package projects

// Tests for POST /v1/project/:slug/purge — the dedicated edge cache purge that
// flushes a project's edge cache-tag WITHOUT a redeploy. They prove the contract:
// org-scoped (403 no principal, 404 wrong org / unknown slug), stamps LastPurgeAt,
// 200 even when the edge (CF) is unconfigured, and — critically — the S3 origin is
// never written or deleted (only the edge is flushed). Driven over HTTP through the
// REAL Mount + zip stack against the in-memory S3 double, exactly like the /v1/project/sites
// tests; CF is unconfigured in this harness (no CF_API_TOKEN/CF_ZONE_ID), so the
// purge is a warn-only no-op that must still succeed.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/apps/sites"
	"hanzo.ai/cloud/apps/sites/cloudflare"
	"hanzo.ai/cloud/internal/sqltest"
	luxlog "lux.network/log"
)

// TestPurge_StampsLastPurgeAt_DraftProject: a never-deployed project (LastPurgeAt
// == 0) purges to 200 and returns a non-zero lastPurgeAt. CF is unconfigured, so
// this also proves an unconfigured edge purge is non-fatal.
func TestPurge_StampsLastPurgeAt_DraftProject(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		startFakeS3(t)
		bs := &billServer{available: 1000000}
		app := mountSites(t, &fakeAI{content: okManifest()}, bs.start(t))

		if code, _ := doSite(t, app, http.MethodPost, "/v1/project", "acme",
			map[string]any{"name": "Draft Flush", "slug": "draftflush"}); code != http.StatusCreated {
			t.Fatalf("create want 201, got %d", code)
		}

		code, body := doSite(t, app, http.MethodPost, "/v1/project/draftflush/purge", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("purge want 200 (unconfigured edge is non-fatal), got %d (%s)", code, body)
		}
		var pv struct {
			Slug        string `json:"slug"`
			LastPurgeAt int64  `json:"lastPurgeAt"`
			EdgePurged  *bool  `json:"edgePurged"`
		}
		mustJSON(t, body, &pv)
		if pv.Slug != "draftflush" || pv.LastPurgeAt <= 0 {
			t.Fatalf("purge must stamp lastPurgeAt: %+v", pv)
		}
		if pv.EdgePurged == nil || *pv.EdgePurged {
			t.Fatalf("unconfigured edge must report edgePurged=false, got %v", pv.EdgePurged)
		}
	})
}

// TestPurge_S3OriginUntouched: purging a LIVE deployed project flushes the edge but
// never writes or deletes the S3 origin — the exact stored bytes and the object
// count under the site prefix are unchanged, and no new PUT is issued.
func TestPurge_S3OriginUntouched(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		bs := &billServer{available: 1000000}
		app := mountSites(t, &fakeAI{content: okManifest()}, bs.start(t))

		if url := deployVia(t, app, "acme", "flushme"); url != "https://flushme.hanzo.app" {
			t.Fatalf("deploy url=%q", url)
		}
		const prefix = "hanzo-sites/acme/flushme/"
		putsBefore := f.puts
		countBefore := f.count(prefix)
		indexBefore, _ := f.body("hanzo-sites", strings.TrimPrefix(prefix, "hanzo-sites/")+"index.html")
		if countBefore == 0 || indexBefore == "" {
			t.Fatalf("precondition: site not written to S3 (count=%d)", countBefore)
		}

		code, body := doSite(t, app, http.MethodPost, "/v1/project/flushme/purge", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("purge want 200, got %d (%s)", code, body)
		}
		var pv struct {
			LastPurgeAt int64 `json:"lastPurgeAt"`
		}
		mustJSON(t, body, &pv)
		if pv.LastPurgeAt <= 0 {
			t.Fatalf("purge must stamp lastPurgeAt, got %d", pv.LastPurgeAt)
		}

		if f.puts != putsBefore {
			t.Fatalf("purge must not write S3: puts %d → %d", putsBefore, f.puts)
		}
		if got := f.count(prefix); got != countBefore {
			t.Fatalf("purge must not add/remove S3 objects: count %d → %d", countBefore, got)
		}
		f.mu.Lock()
		indexAfter, _ := f.body("hanzo-sites", strings.TrimPrefix(prefix, "hanzo-sites/")+"index.html")
		f.mu.Unlock()
		if indexAfter != indexBefore {
			t.Fatal("purge must not modify the S3 origin object")
		}
	})
}

// TestPurge_OrgScoped: no principal → 401; a different org or an unknown slug → 404.
// The tenant boundary is the gateway-minted X-Org-Id, exactly like every other
// projects route.
func TestPurge_OrgScoped(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		startFakeS3(t)
		bs := &billServer{available: 1000000}
		app := mountSites(t, &fakeAI{content: okManifest()}, bs.start(t))

		deployVia(t, app, "acme", "flushme") // owned by acme

		if code, _ := doSite(t, app, http.MethodPost, "/v1/project/flushme/purge", "", nil); code != http.StatusUnauthorized {
			t.Fatalf("no-principal purge want 401, got %d", code)
		}
		if code, _ := doSite(t, app, http.MethodPost, "/v1/project/flushme/purge", "other", nil); code != http.StatusNotFound {
			t.Fatalf("wrong-org purge want 404, got %d", code)
		}
		if code, _ := doSite(t, app, http.MethodPost, "/v1/project/nope/purge", "acme", nil); code != http.StatusNotFound {
			t.Fatalf("unknown-slug purge want 404, got %d", code)
		}
	})
}

// TestPurgePrefix_RefusesAnUnscopedPrefix: purgePrefix is the one primitive that
// deletes objects, and retention now hands it a prefix READ FROM A ROW. An empty
// or root prefix would enumerate the whole bucket and delete it, so the primitive
// refuses instead of trusting its caller — one corrupt row cannot become a wipe.
func TestPurgePrefix_RefusesAnUnscopedPrefix(t *testing.T) {
	f := startFakeS3(t)
	f.seed(testBucket, "acme/shop/index.html", "<!doctype html>")
	b := openBlobStore()
	cli := b.store
	for _, prefix := range []string{"", "/", "//"} {
		if err := purgePrefix(t.Context(), cli, testBucket, prefix); err == nil {
			t.Fatalf("purgePrefix(%q) must be refused", prefix)
		}
	}
	if _, ok := f.body(testBucket, "acme/shop/index.html"); !ok {
		t.Fatal("an unscoped purge deleted real objects")
	}
}

type recordingEdge struct {
	sites.NoEdge
	configured bool
	tagErr     error
	urlErr     error
	mu         sync.Mutex
	tags       []string
	urls       []string
}

func (e *recordingEdge) Name() string     { return "cloudflare" }
func (e *recordingEdge) Configured() bool { return e.configured }
func (e *recordingEdge) PurgeTags(_ context.Context, tags ...string) error {
	e.mu.Lock()
	e.tags = append(e.tags, tags...)
	e.mu.Unlock()
	return e.tagErr
}
func (e *recordingEdge) PurgeURLs(_ context.Context, urls ...string) error {
	e.mu.Lock()
	e.urls = append(e.urls, urls...)
	e.mu.Unlock()
	return e.urlErr
}

// TestPurge_InvokesPurgeURLsForLiveAndCustomDomains_SurvivesNonEnterpriseTagFailure
// proves the Free/Pro/Business Cloudflare zone fix: when PurgeTags fails with a
// non-Enterprise rejection, PurgeURLs still runs for liveUrl + all verified
// custom domains (/, /index.html, /404.html, /config.json) and reports
// edgePurged=true.
func TestPurge_InvokesPurgeURLsForLiveAndCustomDomains_SurvivesNonEnterpriseTagFailure(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		startFakeS3(t)
		bs := &billServer{available: 1000000}
		app := mountSites(t, &fakeAI{content: okManifest()}, bs.start(t))

		if url := deployVia(t, app, "acme", "markets"); url != "https://markets.hanzo.app" {
			t.Fatalf("deploy url=%q", url)
		}
		if err := mounted.State.store.BindHost(t.Context(), "markets.example.com", "acme", "markets", 1); err != nil {
			t.Fatalf("BindHost verified custom domain: %v", err)
		}
		// A pending (unverified) claim must NOT be purged.
		if err := mounted.State.store.ClaimHost(t.Context(), "pending.example.com", "acme", "markets", "tok-1", 1); err != nil {
			t.Fatalf("ClaimHost pending domain: %v", err)
		}

		edge := &recordingEdge{
			configured: true,
			tagErr:     errors.New("cf purge zone z1: status 400: Only Enterprise zones can purge by tag"),
		}
		mounted.State.edge = edge

		code, body := doSite(t, app, http.MethodPost, "/v1/project/markets/purge", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("purge want 200, got %d (%s)", code, body)
		}
		var pv struct {
			LastPurgeAt int64 `json:"lastPurgeAt"`
			EdgePurged  *bool `json:"edgePurged"`
		}
		mustJSON(t, body, &pv)
		if pv.LastPurgeAt <= 0 {
			t.Fatalf("lastPurgeAt = %d, want > 0", pv.LastPurgeAt)
		}
		if pv.EdgePurged == nil || !*pv.EdgePurged {
			t.Fatalf("edgePurged = %v, want true when PurgeURLs succeeded", pv.EdgePurged)
		}

		wantURLs := []string{
			"https://markets.hanzo.app/",
			"https://markets.hanzo.app/index.html",
			"https://markets.hanzo.app/404.html",
			"https://markets.hanzo.app/config.json",
			"https://markets.example.com/",
			"https://markets.example.com/index.html",
			"https://markets.example.com/404.html",
			"https://markets.example.com/config.json",
		}
		edge.mu.Lock()
		gotURLs := append([]string(nil), edge.urls...)
		gotTags := append([]string(nil), edge.tags...)
		edge.mu.Unlock()
		if !slices.Equal(gotTags, []string{"site-acme-markets"}) {
			t.Errorf("PurgeTags = %v, want [site-acme-markets]", gotTags)
		}
		if !slices.Equal(gotURLs, wantURLs) {
			t.Errorf("PurgeURLs = %v, want %v", gotURLs, wantURLs)
		}

		// When BOTH tag and URL purges fail, edgePurged must honestly report false.
		edge.urlErr = errors.New("cf purge zone z1: status 500")
		code, body = doSite(t, app, http.MethodPost, "/v1/project/markets/purge", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("failing purge want 200 (non-fatal), got %d (%s)", code, body)
		}
		pv = struct {
			LastPurgeAt int64 `json:"lastPurgeAt"`
			EdgePurged  *bool `json:"edgePurged"`
		}{}
		mustJSON(t, body, &pv)
		if pv.EdgePurged == nil || *pv.EdgePurged {
			t.Fatalf("edgePurged = %v, want false when both PurgeTags and PurgeURLs failed", pv.EdgePurged)
		}
	})
}

// TestPurge_RouteSpecificPathsInvalidatesOnlyRequestedRoutes proves that
// POST /v1/project/:slug/purge with explicit paths purges ONLY those exact
// canonical route URLs across liveUrl and verified custom domains (never
// calling PurgeTags or purge_everything), refuses traversal paths with 400, and
// reports edgePurged=false when Cloudflare returns HTTP 200 {"success":false}.
func TestPurge_RouteSpecificPathsInvalidatesOnlyRequestedRoutes(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		startFakeS3(t)
		bs := &billServer{available: 1000000}
		app := mountSites(t, &fakeAI{content: okManifest()}, bs.start(t))

		if url := deployVia(t, app, "acme", "markets"); url != "https://markets.hanzo.app" {
			t.Fatalf("deploy url=%q", url)
		}
		if err := mounted.State.store.BindHost(t.Context(), "markets.example.com", "acme", "markets", 1); err != nil {
			t.Fatalf("BindHost: %v", err)
		}

		edge := &recordingEdge{configured: true}
		mounted.State.edge = edge

		// Invalid traversal path refused with 400 before touching edge.
		if code, body := doSite(t, app, http.MethodPost, "/v1/project/markets/purge", "acme",
			map[string]any{"paths": []string{"/../etc/passwd"}}); code != http.StatusBadRequest {
			t.Fatalf("traversal path purge = %d %s, want 400", code, body)
		}

		// Valid route-specific purge: must NOT call PurgeTags, must call PurgeURLs
		// with exact canonical route URLs across liveUrl + verified custom domain.
		code, body := doSite(t, app, http.MethodPost, "/v1/project/markets/purge", "acme",
			map[string]any{"paths": []string{"/pricing", "docs/api#intro"}})
		if code != http.StatusOK {
			t.Fatalf("route purge = %d %s, want 200", code, body)
		}
		var pv struct {
			EdgePurged *bool `json:"edgePurged"`
		}
		mustJSON(t, body, &pv)
		if pv.EdgePurged == nil || !*pv.EdgePurged {
			t.Fatalf("edgePurged = %v, want true", pv.EdgePurged)
		}
		edge.mu.Lock()
		gotTags := append([]string(nil), edge.tags...)
		gotURLs := append([]string(nil), edge.urls...)
		edge.mu.Unlock()
		if len(gotTags) != 0 {
			t.Errorf("route-specific purge must not call PurgeTags, got %v", gotTags)
		}
		wantURLs := []string{
			"https://markets.hanzo.app/pricing",
			"https://markets.hanzo.app/docs/api",
			"https://markets.example.com/pricing",
			"https://markets.example.com/docs/api",
		}
		if !slices.Equal(gotURLs, wantURLs) {
			t.Errorf("route-specific PurgeURLs = %v, want %v", gotURLs, wantURLs)
		}

		// End-to-end against a real cloudflare.Edge + httptest.Server answering
		// HTTP 200 {"success": false}: edgePurged MUST be false (no false positive).
		cfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`))
		}))
		defer cfSrv.Close()
		realEdge := cloudflare.WithEndpoint("tok-test", "zone-test", cfSrv.URL, cfSrv.Client(), luxlog.New("test"))
		t.Cleanup(realEdge.Stop)
		mounted.State.edge = realEdge
		code, body = doSite(t, app, http.MethodPost, "/v1/project/markets/purge", "acme",
			map[string]any{"paths": []string{"/pricing"}})
		if code != http.StatusOK {
			t.Fatalf("purge against HTTP 200 success=false want 200 (non-fatal), got %d (%s)", code, body)
		}
		pv = struct {
			EdgePurged *bool `json:"edgePurged"`
		}{}
		mustJSON(t, body, &pv)
		if pv.EdgePurged == nil || *pv.EdgePurged {
			t.Fatalf("edgePurged = %v, want false when Cloudflare returns HTTP 200 success=false", pv.EdgePurged)
		}
	})
}

func TestChangedRoutePathsDerivesExactHTMLRoutes(t *testing.T) {
	keys := []string{
		"index.html",
		"pricing/index.html",
		"about.html",
		"assets/app.9f8a7b6c.js",
		"_next/static/chunks/main.12345.js",
		"styles/site.css",
		"sitemap.xml",
	}
	got := changedRoutePaths(keys)
	for _, want := range []string{"/", "/index.html", "/404.html", "/config.json", "/pricing", "/pricing/", "/pricing/index.html", "/about.html", "/about", "/sitemap.xml"} {
		if !slices.Contains(got, want) {
			t.Errorf("changedRoutePaths missing %q in %v", want, got)
		}
	}
	for _, forbidden := range []string{"/assets/app.9f8a7b6c.js", "/_next/static/chunks/main.12345.js", "/styles/site.css"} {
		if slices.Contains(got, forbidden) {
			t.Errorf("changedRoutePaths must not include fingerprinted/static asset %q", forbidden)
		}
	}
}
