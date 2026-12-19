package host

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/apps/sites"
	inthost "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/kit"
)

// The edge must be mounted in THIS binary, because this is the process that owns
// the public port. It was mounted only in serve.go — the fused composition root,
// which the image never runs — so every published site fell through to the
// console SPA and the whole /v1 surface answered on the customer's hostname.
//
// This test is deliberately about WIRING, not behaviour: the defect was never a
// logic error, it was a middleware that ran nowhere.
func TestSitesEdgeIsMountedInTheRouter(t *testing.T) {
	// The resolver registry is package-level in apps/sites, so installing it here
	// and reading it back proves mountSites reached that far.
	sites.SetFallbackResolver(nil)
	defer sites.SetFallbackResolver(nil)

	// Read run()'s OWN source, not a reconstruction of it. Calling mountSites
	// here would prove only that the function works — which it always did. The
	// defect was that nothing CALLED it in the process that owns the public
	// port, so that call site is the thing under test.
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	body := string(src)
	i := strings.Index(body, "func run(")
	if i < 0 {
		t.Fatal("run() not found — this test is pinned to the router's entrypoint")
	}
	run := body[i:]

	mount := strings.Index(run, "mountSites(app)")
	if mount < 0 {
		t.Fatal("run() does not call mountSites — every published site would fall through to the console SPA, and /v1 would answer on the customer's hostname")
	}
	// ...and BEFORE the console, which owns "/" for every unclaimed path.
	//
	// Matched on the CALL, not on its full text: the console takes its bytes as an
	// argument now (webui.Use(app, release.FS(…))), and a pattern pinned to the
	// old spelling would have gone quietly to -1 and asserted nothing — a test that
	// passes because it stopped looking. The ordering it guards is the same, and it
	// matters twice over now: mountSites installs the resolver the console reads
	// its OWN release through, so mounting the console first would find no resolver
	// at all.
	console := strings.Index(run, "webui.Use(app")
	if console < 0 {
		t.Fatal("run() does not mount the console — the host owns \"/\" and nothing would serve it")
	}
	if console < mount {
		t.Fatal("the console is mounted before the site edge — it owns \"/\" and would answer first for every site host")
	}
	// ...and BEFORE embedded routes (emb.Routes) and plugin mounts so a published
	// site host (<slug>.hanzo.app/v1/base/*) hits sites.Middleware() first instead
	// of landing on the authenticated /v1/base/* API lane with 401.
	emb := strings.Index(run, "app.Use(emb.Routes)")
	if emb < 0 {
		t.Fatal("run() does not mount emb.Routes")
	}
	if emb < mount {
		t.Fatal("emb.Routes is mounted before mountSites(app) — published-site /v1/base/* requests would hit authenticated /v1/base/* and 401")
	}
}

// The console's own release is read through the site resolver, so the same call
// order carries a second requirement: the release must be mounted AFTER mountSites.
// Pinned here rather than left to the reader, because the failure it prevents is
// a boot that dies with "no site resolver installed" and looks like a bad deploy.
func TestTheConsoleReleaseIsLoadedAfterTheResolverIsInstalled(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	body := string(src)
	i := strings.Index(body, "func run(")
	if i < 0 {
		t.Fatal("run() not found — this test is pinned to the router's entrypoint")
	}
	run := body[i:]

	mount := strings.Index(run, "mountSites(app)")
	load := strings.Index(run, "release.New(")
	if load < 0 {
		t.Fatal("run() does not mount the console release — the host would serve no console")
	}
	if load < mount {
		t.Fatal("the console release is mounted before mountSites installs the resolver — every read can only fail")
	}
	// The boot read happens in boot, which runs only once run() has composed
	// everything and is listening, so it is after the resolver by construction.
	if !strings.Contains(body, "console.Prime(") {
		t.Fatal("boot does not prime the console release — the first browser pays the whole mount")
	}
}

// mountSites itself installs the cross-process resolver.
func TestMountSitesInstallsTheResolver(t *testing.T) {
	sites.SetFallbackResolver(nil)
	defer sites.SetFallbackResolver(nil)
	mountSites(zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true}))
	if !sites.HasFallbackResolver() {
		t.Fatal("no resolver installed — the edge would resolve nothing")
	}
}

// The blank-dropping env split this file used to own moved to apps/sites with the
// rest of the resolution (TestConfigFromEnvDropsBlanks).

// This binary must not resolve the site config for itself. It did — with its own
// spelling of the first-party keys and its own (empty) defaults — so the policy in
// force depended on whether a request reached the router or a per-app child. Same
// shape as the wiring test above: the defect is a call site, so the call site is
// what is pinned.
func TestSitesConfigIsNotResolvedHere(t *testing.T) {
	src, err := os.ReadFile("../../../internal/host/sites_edge.go")
	if err != nil {
		t.Fatalf("read sites_edge.go: %v", err)
	}
	body := string(src)
	if strings.Contains(body, "sites.Config{") {
		t.Error("this binary builds a sites.Config of its own — apps/sites.ConfigFromEnv is the ONE resolution, or the edge and the children drift apart again")
	}
	if !strings.Contains(body, "sites.ConfigFromEnv(") {
		t.Error("MountSitesEdge no longer reads the shared resolution")
	}
	// The keys themselves belong to apps/sites. A CLOUD_SITES_* literal here is a
	// second spelling waiting to happen — the FIRST_PARTY/FIRSTPARTY split was
	// exactly that.
	if strings.Contains(body, "CLOUD_SITES_") {
		t.Error("a CLOUD_SITES_* key is spelled in this binary; the env contract lives in apps/sites/env.go")
	}
}

// The host serves the API even when it cannot read the console.
//
// Pinned in run()'s source for the reason the tests above are: this is a fact
// about the ENTRYPOINT's control flow, and there is no client that returns it.
//
// It is matched on the mount call rather than on the absence of a `return`,
// because "no return of consoleErr" is a claim about every line and would pass
// the day someone spells the return differently — a test that stops looking.
//
// WHAT THE POSITIVE ACT IS CHANGED, and this test changed with it. It used to be
// webui.Use(app, nil): the console failed to load, so the process mounted
// nothing. That kept the API up and cost a different outage — nothing was left to
// re-read the release, so the console stayed down after the object that broke it
// was repaired. The Source is polled now and mounts EMPTY, answering 503 until a
// poll fills it, so the positive act is mounting it UNCONDITIONALLY. The property
// is the same one: the console never decides whether the API serves.
func TestAnUnreadableConsoleDoesNotStopTheEdge(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	i := strings.Index(string(src), "func run(")
	if i < 0 {
		t.Fatal("run() not found — this test is pinned to the router's entrypoint")
	}
	run := string(src)[i:]

	if !strings.Contains(run, "webui.Use(app, release.FS(consoleSrc)") {
		t.Fatal("run() never mounts the console — a console the store cannot serve " +
			"takes the whole API down with it, which is the 2026-08-15 outage")
	}
	// And the mount is not gated on the load having succeeded. Gating it is what
	// made a failed boot read permanent: unmounted, unwatched, and unrecoverable
	// until someone restarted the process.
	if strings.Contains(run, "if consoleErr == nil {") {
		t.Error("run() gates the console mount on the load — a boot read that failed can then " +
			"never recover, because nothing re-reads the release")
	}
	for line := range strings.SplitSeq(run, "\n") {
		if strings.Contains(line, "return") && strings.Contains(line, "consoleErr") {
			t.Fatalf("run() returns the console load error (%q) — exiting does not save the "+
				"console, it only adds the API to what is lost", strings.TrimSpace(line))
		}
	}
}

type staticSiteResolver struct{ site sites.Site }

func (r staticSiteResolver) Resolve(_ context.Context, slug string) (sites.Site, bool, error) {
	if slug == r.site.Slug {
		return r.site, true, nil
	}
	return sites.Site{}, false, nil
}

func (r staticSiteResolver) ResolveOrg(_ context.Context, org, slug string) (sites.Site, bool, error) {
	if org == r.site.Org && slug == r.site.Slug {
		return r.site, true, nil
	}
	return sites.Site{}, false, nil
}

// Proves both halves of the published-site Base contract in the light router:
//  1. MountEmbedded(base) boots cleanly when CLOUD_BASE_EMBED=1 and CLOUD_BASE_PUBLIC_HOST=1
//     (no routes registered outside /v1/base, /v1/waitlist).
//  2. Mounting sites before emb.Routes routes <slug>.hanzo.app/v1/base/api/health
//     to the site's org Base (200) instead of falling into the authenticated /v1/base/* lane (401),
//     while api.hanzo.ai/v1/base/api/health remains authenticated (401).
func TestEmbeddedBasePublicHostServesSiteBeforeAuth(t *testing.T) {
	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("CLOUD_BASE_PUBLIC_HOST", "1")
	t.Setenv("CLOUD_BASE_ADDR", "")
	t.Setenv("CLOUD_BASE_BIN", "")
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("CLOUD_MASTER_KEY", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))

	_, embeddedPlugins := activeEmbedded(manifest.Apps)
	filtered := embeddedPlugins[:0]
	for _, p := range embeddedPlugins {
		if p.Name == "base" {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) != 1 {
		t.Fatalf("expected embedded base plugin, found %d", len(filtered))
	}

	sites.SetResolver(staticSiteResolver{site: sites.Site{
		Org: "sheroes", Slug: "sheroes", Status: "live",
	}})
	defer sites.SetResolver(nil)
	defer sites.SetBaseHostHandler(nil)

	app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
	mountSites(app)
	emb, err := inthost.MountEmbedded(filtered, inthost.EmbeddedOptions{Logger: app.Logger()})
	if err != nil {
		t.Fatalf("MountEmbedded(base) with CLOUD_BASE_PUBLIC_HOST=1 failed: %v", err)
	}
	defer func() { _ = emb.Shutdown(context.Background()) }()
	app.Use(emb.Routes)

	// 1. Published site host reaches sheroes's Base without a Bearer token:
	//    BASE_API_PREFIX=/v1/base maps Base's /api/health to /v1/base/health -> 200 "API is healthy."
	//    (and /v1/base/collections reaches Base's own authz, never cloud's principal gate).
	reqSite := httptest.NewRequest(http.MethodGet, "http://sheroes.hanzo.app/v1/base/health", nil)
	respSite, err := app.Test(reqSite, deadline)
	if err != nil {
		t.Fatalf("site health request failed: %v", err)
	}
	siteHealthBody, _ := io.ReadAll(respSite.Body)
	respSite.Body.Close()
	if respSite.StatusCode != http.StatusOK || !strings.Contains(string(siteHealthBody), "API is healthy") {
		t.Fatalf("GET sheroes.hanzo.app/v1/base/health = %d %q, want 200 Base health", respSite.StatusCode, siteHealthBody)
	}

	reqCol := httptest.NewRequest(http.MethodGet, "http://sheroes.hanzo.app/v1/base/collections", nil)
	respCol, err := app.Test(reqCol, deadline)
	if err != nil {
		t.Fatalf("site collections request failed: %v", err)
	}
	colBody, _ := io.ReadAll(respCol.Body)
	respCol.Body.Close()
	if strings.Contains(string(colBody), "a validated principal is required") {
		t.Fatalf("GET sheroes.hanzo.app/v1/base/collections hit cloud principal gate instead of sheroes Base: %s", colBody)
	}

	// 2. API host still hits cloud's authenticated /v1/base/* lane -> 401 principal gate.
	reqAPI := httptest.NewRequest(http.MethodGet, "http://api.hanzo.ai/v1/base/collections", nil)
	respAPI, err := app.Test(reqAPI, deadline)
	if err != nil {
		t.Fatalf("api request failed: %v", err)
	}
	apiBody, _ := io.ReadAll(respAPI.Body)
	respAPI.Body.Close()
	if respAPI.StatusCode != http.StatusUnauthorized || !strings.Contains(string(apiBody), "a validated principal is required") {
		t.Fatalf("GET api.hanzo.ai/v1/base/collections = %d %q, want 401 principal gate", respAPI.StatusCode, apiBody)
	}
}
