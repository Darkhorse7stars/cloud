package platform

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/forgetest"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// holdAudience stands in for a forge that named aud at discovery: bindForge
// answers from it without asking, and the mint image is pinned.
func holdAudience(t *testing.T, aud string) {
	t.Helper()
	t.Setenv("CLOUD_FACTORY_TOKEN_IMAGE", "ghcr.io/hanzoai/factory-token:5@sha256:"+strings.Repeat("a", 64))
	forgeAudience.Lock()
	was, at := forgeAudience.value, forgeAudience.at
	forgeAudience.value, forgeAudience.at = aud, time.Now()
	forgeAudience.Unlock()
	t.Cleanup(func() {
		forgeAudience.Lock()
		forgeAudience.value, forgeAudience.at = was, at
		forgeAudience.Unlock()
	})
}

// forgetAudience is a deployment whose forge has never named its audience.
func forgetAudience(t *testing.T) {
	t.Helper()
	holdAudience(t, "")
	forgeAudience.Lock()
	forgeAudience.at = time.Time{}
	forgeAudience.Unlock()
}

func TestNativeFactoryBuildUsesNativeIAMAndKeepsAssertionOutOfSolve(t *testing.T) {
	t.Setenv("CLOUD_FACTORY_BUILD_SA", "")
	was := forgeHost
	forgeHost = "factory.hanzo.ai"
	t.Cleanup(func() { forgeHost = was })
	holdAudience(t, "https://git.hanzo.ai")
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
	wantCmd := []string{"/cloud", "secret", "token", "--out", factoryTokenPath, "--scope", "read:repository read:package", "--resource", "https://git.hanzo.ai"}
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
	holdAudience(t, "https://git.hanzo.ai")
	t.Setenv("CLOUD_FACTORY_BUILD_SA", "hanzo-builder")
	k := fakeK8s()
	job := k.buildJobSpec(estate, "test", "bld_sa", "hanzo", "git", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, defaultArch, []solveSecret{forgeRead})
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

// THE BUILD TOKEN IS MINTED FOR THE AUDIENCE THE FORGE NAMES. The door dials one
// address (factory.hanzo.ai) and the forge behind it accepts only its ROOT_URL
// origin (git.hanzo.ai), so the rendered mint carries the forge's own answer.
func TestTheBuildDoorMintsForTheAudienceTheForgeAdvertises(t *testing.T) {
	const advertised = "http://localhost:3000"
	srv := forgetest.ServeAs(t, advertised, http.NotFoundHandler())
	t.Setenv("CLOUD_IAM_ISSUER", srv.URL)
	was := forgeHost
	forgeHost = srv.URL
	t.Cleanup(func() { forgeHost = was })
	forgetAudience(t)
	if err := bindForge(t.Context()); err != nil {
		t.Fatal(err)
	}
	job := fakeK8s().buildJobSpec(estate, "test", "bld_aud", "hanzo", "git", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, defaultArch,
		solveSecrets(estate, srv.URL+"/hanzoai/git.git#main", false))
	init := podSpec(job.Object)["initContainers"].([]any)[0].(map[string]any)
	cmd, _, _ := unstructured.NestedStringSlice(init, "command")
	if i := slices.Index(cmd, "--resource"); i < 0 || i+1 >= len(cmd) || cmd[i+1] != advertised {
		t.Fatalf("factory-identity command = %v, want --resource %s (dialed %s)", cmd, advertised, srv.URL)
	}
}

// An estate build carries the identity only when its solve is handed a forge
// credential; the index build, which executes nothing, mints no token.
func TestOnlyABuildHandedTheForgeCarriesTheIdentity(t *testing.T) {
	holdAudience(t, "https://git.hanzo.ai")
	job := fakeK8s().buildJobSpec(estate, "idx", "bld_idx", "hanzo", "runner", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, "", nil)
	raw, _ := json.Marshal(job.Object)
	if strings.Contains(string(raw), "factory-identity") || strings.Contains(string(raw), "factory-assertion") {
		t.Fatal("a build handed no forge credential carries the build identity")
	}
}
