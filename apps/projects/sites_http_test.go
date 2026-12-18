package projects

// End-to-end tests for the /v1/project/sites surface, driven over HTTP through the REAL
// Mount + zip stack against an in-memory S3 double (fakeS3) and an in-memory
// commerce double (billServer). They prove the security + billing contract of the
// deploy_site capability: org 403, a free publish for an org of any balance inside
// the storage tier, a storage 402/503 fail-closed BEFORE any work past it, no debit
// for any publish, idempotent redeploy with tenant-safe host binding, and the raw
// file-manifest path. SanitizeIdentity is not wired in
// this harness, so a validated principal is simulated by setting the identity
// headers the gateway would mint (X-Org-Id + X-User-Id), exactly like the s3 and
// agents billing tests.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/planetest"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/infer"
	"hanzo.ai/cloud/sdk/meter"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// billServer is a minimal commerce double: a fixed balance + records the X-Org-Id
// header (the debited tenant) and body of every usage debit. Mirrors the header
// commerce's service-token auth reads (metering v0.1.2), so a wrong tenant here
// would prove a cross-tenant leak.
type billServer struct {
	available int64

	// The usage DEBIT crosses the internal plane, not HTTP — metering.Usage.Ref is
	// `json:"-"` and could not survive a JSON body. The balance READ above is still
	// HTTP. See internal/planetest.
	peer *planetest.Commerce
}

func (b *billServer) start(t *testing.T) string {
	t.Helper()
	b.peer = planetest.Serve(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/billing/balance", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"available": b.available})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func (b *billServer) debits() int32               { return b.peer.Count() }
func (b *billServer) lastDebit() (string, []byte) { return b.peer.Org(), b.peer.Body() }

func waitForDebit(cond func() bool) bool { return planetest.Wait(cond) }

// mountSites mounts the projects surface with the given AI, a metering client
// pointed at commerceURL (default org "hanzo", so a debit landing on the CALLER
// proves the per-call override), and whatever S3 env the caller already set.
func mountSites(t *testing.T, ai *fakeAI, commerceURL string) *zip.App {
	t.Helper()
	m, err := meter.New(meter.Config{BaseURL: commerceURL, Timeout: time.Second})
	if err != nil {
		t.Fatalf("metering.New: %v", err)
	}
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	var aic infer.Client
	if ai != nil {
		aic = ai
	}
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("CLOUD_ENV", "mainnet")
	deps := cloud.Deps{AI: aic, Metering: m, MasterKey: testMaster, KMS: testKMS}
	if err := Use(app, deps); err != nil {
		t.Fatalf("Use:  %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })
	return app
}

// doSite issues a request with a simulated validated principal (X-Org-Id +
// X-User-Id). An empty org sends neither header (the anonymous 403 path).
func doSite(t *testing.T, app *zip.App, method, path, org string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "u-"+org)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// okManifest is a valid model manifest (model omits the viewport tag on purpose).
func okManifest() string {
	return manifest("Acme Landing", map[string]string{
		"index.html": htmlNoViewport,
		"style.css":  "body{margin:0;max-width:100%}",
	})
}

// TestSites_NoPrincipal_401: POST /v1/project/sites with no validated principal (no
// X-User-Id) is refused 401 — the tenant boundary precedes generation, S3, and
// billing. Nothing is generated, uploaded, or debited.
func TestSites_NoPrincipal_401(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		bs := &billServer{available: 100000}
		ai := &fakeAI{content: okManifest()}
		app := mountSites(t, ai, bs.start(t))

		code, _ := doSite(t, app, http.MethodPost, "/v1/project/sites", "", map[string]any{"brief": "hi"})
		if code != http.StatusUnauthorized {
			t.Fatalf("no-principal want 401, got %d", code)
		}
		if ai.calls != 0 {
			t.Fatalf("no generation may occur, AI called %d times", ai.calls)
		}
		if f.puts != 0 {
			t.Fatalf("no upload may occur, %d puts", f.puts)
		}
		if bs.debits() != 0 {
			t.Fatalf("no debit for a refused request, got %d", bs.debits())
		}
	})
}

// TestSites_UnfundedPublishesFree: an org with nothing in its wallet publishes a
// site and gets it live, and nothing is debited — a publish is not a billable
// event, and an org inside the free storage tier is never asked for money.
//
// On the per-deploy fee this was a 402 before any inference or upload.
func TestSites_UnfundedPublishesFree(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		bs := &billServer{available: 0}
		ai := &fakeAI{content: okManifest()}
		app := mountSites(t, ai, bs.start(t))

		code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", "acme", map[string]any{"brief": "a shop", "slug": "shop"})
		if code != http.StatusOK {
			t.Fatalf("an unfunded org's publish want 200, got %d (%s)", code, body)
		}
		if f.count("hanzo-sites/acme/shop/") == 0 {
			t.Fatal("the site was not written")
		}
		if waitForDebit(func() bool { return bs.debits() > 0 }) {
			t.Fatalf("a publish must not be charged, got %d debits", bs.debits())
		}
	})
}

// TestSites_PastTheTierUnfunded_402: an org already holding more than the free
// storage tier, with nothing to pay for it, is refused 402 BEFORE any inference or
// upload, and nothing is debited — the storage gate.
func TestSites_PastTheTierUnfunded_402(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		bs := &billServer{available: 0}
		ai := &fakeAI{content: okManifest()}
		app := mountSites(t, ai, bs.start(t))
		holdPastTheTier(t, f, "acme")

		code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", "acme", map[string]any{"brief": "a shop"})
		if code != http.StatusPaymentRequired {
			t.Fatalf("past the tier and unfunded want 402, got %d (%s)", code, body)
		}
		if ai.calls != 0 {
			t.Fatalf("gate must precede generation, AI called %d times", ai.calls)
		}
		if f.puts != 0 {
			t.Fatalf("gate must precede upload, %d puts", f.puts)
		}
		if bs.debits() != 0 {
			t.Fatalf("a gate-refused publish must not debit, got %d", bs.debits())
		}
	})
}

// TestSites_PastTheTierFunded: an org past the free tier whose wallet covers a
// month of what it holds there publishes, and the publish is still not charged —
// the gate asks, it does not take.
func TestSites_PastTheTierFunded(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		bs := &billServer{available: 100000}
		app := mountSites(t, &fakeAI{content: okManifest()}, bs.start(t))
		holdPastTheTier(t, f, "acme")

		if code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", "acme", map[string]any{"brief": "a shop"}); code != http.StatusOK {
			t.Fatalf("past the tier and funded want 200, got %d (%s)", code, body)
		}
		if waitForDebit(func() bool { return bs.debits() > 0 }) {
			t.Fatalf("a publish must not be charged, got %d debits", bs.debits())
		}
	})
}

// holdPastTheTier makes org hold a gigabyte more than the free storage tier — a
// declared-size object, so nothing is allocated — and measures it, as the sweep
// or a landed publish would.
func holdPastTheTier(t *testing.T, f *fakeS3, org string) {
	t.Helper()
	f.seedSparse(testBucket, org+"/archive/blob.bin", freeSiteBytes+gb)
	if _, err := measure(mounted, t.Context(), org); err != nil {
		t.Fatalf("measure %s: %v", org, err)
	}
}

// TestSites_FailClosedCommerce_503: past the free tier the gate has to ask
// commerce, and when commerce is unreachable it denies (fail-closed) with 503 and
// no work runs. Inside the tier nothing is asked, so the same outage publishes.
func TestSites_FailClosedCommerce_503(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		ai := &fakeAI{content: okManifest()}
		app := mountSites(t, ai, "http://127.0.0.1:1") // dead commerce

		if code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", "globex", map[string]any{"brief": "x"}); code != http.StatusOK {
			t.Fatalf("inside the tier a commerce outage is not asked about: want 200, got %d (%s)", code, body)
		}
		calls, puts := ai.calls, f.puts

		holdPastTheTier(t, f, "acme")
		code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", "acme", map[string]any{"brief": "x"})
		if code != http.StatusServiceUnavailable {
			t.Fatalf("unreachable commerce want 503, got %d (%s)", code, body)
		}
		if ai.calls != calls || f.puts != puts {
			t.Fatalf("no work on a fail-closed gate: aiCalls=%d puts=%d", ai.calls-calls, f.puts-puts)
		}
	})
}

// TestSites_AINotConfigured_503: buildSite with no inference client is an honest
// 503 (not a silent success), and never touches billing or S3.
func TestSites_AINotConfigured_503(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		bs := &billServer{available: 100000}
		app := mountSites(t, nil, bs.start(t)) // nil AI

		code, _ := doSite(t, app, http.MethodPost, "/v1/project/sites", "acme", map[string]any{"brief": "x"})
		if code != http.StatusServiceUnavailable {
			t.Fatalf("nil AI want 503, got %d", code)
		}
		if f.puts != 0 || bs.debits() != 0 {
			t.Fatalf("no work when AI unconfigured: puts=%d debits=%d", f.puts, bs.debits())
		}
	})
}

// TestBuildSite_ChargesNoDeployFee: a build succeeds (200), returns the pretty
// <slug>.hanzo.app URL, actually writes the site to S3, and debits NOTHING — the
// per-deploy fee is gone; what a site costs is the storage its org holds.
//
// On the per-deploy fee this debited the caller $1.00 under provider hosting.
func TestBuildSite_ChargesNoDeployFee(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		bs := &billServer{available: 100000}
		ai := &fakeAI{content: okManifest()}
		app := mountSites(t, ai, bs.start(t))

		code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", "acme",
			map[string]any{"brief": "a landing page", "slug": "shop"})
		if code != http.StatusOK {
			t.Fatalf("funded build want 200, got %d (%s)", code, body)
		}
		var resp struct {
			URL, Slug, Name, DeploymentID, Status string
			Files                                 []string
		}
		mustJSON(t, body, &resp)
		if resp.URL != "https://shop.hanzo.app" {
			t.Fatalf("url=%q want https://shop.hanzo.app", resp.URL)
		}
		if resp.Slug != "shop" || resp.Status != "live" || resp.DeploymentID == "" {
			t.Fatalf("bad response: %+v", resp)
		}
		if !slices.Contains(resp.Files, "index.html") {
			t.Fatalf("response files must include index.html: %v", resp.Files)
		}
		if ai.calls != 1 {
			t.Fatalf("exactly one generation expected, got %d", ai.calls)
		}
		if f.count("hanzo-sites/acme/shop/") == 0 {
			t.Fatal("site was not written to S3")
		}
		// The responsive guarantee survives the round-trip to storage.
		f.mu.Lock()
		stored, _ := f.body("hanzo-sites", "acme/shop/index.html")
		f.mu.Unlock()
		if !bytesContains(stored, viewportMeta) {
			t.Fatal("stored index.html is missing the viewport meta (responsive guarantee)")
		}

		if waitForDebit(func() bool { return bs.debits() > 0 }) {
			org, ubody := bs.lastDebit()
			t.Fatalf("a publish must not be charged; got %d debits, last to %q: %s", bs.debits(), org, ubody)
		}
	})
}

// TestFailedDeploy_NotBilled: when the S3 upload fails, the deploy returns 502 and
// NOTHING is debited — failed work is never charged.
func TestFailedDeploy_NotBilled(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		// S3 is reachable (so blob.configured() is true and the gate is passed and
		// generation runs) but every object PUT is rejected, so the UPLOAD is where the
		// deploy breaks — the one place we must NOT bill.
		f := startFakeS3(t)
		f.failPut.Store(true)
		bs := &billServer{available: 100000}
		ai := &fakeAI{content: okManifest()}
		app := mountSites(t, ai, bs.start(t))

		code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", "acme", map[string]any{"brief": "x", "slug": "brokensite"})
		if code != http.StatusBadGateway {
			t.Fatalf("failed upload want 502, got %d (%s)", code, body)
		}
		if ai.calls != 1 {
			t.Fatalf("generation should have run once, got %d", ai.calls)
		}
		if waitForDebit(func() bool { return bs.debits() > 0 }) {
			t.Fatalf("a failed deploy must NOT be billed, got %d debits", bs.debits())
		}
	})
}

// TestIdempotentRedeploy: deploying the same slug twice returns the SAME
// bare <slug>.hanzo.app URL and charges neither deploy.
// The bare slug is a GLOBAL first-come namespace: the first org to publish a slug
// owns the subdomain; a second org publishing the same slug is REFUSED the host
// binding (it still deploys, its bytes are live at its own S3 prefix) and
// is given NO public URL, because the only one its slug names belongs to someone
// else. This is the anti-hijack guarantee at the host boundary.
func TestIdempotentRedeploy(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		startFakeS3(t)
		bs := &billServer{available: 1000000}
		ai := &fakeAI{content: okManifest()}
		app := mountSites(t, ai, bs.start(t))

		first := deployVia(t, app, "acme", "myapp")
		second := deployVia(t, app, "acme", "myapp") // redeploy, same owner+slug
		if first != "https://myapp.hanzo.app" || second != first {
			t.Fatalf("redeploy URL not stable: first=%q second=%q", first, second)
		}
		// Two deploys, and neither is a billable event.
		if waitForDebit(func() bool { return bs.debits() > 0 }) {
			t.Fatalf("a redeploy must not be charged, got %d debits", bs.debits())
		}
		// The bare host binding resolves to acme (first-come owner).
		if p, err := mounted.State.store.ResolveHost(context.Background(), "myapp"); err != nil || p.Org != "acme" {
			t.Fatalf("host myapp must resolve to acme, got org=%q err=%v", p.Org, err)
		}

		// A different org deploying the SAME slug is refused the name at create, 409,
		// and the bare host stays bound to acme — evil never hijacks it.
		if code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", "evil", map[string]any{"brief": "b", "slug": "myapp"}); code != http.StatusConflict {
			t.Fatalf("evil deploy of acme's name want 409, got %d (%s)", code, body)
		}
		if p, err := mounted.State.store.ResolveHost(context.Background(), "myapp"); err != nil || p.Org != "acme" {
			t.Fatalf("bare host myapp must STILL resolve to acme (first-come), got %q err=%v", p.Org, err)
		}
	})
}

// TestDeploySiteFiles_JSONPath: POST /v1/project/sites/deploy with a raw file manifest
// deploys and returns the pretty URL, and injects the viewport guarantee.
func TestDeploySiteFiles_JSONPath(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		bs := &billServer{available: 100000}
		app := mountSites(t, &fakeAI{}, bs.start(t))

		code, body := doSite(t, app, http.MethodPost, "/v1/project/sites/deploy", "acme", map[string]any{
			"slug": "raw",
			"name": "Raw Site",
			"files": []map[string]string{
				{"path": "index.html", "content": htmlNoViewport},
				{"path": "app.js", "content": "console.log(1)"},
			},
		})
		if code != http.StatusOK {
			t.Fatalf("deploy_site want 200, got %d (%s)", code, body)
		}
		var resp struct{ URL, Slug, Status string }
		mustJSON(t, body, &resp)
		if resp.URL != "https://raw.hanzo.app" || resp.Slug != "raw" || resp.Status != "live" {
			t.Fatalf("bad deploy_site response: %+v", resp)
		}
		f.mu.Lock()
		stored, _ := f.body("hanzo-sites", "acme/raw/index.html")
		f.mu.Unlock()
		if !bytesContains(stored, viewportMeta) {
			t.Fatal("deploy_site must inject the viewport guarantee")
		}
		if waitForDebit(func() bool { return bs.debits() > 0 }) {
			t.Fatalf("deploy_site must not be charged, got %d debits", bs.debits())
		}
	})
}

// TestListSites: only LIVE sites are listed, at their pretty URLs, and only for
// the caller's org (tenant isolation).
func TestListSites(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		startFakeS3(t)
		bs := &billServer{available: 1000000}
		ai := &fakeAI{content: okManifest()}
		app := mountSites(t, ai, bs.start(t))

		deployVia(t, app, "acme", "one")
		deployVia(t, app, "other", "two") // different tenant

		code, body := doSite(t, app, http.MethodGet, "/v1/project/sites", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("list want 200, got %d", code)
		}
		var sites []projectsSite
		mustJSON(t, body, &sites)
		if len(sites) != 1 {
			t.Fatalf("acme must see exactly its 1 live site, got %d: %+v", len(sites), sites)
		}
		if sites[0].Slug != "one" || sites[0].URL != "https://one.hanzo.app" || sites[0].Status != "live" {
			t.Fatalf("bad site view: %+v", sites[0])
		}

		// A draft project (created, never deployed) is excluded from the sites list.
		if err := mounted.State.store.CreateProject(context.Background(), Project{
			ID: "p_draft", Org: "acme", Slug: "draft", Name: "Draft", Framework: "static",
			Status: "draft", CreatedAt: 1, UpdatedAt: 1,
		}); err != nil {
			t.Fatalf("seed draft: %v", err)
		}
		_, body2 := doSite(t, app, http.MethodGet, "/v1/project/sites", "acme", nil)
		var sites2 []projectsSite
		mustJSON(t, body2, &sites2)
		if len(sites2) != 1 {
			t.Fatalf("draft must be excluded; got %d sites", len(sites2))
		}
	})
}

// capturingObserver records the last OnDeploy notification for assertions.
type capturingObserver struct {
	mu                           sync.Mutex
	org, slug, url, deploymentID string
	calls                        int
}

func (o *capturingObserver) OnDeploy(_ context.Context, org, slug, url, deploymentID string) {
	o.mu.Lock()
	o.org, o.slug, o.url, o.deploymentID, o.calls = org, slug, url, deploymentID, o.calls+1
	o.mu.Unlock()
}

// TestDeployObserver: the session-event client fires exactly once per /v1/project/sites
// deploy with the canonical org/slug/url/deploymentId, and clearing it (nil) makes
// notifyDeploy a safe no-op.
func TestDeployObserver(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		startFakeS3(t)
		bs := &billServer{available: 1000000}
		app := mountSites(t, &fakeAI{content: okManifest()}, bs.start(t))

		obs := &capturingObserver{}
		SetDeployObserver(obs)
		t.Cleanup(func() { SetDeployObserver(nil) }) // don't leak into other tests

		url := deployVia(t, app, "acme", "watched")
		obs.mu.Lock()
		calls, gotOrg, gotSlug, gotURL, gotDep := obs.calls, obs.org, obs.slug, obs.url, obs.deploymentID
		obs.mu.Unlock()
		if calls != 1 || gotOrg != "acme" || gotSlug != "watched" || gotURL != url || gotDep == "" {
			t.Fatalf("observer got calls=%d org=%q slug=%q url=%q dep=%q; want one call for acme/watched at %q",
				calls, gotOrg, gotSlug, gotURL, gotDep, url)
		}

		// Cleared observer: a further deploy must not panic and must not notify.
		SetDeployObserver(nil)
		deployVia(t, app, "acme", "watched") // redeploy — no observer registered
		obs.mu.Lock()
		after := obs.calls
		obs.mu.Unlock()
		if after != 1 {
			t.Fatalf("observer must not fire after being cleared, calls=%d", after)
		}
	})
}

// ---- small helpers ----

// deployVia deploys a generated site for org+slug and returns the live URL.
func deployVia(t *testing.T, app *zip.App, org, slug string) string {
	t.Helper()
	code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", org, map[string]any{"brief": "b", "slug": slug})
	if code != http.StatusOK {
		t.Fatalf("deploy %s/%s want 200, got %d (%s)", org, slug, code, body)
	}
	var resp struct{ URL string }
	mustJSON(t, body, &resp)
	return resp.URL
}

func mustJSON(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("unmarshal %s: %v", b, err)
	}
}

func bytesContains(hay, needle string) bool { return bytes.Contains([]byte(hay), []byte(needle)) }

// TestSites_GetSite: one site, by slug.
//
// Every sub-resource under a site already answered — deployments, releases,
// publish — and the site itself did not, so `GET /v1/project/sites/<slug>` returned 404
// for a LIVE site exactly as for one that never existed. A client could not tell
// "not yet" from "not a route", and the one call a CI lane makes to watch for
// its own publish could only ever say no.
func TestSites_GetSite(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		bs := &billServer{available: 100000}
		ai := &fakeAI{content: okManifest()}
		app := mountSites(t, ai, bs.start(t))
		_ = f

		// A slug nobody has published is honestly absent.
		code, _ := doSite(t, app, http.MethodGet, "/v1/project/sites/nothing-here", "acme", nil)
		if code != http.StatusNotFound {
			t.Fatalf("absent site want 404, got %d", code)
		}

		// Build one, then read it back at its own address.
		code, body := doSite(t, app, http.MethodPost, "/v1/project/sites", "acme",
			map[string]any{"brief": "hi", "slug": "shop"})
		if code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("build want 2xx, got %d: %s", code, body)
		}

		code, body = doSite(t, app, http.MethodGet, "/v1/project/sites/shop", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("live site want 200, got %d: %s", code, body)
		}
		var got struct {
			Slug, URL, Name, Status string
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("decode: %v (%s)", err, body)
		}
		if got.Slug != "shop" {
			t.Errorf("slug = %q, want shop", got.Slug)
		}
		if got.Status != "live" {
			t.Errorf("status = %q, want live", got.Status)
		}
		if got.URL == "" {
			t.Error("url is empty — the address a site serves at is the point of reading one")
		}

		// The org comes from the validated principal, never the path: another
		// tenant's identically-named site is a 404, not someone else's row.
		code, _ = doSite(t, app, http.MethodGet, "/v1/project/sites/shop", "evil", nil)
		if code != http.StatusNotFound {
			t.Fatalf("cross-tenant read want 404, got %d", code)
		}

		// No principal at all is refused before any lookup.
		code, _ = doSite(t, app, http.MethodGet, "/v1/project/sites/shop", "", nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("no-principal want 401, got %d", code)
		}
	})
}
