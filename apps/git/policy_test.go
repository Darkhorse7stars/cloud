package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
)

func setPaidStanding(t *testing.T, paid bool, err error) {
	t.Helper()
	prev := paidCheck
	paidCheck = func(context.Context, *cloud.Service[state], string, string) (bool, error) {
		return paid, err
	}
	t.Cleanup(func() { paidCheck = prev })
}

func TestFreeGitPolicy(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		t.Setenv("CLOUD_GIT_FREE_MAX_REPOS", "2")
		setPaidStanding(t, false, nil)

		// Creating a private repo on free tier is refused with 402.
		code, body := do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "secret-app"})
		if code != http.StatusPaymentRequired || !strings.Contains(string(body), "paid_plan_required") {
			t.Fatalf("free private create: got %d %s, want 402 paid_plan_required", code, body)
		}

		// Creating public OSS repos succeeds up to the free cap.
		for _, name := range []string{"oss-1", "oss-2"} {
			code, body = do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": name, "public": true})
			if code != http.StatusCreated {
				t.Fatalf("free public create %s: got %d %s, want 201", name, code, body)
			}
		}

		// Exceeding the free repo count cap is refused with 402.
		code, body = do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "oss-3", "public": true})
		if code != http.StatusPaymentRequired || !strings.Contains(string(body), "paid_plan_required") {
			t.Fatalf("free repo cap: got %d %s, want 402 paid_plan_required", code, body)
		}

		// Flipping a public repo to private on free tier is refused with 402.
		code, body = do(t, app, http.MethodPatch, "/v1/git/repos/oss-1", "acme", map[string]any{"public": false})
		if code != http.StatusPaymentRequired || !strings.Contains(string(body), "paid_plan_required") {
			t.Fatalf("free make private: got %d %s, want 402 paid_plan_required", code, body)
		}

		// Billing outage fails closed (503) rather than admitting private repos.
		setPaidStanding(t, false, errors.New("commerce unreachable"))
		code, body = do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "outage-private"})
		if code != http.StatusServiceUnavailable {
			t.Fatalf("billing outage private create: got %d %s, want 503", code, body)
		}

		// Paid tier unlocks private repos and higher repo caps.
		setPaidStanding(t, true, nil)
		code, body = do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "paid-private"})
		if code != http.StatusCreated {
			t.Fatalf("paid private create: got %d %s, want 201", code, body)
		}
		code, body = do(t, app, http.MethodPatch, "/v1/git/repos/oss-1", "acme", map[string]any{"public": false})
		if code != http.StatusOK {
			t.Fatalf("paid make private: got %d %s, want 200", code, body)
		}
	})
}

func TestFreeGitWorkspace(t *testing.T) {
	app := mountAs(t, principal.Person)
	_, _ = servesDesk(t)
	setPaidStanding(t, false, nil)

	code, body := do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "priv-ws"})
	if code != http.StatusPaymentRequired || !strings.Contains(string(body), "paid_plan_required") {
		t.Fatalf("free made workspace create: got %d %s, want 402 paid_plan_required", code, body)
	}
}

func TestFreeGitQuotas(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		t.Setenv("CLOUD_GIT_FREE_MAX_PUSH_BYTES", "1024")
		t.Setenv("CLOUD_GIT_FREE_MAX_REPO_BYTES", "2048")
		t.Setenv("CLOUD_GIT_FREE_MAX_ORG_BYTES", "3072")

		// Create a private repo while paid, then downgrade org to free.
		setPaidStanding(t, true, nil)
		code, body := do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "legacy-private"})
		if code != http.StatusCreated {
			t.Fatalf("create private: got %d %s", code, body)
		}

		setPaidStanding(t, false, nil)

		// Pushing to an existing private repo on free tier is refused with 402.
		code, body = do(t, app, http.MethodPost, "/v1/git/repos/legacy-private/push", "acme", map[string]any{
			"files": []map[string]any{{"path": "README.md", "content": "hi"}},
		})
		if code != http.StatusPaymentRequired || !strings.Contains(string(body), "paid_plan_required") {
			t.Fatalf("push to private repo on free tier: got %d %s, want 402", code, body)
		}

		// Starting a workflow run on a private repo on free tier is refused with 402.
		code, body = do(t, app, http.MethodPost, "/v1/git/runs", "acme", map[string]any{"repo": "legacy-private", "ref": "main"})
		if code != http.StatusPaymentRequired || !strings.Contains(string(body), "paid_plan_required") {
			t.Fatalf("startRun on private repo on free tier: got %d %s, want 402", code, body)
		}

		// Auto-create via /push on free tier creates a PUBLIC OSS repo and succeeds within push cap.
		code, body = do(t, app, http.MethodPost, "/v1/git/repos/oss-push/push", "acme", map[string]any{
			"files": []map[string]any{{"path": "README.md", "content": "hello oss"}},
		})
		if code != http.StatusOK {
			t.Fatalf("free public push: got %d %s, want 200", code, body)
		}
		code, body = do(t, app, http.MethodGet, "/v1/git/repos/oss-push", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("get auto-created repo: got %d %s", code, body)
		}
		var v repoView
		if err := json.Unmarshal(body, &v); err != nil || !v.Public {
			t.Fatalf("auto-created free repo must be public: err=%v view=%+v", err, v)
		}

		// Single push exceeding CLOUD_GIT_FREE_MAX_PUSH_BYTES is refused with 413.
		code, body = do(t, app, http.MethodPost, "/v1/git/repos/oss-push/push", "acme", map[string]any{
			"files": []map[string]any{{"path": "big.bin", "content": strings.Repeat("a", 2048)}},
		})
		if code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized free push: got %d %s, want 413", code, body)
		}

		// Pre-seeded repo near size cap rejects additional push with 413.
		st, err := storeFor(mounted.Load(), "acme")
		if err != nil {
			t.Fatalf("storeFor: %v", err)
		}
		if err := st.SetSize(context.Background(), "acme", "", "oss-push", 1900, 1); err != nil {
			t.Fatalf("SetSize: %v", err)
		}
		code, body = do(t, app, http.MethodPost, "/v1/git/repos/oss-push/push", "acme", map[string]any{
			"files": []map[string]any{{"path": "more.txt", "content": strings.Repeat("b", 512)}},
		})
		if code != http.StatusRequestEntityTooLarge {
			t.Fatalf("repo size cap push: got %d %s, want 413", code, body)
		}
	})
}

func TestReadPackRejectsOversizedStream(t *testing.T) {
	// A bogus pack stream larger than maxBytes must terminate immediately with
	// errPushTooLarge rather than buffering unbounded bytes into memory.
	fakeStream := bytes.NewReader(append([]byte("PACK\x00\x00\x00\x02\x00\x00\x00\x01"), bytes.Repeat([]byte("x"), 4096)...))
	var dst bytes.Buffer
	err := readPack(fakeStream, &dst, 128)
	if !errors.Is(err, errPushTooLarge) {
		t.Fatalf("readPack oversized stream: got %v, want errPushTooLarge", err)
	}
	if dst.Len() > 256 {
		t.Fatalf("readPack buffered %d bytes past 128-byte cap", dst.Len())
	}
}

func TestDynamicGitLimitsFromCommerce(t *testing.T) {
	// Default paid repo cap is 5000 (aligned with client.LimitGitRepos).
	if got := paidQuota().maxRepos; got != 5000 {
		t.Fatalf("default paid maxRepos = %d, want 5000", got)
	}
	l, ok := client.LimitOf(client.LimitGitRepos)
	if !ok || l.Default != 5000 || !l.Unlimited {
		t.Fatalf("client.LimitGitRepos = %+v (ok=%v), want default=5000 unlimited=true", l, ok)
	}

	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		setPaidStanding(t, true, nil)

		prevAsk := askGitLimits
		t.Cleanup(func() {
			askGitLimits = prevAsk
			liveGitLimits.clear()
		})

		// Dynamic override from /v1/admin/limits sets git.repos = 2 for org "dyn-org".
		liveGitLimits.clear()
		askGitLimits = func(_ context.Context, org, _ string) (*client.LimitSheet, error) {
			return &client.LimitSheet{
				Org: org,
				Values: []client.LimitValue{
					{Key: client.LimitGitRepos, Value: 2, Source: client.LimitOrg},
				},
			}, nil
		}

		for _, name := range []string{"repo-1", "repo-2"} {
			code, body := do(t, app, http.MethodPost, "/v1/git/repos", "dyn-org", map[string]any{"name": name})
			if code != http.StatusCreated {
				t.Fatalf("create %s under dynamic limit 2: got %d %s", name, code, body)
			}
		}
		code, body := do(t, app, http.MethodPost, "/v1/git/repos", "dyn-org", map[string]any{"name": "repo-3"})
		if code != http.StatusBadRequest || !strings.Contains(string(body), "max 2 repositories per org") {
			t.Fatalf("create repo-3 past dynamic limit 2: got %d %s, want 400 max 2", code, body)
		}

		// Dynamic override to -1 (unlimited) via /v1/admin/limits immediately unlocks creation.
		liveGitLimits.clear()
		askGitLimits = func(_ context.Context, org, _ string) (*client.LimitSheet, error) {
			return &client.LimitSheet{
				Org: org,
				Values: []client.LimitValue{
					{Key: client.LimitGitRepos, Value: -1, Source: client.LimitUser},
				},
			}, nil
		}
		code, body = do(t, app, http.MethodPost, "/v1/git/repos", "dyn-org", map[string]any{"name": "repo-3"})
		if code != http.StatusCreated {
			t.Fatalf("create repo-3 under unlimited (-1) override: got %d %s, want 201", code, body)
		}
	})
}
