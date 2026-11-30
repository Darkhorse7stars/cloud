package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hanzoai/cloud/client"
	"github.com/hanzoai/cloud/sdk"
)

// TestGitHubGrant_PersonalAccountCaseInsensitiveAndClearErrors verifies Issue #8 (§3.6):
//  1. A personal GitHub App installation (e.g. JamessBurnss1313-dev) resolves
//     case-insensitively even when the org has multiple GitHub connections.
//  2. When the org has other GitHub connections (e.g. hanzoai) but none covers
//     the requested owner, the error names the missing owner and lists connected
//     accounts instead of an opaque mismatch.
//  3. A context without org still fails closed with "github grant: no org on the call".
func TestGitHubGrant_PersonalAccountCaseInsensitiveAndClearErrors(t *testing.T) {
	newApp(t, newKMS(t))
	a := &mintAnswer{
		status: http.StatusCreated,
		body:   scoped("JamessBurnss1313-dev/carbon-district-hq"),
		where: map[string][2]string{
			"/repos/jamessburnss1313-dev/carbon-district-hq": {"JamessBurnss1313-dev/carbon-district-hq", "777"},
			"/repos/JamessBurnss1313-dev/carbon-district-hq": {"JamessBurnss1313-dev/carbon-district-hq", "777"},
		},
	}
	serveMint(t, a)
	connect(t, "jamessburnss1313", "hanzoai", "111")
	connect(t, "jamessburnss1313", "JamessBurnss1313-dev", "777")

	// Missing org fails closed cleanly.
	if _, err := planeGitHubGrant(context.Background(), &client.GitHubGrantIn{Owner: "jamessburnss1313-dev", Repo: "carbon-district-hq"}); err == nil || !strings.Contains(err.Error(), "no org on the call") {
		t.Fatalf("missing org err = %v, want no org on the call", err)
	}

	// Lowercase owner matches mixed-case personal account connection.
	got, err := planeGitHubGrant(cloud.For(context.Background(), "jamessburnss1313"), &client.GitHubGrantIn{
		Owner: "jamessburnss1313-dev",
		Repo:  "carbon-district-hq",
	})
	if err != nil {
		t.Fatalf("personal account grant failed: %v", err)
	}
	if got.Token != "ghs_scoped" || got.Owner != "JamessBurnss1313-dev" || got.Repo != "carbon-district-hq" {
		t.Fatalf("got = %+v", got)
	}
	if len(a.paths) != 1 || a.paths[0] != "/app/installations/777/access_tokens" {
		t.Fatalf("paths = %v, want installation 777", a.paths)
	}

	// Uncovered owner lists the org's connected installations clearly.
	_, err = planeGitHubGrant(cloud.For(context.Background(), "jamessburnss1313"), &client.GitHubGrantIn{
		Owner: "uninstalled-user",
		Repo:  "private-repo",
	})
	if err == nil || !strings.Contains(err.Error(), "uninstalled-user") || !strings.Contains(err.Error(), "hanzoai") {
		t.Fatalf("uncovered owner err = %v, want clear hint naming owner and connected accounts", err)
	}
}
