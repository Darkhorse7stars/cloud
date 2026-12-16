package platform

// usage.go — what each runner used, kept so the next runner of its workload is
// sized by it (capacity.go size).
//
// While a runner pod runs, its usage is read from metrics.k8s.io every
// usageInterval; when the pod ends, its mean CPU, peak CPU and peak memory are
// written to platform_runner_usage under its org, workload and architecture,
// once. A runner killed for memory is recorded as having peaked at its limit,
// which a reading every usageInterval would not show, so its next runner's
// limit grows past it. One replica samples at a time. A cluster that serves no
// metrics API records nothing, and every runner asks the baseline.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// usageInterval is how often a runner is sampled: the metrics server's own
	// resolution, so each sample is a new reading.
	usageInterval = 15 * time.Second
	// usageKept is how many runs of one workload the table keeps, and the most the
	// window switch may ask for.
	usageKept = 200
	// What a runner pod carries for its sampler: the workload it is sized and
	// recorded under, its org, and the architecture of the node it was pinned to.
	workloadAnnotation = "hanzo.ai/workload"
	orgAnnotation      = "hanzo.ai/org"
	archAnnotation     = "hanzo.ai/arch"
)

// metricsAbsentLog says once that the cluster serves no metrics API.
var metricsAbsentLog atomic.Bool

// runUsage samples the runners while this replica holds the loop. A replica that
// loses it forgets what it saw, so a run it saw only part of is never recorded.
func runUsage(s *cloud.Service[state], ctx context.Context) {
	lead := s.Coord.Lead("platform:usage")
	t := time.NewTicker(usageInterval)
	defer t.Stop()
	seen := map[string]*trace{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := lead.Do(ctx, func(ctx context.Context) { sample(s, ctx, seen) }); err != nil {
				clear(seen)
			}
		}
	}
}

// sample reads the runner pods and their usage once, and records the runs that ended.
func sample(s *cloud.Service[state], ctx context.Context, seen map[string]*trace) {
	k := s.State.k8s
	ns, err := ownNamespace()
	if err != nil || k.ready() != nil {
		return
	}
	pods, err := k.dyn.Resource(k8s.Pods).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: "hanzo.ai/runner"})
	if err != nil {
		s.Log.Warn("runner usage: list runner pods", "err", err)
		return
	}
	metrics, err := k.dyn.Resource(k8s.PodMetrics).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: "hanzo.ai/runner"})
	if err != nil {
		if metricsAbsentLog.CompareAndSwap(false, true) {
			s.Log.Info("runner usage: metrics.k8s.io unreadable; runners are sized by the baseline until it answers", "err", err)
		}
		return
	}
	metricsAbsentLog.Store(false)
	usage := map[string]amount{}
	for i := range metrics.Items {
		var u amount
		containers, _, _ := unstructured.NestedSlice(metrics.Items[i].Object, "containers")
		for _, c := range containers {
			m, _ := c.(map[string]any)
			list, _, _ := unstructured.NestedMap(m, "usage")
			u = u.add(read(list, 0))
		}
		usage[metrics.Items[i].GetName()] = u
	}
	var live []sampled
	for i := range pods.Items {
		p := &pods.Items[i]
		a := p.GetAnnotations()
		phase, _, _ := unstructured.NestedString(p.Object, "status", "phase")
		live = append(live, sampled{
			name: p.GetName(), org: a[orgAnnotation], workload: a[workloadAnnotation], arch: a[archAnnotation],
			running: phase != "Succeeded" && phase != "Failed", oom: killedAt(p.Object),
		})
	}
	now := time.Now()
	for _, r := range fold(seen, live, usage) {
		if err := s.State.store.recordRun(ctx, r, now); err != nil {
			s.Log.Warn("runner usage: not recorded", "pod", r.pod, "workload", r.workload, "err", err)
			continue
		}
		s.Log.Info("runner usage recorded", "org", r.org, "workload", r.workload, "arch", r.arch, "pod", r.pod,
			"cpu", milli(r.cpu), "cpu_peak", milli(r.cpuPeak), "memory", binary(r.mem), "samples", r.samples)
	}
}

// sampled is one runner pod as a sampling pass reads it.
type sampled struct {
	name, org, workload, arch string
	running                   bool  // not yet Succeeded or Failed
	oom                       int64 // its memory limit, when a container was killed for memory; else 0
}

// killedAt is the memory limit of a pod whose container was killed for memory
// — terminated OOMKilled, or with exit code 137, the SIGKILL a microVM's
// guest kernel answers memory exhaustion with — and 0 for any other pod.
func killedAt(pod map[string]any) int64 {
	statuses, _, _ := unstructured.NestedSlice(pod, "status", "containerStatuses")
	for _, st := range statuses {
		m, _ := st.(map[string]any)
		for _, state := range []string{"state", "lastState"} {
			reason, _, _ := unstructured.NestedString(m, state, "terminated", "reason")
			code, _, _ := unstructured.NestedInt64(m, state, "terminated", "exitCode")
			if reason == "OOMKilled" || code == 137 {
				spec, _, _ := unstructured.NestedMap(pod, "spec")
				return podMemLimit(spec)
			}
		}
	}
	return 0
}

// trace is what one runner pod's samples have shown so far: CPU summed over
// samples and at its peak, and memory at its peak.
type trace struct {
	org, workload, arch string
	cpu, cpuPeak, mem   int64
	samples             int64
}

// record is one finished runner's usage, as the table keeps it: mean and peak
// CPU in millicores, peak memory in bytes.
type record struct {
	org, workload, arch, pod string
	cpu, cpuPeak, mem        int64
	samples                  int64
}

// fold adds one pass's usage to seen and answers the runs that ended — a pod
// that finished or is gone — each once, forgetting it. A pod that carries no
// workload (a runner made before sizing) is not followed.
func fold(seen map[string]*trace, pods []sampled, usage map[string]amount) []record {
	running := map[string]bool{}
	for _, p := range pods {
		if o := seen[p.name]; o != nil && p.oom > 0 {
			o.mem = max(o.mem, p.oom)
		}
		if !p.running || p.workload == "" || p.org == "" {
			continue
		}
		running[p.name] = true
		u, ok := usage[p.name]
		if !ok {
			continue
		}
		o := seen[p.name]
		if o == nil {
			o = &trace{org: p.org, workload: p.workload, arch: p.arch}
			seen[p.name] = o
		}
		o.cpu += u.cpu
		o.cpuPeak, o.mem = max(o.cpuPeak, u.cpu), max(o.mem, u.mem)
		o.samples++
	}
	var out []record
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		if running[name] {
			continue
		}
		o := seen[name]
		out = append(out, record{
			org: o.org, workload: o.workload, arch: o.arch, pod: name,
			cpu: o.cpu / o.samples, cpuPeak: o.cpuPeak, mem: o.mem, samples: o.samples,
		})
		delete(seen, name)
	}
	return out
}

// recordRun keeps one finished runner's usage, once per pod, and lets its
// workload's runs past the newest usageKept go.
func (s *Store) recordRun(ctx context.Context, r record, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record runner usage: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO platform_runner_usage (org,pod,workload,arch,cpu,cpu_peak,memory,ended_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`,
		r.org, r.pod, r.workload, r.arch, r.cpu, r.cpuPeak, r.mem, at.Unix()); err != nil {
		return fmt.Errorf("record runner usage: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM platform_runner_usage WHERE org=$1 AND workload=$2 AND arch=$3 AND pod NOT IN (
		   SELECT pod FROM platform_runner_usage WHERE org=$4 AND workload=$5 AND arch=$6 ORDER BY ended_at DESC, pod DESC LIMIT $7)`,
		r.org, r.workload, r.arch, r.org, r.workload, r.arch, usageKept); err != nil {
		return fmt.Errorf("record runner usage: %w", err)
	}
	return tx.Commit()
}

// runs is a workload's newest n finished runs on one architecture, newest first.
func (s *Store) runs(ctx context.Context, org, workload, arch string, n int) ([]run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT cpu, cpu_peak, memory FROM platform_runner_usage WHERE org=$1 AND workload=$2 AND arch=$3 ORDER BY ended_at DESC, pod DESC LIMIT $4`,
		org, workload, arch, n)
	if err != nil {
		return nil, fmt.Errorf("runner usage: %w", err)
	}
	defer rows.Close()
	var out []run
	for rows.Next() {
		var r run
		if err := rows.Scan(&r.cpu, &r.peak, &r.mem); err != nil {
			return nil, fmt.Errorf("runner usage: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
