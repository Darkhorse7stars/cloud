package dns

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// stubDNS is a fake DNS control plane: it records what the forward head sent and
// serves per-org zones keyed on the X-Org-Id it receives, so a test can assert both
// faithful passthrough AND that a caller only ever presents its OWN tenant.
type stubDNS struct {
	*httptest.Server
	mu         sync.Mutex
	hits       int
	method     string
	path       string
	query      string
	body       string
	auth       string
	orgHdr     string
	hdrs       http.Header
	zonesByOrg map[string]string // tenant-keyed store, served from X-Org-Id
	status     int               // response status (0 => 200)
}

func newStubDNS() *stubDNS {
	s := &stubDNS{zonesByOrg: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.hits++
		s.method, s.path, s.query = r.Method, r.URL.Path, r.URL.RawQuery
		s.body = string(body)
		s.auth = r.Header.Get("Authorization")
		s.orgHdr = r.Header.Get("X-Org-Id")
		s.hdrs = r.Header.Clone()
		status, zone := s.status, s.zonesByOrg[s.orgHdr]
		s.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		// Echo the tenant the plane resolved + its zone, so isolation is visible.
		_, _ = w.Write([]byte(`{"org":"` + s.orgHdr + `","zones":["` + zone + `"]}`))
	}))
	return s
}

// dnsApp mounts the forward head pointed at the stub (via HANZO_DNS_URL).
func dnsApp(t *testing.T, upstream string) *zip.App {
	t.Helper()
	t.Setenv("HANZO_DNS_URL", upstream)
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use:  %v", err)
	}
	return app
}

// as stamps the identity headers SanitizeIdentity mints for a validated principal
// (X-User-Id + X-Org-Id) plus the caller's own bearer (what CallerBearer relays).
func as(req *http.Request, org, user, bearer string) *http.Request {
	req.Header.Set("X-User-Id", user)
	req.Header.Set("X-Org-Id", org)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return req
}

func do(t *testing.T, app *zip.App, req *http.Request) (*http.Response, string) {
	t.Helper()
	res, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(b)
}

// A write forwards verb + path + body verbatim and relays the caller's OWN bearer
// and validated org; the upstream response passes back unchanged.
func TestForwardsVerbPathBodyAndRelaysIdentity(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	up.status = http.StatusCreated
	app := dnsApp(t, up.URL)

	req := as(httptest.NewRequest(http.MethodPost, "/v1/dns/zones", strings.NewReader(`{"zone":"a.com"}`)), "orgA", "orgA/dave", "tokenA")
	req.Header.Set("Content-Type", "application/json")
	res, body := do(t, app, req)

	if res.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (upstream status must pass through)", res.StatusCode)
	}
	if up.method != http.MethodPost || up.path != "/v1/dns/zones" {
		t.Fatalf("upstream saw %s %s, want POST /v1/dns/zones", up.method, up.path)
	}
	if up.body != `{"zone":"a.com"}` {
		t.Fatalf("upstream body = %q, want the request body verbatim", up.body)
	}
	if up.auth != "Bearer tokenA" {
		t.Fatalf("upstream Authorization = %q, want the caller's own bearer relayed unchanged", up.auth)
	}
	if up.orgHdr != "orgA" {
		t.Fatalf("upstream X-Org-Id = %q, want the validated org", up.orgHdr)
	}
	if !strings.Contains(body, `"org":"orgA"`) {
		t.Fatalf("response body = %q, want the upstream envelope verbatim", body)
	}
}

// A 4xx from the plane (status + body) passes back faithfully.
func TestStatusAndErrorBodyPassThrough(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	up.status = http.StatusConflict
	app := dnsApp(t, up.URL)

	res, body := do(t, app, as(httptest.NewRequest(http.MethodPost, "/v1/dns/zones", strings.NewReader(`{}`)), "orgA", "orgA/dave", "tokenA"))
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (error status must pass through)", res.StatusCode)
	}
	if !strings.Contains(body, `"org":"orgA"`) {
		t.Fatalf("error body = %q, want the upstream body verbatim", body)
	}
}

// Nested path + query pass through verbatim (records under a zone).
func TestPathAndQueryPassthrough(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	app := dnsApp(t, up.URL)

	do(t, app, as(httptest.NewRequest(http.MethodGet, "/v1/dns/zones/example.com/records?type=A", nil), "orgA", "orgA/dave", "tokenA"))
	if up.path != "/v1/dns/zones/example.com/records" {
		t.Fatalf("upstream path = %q, want the full nested path", up.path)
	}
	if up.query != "type=A" {
		t.Fatalf("upstream query = %q, want type=A passed through", up.query)
	}
}

// TENANT ISOLATION: each caller reaches ONLY its own org's zones through the proxy,
// and always presents its OWN identity upstream -- org A can never reach org B.
func TestTenantIsolation_CallerReachesOnlyOwnOrg(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	up.zonesByOrg = map[string]string{"orgA": "a.com", "orgB": "b.com"}
	app := dnsApp(t, up.URL)

	_, aBody := do(t, app, as(httptest.NewRequest(http.MethodGet, "/v1/dns/zones", nil), "orgA", "orgA/dave", "tokenA"))
	if up.orgHdr != "orgA" || up.auth != "Bearer tokenA" {
		t.Fatalf("caller A presented org=%q auth=%q upstream, want orgA / Bearer tokenA", up.orgHdr, up.auth)
	}
	if !strings.Contains(aBody, "a.com") || strings.Contains(aBody, "b.com") {
		t.Fatalf("caller A saw %q, want ONLY a.com (org B's zones must be unreachable)", aBody)
	}

	_, bBody := do(t, app, as(httptest.NewRequest(http.MethodGet, "/v1/dns/zones", nil), "orgB", "orgB/eve", "tokenB"))
	if up.orgHdr != "orgB" || up.auth != "Bearer tokenB" {
		t.Fatalf("caller B presented org=%q auth=%q upstream, want orgB / Bearer tokenB", up.orgHdr, up.auth)
	}
	if !strings.Contains(bBody, "b.com") || strings.Contains(bBody, "a.com") {
		t.Fatalf("caller B saw %q, want ONLY b.com", bBody)
	}
}

// A forged / anonymous org (X-Org-Id present but NO validated principal) is refused
// 403 and NEVER reaches the DNS plane -- the cloud-side tenant gate, fail-closed.
func TestForgedOrgIsRefusedAndNeverReachesUpstream(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	up.zonesByOrg = map[string]string{"victim": "secret.com"}
	app := dnsApp(t, up.URL)

	// No X-User-Id => principal.Org fails closed. X-Org-Id is a bare forge.
	req := httptest.NewRequest(http.MethodGet, "/v1/dns/zones", nil)
	req.Header.Set("X-Org-Id", "victim")
	res, _ := do(t, app, req)

	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for an unvalidated (forged) org", res.StatusCode)
	}
	if up.hits != 0 {
		t.Fatalf("upstream was reached %d time(s), want 0 -- a forge must be refused before forwarding", up.hits)
	}
}

// The head builds a FRESH upstream request: an injected inbound header (or cookie)
// that the head does not explicitly set NEVER reaches the DNS plane.
func TestOnlyExplicitHeadersReachUpstream(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	app := dnsApp(t, up.URL)

	req := as(httptest.NewRequest(http.MethodGet, "/v1/dns/zones", nil), "orgA", "orgA/dave", "tokenA")
	req.Header.Set("X-Injected", "evil")
	req.Header.Set("Cookie", "hanzo_iam_token=steal")
	do(t, app, req)

	if v := up.hdrs.Get("X-Injected"); v != "" {
		t.Fatalf("upstream saw injected header X-Injected=%q, want it dropped", v)
	}
	if v := up.hdrs.Get("Cookie"); v != "" {
		t.Fatalf("upstream saw a relayed Cookie=%q, want it dropped (no blind header passthrough)", v)
	}
}

// PATH-SCOPE GUARD: a dot-segment or encoded-dot traversal that Fiber's raw
// wildcard still matches but whose NORMALIZED path walks OUTSIDE /v1/dns is refused
// (400) and NEVER reaches the DNS host -- the caller can never seize control of the
// whole upstream path. Fail-closed: 0 bytes forwarded.
func TestEscapedPathIsRefusedAndNeverReachesUpstream(t *testing.T) {
	for _, target := range []string{
		"/v1/dns/../../admin/secrets",
		"/v1/dns/../../admin",
		"/v1/dns/..%2f..%2fadmin",
		"/v1/dns/../../../metrics",
		// Double-encoding: fasthttp URI().Path() decodes ONE layer, leaving a
		// literal `%2e`/`%2f` that KEEPS the /v1/dns/ prefix (so a prefix-only
		// check passes) yet the UPSTREAM decodes the second layer and resolves
		// outside /v1/dns. A surviving `%` or `..` in the normalized path is the
		// tell -- neither appears in a legitimate DNS-API path.
		"/v1/dns/%252e%252e/admin",
		"/v1/dns/%252e%252e%252fadmin",
		"/v1/dns/..%252fadmin",
	} {
		t.Run(target, func(t *testing.T) {
			up := newStubDNS()
			defer up.Close()
			up.zonesByOrg = map[string]string{"orgA": "a.com"}
			app := dnsApp(t, up.URL)

			res, _ := do(t, app, as(httptest.NewRequest(http.MethodGet, target, nil), "orgA", "orgA/dave", "tokenA"))
			if res.StatusCode != http.StatusBadRequest && res.StatusCode != http.StatusNotFound {
				t.Fatalf("status = %d for %q, want 400/404 (an escaped path must be refused)", res.StatusCode, target)
			}
			if up.hits != 0 {
				t.Fatalf("upstream reached %d time(s) for %q, want 0 -- traversal must be refused before forwarding", up.hits, target)
			}
		})
	}
}

// An upstream 3xx is NOT followed: the head relays it verbatim (status + Location)
// so a redirect can never silently re-target the request onto another host or path.
func TestUpstreamRedirectIsNotFollowedAndPassesThrough(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		// If the head followed this, the client would re-request /v1/dns/elsewhere
		// on this same host and bump hits to 2.
		w.Header().Set("Location", "/v1/dns/elsewhere")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	app := dnsApp(t, srv.URL)

	res, _ := do(t, app, as(httptest.NewRequest(http.MethodGet, "/v1/dns/zones", nil), "orgA", "orgA/dave", "tokenA"))
	if res.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302 (upstream 3xx must pass through, not be followed)", res.StatusCode)
	}
	if loc := res.Header.Get("Location"); loc != "/v1/dns/elsewhere" {
		t.Fatalf("Location = %q, want /v1/dns/elsewhere relayed verbatim", loc)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("upstream reached %d time(s), want 1 -- a 3xx must NOT be followed", n)
	}
}

// A degenerate HANZO_DNS_URL that trims to an empty base fails closed (503), never
// forwarding to an unintended host.
func TestDegenerateURLFailsClosed(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	app := dnsApp(t, "/") // TrimRight("/","/") => "" base

	res, _ := do(t, app, as(httptest.NewRequest(http.MethodGet, "/v1/dns/zones", nil), "orgA", "orgA/dave", "tokenA"))
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (empty base must fail closed)", res.StatusCode)
	}
	if up.hits != 0 {
		t.Fatalf("upstream reached %d time(s), want 0", up.hits)
	}
}

// An API KEY caller is refused BY CLOUD, and the DNS plane is never touched.
//
// CallerBearer returns "" for pk-/sk- (middleware_identity: an API key is not a
// JWT, and the OIDC-gated DNS plane cannot validate one). The relay used to set the
// Authorization header only when that was non-empty, so an API-key request was
// forwarded with NO credential at all and the caller received the DNS plane's own
// {"code":"unauthorized","message":"missing Authorization header"} — an upstream
// error that reads like the plane is down, when the real answer is that this
// credential type cannot reach it. Verified against the live plane before fixing.
//
// Two properties matter here, and the upstream-hit assertion is the load-bearing
// one: cloud must refuse a request it cannot authenticate rather than let an
// upstream do it, because X-Org-Id is stamped from the validated org and a
// headerless forward would arrive carrying a tenant claim with no proof of identity.
func TestAPIKeyCallerIsRefusedAndNeverReachesUpstream(t *testing.T) {
	for _, key := range []string{"sk-live-abc123", "pk-live-abc123"} {
		t.Run(key[:3], func(t *testing.T) {
			up := newStubDNS()
			defer up.Close()
			app := dnsApp(t, up.URL)

			req := as(httptest.NewRequest(http.MethodGet, "/v1/dns/zones", nil), "orgA", "orgA/dave", key)
			res, body := do(t, app, req)

			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 — cloud must refuse a credential it cannot relay", res.StatusCode)
			}
			if up.hits != 0 {
				t.Fatalf("upstream hits = %d, want 0 — an unauthenticatable request must not leave cloud", up.hits)
			}
			if !strings.Contains(body, "session bearer") {
				t.Fatalf("body = %q, want an explanation naming the credential problem, not an opaque upstream 401", body)
			}
		})
	}
}

// The plane's OWN Content-Type and its bytes come back untouched.
//
// This is the fact that decides the shape of this head, so it is driven rather
// than asserted about: a typed op answers c.JSON under a declared status and
// fiber stamps application/json over anything a header coder set, so a surface
// that must carry `text/dns` for a zone file cannot be one (typed_wire_test.go
// runs the framework half). The bytes are compared exactly — a relay that
// re-encoded a body would still pass a status check.
func TestPlaneContentTypeAndBytesPassThrough(t *testing.T) {
	const zoneFile = "a.com.\t300\tIN\tA\t192.0.2.1\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/dns; charset=utf-8")
		_, _ = w.Write([]byte(zoneFile))
	}))
	defer srv.Close()
	app := dnsApp(t, srv.URL)

	res, body := do(t, app, as(httptest.NewRequest(http.MethodGet, "/v1/dns/zones/a.com", nil), "orgA", "orgA/dave", "eyJhbGciOiJSUzI1NiJ9.session"))
	if ct := res.Header.Get("Content-Type"); ct != "text/dns; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want the plane's own relayed verbatim", ct)
	}
	if body != zoneFile {
		t.Fatalf("body = %q, want the plane's bytes unchanged", body)
	}
}

// An address the plane does not serve never leaves cloud.
//
// The head used to relay EVERY path under /v1/dns and let the plane answer 404,
// which is what a greedy wildcard buys: an address that is not in any document
// still reached another process. routes declares the plane's own addresses, so
// an unknown one is refused at cloud's router. The status a caller sees is the
// same 404; the body is cloud's own, and nothing is forwarded.
func TestAnUndeclaredAddressIsNotRelayed(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	app := dnsApp(t, up.URL)

	res, _ := do(t, app, as(httptest.NewRequest(http.MethodGet, "/v1/dns/nope", nil), "orgA", "orgA/dave", "eyJhbGciOiJSUzI1NiJ9.session"))
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for an address the plane does not serve", res.StatusCode)
	}
	if up.hits != 0 {
		t.Fatalf("upstream reached %d time(s), want 0 — an undeclared address must not be forwarded", up.hits)
	}
}

// A session bearer still relays unchanged — the refusal above must not have blocked
// the console, which is what this head exists to serve.
func TestSessionBearerStillRelays(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	app := dnsApp(t, up.URL)

	req := as(httptest.NewRequest(http.MethodGet, "/v1/dns/zones", nil), "orgA", "orgA/dave", "eyJhbGciOiJSUzI1NiJ9.session")
	res, _ := do(t, app, req)

	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 — a real session bearer must still reach the plane", res.StatusCode)
	}
	if up.auth != "Bearer eyJhbGciOiJSUzI1NiJ9.session" {
		t.Fatalf("upstream Authorization = %q, want the session bearer relayed unchanged", up.auth)
	}
}
