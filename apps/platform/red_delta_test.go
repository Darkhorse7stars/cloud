package platform

// red_delta_test.go: what a node's other pods hold against a runner, written to
// fail against the admission they test and kept.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

// van gives one runner 28413Mi at most beside its 10Gi serving pod, which no
// runner finishing frees: 80% of its 54.68Gi, less the serving pod, less the 6Gi
// overhead. A workload that peaked at 24Gi, whose headroom (30Gi) does not fit
// there but half of it (27Gi) does, is sized toward its peak and starts. One that
// peaked at 30Gi (33.75Gi with half its headroom) outgrows van: it holds no lane,
// the job behind it starts, and why it waits is said once an hour, not every
// pass.
func TestAJobTooBigForVanBesideItsServingPodHoldsNoLane(t *testing.T) {
	for _, c := range []struct {
		name string
		peak int64
		run  string // the Job made on the first pass
	}{
		{"a 24Gi peak is sized toward it", 24 * gi, "runner-factory-wide-7"},
		{"a 30Gi peak outgrows van", 30 * gi, "runner-factory-cloud-8"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, "")
			s := clusterService(t, nil, measuredLAN()...)
			var buf bytes.Buffer
			s.Log = luxlog.New("test").Output(&buf)
			ctx := context.Background()
			org, err := forge.Org("hanzo-inc")
			if err != nil {
				t.Fatal(err)
			}
			labels := []string{"linux-amd64"}
			if err := s.State.store.recordRun(ctx, record{org: org, workload: workload("forge", "hanzo-inc/wide", labels), arch: "amd64", pod: "w0",
				cpu: 1000, cpuPeak: 2000, mem: c.peak, samples: 40}, recent(0)); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/admin/actions/jobs":
					_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 2, "jobs": []map[string]any{
						{"id": 7, "labels": labels, "url": "https://git.hanzo.ai/v1/repos/hanzo-inc/wide/actions/jobs/7"},
						{"id": 8, "labels": []string{"heavy-linux-amd64"}, "url": "https://git.hanzo.ai/v1/repos/hanzo-inc/cloud/actions/jobs/8"},
					}})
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
				t.Fatalf("started %d, want 1\n%s", n, buf.String())
			}
			job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, c.run, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("%s not made: %v\n%s", c.run, err, buf.String())
			}
			if c.peak == 24*gi {
				containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
				lim, _, _ := unstructured.NestedString(containers[0].(map[string]any), "resources", "limits", "memory")
				if lim != "28413Mi" {
					t.Errorf("a 24Gi peak beside van's serving pod has a %s limit, want 28413Mi: above the peak, within what van gives", lim)
				}
				return
			}
			// The second pass asks for job 7 again, and job 8 has its runner.
			queued(s, ctx, fc.Machine())
			if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, "runner-factory-wide-7", metav1.GetOptions{}); err == nil {
				t.Fatal("job 7 got a runner below its 30Gi peak")
			}
			want := "van: no room above its largest peak: 34560Mi needed, 28413Mi at most"
			if logs := buf.String(); strings.Count(logs, "job outgrows every node") != 1 || !strings.Contains(logs, want) || !strings.Contains(logs, `"ages_out_after":"168h0m0s"`) {
				t.Fatalf("two passes logged:\n%s\nwant one outgrown line naming %q", logs, want)
			}
		})
	}
}

// A pod that is no microVM holds what it uses where that is more than it
// requests: its pod metrics read its own memory on the host. dgx's serving pod
// asks 20Gi and uses 40Gi while its two 22Gi microVMs sit at 5Gi each, so the
// node's 50Gi use less the microVMs' memory.max (6Gi) would hide it; counted at
// its use, a third microVM (40Gi + 3x22Gi of dgx's 94.15Gi of room) is refused.
// Node use alone cannot tell the serving pod's memory from the microVMs'.
func TestAServingPodsUseAboveItsRequestIsCounted(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	ctx := context.Background()
	s := clusterService(t, nil, measuredLAN()...)
	fake := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)
	if err := fake.Tracker().Create(k8s.Pods, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "svc", "namespace": "serving"},
		"spec":   map[string]any{"nodeName": "dgx", "containers": []any{map[string]any{"name": "svc", "resources": map[string]any{"requests": map[string]any{"cpu": "2", "memory": "20Gi"}}}}},
		"status": map[string]any{"phase": "Running"},
	}}, "serving"); err != nil {
		t.Fatal(err)
	}
	ev := cloud.JobEvent{Provider: "forge", Org: "hanzo", Repo: "hanzoai/cloud", URL: "https://git.hanzo.ai", Token: "reg", Labels: []string{"heavy-linux-arm64"}}
	for id := int64(1); id <= 2; id++ {
		ev.ID = id
		name, err := launch(s, ctx, ev)
		if err != nil {
			t.Fatal(err)
		}
		bind(t, s, name, "dgx")
	}
	if err := fake.Tracker().Create(k8s.NodeMetrics, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "NodeMetrics", "metadata": map[string]any{"name": "dgx"},
		"usage": map[string]any{"cpu": "6", "memory": "50Gi"},
	}}, ""); err != nil {
		t.Fatal(err)
	}
	if err := fake.Tracker().Create(k8s.PodMetrics, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics", "metadata": map[string]any{"name": "svc", "namespace": "serving"},
		"containers": []any{map[string]any{"name": "svc", "usage": map[string]any{"cpu": "2", "memory": "40Gi"}}},
	}}, "serving"); err != nil {
		t.Fatal(err)
	}
	ev.ID = 3
	if name, err := launch(s, ctx, ev); err == nil || !strings.Contains(err.Error(), "dgx: no room for memory limits: 22Gi asked, 10393Mi free") {
		t.Fatalf("third 22Gi microVM %q beside a serving pod using 40Gi: %v", name, err)
	}
}

// A peak older than historyAge no longer governs: the 38Gi peak that outgrew
// van eight days ago leaves its workload with no history, and its next job
// starts at the baseline.
func TestAnOutgrownPeakAgesOut(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	ctx := context.Background()
	s := clusterService(t, nil, measuredLAN()...)
	labels := []string{"linux-amd64"}
	if err := s.State.store.recordRun(ctx, record{org: "hanzo", workload: workload("forge", "hanzoai/big", labels), arch: "amd64", pod: "b0",
		cpu: 1000, cpuPeak: 2000, mem: 38 * gi, samples: 40}, time.Now().Add(-historyAge-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	ev := cloud.JobEvent{Provider: "forge", Org: "hanzo", Repo: "hanzoai/big", URL: "https://git.hanzo.ai", Token: "reg", Labels: labels, ID: 1}
	name, err := launch(s, ctx, ev)
	if err != nil {
		t.Fatalf("a job whose only peak is eight days old: %v", err)
	}
	job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
	if lim, _, _ := unstructured.NestedString(containers[0].(map[string]any), "resources", "limits", "memory"); lim != "16Gi" {
		t.Fatalf("memory limit %s, want the baseline 16Gi", lim)
	}
}
