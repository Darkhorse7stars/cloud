package sandbox

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestLeasePlacementRequiresLiveKataHandler(t *testing.T) {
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
	if err := r.place(context.Background(), Sandbox{Runtime: shared}, cred{}); err == nil {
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
	for _, legacy := range []string{"", "runc", "visor", "kata-clh"} {
		r := &runtime{}
		m := Sandbox{Runtime: legacy, Org: "acme", Class: "exec", Pod: "pod"}
		spec := r.podSpec(m, cred{}).Object["spec"].(map[string]any)
		if spec["runtimeClassName"] != "kata-clh" || spec["nodeSelector"].(map[string]any)["hanzo.ai/kata-clh"] != "true" {
			t.Fatal("missing kata-clh pin")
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
	for _, name := range []string{"", "visor", "runc"} {
		pod := runningPod("old")
		pod.Object["spec"] = map[string]any{"runtimeClassName": name}
		r := fakeRuntime(pod)
		m := Sandbox{Runtime: name, Pod: "old", Status: statusRunning}
		if _, err := r.forSession(context.Background(), m); err == nil {
			t.Fatalf("accepted legacy session %q", name)
		}
		m.Runtime = shared
		if err := r.waitRunning(context.Background(), m); err == nil {
			t.Fatalf("accepted running pod with runtime %q", name)
		}
	}
}
