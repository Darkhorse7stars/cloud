package platform

// red_capacity_test.go: how runner admission charges a node, written to fail
// against the admission they test and kept.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// boundPodOf is the pod the Job controller and scheduler would make for Job
// name, bound to node, built as bind builds it but not written.
func boundPodOf(t *testing.T, s *cloud.Service[state], name, node string) *unstructured.Unstructured {
	t.Helper()
	ctx := context.Background()
	job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(job.Object, "spec", "template", "spec")
	spec["nodeName"] = node
	spec["overhead"] = map[string]any{"cpu": "1", "memory": "6Gi"}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": name + "-pod", "namespace": "hanzo", "creationTimestamp": time.Now().UTC().Format(time.RFC3339),
			"labels": map[string]any{"hanzo.ai/runner": job.GetLabels()["hanzo.ai/runner"], "job-name": name,
				"controller-uid": string(job.GetUID()), "batch.kubernetes.io/controller-uid": string(job.GetUID())},
		},
		"spec":   spec,
		"status": map[string]any{"phase": "Pending"},
	}}
}

// A runner pod is charged to its node by its own requests or by its Job's pin,
// read from one list of the pods: bound as the pods are listed, or just after
// and before the Jobs are, it holds van's room for one baseline runner, and a
// second is refused. A read that listed pods twice would charge a pod bound
// between the two lists by neither.
func TestARunnerBoundWhileTheClusterIsReadHoldsItsRoom(t *testing.T) {
	for _, at := range []string{"pods", "jobs"} {
		t.Run("bound as the "+at+" are listed", func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, "")
			ctx := context.Background()
			s := clusterService(t, nil, measuredLAN()...)
			ev := cloud.JobEvent{Provider: "forge", Org: "hanzo", Repo: "hanzoai/cloud", URL: "https://git.hanzo.ai", Token: "reg", Labels: []string{"heavy-linux-amd64"}, ID: 10}
			a, err := launch(s, ctx, ev)
			if err != nil {
				t.Fatal(err)
			}
			pod := boundPodOf(t, s, a, "van")
			fake := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)
			lists, fired := 0, false
			fake.PrependReactor("list", "*", func(act clienttesting.Action) (bool, runtime.Object, error) {
				res := act.GetResource()
				if res.Resource == "pods" && res.Group == "" {
					lists++
				}
				if res.Resource == at && !fired && (at == "pods" || lists > 0) {
					fired = true
					if err := fake.Tracker().Create(k8s.Pods, pod.DeepCopy(), "hanzo"); err != nil {
						t.Error(err)
					}
				}
				return false, nil, nil
			})
			ev.ID = 11
			b, err := launch(s, ctx, ev)
			if !fired {
				t.Fatalf("%s bound at no read of the %s", a, at)
			}
			if lists != 1 {
				t.Errorf("one admission listed the pods %d times", lists)
			}
			if err == nil {
				t.Fatalf("second 16Gi runner %s admitted to van beside %s (bound there): van's room for one baseline runner counted twice", b, a)
			}
		})
	}
}

// A microVM's pod metrics read its guest's container alone, while the node's
// use holds its whole sandbox: what the node's other pods use is its use less
// every microVM's memory.max. With one 8Gi runner's sandbox at its 14Gi beside
// the 10Gi serving pod, van (43.75Gi of room) takes a second and refuses a
// third.
func TestAMicroVMsHostMemoryIsCountedOnce(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	ctx := context.Background()
	s := clusterService(t, nil, measuredLAN()...)
	light := []string{"linux-amd64"}
	work := workload("github", "hanzoai/universe", light)
	if err := s.State.store.recordRun(ctx, record{org: "hanzo", workload: work, arch: "amd64", pod: "u0",
		cpu: 1000, cpuPeak: 2000, mem: 2119 * mi, samples: 40}, recent(0)); err != nil {
		t.Fatal(err)
	}
	ev := cloud.JobEvent{Provider: "github", Org: "hanzo", Repo: "hanzoai/universe", Token: "jit", Labels: light, ID: 1}
	name, err := launch(s, ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	bind(t, s, name, "van")
	fake := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)
	// van: the serving pod at its 10Gi request and runner 1's VM at its 14Gi
	// memory.max; the guest container at 2.3Gi.
	if err := fake.Tracker().Create(k8s.NodeMetrics, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "NodeMetrics", "metadata": map[string]any{"name": "van"},
		"usage": map[string]any{"cpu": "6", "memory": "24Gi"},
	}}, ""); err != nil {
		t.Fatal(err)
	}
	if err := fake.Tracker().Create(k8s.PodMetrics, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics",
		"metadata":   map[string]any{"name": name + "-pod", "namespace": "hanzo", "labels": map[string]any{"hanzo.ai/runner": "github"}},
		"containers": []any{map[string]any{"name": "runner", "usage": map[string]any{"cpu": "1", "memory": "2355Mi"}}},
	}}, "hanzo"); err != nil {
		t.Fatal(err)
	}
	ev.ID = 2
	if _, err := launch(s, ctx, ev); err != nil {
		t.Fatalf("second 8Gi runner on van (24Gi used of 43.75Gi room, 14Gi more needed): %v", err)
	}
	ev.ID = 3
	if _, err := launch(s, ctx, ev); err == nil || !strings.Contains(err.Error(), "van: no room for memory: 14Gi asked, 5885Mi free") {
		t.Fatalf("third 8Gi runner on van (38Gi held of 43.75Gi room): %v", err)
	}
}

// A runner's memory is the largest peak its workload reached with at least half
// its headroom, or it is not launched: a node whose room for a runner is 34Gi
// refuses a workload that peaked at 36Gi (40.5Gi needed), boots one that peaked
// at 30Gi (33.75Gi needed) at 34Gi, and, once that runner is killed for memory
// and recorded at its limit, refuses the next rather than boot it at the same
// size. With every node of its kind too small the job
// is errOutgrown, which holds no lane; with another node only full, it waits for
// that node's room.
func TestARunnerIsSizedAboveItsLargestPeak(t *testing.T) {
	n := node{name: "big", labels: map[string]string{"kubernetes.io/arch": "amd64", microVMNodeLabel: "true"},
		alloc: amount{32000, 50 * gi, 400 * gi}}
	pl := placement{need: need{arch: "amd64"}, selector: map[string]string{microVMNodeLabel: "true"},
		overhead: amount{1000, 6 * gi, 0}, bounds: bounds{max: boundless, pod: boundless, ratio: boundless},
		runs: map[string][]run{"amd64": {{cpu: 1000, peak: 2000, mem: 36 * gi}}}, policy: policy{reserve: 20, headroom: 25, window: 20}}
	if c, err := pl.place([]node{n}); err == nil {
		t.Errorf("admitted at %dMi with a known 36Gi peak (clamped=%q): boots below its peak", c.shape.lim.mem/mi, c.clamped)
	} else if want := "big: no room above its largest peak: 41472Mi needed, 34Gi at most"; !strings.Contains(err.Error(), want) || !errors.Is(err, errOutgrown) || errors.Is(err, errTooManyRunners) {
		t.Errorf("refusal %q, want errOutgrown naming %q", err, want)
	}
	full := node{name: "huge", labels: n.labels, alloc: amount{32000, 100 * gi, 400 * gi}, held: amount{mem: 80 * gi}}
	if _, err := pl.place([]node{n, full}); !errors.Is(err, errLane) || !strings.Contains(err.Error(), "huge: no room for memory") {
		t.Errorf("one node too small and one full: %v, want errLane", err)
	}
	pl.runs["amd64"] = []run{{cpu: 1000, peak: 2000, mem: 30 * gi}}
	c, err := pl.place([]node{n})
	if err != nil || c.shape.req.mem != 34*gi || c.shape.lim.mem != 34*gi {
		t.Fatalf("a 30Gi peak on a node with 34Gi of room: %+v, %v", c.shape, err)
	}
	pl.runs["amd64"] = []run{{cpu: 1000, peak: 2000, mem: c.shape.lim.mem}} // killed for memory: recorded at its limit
	if c2, err := pl.place([]node{n}); err == nil {
		t.Errorf("after an OOM at %dMi the next runner is %dMi: the ratchet cannot grow", c.shape.lim.mem/mi, c2.shape.lim.mem/mi)
	} else if want := "big: no room above its largest peak: 39168Mi needed, 34Gi at most"; !strings.Contains(err.Error(), want) {
		t.Errorf("refusal %q, want %q", err, want)
	}
}
