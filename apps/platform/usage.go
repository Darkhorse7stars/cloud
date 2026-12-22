package platform

// usage.go — what each runner used, kept so the next runner of its workload is
// sized by it (capacity.go size).
//
// While a runner pod runs, its usage is read from metrics.k8s.io every
// usageInterval; when the pod ends, its mean CPU, peak CPU and peak memory are
// written to platform_runner_usage under its org, workload and architecture,
// once, each held to the pod's limits. A runner the kubelet reports OOMKilled is
// recorded as having peaked at its containers' limit, which a reading every
// usageInterval would not show, so its next runner's limit grows past it — also
// when it was killed before its first reading. One replica samples at a time,
// and records only the runs it saw from their start. A cluster that serves no
// metrics API records nothing, and every runner asks the baseline.
//
// A microVM's guest has the pod's memory limit and the runtime's overhead, and
// its own kernel may kill the job's process for memory before the pod's cgroup
// limit is reached. The kubelet then reports the container's exit (137, Error),
// not OOMKilled, as it does for preemption and the Job's deadline, so such a run
// is recorded at its sampled peak, not its limit.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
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
// loses it forgets what it saw; one that takes it records no run that started
// before it did (since), whose early peak it never read — only its kill for
// memory.
func runUsage(s *cloud.Service[state], ctx context.Context) {
	lead := s.Coord.Lead("platform:usage")
	t := time.NewTicker(usageInterval)
	defer t.Stop()
	seen := map[string]*trace{}
	var since time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			err := lead.Do(ctx, func(ctx context.Context) {
				if since.IsZero() {
					since = time.Now()
				}
				sample(s, ctx, seen, since)
			})
			if err != nil {
				clear(seen)
				since = time.Time{}
			}
		}
	}
}

// sample reads the runner pods and their usage once, and records the runs that
// ended. A pod that started before since is followed in part.
func sample(s *cloud.Service[state], ctx context.Context, seen map[string]*trace, since time.Time) {
	k := s.State.k8s
	ns, err := runnerNamespace(ctx, s)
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
		started, _, _ := unstructured.NestedString(p.Object, "status", "startTime")
		at, err := time.Parse(time.RFC3339, started)
		spec, _, _ := unstructured.NestedMap(p.Object, "spec")
		live = append(live, sampled{
			name: p.GetName(), org: a[orgAnnotation], workload: a[workloadAnnotation], arch: a[archAnnotation],
			running: phase != "Succeeded" && phase != "Failed", oom: killedAt(p.Object),
			partial: err == nil && at.Before(since), lim: podLimit(spec), req: podRequest(spec),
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
	running                   bool   // not yet Succeeded or Failed
	oom                       int64  // its memory limit, when a container was killed for memory; else 0
	partial                   bool   // it started before this replica sampled
	lim, req                  amount // what it may hold (podLimit) and what it asked (podRequest)
}

// killedAt is the memory limit of the containers of a pod whose container the
// kubelet reports killed for memory — terminated OOMKilled — and 0 for any other
// pod: the figure a peak is read against (size), not the runtime's overhead
// beside it. Exit 137 alone is any SIGKILL: preemption, the Job's deadline, a
// guest kernel's.
func killedAt(pod map[string]any) int64 {
	statuses, _, _ := unstructured.NestedSlice(pod, "status", "containerStatuses")
	for _, st := range statuses {
		m, _ := st.(map[string]any)
		for _, state := range []string{"state", "lastState"} {
			if reason, _, _ := unstructured.NestedString(m, state, "terminated", "reason"); reason == "OOMKilled" {
				spec, _, _ := unstructured.NestedMap(pod, "spec")
				overhead, _, _ := unstructured.NestedMap(spec, "overhead")
				return podLimit(spec).sub(read(overhead, 0)).mem
			}
		}
	}
	return 0
}

// trace is what one runner pod's samples have shown so far: CPU summed over
// samples and at its peak, and memory at its peak. A partial trace began after
// its pod did; a done one was recorded, and is kept until its pod is gone.
type trace struct {
	org, workload, arch string
	cpu, cpuPeak, mem   int64
	samples             int64
	partial, done       bool
}

// record is one finished runner's usage, as the table keeps it: mean and peak
// CPU in millicores, peak memory in bytes.
type record struct {
	org, workload, arch, pod string
	cpu, cpuPeak, mem        int64
	samples                  int64
}

// fold adds one pass's usage to seen and answers the runs that ended — a pod
// that finished or is gone — each once. A reading past the pod's limits counts
// at them. A pod killed for memory is a run that peaked at its limit, read or
// not; a run followed only in part is otherwise not answered. A pod that
// carries no workload (a runner made before sizing) is not followed.
func fold(seen map[string]*trace, pods []sampled, usage map[string]amount) []record {
	listed := map[string]bool{}
	var out []record
	end := func(name string, o *trace) {
		if o.done || o.partial {
			return
		}
		o.done = true
		r := record{org: o.org, workload: o.workload, arch: o.arch, pod: name, cpu: o.cpu, cpuPeak: o.cpuPeak, mem: o.mem, samples: o.samples}
		if o.samples > 0 {
			r.cpu = o.cpu / o.samples
		}
		out = append(out, r)
	}
	for _, p := range pods {
		listed[p.name] = true
		if p.workload == "" || p.org == "" {
			continue
		}
		o := seen[p.name]
		u, read := usage[p.name]
		read = read && p.running
		if o == nil {
			switch {
			case read:
				o = &trace{org: p.org, workload: p.workload, arch: p.arch, partial: p.partial}
			case p.oom > 0:
				// Killed before its first reading: what it asked is all that is
				// known of its CPU.
				o = &trace{org: p.org, workload: p.workload, arch: p.arch, cpu: p.req.cpu, cpuPeak: p.req.cpu}
			default:
				continue
			}
			seen[p.name] = o
		}
		if p.oom > 0 {
			o.mem, o.partial = max(o.mem, p.oom), false
		}
		if !p.running {
			end(p.name, o)
			continue
		}
		if !read {
			continue
		}
		if p.lim.cpu > 0 {
			u.cpu = min(u.cpu, p.lim.cpu)
		}
		if p.lim.mem > 0 {
			u.mem = min(u.mem, p.lim.mem)
		}
		o.cpu += u.cpu
		o.cpuPeak, o.mem = max(o.cpuPeak, u.cpu), max(o.mem, u.mem)
		o.samples++
	}
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		if listed[name] {
			continue
		}
		end(name, seen[name])
		delete(seen, name)
	}
	slices.SortFunc(out, func(a, b record) int { return strings.Compare(a.pod, b.pod) })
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

// runs is a workload's newest n finished runs on one architecture that ended
// at or after since, newest first.
func (s *Store) runs(ctx context.Context, org, workload, arch string, n int, since time.Time) ([]run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT cpu, cpu_peak, memory FROM platform_runner_usage WHERE org=$1 AND workload=$2 AND arch=$3 AND ended_at >= $4 ORDER BY ended_at DESC, pod DESC LIMIT $5`,
		org, workload, arch, since.Unix(), n)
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
