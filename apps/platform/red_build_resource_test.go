package platform

import (
	"context"
	"slices"
	"testing"

	"hanzo.ai/cloud/forge"
)

// RED (cloud#315). A forge host New refuses (a non-loopback http origin) has no
// audience, and a build token minted without --resource is addressed by IAM to the
// builder's own client id: bound to no forge, and nothing says so. The door must
// refuse rather than mint unbound: the launch is refused before any Job exists,
// and a spec rendered with nothing bound still names --resource, which the mint
// refuses empty (secret.writeToken).
func TestRedBuildTokenIsAlwaysBoundToTheForge(t *testing.T) {
	t.Setenv("CLOUD_FACTORY_HOST", "http://forge.internal:3000")
	was := forgeHost
	t.Cleanup(func() { forgeHost = was })
	forgeHost = forge.Host("api.hanzo.ai")
	forgetAudience(t)

	k := fakeK8s()
	bins := []binarySpec{{Name: "x", Main: ".", Platforms: []string{"linux/amd64"}, Image: defaultToolchainImage}}
	if _, err := k.launchArtifactBuild(context.Background(), estate, "hanzo", "https://github.com/hanzoai/cloud", "v1", "v1", "https://s3/x", "http://s3/x", bins, "bld_red"); err == nil {
		t.Fatal("a build was launched with no forge audience to bind its token to")
	}
	if n := len(jobs(t, k)); n != 0 {
		t.Fatalf("%d Job(s) created for a build whose token could not be bound", n)
	}
	cmd := tokenCommand()
	if !slices.Contains(cmd, any("--resource")) {
		t.Fatalf("build token minted with no audience: %v", cmd)
	}
}
