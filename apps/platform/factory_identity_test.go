package platform

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestNativeFactoryBuildUsesNativeIAMAndKeepsAssertionOutOfSolve(t *testing.T) {
	t.Setenv("CLOUD_FACTORY_BUILD_AUTH", "iam")
	t.Setenv("CLOUD_FACTORY_TOKEN_IMAGE", "ghcr.io/hanzoai/factory-token:5@sha256:"+strings.Repeat("a", 64))
	t.Setenv("CLOUD_FACTORY_BUILD_SA", "")
	was, wasResource := forgeHost, forgeResource
	forgeHost, forgeResource = "factory.hanzo.ai", "https://factory.hanzo.ai"
	t.Cleanup(func() { forgeHost, forgeResource = was, wasResource })
	k := fakeK8s()
	job := k.buildJobSpec(estate, "test", "bld_test", "hanzo", "git", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, defaultArch, solveSecrets(estate, "https://factory.hanzo.ai/hanzoai/git.git#main", false))
	pod := podSpec(job.Object)
	if _, hasSA := pod["serviceAccountName"]; hasSA {
		t.Fatalf("serviceAccountName = %v, want unset when CLOUD_FACTORY_BUILD_SA is empty", pod["serviceAccountName"])
	}
	if pod["automountServiceAccountToken"] != false {
		t.Fatal("automountServiceAccountToken must be false")
	}
	inits := pod["initContainers"].([]any)
	if len(inits) != 1 {
		t.Fatal("factory-identity initContainer must run before the solve")
	}
	init := inits[0].(map[string]any)
	if init["name"] != "factory-identity" {
		t.Fatalf("initContainer name = %v, want factory-identity", init["name"])
	}
	cmd, _, _ := unstructured.NestedStringSlice(init, "command")
	wantCmd := []string{"/cloud", "secret", "token", "--out", factoryTokenPath, "--scope", "read:repository read:package", "--resource", "https://factory.hanzo.ai"}
	if !slices.Equal(cmd, wantCmd) {
		t.Fatalf("factory-identity command = %v, want %v", cmd, wantCmd)
	}
	// factory-identity initContainer must remain strictly confined.
	sc, _ := init["securityContext"].(map[string]any)
	if ape, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); !found || ape {
		t.Fatalf("factory-identity allowPrivilegeEscalation = %v (found=%v), want false", ape, found)
	}
	if drop, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
		t.Fatalf("factory-identity capabilities.drop = %v, want [ALL]", drop)
	}
	if sp, _, _ := unstructured.NestedString(sc, "seccompProfile", "type"); sp != "RuntimeDefault" {
		t.Fatalf("factory-identity seccompProfile.type = %q, want RuntimeDefault", sp)
	}
	solve := pod["containers"].([]any)[0].(map[string]any)
	raw, _ := json.Marshal(solve)
	for _, forbidden := range []string{"factory-assertion", "forge-assertion", "forge-token", "forge-registry-token", "FORGE_TRACKER"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("solve leaked %s", forbidden)
		}
	}
	for _, required := range []string{"id=GIT_AUTH_TOKEN,src=" + factoryTokenPath, "id=REGISTRY_TOKEN,src=" + factoryTokenPath} {
		if !strings.Contains(string(raw), required) {
			t.Fatalf("no native factory secret %s: command=%v", required, solve["command"])
		}
	}
	customer := k.buildJobSpec(customer, "customer", "bld_customer", "tenant", "app", "push-hanzoai", "ghcr.io/hanzoai/test:1", []any{"buildctl-daemonless.sh"}, defaultArch, nil)
	raw, _ = json.Marshal(customer.Object)
	if strings.Contains(string(raw), "factory-identity") || strings.Contains(string(raw), "factory-assertion") {
		t.Fatal("customer acquired estate identity")
	}
}

func TestNativeFactoryBuildHonorsConfiguredWorkloadSA(t *testing.T) {
	t.Setenv("CLOUD_FACTORY_BUILD_AUTH", "iam")
	t.Setenv("CLOUD_FACTORY_TOKEN_IMAGE", "ghcr.io/hanzoai/factory-token:5@sha256:"+strings.Repeat("b", 64))
	t.Setenv("CLOUD_FACTORY_BUILD_SA", "hanzo-builder")
	k := fakeK8s()
	job := k.buildJobSpec(estate, "test", "bld_sa", "hanzo", "git", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, defaultArch, nil)
	pod := podSpec(job.Object)
	if pod["serviceAccountName"] != "hanzo-builder" {
		t.Fatalf("serviceAccountName = %v, want hanzo-builder", pod["serviceAccountName"])
	}
}

// The build door's token is read-only, whatever the deployment's own forge client
// holds: it runs inside a tenant's solve, so it clones and reads packages and never
// carries an admin scope (write:admin makes an application token a forge site
// administrator, with Sudo).
func TestTheBuildDoorScopeIsReadOnlyAndNeverAdmin(t *testing.T) {
	if buildScope != "read:repository read:package" {
		t.Fatalf("buildScope = %q, want %q", buildScope, "read:repository read:package")
	}
	for _, s := range strings.Fields(buildScope) {
		if !strings.HasPrefix(s, "read:") || strings.HasSuffix(s, ":admin") || s == "all" {
			t.Fatalf("buildScope asks %q", s)
		}
	}
}
