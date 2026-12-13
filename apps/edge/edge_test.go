package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

type capturedReq struct {
	method string
	path   string
	auth   string
	body   string
}

type capture struct {
	mu   sync.Mutex
	reqs []capturedReq
}

func (c *capture) add(r capturedReq) {
	c.mu.Lock()
	c.reqs = append(c.reqs, r)
	c.mu.Unlock()
}

func (c *capture) has(method, path string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.reqs {
		if r.method == method && r.path == path {
			return true
		}
	}
	return false
}

func testHarness(t *testing.T, tokens map[string]string, rec *capture) *zip.App {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.add(capturedReq{
			method: r.Method,
			path:   r.URL.RequestURI(),
			auth:   r.Header.Get("Authorization"),
			body:   string(b),
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"result":{"ok":true}}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CLOUDFLARE_API_BASE", srv.URL)

	origTokenFor := tokenFor
	tokenFor = func(_ context.Context, org, prov, _ string) ([]byte, error) {
		if tok, ok := tokens[org+":"+prov]; ok {
			return []byte(tok), nil
		}
		return nil, errors.New("not connected")
	}
	t.Cleanup(func() { tokenFor = origTokenFor })

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	return app
}

func doReq(t *testing.T, app *zip.App, method, path, user, org string, admin bool, body string, extraHdrs ...[2]string) (int, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if user != "" {
		req.Header.Set("X-User-Id", user)
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
	}
	if admin {
		req.Header.Set("X-User-IsOrgAdmin", "true")
	}
	for _, h := range extraHdrs {
		req.Header.Set(h[0], h[1])
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

type mockSecondProvider struct {
	mu    sync.Mutex
	calls []string
}

func (m *mockSecondProvider) Slug() string           { return "fastly" }
func (m *mockSecondProvider) Capabilities() []string { return []string{"zones", "purge", "cache-rules"} }
func (m *mockSecondProvider) Connected(ctx context.Context, org string) bool {
	tok, err := tokenFor(ctx, org, "fastly", "api_token")
	return err == nil && len(bytes.TrimSpace(tok)) > 0
}
func (m *mockSecondProvider) record(op string) (*Result, error) {
	m.mu.Lock()
	m.calls = append(m.calls, op)
	m.mu.Unlock()
	return &Result{Provider: "fastly", Data: json.RawMessage(`{"provider":"fastly"}`)}, nil
}
func (m *mockSecondProvider) ZonesList(_ context.Context, org string, _ *zonesIn) (*Result, error) {
	return m.record("zones:" + org)
}
func (m *mockSecondProvider) ZoneGet(_ context.Context, org, z string) (*Result, error) {
	return m.record("zone:" + org + ":" + z)
}
func (m *mockSecondProvider) ZoneAnalytics(_ context.Context, org, z string, _ *analyticsIn) (*Result, error) {
	return m.record("analytics:" + org + ":" + z)
}
func (m *mockSecondProvider) ZonePurge(_ context.Context, org, z string, _ *PurgeRequest) (*Result, error) {
	return m.record("purge:" + org + ":" + z)
}
func (m *mockSecondProvider) CacheRulesGet(_ context.Context, org, z string) (*Result, error) {
	return m.record("rules-get:" + org + ":" + z)
}
func (m *mockSecondProvider) CacheRulesPut(_ context.Context, org, z string, _ []CacheRule) (*Result, error) {
	return m.record("rules-put:" + org + ":" + z)
}
func (m *mockSecondProvider) TieredCacheGet(_ context.Context, org, z string) (*Result, error) {
	return m.record("tiered-get:" + org + ":" + z)
}
func (m *mockSecondProvider) TieredCacheSet(_ context.Context, org, z string, _ *TieredCacheRequest) (*Result, error) {
	return m.record("tiered-set:" + org + ":" + z)
}

func TestEdgeControlPlane_RBAC_Validation_TenantIsolation(t *testing.T) {
	const zone = "0123456789abcdef0123456789abcdef"
	rec := &capture{}
	app := testHarness(t, map[string]string{
		"acme:cloudflare": "tok-acme-secret",
	}, rec)

	if code, _ := doReq(t, app, http.MethodGet, "/v1/edge/zones", "u2", "other", false, ""); code != http.StatusServiceUnavailable {
		t.Fatalf("disconnected org GET zones = %d, want 503", code)
	}

	for _, p := range []string{
		"/v1/edge/providers",
		"/v1/edge/zones",
		"/v1/edge/zones/" + zone,
		"/v1/edge/zones/" + zone + "/analytics?since=-1440",
		"/v1/edge/zones/" + zone + "/cache-rules",
		"/v1/edge/zones/" + zone + "/tiered-cache",
	} {
		if code, body := doReq(t, app, http.MethodGet, p, "u1", "acme", false, ""); code != http.StatusOK {
			t.Fatalf("member GET %s = %d (%s), want 200", p, code, body)
		}
	}

	validRule := `{"rules":[{"action":"set_cache_settings","enabled":true,"description":"immutable","expression":"(http.host eq \"hanzo.app\")","action_parameters":{"cache":true}}]}`
	if code, _ := doReq(t, app, http.MethodPost, "/v1/edge/zones/"+zone+"/purge", "u1", "acme", false, `{"purge_everything":true}`); code != http.StatusForbidden {
		t.Fatalf("member purge = %d, want 403", code)
	}
	if code, _ := doReq(t, app, http.MethodPut, "/v1/edge/zones/"+zone+"/cache-rules", "u1", "acme", false, validRule); code != http.StatusForbidden {
		t.Fatalf("member cache-rules PUT = %d, want 403", code)
	}
	if code, _ := doReq(t, app, http.MethodPatch, "/v1/edge/zones/"+zone+"/tiered-cache", "u1", "acme", false, `{"value":"on"}`); code != http.StatusForbidden {
		t.Fatalf("member tiered-cache PATCH = %d, want 403", code)
	}

	before := len(rec.reqs)
	if code, _ := doReq(t, app, http.MethodPost, "/v1/edge/zones/"+zone+"/purge", "u1", "acme", true, `{}`); code != http.StatusBadRequest {
		t.Fatalf("empty purge = %d, want 400", code)
	}
	if code, _ := doReq(t, app, http.MethodPost, "/v1/edge/zones/"+zone+"/purge", "u1", "acme", true, `{"purge_everything":true,"files":["https://hanzo.app/"]}`); code != http.StatusBadRequest {
		t.Fatalf("ambiguous purge = %d, want 400", code)
	}
	if code, _ := doReq(t, app, http.MethodPut, "/v1/edge/zones/"+zone+"/cache-rules", "u1", "acme", true, `{"rules":[{"action":"redirect","enabled":true,"expression":"true","action_parameters":{"cache":true}}]}`); code != http.StatusBadRequest {
		t.Fatalf("bad rule action = %d, want 400", code)
	}
	if code, _ := doReq(t, app, http.MethodPatch, "/v1/edge/zones/"+zone+"/tiered-cache", "u1", "acme", true, `{"value":"invalid"}`); code != http.StatusBadRequest {
		t.Fatalf("bad tiered value = %d, want 400", code)
	}
	if len(rec.reqs) != before {
		t.Fatalf("invalid writes reached upstream: before=%d after=%d", before, len(rec.reqs))
	}

	if code, body := doReq(t, app, http.MethodPost, "/v1/edge/zones/"+zone+"/purge", "u1", "acme", true, `{"files":["https://hanzo.app/"]}`); code != http.StatusOK {
		t.Fatalf("admin purge = %d (%s), want 200", code, body)
	}
	if code, body := doReq(t, app, http.MethodPut, "/v1/edge/zones/"+zone+"/cache-rules", "u1", "acme", true, validRule); code != http.StatusOK {
		t.Fatalf("admin cache-rules PUT = %d (%s), want 200", code, body)
	}
	if code, body := doReq(t, app, http.MethodPatch, "/v1/edge/zones/"+zone+"/tiered-cache", "u1", "acme", true, `{"value":"on","smart_topology":true}`); code != http.StatusOK {
		t.Fatalf("admin tiered-cache PATCH = %d (%s), want 200", code, body)
	}

	if !rec.has(http.MethodPost, "/zones/"+zone+"/purge_cache") {
		t.Fatal("missing upstream purge_cache")
	}
	if !rec.has(http.MethodPut, "/zones/"+zone+"/rulesets/phases/http_request_cache_settings/entrypoint") {
		t.Fatal("missing upstream cache ruleset PUT")
	}
	if !rec.has(http.MethodPatch, "/zones/"+zone+"/cache/tiered_cache_smart_topology_enable") {
		t.Fatal("missing upstream smart tiered cache PATCH")
	}
}

func TestEdgeControlPlane_MultiProviderDispatch(t *testing.T) {
	mock := &mockSecondProvider{}
	RegisterProvider(mock)
	t.Cleanup(func() { unregisterProvider("fastly") })

	rec := &capture{}
	app := testHarness(t, map[string]string{
		"acme:cloudflare": "tok-cf",
		"acme:fastly":     "tok-fastly",
	}, rec)

	code, body := doReq(t, app, http.MethodPost, "/v1/edge/zones/site-prod/purge?provider=fastly", "u1", "acme", true, `{"purge_everything":true}`)
	if code != http.StatusOK || !strings.Contains(body, `"provider":"fastly"`) {
		t.Fatalf("fastly purge = %d %s", code, body)
	}
	code, body = doReq(t, app, http.MethodGet, "/v1/edge/zones/site-prod/cache-rules", "u1", "acme", false, "", [2]string{"X-Edge-Provider", "fastly"})
	if code != http.StatusOK || !strings.Contains(body, `"provider":"fastly"`) {
		t.Fatalf("fastly cache-rules GET = %d %s", code, body)
	}
	if code, _ := doReq(t, app, http.MethodGet, "/v1/edge/zones?provider=nonexistent", "u1", "acme", false, ""); code != http.StatusBadRequest {
		t.Fatalf("unknown provider = %d, want 400", code)
	}
	if len(rec.reqs) != 0 {
		t.Fatalf("expected 0 requests to default adapter when fastly was selected, got %d", len(rec.reqs))
	}
}
