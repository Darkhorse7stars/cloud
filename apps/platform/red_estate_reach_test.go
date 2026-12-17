package platform

import "testing"

// RED r2 (claim 5 scope): runnerBuild hands laneOf(org, true) to ANY caller
// runnerOrg admits — an org admin, or any application of that org acting as
// itself (principal.IsApp). The image lane binds only the PUSH namespace to the
// org, never the repository whose Dockerfile runs. For every estate org (hanzo,
// lux, zoo, adnexus) the solve is then handed the shared forge-reader token as
// REGISTRY_TOKEN, whatever host the context names, so a Dockerfile from any
// public repository can `RUN --mount=type=secret,id=REGISTRY_TOKEN` and carry it
// off.
func TestRedAnyEstateOrgAppHandsAForeignDockerfileTheReaderToken(t *testing.T) {
	for _, org := range []string{"hanzo", "lux", "zoo", "adnexus"} {
		l := laneOf(org, true) // runner.go: every caller runnerOrg names is "staff"
		if l != estate {
			t.Fatalf("%s: lane %v", org, l)
		}
		secrets := solveSecrets(l, "https://github.com/someone-else/anything", false)
		// Blue r3: the fix hands such a solve no identity at all, which is stronger
		// than the REGISTRY_TOKEN check below; Red's precondition is inverted.
		if carriesIdentity(secrets) {
			t.Errorf("%s: a build of github.com/someone-else/anything carries the build identity", org)
		}
		for _, s := range secrets {
			if s.id == "REGISTRY_TOKEN" && s.identity {
				t.Errorf("%s: a build of github.com/someone-else/anything is handed the forge-reader token as %s", org, s.id)
			}
		}
	}
}
