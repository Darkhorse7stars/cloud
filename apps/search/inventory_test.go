package search

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"
)

type stubKMS map[string][]byte

func (s stubKMS) GetSecret(_ context.Context, ref string) ([]byte, error) {
	v, ok := s[ref]
	if !ok {
		return nil, secret.ErrNone
	}
	return v, nil
}
func (s stubKMS) PutSecret(_ context.Context, _ string, _ []byte) error { return nil }
func (s stubKMS) DeleteSecret(_ context.Context, _ string) error        { return nil }
func (s stubKMS) Sign(_ context.Context, _ string, _ []byte) ([]byte, error) {
	return nil, nil
}

func mountWithDeps(t *testing.T, deps cloud.Deps) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	t.Setenv("CLOUD_DOMAIN", "api.test")
	if err := Use(app, deps); err != nil {
		t.Fatalf("search.Use: %v", err)
	}
	return app
}

func TestAdminSearchInventoryRequiresIAMSuperAdmin(t *testing.T) {
	const masterKey = "meili-db-master-secret"
	const ref = "orgs/hanzo/search-secrets/SEARCH_MASTER_KEY@prod"

	var sawAuth []string
	meili := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = append(sawAuth, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/stats":
			_, _ = w.Write([]byte(`{"indexes":{"zeta":{"numberOfDocuments":7},"alpha":{"numberOfDocuments":5}}}`))
		case "/indexes":
			_, _ = w.Write([]byte(`{"results":[{"uid":"alpha","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer meili.Close()

	t.Setenv("CLOUD_SEARCH_ADMIN_URL", meili.URL)
	t.Setenv("CLOUD_SEARCH_ADMIN_KEY_REF", ref)
	// Even if legacy searchApiKey is set in env, it must NEVER be accepted as inbound auth.
	t.Setenv("searchApiKey", masterKey)

	app := mountWithDeps(t, cloud.Deps{KMS: stubKMS{ref: []byte(masterKey)}})

	for _, path := range []string{"/v1/admin/search/indexes", "/v1/admin/search/stats"} {
		// 1. Unauthenticated caller -> 401
		req := httptest.NewRequest(http.MethodGet, path, nil)
		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s unauth: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s unauth: status = %d, want 401", path, resp.StatusCode)
		}

		// 2. Presenting the Meilisearch master key as Bearer WITHOUT IAM SuperAdmin -> 401
		req = httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+masterKey)
		resp, err = app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s master key bearer: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s master key bearer: status = %d, want 401 (DB key must never authorize inbound HTTP)", path, resp.StatusCode)
		}

		// 3. Authenticated brand-org admin (NOT SuperAdmin) -> 403
		req = httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-User-Id", "u_brand")
		req.Header.Set("X-Org-Id", "acme")
		req.Header.Set("X-User-IsOrgAdmin", "true")
		resp, err = app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s org admin: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s org admin: status = %d, want 403", path, resp.StatusCode)
		}
	}

	if len(sawAuth) != 0 {
		t.Fatalf("upstream Meilisearch must not be called for refused requests, saw %d calls", len(sawAuth))
	}

	// 4. IAM SuperAdmin -> 200, and outbound Meilisearch call carries the KMS-resolved key.
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/search/indexes", nil)
	req.Header.Set("X-User-Id", "u_root")
	req.Header.Set("X-Org-Id", "admin")
	req.Header.Set("X-User-IsAdmin", "true")
	resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("superadmin indexes: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("superadmin indexes: status = %d body = %s", resp.StatusCode, raw)
	}
	var list searchIndexList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("unmarshal indexes: %v", err)
	}
	if len(list.Indexes) != 2 || list.Indexes[0].Name != "alpha" || list.Indexes[0].DocCount != 5 || list.Indexes[1].Name != "zeta" {
		t.Fatalf("unexpected index list: %+v", list)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/admin/search/stats", nil)
	req.Header.Set("X-User-Id", "u_root")
	req.Header.Set("X-Org-Id", "admin")
	req.Header.Set("X-User-IsAdmin", "true")
	resp, err = app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("superadmin stats: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("superadmin stats: status = %d body = %s", resp.StatusCode, raw)
	}
	var st searchStats
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if st.TotalDocuments != 12 {
		t.Fatalf("totalDocuments = %d, want 12", st.TotalDocuments)
	}

	if len(sawAuth) != 3 {
		t.Fatalf("expected 3 upstream Meilisearch calls, got %d", len(sawAuth))
	}
	for i, got := range sawAuth {
		if got != "Bearer "+masterKey {
			t.Fatalf("upstream call %d Authorization = %q, want Bearer <kms-key>", i, got)
		}
	}
}

func TestAdminSearchInventoryDegradesOnUnreachableMeili(t *testing.T) {
	// Point at a closed local port so Meilisearch is unreachable.
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close()

	t.Setenv("CLOUD_SEARCH_ADMIN_URL", addr)
	app := mountWithDeps(t, cloud.Deps{})

	req := httptest.NewRequest(http.MethodGet, "/v1/admin/search/indexes", nil)
	req.Header.Set("X-User-Id", "u_root")
	req.Header.Set("X-Org-Id", "admin")
	req.Header.Set("X-User-IsAdmin", "true")
	resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("unreachable indexes: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unreachable indexes: status = %d, want 200", resp.StatusCode)
	}
	var list searchIndexList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if list.Indexes == nil || len(list.Indexes) != 0 {
		t.Fatalf("want empty non-nil indexes slice, got %+v", list.Indexes)
	}
}
