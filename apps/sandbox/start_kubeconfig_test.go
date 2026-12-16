package sandbox

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"

	"hanzo.ai/account"
	"hanzo.ai/cloud/internal/sqltest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/remotecommand"
	"zap-proto.io/zip"
)

// recorder is a streamer that answers every exec successfully and remembers what
// it was asked to run and what it was handed on stdin. It is the whole cluster
// these tests need: the question is not what the pod does with the kubeconfig, it
// is whether the write is ATTEMPTED, and with which bytes.
type recorder struct {
	argv  [][]string
	stdin [][]byte
}

func (s *recorder) stream(_ context.Context, _, _ string, argv []string, stdin io.Reader, _, _ io.Writer) error {
	var in []byte
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	s.argv = append(s.argv, argv)
	s.stdin = append(s.stdin, in)
	return nil
}

func (s *recorder) tty(context.Context, string, string, []string, io.Reader, io.Writer, remotecommand.TerminalSizeQueue) error {
	return nil
}

// runningPod is a pod object the fake apiserver will hand back as Running, so
// waitRunning returns immediately and the test is about what happens AFTER it.
func runningPod(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": "hanzo-sandboxes"},
		"spec":     map[string]any{"runtimeClassName": shared},
		"status":   map[string]any{"phase": "Running"},
	}}
}

func TestStartWritesNothingWhenThereIsNoKubeconfig(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		pod := podName("m_plain")
		rec := &recorder{}
		r := fakeRuntime(runningPod(pod))
		r.str = rec
		r.startTimeout = 2 * time.Second

		m := Sandbox{ID: "m_plain", Org: "acme", Class: "exec", Runtime: shared, Pod: pod, Status: "pending"}
		if err := r.start(context.Background(), m, cred{}); err != nil {
			t.Fatalf("start: %v", err)
		}
		if len(rec.argv) != 0 {
			t.Fatalf("a sandbox with no kubeconfig used the exec channel: %v", rec.argv)
		}
	})
}

func TestOperatorLeaseNeverReceivesFleetCredentials(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		rec, err := adminLease(t, &fakeAttached{org: "admin", name: "lab", kube: []byte(labKube)})
		if err != nil {
			t.Fatal(err)
		}
		if len(rec.argv) != 0 || len(rec.stdin) != 0 {
			t.Fatal("operator lease unexpectedly wrote to its pod")
		}
	})
}

// adminLease leases a SuperAdmin's dev sandbox against the fleet given, on a fake
// cluster whose pods come up Running, and reports what the exec channel carried.
func adminLease(t *testing.T, fleet attached) (*recorder, error) {
	t.Helper()
	away(t)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	s, err := New(cloud.Deps{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := &recorder{}
	r := fakeRuntime()
	r.str = rec
	r.startTimeout, r.execTimeout = 2*time.Second, 2*time.Second
	r.attached = fleet
	r.dyn.(*dynamicfake.FakeDynamicClient).PrependReactor("create", "pods",
		func(a k8stesting.Action) (bool, k8sruntime.Object, error) {
			pod := a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
			_ = unstructured.SetNestedField(pod.Object, "Running", "status", "phase")
			return false, nil, nil
		})
	s.State.rt = r
	_, err = Lease(s, zip.WithCaller(context.Background(), zip.Caller{Org: "admin", User: "dave", Admin: true}), "admin", account.Org("admin"), true, "", Spec{Class: "dev", Project: "ops"})
	return rec, err
}

func wroteKube(rec *recorder) bool {
	for _, a := range rec.argv {
		if strings.Contains(strings.Join(a, " "), ".kube/config") {
			return true
		}
	}
	return false
}

// AN ORG WITH NOTHING ATTACHED STILL GETS ITS OPERATOR A SHELL. Zero clusters is
// an org with no fleet, not a failure, and the lease holds no kubeconfig.
func TestAnAdminLeaseWithNoFleetIsAShell(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		rec, err := adminLease(t, &fakeAttached{org: "admin"})
		if err != nil {
			t.Fatalf("a SuperAdmin with no attached cluster was refused a dev sandbox: %v", err)
		}
		if wroteKube(rec) {
			t.Fatalf("a lease with no fleet wrote a kubeconfig: %v", rec.argv)
		}
	})
}

func TestAnAdminLeaseWithAnUnreadableFleetIsAShell(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		rec, err := adminLease(t, &fakeAttached{org: "admin", name: "lab"})
		if err != nil {
			t.Fatalf("an unreadable fleet refused the operator's shell: %v", err)
		}
		if wroteKube(rec) {
			t.Fatalf("an unreadable fleet wrote a kubeconfig: %v", rec.argv)
		}
	})
}

var _ = k8s.Pods

// pullingPod is a pod on a node whose container kubelet is still creating, which
// is what it reports for the length of an image pull.
func pullingPod(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": "hanzo-sandboxes"},
		"spec":     map[string]any{"nodeName": "visor-1"},
		"status": map[string]any{"phase": "Pending", "containerStatuses": []any{
			map[string]any{"name": "sandbox", "state": map[string]any{"waiting": map[string]any{"reason": "ContainerCreating"}}},
		}},
	}}
}

// A PULL IS NOT A START. The first lease on a node pulled the 1.9 GB image for
// 4m59s and was refused at the 5-minute start budget with the image one second
// from landing. A pod whose container is being created waits the pull budget;
// the start budget still bounds a pod that is not pulling.
func TestAPullInProgressWaitsThePullBudget(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		pod := podName("m_pull")
		r := fakeRuntime(pullingPod(pod))
		r.startTimeout, r.pullTimeout = 200*time.Millisecond, 5*time.Second
		go func() {
			time.Sleep(600 * time.Millisecond)
			_, _ = r.pods().Update(context.Background(), runningPod(pod), metav1.UpdateOptions{})
		}()
		if err := r.waitRunning(context.Background(), Sandbox{ID: "m_pull", Pod: pod}); err != nil {
			t.Fatalf("a pod that finished pulling after the start budget was refused: %v", err)
		}
	})
}

// CONTROL: a pod that is not pulling — here, one with no node — still fails at
// the start budget, so a cluster that cannot place a sandbox answers in
// minutes, not in the pull budget.
func TestAPodNotPullingStillFailsAtTheStartBudget(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		pod := podName("m_stuck")
		stuck := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": pod, "namespace": "hanzo-sandboxes"},
			"status":   map[string]any{"phase": "Pending", "message": "0/9 nodes are available"},
		}}
		r := fakeRuntime(stuck)
		r.startTimeout, r.pullTimeout = 200*time.Millisecond, time.Minute
		began := time.Now()
		err := r.waitRunning(context.Background(), Sandbox{ID: "m_stuck", Pod: pod})
		if err == nil || !strings.Contains(err.Error(), "not running after 200ms") {
			t.Fatalf("want the start budget's refusal, got %v", err)
		}
		if time.Since(began) > 5*time.Second {
			t.Fatalf("an unplaced pod waited %v, the pull budget", time.Since(began))
		}
	})
}
