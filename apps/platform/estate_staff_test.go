package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

// ONLY AN ORG'S OWN CI BUILDS ON ITS ESTATE LANE, AND ONLY ITS OWN REPOSITORIES.
// An org admin, a SuperAdmin acting in the org and any other application of it
// build as a customer, and so does the org's CI building a repository the org does
// not hold: the solve that runs someone else's Dockerfile is handed nothing.
func TestOnlyTheOrgsOwnCIBuildsItsOwnRepositoriesOnTheEstateLane(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, store := runnerAppStore(t)
		own := "https://github.com/hanzoai/app"
		for _, c := range []struct {
			name string
			who  map[string]string
			repo string
			want lane
		}{
			{"hanzo's CI, its own repository", appIdentity("hanzo-ci", "hanzo"), own, estate},
			{"hanzo's CI, hanzo-inc's repository", appIdentity("hanzo-ci", "hanzo"), "https://github.com/hanzo-inc/app", estate},
			{"hanzo's CI, someone else's repository", appIdentity("hanzo-ci", "hanzo"), "https://github.com/someone-else/anything", customer},
			{"hanzo's CI, lux's repository", appIdentity("hanzo-ci", "hanzo"), "https://github.com/luxfi/node", customer},
			{"hanzo's CI, another host", appIdentity("hanzo-ci", "hanzo"), "https://gitlab.com/hanzoai/app", customer},
			{"an org admin", identity("e7d7-uuid", "hanzo", true, false), own, customer},
			{"a SuperAdmin acting in hanzo", identity("root-uuid", "hanzo", true, true), own, customer},
			{"another application of hanzo", appIdentity("hanzo-kms", "hanzo"), own, customer},
			{"another org's CI named for hanzo", appIdentity("lux-ci", "hanzo"), own, customer},
		} {
			code, body := postRunnerWith(t, app, c.who, "", onePlatform(map[string]any{
				"repo": c.repo, "sha": "00971263b1c4e5f60718293a4b5c6d7e8f90a1b2", "image": "ghcr.io/hanzoai/app-web:00971263b"}))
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
