package sandbox

// Where a sandbox can run, and what a lease answers when the one node it can use
// is shut (hanzo-inc/cloud#1143). Before this, a project disk on a cordoned,
// tainted or removed node held the pod Pending for the full start budget and the
// caller got "not running after 5m0s" with the scheduler's tally of every node.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/hanzoai/cloud/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// pvAffinity is the scheduler's refusal from the 2026-11-27 alert, verbatim up
// to where the alert cut it.
const pvAffinity = "0/20 nodes are available: 3 node(s) didn't match PersistentVolume's node affinity, " +
	"4 node(s) didn't match Pod's node affinity/selector, 6 node(s) were unschedulable, 7 node(s) had untolerated taint"

func cordoned(name string) *unstructured.Unstructured {
	n := node(name)
	n.Object["spec"] = map[string]any{"unschedulable": true}
	return n
}

func draining(name string) *unstructured.Unstructured {
	n := node(name)
	n.Object["spec"] = map[string]any{"taints": []any{map[string]any{
		"key": "ToBeDeletedByClusterAutoscaler", "value": "1764400000", "effect": "NoSchedule",
	}}}
	return n
}

func notReady(name string) *unstructured.Unstructured {
	n := node(name)
	n.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "Unknown"}}}
	return n
}

func pressured(name string) *unstructured.Unstructured {
	n := node(name)
	n.SetLabels(map[string]string{k8s.DiskLabel: k8s.DiskPressure})
	return n
}

// unschedulable is a Pending pod the scheduler refused, with no node.
func unschedulable(name, msg string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": "hanzo-sandboxes", "labels": map[string]any{labSandbox: "m_1"}},
		"status": map[string]any{
			"phase": "Pending",
			"conditions": []any{map[string]any{
				"type": "PodScheduled", "status": "False", "reason": "Unschedulable", "message": msg,
			}},
		},
	}}
}

// A DISK ON A NODE THAT TAKES NO PODS REFUSES THE LEASE AT ONCE, typed, and the
// disk is kept: the node exists and may come back with the tenant's work on it.
func TestADiskOnAShutNodeRefusesAtOnceAndIsKept(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		for _, tc := range []struct {
			name string
			node *unstructured.Unstructured
			why  string
		}{
			{"cordoned", cordoned("i-a"), "is cordoned"},
			{"not ready", notReady("i-a"), "is not ready"},
			{"disk pressure", pressured("i-a"), "short of disk"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := Sandbox{ID: "m_1", Org: "acme", Class: "dev", Project: "p", Volume: "m-acme-p-abc"}
				r := fakeRuntime(boundDisk(m.Volume, "i-a"), tc.node)
				err := r.ensureVolume(context.Background(), m)
				var u *unplaced
				if !errors.As(err, &u) || u.Moved || u.Node != "i-a" || !strings.Contains(err.Error(), tc.why) {
					t.Fatalf("want a typed refusal naming i-a (%q), got %v", tc.why, err)
				}
				if got := disks(t, r)[m.Volume]; got == nil || string(got.GetUID()) != "uid-"+m.Volume {
					t.Fatalf("a disk on a shut node was replaced: %v", got)
				}
			})
		}
	})
}

// A DISK ON A NODE THE AUTOSCALER IS REMOVING IS MADE AGAIN, like one whose node
// is already gone: the node answers a GET for a few more minutes, and nothing
// more will ever be scheduled on it.
func TestADiskOnADrainingNodeIsMadeAgain(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		m := Sandbox{ID: "m_1", Org: "acme", Class: "dev", Project: "p", Volume: "m-acme-p-abc"}
		r := fakeRuntime(boundDisk(m.Volume, "i-a"), draining("i-a"))
		if err := r.ensureVolume(context.Background(), m); err != nil {
			t.Fatalf("ensureVolume: %v", err)
		}
		got := disks(t, r)[m.Volume]
		if got == nil || string(got.GetUID()) == "uid-"+m.Volume {
			t.Fatalf("the claim on a draining node was kept: %v", got)
		}
	})
}

// A POD HELD BY ITS DISK ON A SHUT NODE FAILS IN SECONDS, NOT AT THE BUDGET.
func TestAPodHeldByItsDiskOnAShutNodeFailsFast(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		m := Sandbox{ID: "m_1", Org: "acme", Class: "dev", Project: "p", Volume: "m-acme-p-abc", Pod: podName("m_1")}
		r := fakeRuntime(boundDisk(m.Volume, "i-a"), cordoned("i-a"), unschedulable(m.Pod, pvAffinity))
		r.startTimeout, r.pullTimeout = time.Minute, time.Minute
		began := time.Now()
		err := r.waitRunning(context.Background(), m)
		var u *unplaced
		if !errors.As(err, &u) || u.Moved || !u.Disk {
			t.Fatalf("want the disk's node named as shut, got %v", err)
		}
		if time.Since(began) > 5*time.Second {
			t.Fatalf("a pod that can never be placed waited %v", time.Since(began))
		}
	})
}

// CONTROL: a pod the scheduler refuses for capacity, with no disk, waits the
// start budget as before — an autoscaler may yet add the node it needs.
func TestAPodRefusedForCapacityStillWaits(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		m := Sandbox{ID: "m_1", Org: "acme", Class: "exec", Pod: podName("m_1")}
		r := fakeRuntime(unschedulable(m.Pod, "0/9 nodes are available: 9 Insufficient cpu"))
		r.startTimeout, r.pullTimeout = 300*time.Millisecond, time.Minute
		err := r.waitRunning(context.Background(), m)
		var u *unplaced
		if errors.As(err, &u) || err == nil || !strings.Contains(err.Error(), "not running after 300ms") {
			t.Fatalf("want the start budget's refusal, got %v", err)
		}
	})
}

// A DISK WHOSE NODE GOES WHILE ITS POD WAITS IS MADE AGAIN AND THE SANDBOX
// STARTS: one more placement, on a fresh claim, instead of a five-minute 503.
func TestStartMovesASandboxWhoseDiskNodeWentWhileItWaited(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		m := Sandbox{ID: "m_1", Org: "acme", Class: "dev", Project: "p", Volume: "m-acme-p-abc",
			Pod: podName("m_1"), Image: "oci.hanzo.ai/hanzoai/sandbox:dev"}
		r := fakeRuntime(boundDisk(m.Volume, "i-a"), node("i-a"))
		r.startTimeout, r.pullTimeout = 20*time.Second, 20*time.Second
		ctx := context.Background()
		done := make(chan struct{})
		defer close(done)
		go func() {
			// First pod: refused for its disk, and the disk's node is removed.
			first := wait(done, func() *unstructured.Unstructured { return r.pod(ctx, m.Pod) })
			if first == nil {
				return
			}
			_ = r.dyn.Resource(k8s.Nodes).Delete(ctx, "i-a", metav1.DeleteOptions{})
			held := unschedulable(m.Pod, pvAffinity)
			held.SetUID(first.GetUID())
			held.SetLabels(first.GetLabels())
			_, _ = r.pods().Update(ctx, held, metav1.UpdateOptions{})
			// Second pod: a new object under the same name, on a fresh disk.
			second := wait(done, func() *unstructured.Unstructured {
				p := r.pod(ctx, m.Pod)
				if p == nil || p.Object["status"] != nil {
					return nil
				}
				return p
			})
			if second == nil {
				return
			}
			up := runningPod(m.Pod)
			up.SetLabels(second.GetLabels())
			_, _ = r.pods().Update(ctx, up, metav1.UpdateOptions{})
		}()
		if err := r.start(ctx, m, cred{}); err != nil {
			t.Fatalf("start: %v", err)
		}
		if got := disks(t, r)[m.Volume]; got == nil || string(got.GetUID()) == "uid-"+m.Volume {
			t.Fatalf("the claim on the removed node was kept: %v", got)
		}
	})
}

func (r *runtime) pod(ctx context.Context, name string) *unstructured.Unstructured {
	p, err := r.pods().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return p
}

func wait(done <-chan struct{}, f func() *unstructured.Unstructured) *unstructured.Unstructured {
	for {
		if v := f(); v != nil {
			return v
		}
		select {
		case <-done:
			return nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// THE REASON IS THE SPECIFIC ONE. Every pod that is not running yet reads
// "containers with unready status", which is what the 2026-11-29 alert said and
// all it said; the container's own waiting reason comes first now.
func TestPodMessageNamesTheContainerBeforeTheReadyCondition(t *testing.T) {
	pod := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"nodeName": "i-b"},
		"status": map[string]any{
			"phase": "Pending",
			"conditions": []any{map[string]any{
				"type": "Ready", "status": "False", "reason": "ContainersNotReady",
				"message": "containers with unready status: [sandbox]",
			}},
			"containerStatuses": []any{map[string]any{"name": "sandbox", "state": map[string]any{
				"waiting": map[string]any{"reason": "ImagePullBackOff", "message": "Back-off pulling image"},
			}}},
		},
	}}
	if got := podMessage(pod); got != "ImagePullBackOff: Back-off pulling image (node i-b)" {
		t.Fatalf("podMessage = %q", got)
	}
}

// A CALLER CAN TELL "TRY AGAIN" FROM AN OUTAGE: the refusal carries a code.
func TestAnUnplacedStartIsTypedAndRetryable(t *testing.T) {
	err := error(&unplaced{Node: "i-a", Disk: true, Why: "is cordoned"})
	e := unavailable(err, "resume sandbox: %v", err)
	if e.Status != http.StatusServiceUnavailable || e.Code != codeUnplaced || e.Detail["retryable"] != true || e.Detail["node"] != "i-a" {
		t.Fatalf("refusal = %+v", e)
	}
	plain := unavailable(errors.New("boom"), "resume sandbox: boom")
	if plain.Code != "" {
		t.Fatalf("an untyped failure was given a code: %+v", plain)
	}
}
