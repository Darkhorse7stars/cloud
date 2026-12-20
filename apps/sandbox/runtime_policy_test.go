package sandbox

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestLeasePlacementRequiresLiveKataHandler(t *testing.T) {
	t.Setenv("SANDBOX_KATA_FC", "true")
	for _, handler := range []string{"", "runc", "visor"} {
		rc := runtimeClass(shared, nil, nil)
		rc.Object["handler"] = handler
		client := fakeClasses(rc)
		r := &runtime{dyn: client}
		if err := r.place(context.Background(), Sandbox{Runtime: shared, Volume: "project"}, cred{}); err == nil {
			t.Fatalf("accepted handler %q", handler)
		}
		for _, a := range client.Actions() {
			if a.GetVerb() != "list" {
				t.Fatalf("invalid handler triggered %s", a.GetVerb())
			}
		}
	}
	deleting := runtimeClass(shared, nil, nil)
	deleting.Object["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-15T18:00:00Z"
	if (&runtime{dyn: fakeClasses(deleting)}).installed(context.Background(), shared) {
		t.Fatal("accepted terminating RuntimeClass")
	}
	r := &runtime{dyn: fakeClasses()}
	if err := r.place(context.Background(), Sandbox{Runtime: preferred}, cred{}); err == nil {
		t.Fatal("accepted missing RuntimeClass")
	}
	for _, value := range []string{"", "runc", "visor"} {
		r := &runtime{dyn: fakeClasses(runtimeClass(shared, nil, nil))}
		if err := r.place(context.Background(), Sandbox{Runtime: value, Volume: "project"}, cred{}); err == nil {
			t.Fatalf("used stale runtime %q", value)
		}
	}
}

func TestLeasePodIsPinnedEvenForLegacyRows(t *testing.T) {
	t.Setenv("SANDBOX_KATA_FC", "true")
	for _, legacy := range []string{"", "runc", "visor", "kata-clh"} {
		r := &runtime{}
		m := Sandbox{Runtime: legacy, Org: "acme", Class: "exec", Pod: "pod"}
		spec := r.podSpec(m, cred{}).Object["spec"].(map[string]any)
		if spec["runtimeClassName"] != "kata-fc" || spec["nodeSelector"].(map[string]any)["hanzo.ai/kata-fc"] != "true" {
			t.Fatal("missing kata-fc pin")
		}
		container := spec["containers"].([]any)[0].(map[string]any)
		for _, obj := range []map[string]any{spec, container} {
			for _, profile := range []string{"seccompProfile", "appArmorProfile"} {
				got, _, _ := unstructured.NestedString(obj, "securityContext", profile, "type")
				if got != "RuntimeDefault" {
					t.Fatalf("%s = %q", profile, got)
				}
			}
		}
		sc := container["securityContext"].(map[string]any)
		if sc["privileged"] != false || sc["allowPrivilegeEscalation"] != false {
			t.Fatal("privileged container")
		}
	}
}

func TestLeaseRefusesLegacySessionsAndDowngradedPods(t *testing.T) {
	t.Setenv("SANDBOX_KATA_FC", "true")
	for _, name := range []string{"", "visor", "runc"} {
		pod := runningPod("old")
		pod.Object["spec"] = map[string]any{"runtimeClassName": name}
		r := fakeRuntime(pod)
		m := Sandbox{Runtime: name, Pod: "old", Status: statusRunning}
		if _, err := r.forSession(context.Background(), m); err == nil {
			t.Fatalf("accepted legacy session %q", name)
		}
		m.Runtime = preferred
		if err := r.waitRunning(context.Background(), m); err == nil {
			t.Fatalf("accepted running pod with runtime %q", name)
		}
	}
}

func TestScratchRequiresEmptyDirConformance(t *testing.T) {
	t.Setenv("SANDBOX_KATA_FC", "true")
	for _, tc := range []struct {
		handler, label string
		valid          bool
	}{{preferred, "", false}, {"kata-qemu", "true", false}, {preferred, "false", false}, {preferred, "true", true}} {
		rc := runtimeClass(preferred, map[string]any{"hanzo.ai/kata-fc-emptydir": tc.label}, nil)
		rc.Object["handler"] = tc.handler
		r := &runtime{dyn: fakeClasses(rc)}
		if r.installed(context.Background(), preferred) != tc.valid {
			t.Fatalf("unexpected result for %+v", tc)
		}
	}
}

func TestZeroTrustStaysOnCloudHypervisor(t *testing.T) {
	t.Setenv("SANDBOX_KATA_FC", "true")
	t.Setenv("SANDBOX_DEFAULT_NETWORK", networkZT)
	ctx := context.Background()
	network, _, err := resolveNetwork("", nil)
	if err != nil || network != networkZT {
		t.Fatalf("default network: %q %v", network, err)
	}
	m := Sandbox{ID: "test", Org: "acme", Network: network, Runtime: shared, Pod: "zt", Class: "exec"}
	r := &runtime{}
	if got, err := r.runtimeFor(m, "", ""); got != shared || err != nil {
		t.Fatalf("Zero Trust scratch selected %q, %v", got, err)
	}
	if _, err := r.runtimeFor(m, preferred, ""); err == nil {
		t.Fatal("accepted a Firecracker request with a ZT tunnel")
	}
	obj := r.podSpec(m, cred{}).Object
	got, _, _ := unstructured.NestedString(obj, "spec", "runtimeClassName")
	pool, _, _ := unstructured.NestedString(obj, "spec", "nodeSelector", "hanzo.ai/kata-clh")
	if got != shared || pool != "true" {
		t.Fatalf("ZT pod class=%s, CLH selector=%s", got, pool)
	}
	m.Runtime = preferred
	if _, err := r.forSession(ctx, m); err == nil {
		t.Fatal("resumed a ZT session on Firecracker")
	}
	pod := runningPod(m.Pod)
	pod.Object["spec"] = map[string]any{"runtimeClassName": preferred}
	m.Runtime = shared
	if err := fakeRuntime(pod).waitRunning(ctx, m); err == nil {
		t.Fatal("accepted a running ZT pod on Firecracker")
	}
}

func TestKVMRuntimePlacementVerification(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, handler, label string
		valid                bool
	}{
		{"missing hanzo.ai/kvm selector", kvmClass, "", false},
		{"false hanzo.ai/kvm selector", kvmClass, "false", false},
		{"wrong handler runc", "runc", "true", false},
		{"wrong handler kata-clh", shared, "true", false},
		{"valid kvm handler and selector", kvmClass, "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sel map[string]any
			if tc.label != "" {
				sel = map[string]any{"hanzo.ai/kvm": tc.label}
			}
			rc := runtimeClass(kvmClass, sel, nil)
			rc.Object["handler"] = tc.handler
			r := &runtime{dyn: fakeClasses(rc)}
			if got := r.installed(ctx, kvmClass); got != tc.valid {
				t.Fatalf("installed(kvm) = %v, want %v", got, tc.valid)
			}
		})
	}

	// Pod spec for a kvm lease pins runtimeClassName=kvm and hanzo.ai/kvm=true.
	r := &runtime{}
	m := Sandbox{ID: "kvm_1", Org: "acme", Class: "dev", Volume: "m-acme-p-1", Runtime: kvmClass, Pod: "kvm-pod"}
	obj := r.podSpec(m, cred{}).Object
	gotRC, _, _ := unstructured.NestedString(obj, "spec", "runtimeClassName")
	gotLabel, _, _ := unstructured.NestedString(obj, "spec", "nodeSelector", "hanzo.ai/kvm")
	if gotRC != kvmClass || gotLabel != "true" {
		t.Fatalf("kvm podSpec class=%q selector=%q, want kvm / true", gotRC, gotLabel)
	}

	// Running pod downgraded off kvm is rejected by waitRunning.
	pod := runningPod(m.Pod)
	pod.Object["spec"] = map[string]any{"runtimeClassName": shared}
	if err := fakeRuntime(pod).waitRunning(ctx, m); err == nil {
		t.Fatal("accepted running pod downgraded from kvm to kata-clh")
	}
	pod.Object["spec"] = map[string]any{"runtimeClassName": kvmClass}
	if err := fakeRuntime(pod).waitRunning(ctx, m); err != nil {
		t.Fatalf("waitRunning on valid kvm pod: %v", err)
	}

	// place refuses kvm when RuntimeClass/kvm lacks hanzo.ai/kvm=true.
	rcNoLabel := runtimeClass(kvmClass, nil, nil)
	if err := (&runtime{dyn: fakeClasses(rcNoLabel)}).place(ctx, m, cred{}); err == nil {
		t.Fatal("place accepted kvm without hanzo.ai/kvm=true nodeSelector")
	}
}

func TestKVMAutoSelectionAndGracefulFallback(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		sandbox Sandbox
		kataFC  string
		wantFB  string
	}{
		{"scratch default", Sandbox{Class: "exec"}, "", shared},
		{"scratch with kata-fc enabled", Sandbox{Class: "exec"}, "true", preferred},
		{"persistent project volume", Sandbox{Class: "dev", Volume: "m-acme-p-1"}, "true", shared},
		{"zero trust network", Sandbox{Class: "exec", Network: networkZT}, "true", shared},
		{"volume plus zero trust", Sandbox{Class: "dev", Volume: "m-acme-p-1", Network: networkZT}, "true", shared},
	}

	// Cluster WITH valid RuntimeClass/kvm installed auto-selects "kvm".
	kvmRC := runtimeClass(kvmClass, map[string]any{"hanzo.ai/kvm": "true"}, nil)
	clhRC := runtimeClass(shared, nil, nil)
	rWithKVM := &runtime{dyn: fakeClasses(kvmRC, clhRC)}
	for _, tc := range cases {
		t.Run("installed_kvm/"+tc.name, func(t *testing.T) {
			t.Setenv("SANDBOX_KATA_FC", tc.kataFC)
			got, err := rWithKVM.resolveRuntime(ctx, tc.sandbox, "")
			if err != nil || got != kvmClass {
				t.Fatalf("resolveRuntime(kvm installed) = (%q, %v), want (%q, nil)", got, err, kvmClass)
			}
			// Explicit kata-clh request is still respected when matching policy.
			if tc.wantFB == shared {
				gotExplicit, err := rWithKVM.resolveRuntime(ctx, tc.sandbox, shared)
				if err != nil || gotExplicit != shared {
					t.Fatalf("resolveRuntime(explicit %s) = (%q, %v), want (%q, nil)", shared, gotExplicit, err, shared)
				}
			}
		})
	}

	// Cluster WITHOUT RuntimeClass/kvm (or with unqualified kvm) gracefully falls back to kata-clh / kata-fc.
	unqualifiedKVM := runtimeClass(kvmClass, nil, nil)
	for _, cluster := range []struct {
		name string
		rt   *runtime
	}{
		{"no_kvm_class", &runtime{dyn: fakeClasses(clhRC)}},
		{"unqualified_kvm_class", &runtime{dyn: fakeClasses(unqualifiedKVM, clhRC)}},
		{"nil_dyn", &runtime{}},
	} {
		for _, tc := range cases {
			t.Run("fallback_"+cluster.name+"/"+tc.name, func(t *testing.T) {
				t.Setenv("SANDBOX_KATA_FC", tc.kataFC)
				got, err := cluster.rt.resolveRuntime(ctx, tc.sandbox, "")
				if err != nil || got != tc.wantFB {
					t.Fatalf("resolveRuntime(fallback) = (%q, %v), want (%q, nil)", got, err, tc.wantFB)
				}
				// Disallowed runtimes are still rejected fail-closed.
				if bad, err := cluster.rt.resolveRuntime(ctx, tc.sandbox, "runc"); err == nil || bad != "" {
					t.Fatalf("resolveRuntime(runc) = (%q, %v), want refusal", bad, err)
				}
			})
		}
	}
}
