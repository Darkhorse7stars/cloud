package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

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
