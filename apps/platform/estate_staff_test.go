package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

// ONLY AN ORG'S OWN CI BUILDS ON ITS ESTATE LANE, AND ONLY ITS OWN REPOSITORIES
// AT A REF THEY PUBLISH FROM. An org admin, a SuperAdmin acting in the org, any
// other application of it, and an application the org registered for itself under
// the CI's name build as a customer, and so does the org's CI building a
// repository the org does not hold, or its own at a pull request's ref or a
// commit only a fork holds: the solve that runs someone else's Dockerfile is
// handed nothing.
func TestOnlyTheOrgsOwnCIBuildsItsOwnRepositoriesOnTheEstateLane(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		const published, forked = "00971263b1c4e5f60718293a4b5c6d7e8f90a1b2", "3333333333333333333333333333333333333333"
		serveGitHubPeer(t, &githubPeer{trusted: func(_, _, ref string) string {
			if ref == published {
				return "commit"
			}
			return ""
		}})
		app, store := runnerAppStore(t)
		own := "https://github.com/hanzoai/app"
		ci := appIdentity("hanzo-ci", "hanzo")
		for _, c := range []struct {
			name      string
			who       map[string]string
			repo, ref string
			want      lane
		}{
			{"hanzo's CI, its own repository", ci, own, published, estate},
			{"hanzo's CI, hanzo-inc's repository", ci, "https://github.com/hanzo-inc/app", published, estate},
			{"hanzo's CI, its own repository at a pull request's ref", ci, own, "refs/pull/7/head", customer},
			{"hanzo's CI, its own repository at a commit only a fork holds", ci, own, forked, customer},
			{"hanzo's CI, its own repository at an unprotected branch", ci, own, "feature", customer},
			{"hanzo's CI, someone else's repository", ci, "https://github.com/someone-else/anything", published, customer},
			{"hanzo's CI, lux's repository", ci, "https://github.com/luxfi/node", published, customer},
			{"hanzo's CI, another host", ci, "https://gitlab.com/hanzoai/app", published, customer},
			{"an org admin", identity("e7d7-uuid", "hanzo", true, false), own, published, customer},
			{"a SuperAdmin acting in hanzo", identity("root-uuid", "hanzo", true, true), own, published, customer},
			{"another application of hanzo", appIdentity("hanzo-kms", "hanzo"), own, published, customer},
			{"another org's CI named for hanzo", appIdentity("lux-ci", "hanzo"), own, published, customer},
			{"an application hanzo registered as hanzo-ci", ownedAppIdentity("hanzo", "hanzo-ci", "hanzo"), own, published, customer},
		} {
			code, body := postRunnerWith(t, app, c.who, "", onePlatform(map[string]any{
				"repo": c.repo, "ref": c.ref, "image": "ghcr.io/hanzoai/app-web:00971263b"}))
			if code != http.StatusAccepted {
				t.Fatalf("%s: want 202, got %d (%s)", c.name, code, body)
			}
			var resp runnerBuildResp
			if err := json.Unmarshal(body, &resp); err != nil {
				t.Fatal(err)
			}
			b, err := store.GetBuild(context.Background(), "hanzo", resp.BuildJobID)
			if err != nil {
				t.Fatal(err)
			}
			var r buildRequest
			if err := json.Unmarshal([]byte(b.Request), &r); err != nil {
				t.Fatal(err)
			}
			if r.Lane != c.want {
				t.Errorf("%s: lane %v, want %v", c.name, r.Lane, c.want)
			}
		}
	})
}
