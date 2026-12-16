package platform

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestNativeForgeBuildLendsOnlyReaderAndKeepsAssertionOutOfSolve(t *testing.T) {
	t.Setenv("CLOUD_FORGE_BUILD_AUTH", "iam")
	t.Setenv("CLOUD_FORGE_TOKEN_IMAGE", "ghcr.io/hanzoai/forge-token:5@sha256:"+strings.Repeat("a", 64))
	was := forgeHost
	forgeHost = "factory.hanzo.ai"
	t.Cleanup(func() { forgeHost = was })
	k := fakeK8s()
	job := k.buildJobSpec(estate, "test", "bld_test", "hanzo", "git", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, defaultArch, solveSecrets(estate, "https://factory.hanzo.ai/hanzoai/git.git#main", false))
	pod := podSpec(job.Object)
	if pod["serviceAccountName"] != "forge-reader" || pod["automountServiceAccountToken"] != false {
		t.Fatal("wrong workload identity")
	}
	inits := pod["initContainers"].([]any)
	if len(inits) != 1 {
		t.Fatal("reader must be minted before the solve")
	}
	init := inits[0].(map[string]any)
	cmd, _, _ := unstructured.NestedStringSlice(init, "command")
	wantArgs := []string{"--forge-reader", "https://factory.hanzo.ai"}
	foundFlag := false
	for i := 0; i+1 < len(cmd); i++ {
		if cmd[i] == wantArgs[0] && cmd[i+1] == wantArgs[1] {
			foundFlag = true
			break
		}
	}
	if !foundFlag {
		t.Fatalf("forge-identity command = %v, want %v", cmd, wantArgs)
	}
	// forge-identity initContainer must remain strictly confined.
	sc, _ := init["securityContext"].(map[string]any)
	if ape, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); !found || ape {
		t.Fatalf("forge-identity allowPrivilegeEscalation = %v (found=%v), want false", ape, found)
	}
	if drop, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
		t.Fatalf("forge-identity capabilities.drop = %v, want [ALL]", drop)
	}
	if sp, _, _ := unstructured.NestedString(sc, "seccompProfile", "type"); sp != "RuntimeDefault" {
		t.Fatalf("forge-identity seccompProfile.type = %q, want RuntimeDefault", sp)
	}
	solve := pod["containers"].([]any)[0].(map[string]any)
	raw, _ := json.Marshal(solve)
	for _, forbidden := range []string{"forge-assertion", "forge-token", "forge-registry-token", "FORGE_TRACKER"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("solve leaked %s", forbidden)
		}
	}
	for _, required := range []string{"id=GIT_AUTH_TOKEN,src=" + readerTokenPath, "id=REGISTRY_TOKEN,src=" + readerTokenPath} {
		if !strings.Contains(string(raw), required) {
			t.Fatalf("no native reader secret %s: command=%v", required, solve["command"])
		}
	}
	customer := k.buildJobSpec(customer, "customer", "bld_customer", "tenant", "app", "push-hanzoai", "ghcr.io/hanzoai/test:1", []any{"buildctl-daemonless.sh"}, defaultArch, nil)
	raw, _ = json.Marshal(customer.Object)
	if strings.Contains(string(raw), "forge-reader") || strings.Contains(string(raw), "forge-assertion") {
		t.Fatal("customer acquired estate identity")
	}
}

func TestForgeReaderOriginFallsBackToFactoryHost(t *testing.T) {
	was := forgeHost
	forgeHost = ""
	t.Cleanup(func() { forgeHost = was })
	t.Setenv("CLOUD_FACTORY_HOST", "")
	if got := forgeReaderOrigin(); got != "https://factory.hanzo.ai" {
		t.Fatalf("forgeReaderOrigin() = %q, want https://factory.hanzo.ai", got)
	}
	t.Setenv("CLOUD_FACTORY_HOST", "factory.example.com")
	if got := forgeReaderOrigin(); got != "https://factory.example.com" {
		t.Fatalf("forgeReaderOrigin() with CLOUD_FACTORY_HOST = %q, want https://factory.example.com", got)
	}
}
