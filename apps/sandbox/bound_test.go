package sandbox

import (
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// The incident this file is the gate for: a sandbox cleanup deleted every sandbox
// on a node, including kube-system DaemonSet pods. They self-healed. The next one
// might not, so what follows is not "we are careful" — it is that the widening
// cannot be spelled.

// TestSystemNamespacesAreRefused is the first half of the bound. A runtime that
// could ADDRESS a system namespace is a runtime one bad env var away from the
// incident, so the namespace is checked before a client is even built.
func TestSystemNamespacesAreRefused(t *testing.T) {
	for _, ns := range []string{
		"kube-system", "kube-public", "kube-node-lease", "default", "hanzo", "",
		"kube-anything-a-distro-adds-later", "  kube-system  ",
	} {
		if _, err := bindTo(ns); err == nil {
			t.Errorf("bindTo(%q) was allowed — a sweep that can reach %q is a sweep that "+
				"deletes DaemonSets", ns, strings.TrimSpace(ns))
		}
	}
	for _, ns := range []string{"hanzo-sandboxes", "lux-sandboxes", "sandboxes-staging"} {
		b, err := bindTo(ns)
		if err != nil {
			t.Fatalf("bindTo(%q) refused a legitimate sandbox namespace: %v", ns, err)
		}
		if b.Namespace != ns || b.Selector != labSandbox {
			t.Errorf("bindTo(%q) = %+v, want namespace %q and selector %q", ns, b, ns, labSandbox)
		}
	}
}

// TestNewRuntimeFailsClosedInASystemNamespace measures the refusal where it
// actually matters: through the constructor the process uses, so a deployment that
// sets SANDBOX_NAMESPACE=kube-system gets a subsystem that cannot start a pod, let
// alone delete one — not a warning in a log nobody reads.
func TestNewRuntimeFailsClosedInASystemNamespace(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		t.Setenv("SANDBOX_NAMESPACE", "kube-system")
		r := newRuntime()
		err := r.ready()
		if err == nil {
			t.Fatal("a runtime in kube-system reported ready; every call through it can delete " +
				"a DaemonSet pod by name")
		}
		if !strings.Contains(err.Error(), "kube-system") {
			t.Errorf("ready() = %v, want a refusal naming the namespace", err)
		}
		if r.dyn != nil {
			t.Error("a refused namespace still built a Kubernetes client — the refusal must " +
				"come before the capability, not after it")
		}
	})
}

// TestTheSelectorIsNeverJustALabel is the second half. A label with no namespace is
// the cluster-wide selector that caused the incident; there must be no way to hold
// one, so the only constructor returns both halves together and the list options are
// built from the pair rather than from an argument.
func TestTheSelectorIsNeverJustALabel(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		b, err := bindTo("hanzo-sandboxes")
		if err != nil {
			t.Fatalf("bindTo: %v", err)
		}
		if got := b.list().LabelSelector; got != labSandbox {
			t.Errorf("list selector = %q, want %q", got, labSandbox)
		}
		if b.Namespace == "" {
			t.Error("a bound with an empty namespace is the cluster-wide selector by another name")
		}
	})
}

func podObj(ns, name string, labels map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name}
	if labels != nil {
		meta["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod", "metadata": meta}}
}

// TestCoversRefusesEverythingThatIsNotASandbox is the check applied to the object
// READ BACK from the apiserver, and it is the one that would have stopped the
// incident: a kube-system DaemonSet pod fails it on the namespace, and a neighbour
// scheduled into the sandbox namespace fails it on the label.
func TestCoversRefusesEverythingThatIsNotASandbox(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		b, err := bindTo("hanzo-sandboxes")
		if err != nil {
			t.Fatalf("bindTo: %v", err)
		}
		refused := []struct {
			why string
			obj *unstructured.Unstructured
		}{
			{"a kube-system DaemonSet pod — THE incident",
				podObj("kube-system", "cilium-abcde", map[string]any{"k8s-app": "cilium"})},
			{"a kube-system pod that happens to carry our label",
				podObj("kube-system", "cilium-abcde", map[string]any{labSandbox: "m_deadbeef"})},
			{"a neighbour in the sandbox namespace with no sandbox label",
				podObj("hanzo-sandboxes", "csi-node-xyz", map[string]any{"app": "csi"})},
			{"a pod in another tenant namespace",
				podObj("hanzo", "sql-0", map[string]any{labSandbox: "m_deadbeef"})},
			{"nothing at all", nil},
		}
		for _, tc := range refused {
			if b.covers(tc.obj) {
				t.Errorf("covers() accepted %s — a delete would follow", tc.why)
			}
		}
		ours := podObj("hanzo-sandboxes", "m-deadbeef", map[string]any{labSandbox: "m_deadbeef"})
		if !b.covers(ours) {
			t.Error("covers() refused an actual sandbox pod; the bound is now a wall around nothing")
		}
	})
}

// TestDeletePinsTheExactObject: the label check above is a TOCTOU on its own — read
// a sandbox pod, have it deleted and its name reused, delete the replacement. The
// UID precondition is what makes that unspellable, so it has to be on every delete.
func TestDeletePinsTheExactObject(t *testing.T) {
	obj := podObj("hanzo-sandboxes", "m-deadbeef", map[string]any{labSandbox: "m_deadbeef"})
	opts := precondition(obj)
	if opts.Preconditions == nil || opts.Preconditions.UID == nil {
		t.Fatal("delete carries no UID precondition; a name is a claim, not an identity")
	}
	if got := *opts.Preconditions.UID; got != types.UID("uid-m-deadbeef") {
		t.Errorf("precondition UID = %q, want the UID of the object that was inspected", got)
	}
	var bare metav1.DeleteOptions
	if opts.Preconditions == bare.Preconditions {
		t.Error("precondition() produced a bare DeleteOptions")
	}
}

// TestSnapshotPreconditionPinsUIDAndResourceVersion: an in-place patch preserves
// the UID while bumping resourceVersion, so snapshot deletes must pin both and
// refuse to proceed when either is absent.
func TestSnapshotPreconditionPinsUIDAndResourceVersion(t *testing.T) {
	obj := podObj("hanzo-sandboxes", "m-deadbeef", map[string]any{labSandbox: "m_deadbeef"})
	obj.SetResourceVersion("42")
	opts, ok := snapshotPrecondition(obj)
	if !ok {
		t.Fatal("snapshotPrecondition refused object with both UID and ResourceVersion")
	}
	if opts.Preconditions == nil || opts.Preconditions.UID == nil || opts.Preconditions.ResourceVersion == nil {
		t.Fatalf("expected both UID and ResourceVersion preconditions, got %+v", opts.Preconditions)
	}
	if got := *opts.Preconditions.UID; got != types.UID("uid-m-deadbeef") {
		t.Errorf("precondition UID = %q, want uid-m-deadbeef", got)
	}
	if got := *opts.Preconditions.ResourceVersion; got != "42" {
		t.Errorf("precondition ResourceVersion = %q, want 42", got)
	}

	noRV := obj.DeepCopy()
	noRV.SetResourceVersion("")
	if _, ok := snapshotPrecondition(noRV); ok {
		t.Error("snapshotPrecondition accepted object with empty ResourceVersion")
	}
	noUID := obj.DeepCopy()
	noUID.SetUID("")
	if _, ok := snapshotPrecondition(noUID); ok {
		t.Error("snapshotPrecondition accepted object with empty UID")
	}
}

// memStore opens a real per-test store — the same openStore the service uses, so the
// count above is measured against the actual schema and not a stand-in.
func memStore(t *testing.T) *Store {
	t.Helper()
	db, err := locus.Open(namespace.System(), "sandbox", t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	st, err := openStore(db)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}
