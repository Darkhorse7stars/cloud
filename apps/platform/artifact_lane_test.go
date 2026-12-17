package platform

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A CUSTOMER'S ARTIFACT BUILD IS HANDED NO FORGE IDENTITY, the image lane's rule
// (solveSecrets): its Job mints no token, its prepare step clones and downloads
// anonymously, and nothing it runs or prints names a forge repository or tag. It
// does not even need the forge to be reachable. The same request on the estate
// lane, with the forge unbindable, is refused before a Job exists.
func TestACustomerArtifactBuildIsHandedNoForgeIdentity(t *testing.T) {
	forgetAudience(t)
	was := forgeHost
	forgeHost = "http://forge.internal:3000"
	t.Cleanup(func() { forgeHost = was })
	bins := []binarySpec{{Name: "tool", Main: "./cmd/tool"}}
	if err := bins[0].validate(); err != nil {
		t.Fatal(err)
	}

	k := fakeK8s()
	name, err := k.launchArtifactBuild(context.Background(), customer, "acme", "https://github.com/hanzoai/cloud", "v1", "v1", "https://s3/x", "http://s3/x", bins, "bld_cust")
	if err != nil {
		t.Fatalf("a customer build needs no forge, yet was refused: %v", err)
	}
	job, err := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(job.Object)
	for _, never := range []string{"factory-identity", "factory-assertion", "GIT_TOKEN", "FORGE_URL", "extraheader", "module route", "insteadOf", factoryTokenPath, mintImage} {
		if strings.Contains(string(raw), never) {
			t.Errorf("a customer's artifact Job carries %q", never)
		}
	}
	inits, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "initContainers")
	prep := inits[0].(map[string]any)
	if prep["name"] != "prepare" || prep["command"].([]any)[2] != prepareScript(customer) {
		t.Fatalf("first init = %v, want prepare running the customer script", prep["name"])
	}

	if _, err := k.launchArtifactBuild(context.Background(), estate, "hanzo", "https://github.com/hanzoai/cloud", "v1", "v1", "https://s3/x", "http://s3/x", bins, "bld_est"); err == nil {
		t.Fatal("an estate build was launched with no forge to bind its token to")
	}
	if list, _ := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).List(context.Background(), metav1.ListOptions{}); len(list.Items) != 1 {
		t.Fatalf("%d Jobs exist, want the customer's alone", len(list.Items))
	}
}

// THE BUILD TOKEN GOES TO THE FORGE AND NOWHERE ELSE. git is handed it for the
// forge's origin, where it is reached and the one audience its token is bound to;
// the repository's own host never decides it, so a clone from github.com, or from
// another name for the forge, presents nothing.
func TestTheBuildTokenGoesToTheForgeAndNowhereElse(t *testing.T) {
	cmd := exec.Command("sh", "-c", "set -eu\n"+artifactForge+`env | grep '^GIT_CONFIG_' | sort`)
	cmd.Env = append(os.Environ(),
		"REPO_URL=https://github.com/hanzoai/cloud", "GIT_TOKEN=tok",
		"FORGE_URL=https://factory.hanzo.ai", "FORGE_AUDIENCE=https://git.hanzo.ai")
	// FORGE_AUDIENCE is no longer read: an alias in the environment reaches nothing.
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	if got["GIT_CONFIG_COUNT"] != "1" || got["GIT_CONFIG_KEY_0"] != "http.https://factory.hanzo.ai/.extraheader" {
		t.Fatalf("the token is handed to %v, want the forge's origin alone", got)
	}
	if strings.Contains(string(out), "github.com") || strings.Contains(string(out), "git.hanzo.ai") {
		t.Fatalf("the token is keyed to another host:\n%s", out)
	}

	holdAudience(t, "https://factory.hanzo.ai")
	job := fakeK8s().artifactJobSpec("pf-artifact-env", estate, "hanzo", "https://github.com/hanzoai/cloud", "v1", "v1", "https://s3/x", "http://s3/x", nil)
	inits, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "initContainers")
	env := map[string]string{}
	for _, c := range inits {
		if c.(map[string]any)["name"] != "prepare" {
			continue
		}
		for _, e := range c.(map[string]any)["env"].([]any) {
			env[e.(map[string]any)["name"].(string)], _ = e.(map[string]any)["value"].(string)
		}
	}
	if env["FORGE_URL"] != "https://factory.hanzo.ai" || env["FORGE_API"] != "https://factory.hanzo.ai/v1" || env["FORGE_AUDIENCE"] != "" {
		t.Fatalf("prepare is told the forge is %v, want the origin discovery named", env)
	}
}
