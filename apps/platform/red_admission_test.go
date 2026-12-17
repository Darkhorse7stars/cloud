package platform

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"hanzo.ai/cloud/sdk"
)

// redLAN is measuredLAN with hanzo-ci-quota as universe declares it and, when
// vanGi > 0, a pod of that many Gi more on van.
func redLAN(vanGi int) []runtime.Object {
	declared := map[string]any{"pods": "5", "requests.cpu": "16", "requests.memory": "44Gi", "limits.cpu": "18", "limits.memory": "66Gi"}
	objs := slices.DeleteFunc(measuredLAN(), func(o runtime.Object) bool {
		return o.(*unstructured.Unstructured).GetKind() == "ResourceQuota"
	})
	objs = append(objs, runnerQuota(maps.Clone(declared)))
	if vanGi > 0 {
		objs = append(objs, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": "fill", "namespace": "edge"},
			"spec": map[string]any{"nodeName": "van", "containers": []any{map[string]any{"name": "fill",
				"resources": map[string]any{"requests": map[string]any{"cpu": "1", "memory": strings.TrimSpace(redItoa(vanGi)) + "Gi"}}}}},
			"status": map[string]any{"phase": "Running"},
		}})
	}
	return objs
}

// RED-1: a GitHub job refused for room on van (amd64) halves the forge's
// runners on dgx (arm64), where the GitHub job can never run: the room the half
// keeps idles.
func TestRedRivalOnAnotherArchHalvesTheForge(t *testing.T) {
	for _, rival := range []bool{false, true} {
		t.Run(map[bool]string{false: "no github", true: "github waits for van"}[rival], func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, "")
			s := clusterService(t, nil, redLAN(20)...)
			ctx := context.Background()
			gh := cloud.JobEvent{Org: "hanzo", Provider: "github", Repo: "hanzoai/cloud", ID: 9, Labels: []string{"linux-amd64"}, Token: "jit"}
			if rival {
				if _, err := launch(s, ctx, gh); !errors.Is(err, errLane) {
					t.Fatalf("github amd64: %v, want errLane (van full)", err)
				}
			}
			ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", URL: "https://git.hanzo.ai", Token: "reg", Labels: []string{"linux-arm64"}}
			ev.ID = 1
			if _, err := launch(s, ctx, ev); err != nil {
				t.Fatalf("forge 1 on dgx: %v", err)
			}
			ev.ID = 2
			_, err := launch(s, ctx, ev)
			t.Logf("forge 2 on dgx: %v", err)
			if rival {
				gh.ID = 10
				_, gerr := launch(s, ctx, gh)
				t.Logf("github amd64 again: %v", gerr)
				if err != nil && errors.Is(gerr, errLane) {
					t.Errorf("RED-1: forge 2 refused (%v) while the only rival needs van, which the forge does not hold: dgx room idles", err)
				}
			} else if err != nil {
				t.Fatalf("control: forge alone should take dgx: %v", err)
			}
		})
	}
}

// RED-3: the oldest job, heavy, never starts while younger light jobs of its
// lane keep taking the room it needs; on main the lane hold let room gather.
func TestRedHeavyJobStarvesBehindYoungerLights(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, nil, measuredLAN()...)
	ctx := context.Background()
	labels := []string{"linux-amd64"}
	for _, w := range []struct {
		org, repo string
		peak      int64
	}{{"hanzo", "hanzo-inc/engine", 18 * gi}, {"hanzo", "hanzoai/cli", 2119 * mi}} {
		if err := s.State.store.recordRun(ctx, record{org: w.org, workload: workload("forge", w.repo, labels), arch: "amd64", pod: w.repo,
			cpu: 1000, cpuPeak: 2000, mem: w.peak, samples: 40}, recent(0)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := launch(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cli", ID: 1,
		Labels: labels, URL: "https://git.hanzo.ai", Token: "reg"}); err != nil {
		t.Fatalf("light on van: %v", err)
	}
	queue := [][3]string{{"hanzo-inc", "engine", "linux-amd64"}}
	for i := 0; i < 8; i++ {
		queue = append(queue, [3]string{"hanzoai", "cli", "linux-amd64"})
	}
	fc := queueForge(t, queue)
	names := func() []string {
		list, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for i := range list.Items {
			out = append(out, list.Items[i].GetName())
		}
		return out
	}
	running := names()
	for pass := 1; pass <= 5; pass++ {
		before := names()
		queued(s, ctx, fc)
		after := names()
		if slices.Contains(after, "runner-factory-engine-10") {
			t.Logf("engine started on pass %d", pass)
			return
		}
		var fresh []string
		for _, n := range after {
			if !slices.Contains(before, n) {
				fresh = append(fresh, n)
			}
		}
		t.Logf("pass %d: started %v; engine (oldest) waits", pass, fresh)
		// The light that ran longest finishes; the one started this pass runs on.
		for _, n := range running {
			if err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Delete(ctx, n, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		running = fresh
	}
	t.Errorf("RED-3: the oldest job (engine, heavy) never started in 5 passes while younger light jobs of its lane took van each time")
}

// RED-4: one pass with the forge at its half asks — and reads the whole cluster
// for — every forge pool in the queue.
func TestRedPassReadsTheClusterPerPool(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, nil, redLAN(20)...)
	ctx := context.Background()
	if _, err := launch(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "github", Repo: "hanzoai/cloud", ID: 9, Labels: []string{"linux-amd64"}, Token: "jit"}); err == nil {
		t.Fatal("github amd64 should wait for van")
	}
	if _, err := launch(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 1,
		Labels: []string{"linux-arm64"}, URL: "https://git.hanzo.ai", Token: "reg"}); err != nil {
		t.Fatalf("forge 1: %v", err)
	}
	var queue [][3]string
	for i := 0; i < 12; i++ {
		queue = append(queue, [3]string{"hanzoai", "cli", "linux-arm64-p" + redItoa(i)})
	}
	fc := queueForge(t, queue)
	dyn := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)
	dyn.ClearActions()
	n := queued(s, ctx, fc)
	lists := 0
	for _, a := range dyn.Actions() {
		if a.GetVerb() == "list" && a.GetResource().Resource == "pods" && a.GetNamespace() == "" {
			lists++
		}
	}
	t.Logf("12 pools, started %d, cluster-wide pod lists this pass: %d", n, lists)
	// A read lists pods and their metrics: one read for the pass, one after each Job made.
	if want := 2 * (1 + n); lists > want {
		t.Errorf("12 pools listed every pod %d times, want at most %d: one read a pass and one after each launch", lists, want)
	}
}

func redItoa(i int) string { return strconv.Itoa(i) }
