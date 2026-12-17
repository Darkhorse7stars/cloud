package platform

// red_final_test.go: how a runner killed by its guest, a job's own runner and a
// sandbox's microVM weigh in admission, written to fail against the admission
// they test and kept.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// memLimit is the runner container's memory limit on Job name.
func memLimit(t *testing.T, s *cloud.Service[state], name string) string {
	t.Helper()
	job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
	lim, _, _ := unstructured.NestedString(containers[0].(map[string]any), "resources", "limits", "memory")
	return lim
}

// A microVM's guest kernel kills at the limit with exit 137 and no OOMKilled
// reason (killedAt = 0), so the run is recorded at its sampled peak (a 15 s
// PodMetrics reading), below the limit it died at. Sized from that peak with
// half its headroom, the next runner needs more than that limit: on van, which
// gives a runner 28413Mi, it is refused (errOutgrown) rather than booted again at
// 28413Mi to die the same way.
func TestAGuestKillAtTheLimitIsNotRetriedAtTheSameLimit(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	ctx := context.Background()
	s := clusterService(t, nil, measuredLAN()...)
	labels := []string{"linux-amd64"}
	work := workload("forge", "hanzoai/wide", labels)
	if err := s.State.store.recordRun(ctx, record{org: "hanzo", workload: work, arch: "amd64", pod: "w0",
		cpu: 1000, cpuPeak: 2000, mem: 24 * gi, samples: 40}, recent(0)); err != nil {
		t.Fatal(err)
	}
	ev := cloud.JobEvent{Provider: "forge", Org: "hanzo", Repo: "hanzoai/wide", URL: "https://git.hanzo.ai", Token: "reg", Labels: labels, ID: 1}
	first, err := launch(s, ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	died := memLimit(t, s, first)
	if died != "28413Mi" {
		t.Fatalf("first runner %s, want 28413Mi, all van gives beside its serving pod", died)
	}

	// Its guest kernel kills it at the limit: exit 137, no OOMKilled reason.
	pod := map[string]any{
		"spec": map[string]any{"containers": []any{map[string]any{"name": "runner",
			"resources": map[string]any{"limits": map[string]any{"memory": died}}}}},
		"status": map[string]any{"containerStatuses": []any{map[string]any{"name": "runner",
			"state": map[string]any{"terminated": map[string]any{"exitCode": int64(137), "reason": "Error"}}}}},
	}
	lim := 28413 * mi
	seen := map[string]*trace{}
	fold(seen, []sampled{{name: first, org: "hanzo", workload: work, arch: "amd64", running: true, lim: amount{mem: lim}}},
		map[string]amount{first: {cpu: 2000, mem: lim - 300*mi}})
	recs := fold(seen, []sampled{{name: first, org: "hanzo", workload: work, arch: "amd64", running: false, oom: killedAt(pod), lim: amount{mem: lim}}}, nil)
	if len(recs) != 1 || recs[0].mem != lim-300*mi {
		t.Fatalf("recorded %+v, want one run at its sampled peak %d", recs, lim-300*mi)
	}
	if err := s.State.store.recordRun(ctx, recs[0], time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := deleteJob(ctx, s.State.k8s, "hanzo", first, ""); err != nil {
		t.Fatal(err)
	}

	ev.ID = 2
	second, err := launch(s, ctx, ev)
	if err != nil {
		return // refused (errOutgrown): the loop is broken
	}
	if again := memLimit(t, s, second); again == died {
		t.Fatalf("a runner whose guest was killed at %s (sampled peak %dMi) is booted again at %s: same limit, same kill, never errOutgrown",
			died, (lim-300*mi)/mi, again)
	}
}

// A job whose runner Job exists but has not yet registered is still queued at
// the forge. The next pass does not ask for it again: asked, its own pinned
// runner would hold the node's room, the re-ask be refused for room (errLane)
// and its lane be held, so the smaller job behind it that dgx has room for would
// not start.
func TestAJobsOwnUnregisteredRunnerDoesNotHoldItsLane(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, nil, measuredLAN()...)
	var buf bytes.Buffer
	s.Log = luxlog.New("test").Output(&buf)
	ctx := context.Background()
	org, err := forge.Org("hanzo-inc")
	if err != nil {
		t.Fatal(err)
	}
	heavy := []string{"heavy-linux-arm64"}
	if err := s.State.store.recordRun(ctx, record{org: org, workload: workload("forge", "hanzo-inc/big", heavy), arch: "arm64", pod: "b0",
		cpu: 1000, cpuPeak: 2000, mem: 40 * gi, samples: 40}, recent(0)); err != nil {
		t.Fatal(err)
	}
	var pass atomic.Int32
	big := map[string]any{"id": 7, "labels": heavy, "url": "https://git.hanzo.ai/v1/repos/hanzo-inc/big/actions/jobs/7"}
	small := map[string]any{"id": 9, "labels": []string{"linux-arm64"}, "url": "https://git.hanzo.ai/v1/repos/hanzo-inc/small/actions/jobs/9"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/admin/actions/jobs":
			jobs := []map[string]any{big}
			switch pass.Load() {
			case 1:
				jobs = append(jobs, small)
			case 2:
				jobs = []map[string]any{small}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(jobs), "jobs": jobs})
		case "POST /v1/orgs/hanzo-inc/actions/runners/registration-token":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "reg"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	fc, err := forge.New(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if n := queued(s, ctx, fc.Machine()); n != 1 {
		t.Fatalf("pass 0 started %d, want job 7's 50Gi runner on dgx\n%s", n, buf.String())
	}
	// Job 7's runner is pinned to dgx and booting; the forge still lists job 7.
	pass.Store(1)
	queued(s, ctx, fc.Machine())
	if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, "runner-factory-small-9", metav1.GetOptions{}); err != nil {
		pass.Store(2)
		alone := queued(s, ctx, fc.Machine())
		t.Fatalf("job 9 (16Gi) did not start beside job 7's own pinned 50Gi runner on dgx (94.15Gi of room); "+
			"asked alone on the next pass it starts %d runner(s): job 7's re-ask held the arm64 lane\n%s", alone, buf.String())
	}
}

// kata-fc is a second microVM RuntimeClass on the same nodes (universe
// infra/k8s/kata/runtimeclass.yaml; a sandbox lease may ask for it). Its guest is
// sized from the pod's limit and its pod metrics read only the guest's
// container, as kata-clh's do. Every RuntimeClass with a Kata handler is a
// microVM, held at its memory.max: a kata-fc sandbox with a 64Gi limit and a 2Gi
// request holds 70Gi of dgx, not 2Gi, so dgx admits one 16Gi runner beside it.
func TestAFirecrackerMicroVMIsCountedAtItsMemoryMax(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	ctx := context.Background()
	s := clusterService(t, nil, measuredLAN()...)
	fake := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)
	if err := fake.Tracker().Create(k8s.Pods, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "lease", "namespace": "sandbox"},
		"spec": map[string]any{"nodeName": "dgx", "runtimeClassName": "kata-fc",
			"overhead":   map[string]any{"cpu": "1", "memory": "6Gi"},
			"containers": []any{map[string]any{"name": "box", "resources": map[string]any{"requests": map[string]any{"cpu": "1", "memory": "2Gi"}, "limits": map[string]any{"cpu": "8", "memory": "64Gi"}}}}},
		"status": map[string]any{"phase": "Running"},
	}}, "sandbox"); err != nil {
		t.Fatal(err)
	}
	if err := fake.Tracker().Create(k8s.NodeMetrics, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "NodeMetrics", "metadata": map[string]any{"name": "dgx"},
		"usage": map[string]any{"cpu": "2", "memory": "10Gi"},
	}}, ""); err != nil {
		t.Fatal(err)
	}
	if err := fake.Tracker().Create(k8s.PodMetrics, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics", "metadata": map[string]any{"name": "lease", "namespace": "sandbox"},
		"containers": []any{map[string]any{"name": "box", "usage": map[string]any{"cpu": "1", "memory": "1Gi"}}},
	}}, "sandbox"); err != nil {
		t.Fatal(err)
	}
	// dgx: 94.15Gi of room; the sandbox at memory.max holds 70Gi (64Gi + 6Gi), so
	// one 16Gi runner (22Gi with its overhead) fits and a second does not.
	ev := cloud.JobEvent{Provider: "forge", Org: "hanzo", Repo: "hanzoai/cloud", URL: "https://git.hanzo.ai", Token: "reg", Labels: []string{"linux-arm64"}}
	admitted := 0
	for id := int64(1); id <= 4; id++ {
		ev.ID = id
		if _, err := launch(s, ctx, ev); err == nil {
			admitted++
		}
	}
	if admitted > 1 {
		t.Fatalf("dgx admitted %d 16Gi runners beside a 64Gi kata-fc microVM: %dGi of microVM memory.max on 117.69Gi", admitted, 70+22*admitted)
	}
}
