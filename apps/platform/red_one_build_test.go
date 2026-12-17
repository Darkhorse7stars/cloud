package platform

import (
	"testing"
)

// Red: microVMOnly claims to refuse "a pod that relaxes any confinement" off the
// microVM. Each case below relaxes one thing on an otherwise fully confined pod
// (the artifact spec, which microVMOnly admits on any runtime) and moves it to
// runc. Every one must be refused.
func TestRedMicroVMOnlyRefusesEveryRelaxationOffKata(t *testing.T) {
	t.Setenv(buildRuntimeEnv, "")
	k := fakeK8s()
	base := func() map[string]any {
		job := k.artifactJobSpec("pf-artifact-red", estate, "hanzo", "https://github.com/hanzoai/cloud", "main", "v1.0.0",
			"https://s3.hanzo.ai/bin", "http://s3.hanzo.svc:9000/bin", []binarySpec{{Name: "cloud", Image: "golang:1.25", Main: "./cmd/cloud"}})
		pod := podSpec(job.Object)
		pod["runtimeClassName"] = "runc"
		if err := microVMOnly(pod); err != nil {
			t.Fatalf("baseline confined pod refused: %v", err)
		}
		return pod
	}
	first := func(pod map[string]any) map[string]any {
		for _, f := range []string{"initContainers", "containers"} {
			if cs, _ := pod[f].([]any); len(cs) > 0 {
				return cs[0].(map[string]any)["securityContext"].(map[string]any)
			}
		}
		t.Fatal("no container")
		return nil
	}
	cases := map[string]func(pod map[string]any){
		"container seccomp Localhost (any profile, e.g. allow-all)": func(pod map[string]any) {
			first(pod)["seccompProfile"] = map[string]any{"type": "Localhost", "localhostProfile": "allow-all.json"}
		},
		"container AppArmor Localhost": func(pod map[string]any) {
			first(pod)["appArmorProfile"] = map[string]any{"type": "Localhost", "localhostProfile": "unconfined-ish"}
		},
		"pod seccomp Localhost": func(pod map[string]any) {
			pod["securityContext"].(map[string]any)["seccompProfile"] = map[string]any{"type": "Localhost", "localhostProfile": "allow-all.json"}
			delete(first(pod), "seccompProfile")
		},
		"procMount Unmasked": func(pod map[string]any) {
			first(pod)["procMount"] = "Unmasked"
		},
		"root: runAsUser 0, runAsNonRoot false": func(pod map[string]any) {
			sc := first(pod)
			sc["runAsUser"], sc["runAsNonRoot"] = int64(0), false
		},
		"hostPID":     func(pod map[string]any) { pod["hostPID"] = true },
		"hostNetwork": func(pod map[string]any) { pod["hostNetwork"] = true },
		"hostPath volume": func(pod map[string]any) {
			vs, _ := pod["volumes"].([]any)
			pod["volumes"] = append(vs, map[string]any{"name": "host", "hostPath": map[string]any{"path": "/"}})
		},
	}
	for name, relax := range cases {
		t.Run(name, func(t *testing.T) {
			pod := base()
			relax(pod)
			if err := microVMOnly(pod); err == nil {
				t.Errorf("microVMOnly admitted %q on runc; it must refuse every relaxation off kata-clh", name)
			}
		})
	}
}
