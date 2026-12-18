package platform

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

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

func redItoa(i int) string { return strconv.Itoa(i) }
