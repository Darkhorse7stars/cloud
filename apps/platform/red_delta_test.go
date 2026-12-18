package platform

// red_delta_test.go: what a node's other pods hold against a runner, written to
// fail against the admission they test and kept.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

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
// peaked at 30Gi (33.75Gi with half its headroom) outgrows van: it is refused
// (errOutgrown) and makes no Job, rather than booted to die at the limit.
func TestAJobTooBigForVanBesideItsServingPodIsRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		peak int64
	}{
		{"a 24Gi peak is sized toward it", 24 * gi},
		{"a 30Gi peak outgrows van", 30 * gi},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, "")
			s := clusterService(t, nil, measuredLAN()...)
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
			name, err := launch(s, ctx, cloud.JobEvent{Org: org, Provider: "forge", Repo: "hanzo-inc/wide", ID: 7, Labels: labels, URL: "https://git.hanzo.ai"})
			if c.peak == 24*gi {
				if err != nil {
					t.Fatalf("a 24Gi peak did not start: %v", err)
				}
				job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("%s not made: %v", name, err)
				}
				containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
				lim, _, _ := unstructured.NestedString(containers[0].(map[string]any), "resources", "limits", "memory")
				if lim != "28413Mi" {
					t.Errorf("a 24Gi peak beside van's serving pod has a %s limit, want 28413Mi: above the peak, within what van gives", lim)
				}
				return
			}
			want := "van: no room above its largest peak: 34560Mi needed, 28413Mi at most"
			if !errors.Is(err, errOutgrown) || !strings.Contains(err.Error(), want) {
				t.Fatalf("a 30Gi peak launched or failed some other way: %v, want errOutgrown naming %q", err, want)
			}
			if jobs, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(ctx, metav1.ListOptions{}); err != nil || len(jobs.Items) != 0 {
				t.Fatalf("an outgrown job made Jobs: %v, %v", jobs, err)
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
