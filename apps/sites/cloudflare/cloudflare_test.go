package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	luxlog "lux.network/log"
)

// testEdge builds a Edge the way these tests need it: a ZERO coalescing window,
// so every call is admitted and the assertions are about the request rather than the
// debounce, but with the two fields only New otherwise supplies. A bare struct
// literal left pending nil, so admit panicked writing to it, and left ceiling zero,
// so takeToken refused every call and nothing was ever sent.
// The tests do not use New itself because it reads the real environment and
// arms a 10s window.
func testEdge(token, zone, api string, c *http.Client) *Edge {
	return &Edge{
		token: token, zoneID: zone, api: api, client: c,
		log:     luxlog.New("test"),
		pending: map[string]*purgeState{},
		ceiling: 120, // New's default; 0 would rate-limit every call away
	}
}

func TestEdgeUnconfiguredIsNoop(t *testing.T) {
	p := testEdge("", "", "http://127.0.0.1:0", &http.Client{Timeout: time.Second})
	if p.Configured() {
		t.Fatal("expected unconfigured")
	}
	// Must not touch the network and must not error — a missing CF token never
	// fails a deploy.
	if err := p.PurgeTags(context.Background(), "site-acme-blog"); err != nil {
		t.Fatalf("unconfigured PurgeTags returned error: %v", err)
	}
}

func TestEdgePostsTagsWithAuth(t *testing.T) {
	var gotAuth, gotPath, gotCT string
	var gotTags []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotPath = r.URL.Path
		var body struct {
			Tags []string `json:"tags"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		gotTags = body.Tags
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	p := testEdge("tok-secret", "zone123", srv.URL, srv.Client())
	if !p.Configured() {
		t.Fatal("expected configured")
	}
	if err := p.PurgeTags(context.Background(), "site-acme-blog", "site-acme-docs"); err != nil {
		t.Fatalf("PurgeTags: %v", err)
	}
	if gotAuth != "Bearer tok-secret" {
		t.Errorf("auth = %q, want Bearer tok-secret", gotAuth)
	}
	if gotCT != "application/json" {
		t.Errorf("content-type = %q", gotCT)
	}
	if gotPath != "/zones/zone123/purge_cache" {
		t.Errorf("path = %q, want /zones/zone123/purge_cache", gotPath)
	}
	if len(gotTags) != 2 || gotTags[0] != "site-acme-blog" || gotTags[1] != "site-acme-docs" {
		t.Errorf("tags = %v", gotTags)
	}
}

func TestEdgePropagatesServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(403)
	}))
	defer srv.Close()
	p := testEdge("t", "z", srv.URL, srv.Client())
	if err := p.PurgeTags(context.Background(), "site-x-y"); err == nil {
		t.Fatal("expected error on non-2xx")
	}
}

func TestEdgeEmptyTagsIsNoop(t *testing.T) {
	p := testEdge("t", "z", "http://127.0.0.1:0", &http.Client{Timeout: time.Second})
	if err := p.PurgeTags(context.Background()); err != nil {
		t.Fatalf("empty PurgeTags: %v", err)
	}
}

// TestEnsureVerbatimPatchesOnlyDrift is the regression guard for the
// savor.hanzo.app outage: the zone had email_obfuscation ON, so Cloudflare
// rewrote every email address in the served markup and React's hydration
// compared markup it never rendered — #418/#425 → #423 → "Application error"
// on the slow loads. The assertion must turn a drifted rewriter OFF and must
// leave a compliant one alone (a needless PATCH burns the shared account's
// quota on every pod start).
func TestEnsureVerbatimPatchesOnlyDrift(t *testing.T) {
	state := map[string]string{"email_obfuscation": "on", "rocket_loader": "off"}
	var patched []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := path.Base(r.URL.Path)
		if r.Method == http.MethodPatch {
			var body struct {
				Value string `json:"value"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("patch %s: decode: %v", id, err)
			}
			state[id] = body.Value
			patched = append(patched, id+"="+body.Value)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true, "result": map[string]string{"id": id, "value": state[id]},
		})
	}))
	defer srv.Close()

	p := testEdge("tok", "zone1", srv.URL, srv.Client())
	p.EnsureVerbatim(context.Background())

	if len(patched) != 1 || patched[0] != "email_obfuscation=off" {
		t.Fatalf("patched = %v, want exactly [email_obfuscation=off]", patched)
	}
	for id, want := range rewriters {
		if state[id] != want {
			t.Errorf("zone %s = %q, want %q", id, state[id], want)
		}
	}
}

// An unconfigured or unauthorized zone must never be fatal: the site server has
// to boot and serve even when it cannot read Cloudflare — the same degradation
// PurgeTags documents.
func TestEnsureVerbatimDegradesSoftly(t *testing.T) {
	var reads, writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			reads.Add(1)
		} else {
			writes.Add(1)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	// Unconfigured: Cloudflare is not asked at all.
	testEdge("", "", srv.URL, srv.Client()).EnsureVerbatim(context.Background())
	if n := reads.Load() + writes.Load(); n != 0 {
		t.Fatalf("an unconfigured edge made %d requests, want 0", n)
	}

	// Unauthorized: every setting is asked for once, none is written, and one
	// refusal does not stop the rest from being read.
	testEdge("tok", "zone1", srv.URL, srv.Client()).EnsureVerbatim(context.Background())
	if got, want := int(reads.Load()), len(rewriters); got != want {
		t.Errorf("a refused zone was read %d times, want once per setting (%d)", got, want)
	}
	if n := writes.Load(); n != 0 {
		t.Errorf("a zone that could not be read was written %d times, want 0", n)
	}
}

// TestTheCeilingIsTheDeploymentsAcrossReplicas: the Cloudflare account is one however
// many replicas call it, so a ceiling of 3 purges a minute admits 3 in all when two
// replicas are asked in turn, and the other three are served stale until TTL. The
// account's quota is the platform's; a ceiling each pod kept to itself would spend
// it once per replica.
//
// It runs on the in-process KV; the KV driver's own tests (internal/driver/kv) hold
// the same counts to a real server.
//
// MUTATION: count calls in the Edge again (a minute and a counter under its mutex)
// and each replica admits its own 3.
func TestTheCeilingIsTheDeploymentsAcrossReplicas(t *testing.T) {
	t.Run("in-process KV", func(t *testing.T) { shareTheCeiling(t, coordtest.Memory(t)) })
}

func shareTheCeiling(t *testing.T, pod func(id string) *coord.Coord) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	replicas := []*Edge{
		testEdge("tok", "zone", srv.URL, srv.Client()),
		testEdge("tok", "zone", srv.URL, srv.Client()),
	}
	for i, e := range replicas {
		e.ceiling = 3
		e.pods = pod(fmt.Sprintf("cloud-%d", i))
	}
	for i := range 6 {
		if err := replicas[i%2].PurgeTags(context.Background(), fmt.Sprintf("site-acme-%d", i)); err != nil {
			t.Fatalf("purge %d: %v", i, err)
		}
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("two replicas made %d API calls under a ceiling of 3 a minute, want 3 in all", got)
	}
}

// A prefix purge is the tag purge with another field: one call to the zone, the
// prefixes as given, and never taken for a repeat of a tag purge of the same words.
func TestPurgePrefixesNamesURLsByPrefix(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string][]string
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	p := testEdge("tok", "zone123", srv.URL, srv.Client())
	defer p.Stop()
	if err := p.PurgePrefixes(context.Background(), "api.hanzo.ai/v1/pricing", "api.hanzo.ai/v1/models"); err != nil {
		t.Fatalf("PurgePrefixes: %v", err)
	}
	// The same words as tags are another purge, not a repeat inside the window.
	if err := p.PurgeTags(context.Background(), "api.hanzo.ai/v1/pricing", "api.hanzo.ai/v1/models"); err != nil {
		t.Fatalf("PurgeTags: %v", err)
	}
	if err := p.PurgePrefixes(context.Background()); err != nil {
		t.Fatalf("empty PurgePrefixes: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("calls = %d, want 2 (one by prefix, one by tag): %v", len(bodies), bodies)
	}
	if got := bodies[0]["prefixes"]; len(got) != 2 || got[0] != "api.hanzo.ai/v1/pricing" || len(bodies[0]["tags"]) != 0 {
		t.Errorf("first body = %v, want the two prefixes and no tags", bodies[0])
	}
	if got := bodies[1]["tags"]; len(got) != 2 || len(bodies[1]["prefixes"]) != 0 {
		t.Errorf("second body = %v, want the two tags and no prefixes", bodies[1])
	}
}

func TestPurgeURLsBatchesFilesInChunksOf30(t *testing.T) {
	var mu sync.Mutex
	var batches [][]string
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var body map[string][]string
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		if len(body["tags"]) != 0 || len(body["prefixes"]) != 0 {
			t.Errorf("unexpected non-files payload: %v", body)
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		batches = append(batches, body["files"])
		mu.Unlock()
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	urls := make([]string, 0, 70)
	for i := range 65 {
		urls = append(urls, fmt.Sprintf("https://markets.hanzo.app/p%d", i))
	}
	// Duplicates and blanks must be ignored so they do not waste quota.
	urls = append(urls, "https://markets.hanzo.app/p0", "", "   ", "https://markets.hanzo.app/p64")

	p := testEdge("tok", "zone123", srv.URL, srv.Client())
	defer p.Stop()
	if err := p.PurgeURLs(context.Background(), urls...); err != nil {
		t.Fatalf("PurgeURLs: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(batches) != 3 {
		t.Fatalf("batches = %d, want 3 (30 + 30 + 5)", len(batches))
	}
	wantLens := []int{30, 30, 5}
	for i, want := range wantLens {
		if len(batches[i]) != want {
			t.Errorf("batch %d len = %d, want %d", i, len(batches[i]), want)
		}
		if paths[i] != "/zones/zone123/purge_cache" {
			t.Errorf("batch %d path = %q, want /zones/zone123/purge_cache", i, paths[i])
		}
	}
	if batches[0][0] != "https://markets.hanzo.app/p0" || batches[2][4] != "https://markets.hanzo.app/p64" {
		t.Errorf("unexpected batch boundary URLs: first=%q last=%q", batches[0][0], batches[2][4])
	}
}

func TestPurgeURLsRoutesByHostZoneAndSkipsUnknownZones(t *testing.T) {
	var mu sync.Mutex
	lookups := map[string]int{}
	purged := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == "/zones" {
			name := r.URL.Query().Get("name")
			lookups[name]++
			switch name {
			case "hanzo.app":
				_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"zone-app"}]}`))
			case "hanzo.ai":
				_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"zone-ai"}]}`))
			case "lux.network":
				_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"zone-lux"}]}`))
			default:
				_, _ = w.Write([]byte(`{"success":true,"result":[]}`))
			}
			return
		}
		if r.Method == http.MethodPost {
			var body map[string][]string
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			zone := path.Base(path.Dir(r.URL.Path))
			purged[zone] = append(purged[zone], body["files"]...)
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()

	p := testEdge("tok", "", srv.URL, srv.Client())
	defer p.Stop()

	urls := []string{
		"https://markets.hanzo.app/",
		"https://markets.hanzo.app/index.html",
		"https://markets.hanzo.ai/",
		"https://app.lux.network/",
		"https://non-cf.external.invalid/",
	}
	if err := p.PurgeURLs(context.Background(), urls...); err != nil {
		t.Fatalf("PurgeURLs: %v", err)
	}
	// Second call must hit cached zones (including negative cache for external.invalid).
	if err := p.PurgeURLs(context.Background(), "https://app.lux.network/index.html", "https://non-cf.external.invalid/index.html"); err != nil {
		t.Fatalf("second PurgeURLs: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := purged["zone-app"]; len(got) != 2 || got[0] != "https://markets.hanzo.app/" || got[1] != "https://markets.hanzo.app/index.html" {
		t.Errorf("zone-app files = %v", got)
	}
	if got := purged["zone-ai"]; len(got) != 1 || got[0] != "https://markets.hanzo.ai/" {
		t.Errorf("zone-ai files = %v", got)
	}
	if got := purged["zone-lux"]; len(got) != 2 || got[0] != "https://app.lux.network/" || got[1] != "https://app.lux.network/index.html" {
		t.Errorf("zone-lux files = %v", got)
	}
	if lookups["lux.network"] != 1 || lookups["external.invalid"] != 1 {
		t.Errorf("custom domain lookups should be cached once per process, got %v", lookups)
	}
}

func TestPurgeURLsUnconfiguredAndEmptyAreNoops(t *testing.T) {
	p := testEdge("", "", "http://127.0.0.1:0", &http.Client{Timeout: time.Second})
	if err := p.PurgeURLs(context.Background(), "https://markets.hanzo.app/"); err != nil {
		t.Fatalf("unconfigured PurgeURLs returned error: %v", err)
	}
	p2 := testEdge("tok", "zone", "http://127.0.0.1:0", &http.Client{Timeout: time.Second})
	if err := p2.PurgeURLs(context.Background()); err != nil {
		t.Fatalf("empty PurgeURLs returned error: %v", err)
	}
}

// TestPurgeURLsWithPinnedZoneRoutesOtherApexToDiscoveredZone proves that even
// when CF_ZONE_ID is pinned to hanzo.app, PurgeURLs matches each URL's hostname
// against discovered zones so hanzo.ai and custom domains on the account still
// purge against their own Cloudflare zone instead of failing with HTTP 400 on
// the pinned zone.
func TestPurgeURLsWithPinnedZoneRoutesOtherApexToDiscoveredZone(t *testing.T) {
	var mu sync.Mutex
	purged := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == "/zones" {
			switch r.URL.Query().Get("name") {
			case "hanzo.app":
				_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"zone-app"}]}`))
			case "hanzo.ai":
				_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"zone-ai"}]}`))
			default:
				_, _ = w.Write([]byte(`{"success":true,"result":[]}`))
			}
			return
		}
		var body map[string][]string
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		zone := path.Base(path.Dir(r.URL.Path))
		purged[zone] = append(purged[zone], body["files"]...)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	p := testEdge("tok", "zone-app", srv.URL, srv.Client())
	defer p.Stop()
	if err := p.PurgeURLs(context.Background(),
		"https://markets.hanzo.app/",
		"https://markets.hanzo.ai/",
		"https://not-on-cf.example.invalid/",
	); err != nil {
		t.Fatalf("PurgeURLs: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := purged["zone-app"]; len(got) != 1 || got[0] != "https://markets.hanzo.app/" {
		t.Errorf("zone-app files = %v, want [https://markets.hanzo.app/]", got)
	}
	if got := purged["zone-ai"]; len(got) != 1 || got[0] != "https://markets.hanzo.ai/" {
		t.Errorf("zone-ai files = %v, want [https://markets.hanzo.ai/]", got)
	}
	if len(purged) != 2 {
		t.Errorf("unexpected extra zones purged: %v", purged)
	}
}

func fastPurgeRetries(t *testing.T) {
	t.Helper()
	prevBackoffs := purgeRetryBackoffs
	prevMax := maxPurgeRetryAfter
	purgeRetryBackoffs = []time.Duration{time.Millisecond, 2 * time.Millisecond}
	maxPurgeRetryAfter = 5 * time.Millisecond
	t.Cleanup(func() {
		purgeRetryBackoffs = prevBackoffs
		maxPurgeRetryAfter = prevMax
	})
}

// TestPurgeHTTP200SuccessFalseReturnsError proves that Cloudflare HTTP 200 with
// {"success": false, "errors": [...]}, empty body, or malformed JSON NEVER
// returns nil (false-positive success) and is NOT retried as a transient error.
func TestPurgeHTTP200SuccessFalseReturnsError(t *testing.T) {
	fastPurgeRetries(t)
	cases := []struct {
		name    string
		body    string
		wantSub string
	}{
		{
			name:    "success_false_with_errors",
			body:    `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}],"result":null}`,
			wantSub: "[10000] Authentication error",
		},
		{
			name:    "success_false_empty_errors",
			body:    `{"success":false,"errors":[]}`,
			wantSub: "success=false",
		},
		{
			name:    "empty_200_body",
			body:    ``,
			wantSub: "empty response envelope",
		},
		{
			name:    "malformed_200_json",
			body:    `not-json`,
			wantSub: "malformed response envelope",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			p := testEdge("tok", "zone123", srv.URL, srv.Client())
			defer p.Stop()

			err := p.PurgeTags(context.Background(), "site-acme-app")
			if err == nil {
				t.Fatalf("PurgeTags returned nil on HTTP 200 %s; want explicit error", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("PurgeTags error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if got := hits.Load(); got != 1 {
				t.Errorf("PurgeTags attempts = %d, want 1 (logical 200 failure must not retry)", got)
			}

			hits.Store(0)
			report, err := p.PurgeURLsWithReport(context.Background(), "https://markets.hanzo.app/")
			if err == nil {
				t.Fatalf("PurgeURLsWithReport returned nil on HTTP 200 %s; want explicit error", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("PurgeURLsWithReport error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if report == nil || report.Failed != 1 || report.Succeeded != 0 || len(report.Batches) != 1 || report.Batches[0].Success {
				t.Fatalf("unexpected report = %+v", report)
			}
			if got := hits.Load(); got != 1 {
				t.Errorf("PurgeURLsWithReport attempts = %d, want 1", got)
			}
		})
	}
}

// TestPurgeRoutesExactCanonicalBatchesAndReceipts proves route-specific
// invalidation sends exact canonical URLs in <=30-URL {"files":[...]} batches
// (never purge_everything), strips fragments, normalizes host casing, and
// aggregates exact per-batch Cloudflare receipts.
func TestPurgeRoutesExactCanonicalBatchesAndReceipts(t *testing.T) {
	fastPurgeRetries(t)
	var mu sync.Mutex
	var bodies []map[string]any
	var batchSeq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/zones" {
			_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"zone-app"}]}`))
			return
		}
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		n := batchSeq.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"success":true,"result":{"id":"purge-id-%d"}}`, n)
	}))
	defer srv.Close()

	routes := make([]string, 0, 36)
	for i := range 33 {
		routes = append(routes, fmt.Sprintf("/docs/page-%d", i))
	}
	// Duplicates with different fragment/leading-slash/casing must deduplicate.
	routes = append(routes, "docs/page-0#section", "/docs/page-1#top", "../escape", "https://evil.test/x")

	p := testEdge("tok", "", srv.URL, srv.Client())
	defer p.Stop()

	report, err := p.PurgeRoutes(context.Background(), []string{"MARKETS.HANZO.APP."}, routes)
	if err != nil {
		t.Fatalf("PurgeRoutes: %v", err)
	}
	if report.Succeeded != 2 || report.Failed != 0 || len(report.Batches) != 2 {
		t.Fatalf("unexpected report summary: %+v", report)
	}
	if len(report.Batches[0].URLs) != 30 || len(report.Batches[1].URLs) != 3 {
		t.Fatalf("batch sizes = (%d, %d), want (30, 3)", len(report.Batches[0].URLs), len(report.Batches[1].URLs))
	}
	if report.Batches[0].PurgeID != "purge-id-1" || report.Batches[1].PurgeID != "purge-id-2" {
		t.Errorf("batch purge IDs = (%q, %q), want (purge-id-1, purge-id-2)", report.Batches[0].PurgeID, report.Batches[1].PurgeID)
	}
	if report.Batches[0].URLs[0] != "https://markets.hanzo.app/docs/page-0" {
		t.Errorf("first canonical URL = %q", report.Batches[0].URLs[0])
	}

	mu.Lock()
	defer mu.Unlock()
	for i, body := range bodies {
		if _, hasAll := body["purge_everything"]; hasAll {
			t.Errorf("batch %d unexpectedly sent purge_everything: %v", i, body)
		}
		if _, hasFiles := body["files"]; !hasFiles {
			t.Errorf("batch %d missing files selector: %v", i, body)
		}
	}
}

// TestPurgeURLsTransient429And5xxRetryAndExhaustion proves bounded retries for
// transient 429 (honoring Retry-After) and 502/503, plus clean failure when
// transient errors persist past the retry budget.
func TestPurgeURLsTransient429And5xxRetryAndExhaustion(t *testing.T) {
	fastPurgeRetries(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		n := attempts.Add(1)
		switch n {
		case 1:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":971,"message":"rate limited"}]}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":503,"message":"edge busy"}]}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"result":{"id":"recovered-1"}}`))
		}
	}))
	defer srv.Close()

	p := testEdge("tok", "zone123", srv.URL, srv.Client())
	defer p.Stop()

	report, err := p.PurgeURLsWithReport(context.Background(), "https://markets.hanzo.app/")
	if err != nil {
		t.Fatalf("expected transient 429+503 to recover on 3rd attempt, got %v", err)
	}
	if report.Succeeded != 1 || report.Failed != 0 || report.Batches[0].Attempts != 3 || report.Batches[0].PurgeID != "recovered-1" {
		t.Fatalf("unexpected recovery report: %+v", report)
	}

	// Persistent 502 must fail after 1+2 retries and report all 3 attempts.
	var failAttempts atomic.Int32
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		failAttempts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`upstream bad gateway`))
	}))
	defer failSrv.Close()

	pFail := testEdge("tok", "zone123", failSrv.URL, failSrv.Client())
	defer pFail.Stop()

	failReport, err := pFail.PurgeURLsWithReport(context.Background(), "https://markets.hanzo.app/pricing")
	if err == nil {
		t.Fatal("expected error when 502 persists past retry budget")
	}
	if failAttempts.Load() != 3 || failReport.Batches[0].Attempts != 3 || failReport.Batches[0].StatusCode != http.StatusBadGateway {
		t.Fatalf("unexpected exhaustion report: attempts=%d report=%+v", failAttempts.Load(), failReport)
	}
}

// TestPurgeURLsPartialBatchFailureAggregatesAllReceiptsAndErrors proves that in
// a multi-batch purge, one failing batch never aborts subsequent batches AND
// every partial failure (including HTTP 200 success:false and 502) is preserved
// in both the returned *PurgeError and the per-batch PurgeReport.
func TestPurgeURLsPartialBatchFailureAggregatesAllReceiptsAndErrors(t *testing.T) {
	fastPurgeRetries(t)
	var mu sync.Mutex
	batchCalls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var body struct {
			Files []string `json:"files"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		first := body.Files[0]
		mu.Lock()
		batchCalls[first]++
		mu.Unlock()
		switch {
		case strings.HasSuffix(first, "/p0"):
			_, _ = w.Write([]byte(`{"success":true,"result":{"id":"ok-batch-0"}}`))
		case strings.HasSuffix(first, "/p30"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":1080,"message":"batch 1 rejected"}]}`))
		case strings.HasSuffix(first, "/p60"):
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":5020,"message":"batch 2 bad gateway"}]}`))
		default:
			t.Errorf("unexpected batch first URL: %s", first)
		}
	}))
	defer srv.Close()

	urls := make([]string, 0, 65)
	for i := range 65 {
		urls = append(urls, fmt.Sprintf("https://markets.hanzo.app/p%d", i))
	}

	p := testEdge("tok", "zone123", srv.URL, srv.Client())
	defer p.Stop()

	report, err := p.PurgeURLsWithReport(context.Background(), urls...)
	if err == nil {
		t.Fatal("expected partial-batch PurgeError, got nil")
	}
	var perr *PurgeError
	if !errors.As(err, &perr) {
		t.Fatalf("expected *PurgeError, got %T: %v", err, err)
	}
	if len(perr.Errs) != 2 {
		t.Fatalf("len(perr.Errs) = %d, want 2 (batch 1 + batch 2): %v", len(perr.Errs), perr.Errs)
	}
	if !strings.Contains(err.Error(), "batch 1 rejected") || !strings.Contains(err.Error(), "batch 2 bad gateway") {
		t.Errorf("aggregated error missing one of the batch errors: %q", err.Error())
	}
	if report.Succeeded != 1 || report.Failed != 2 || len(report.Batches) != 3 {
		t.Fatalf("report counts = (ok=%d fail=%d batches=%d), want (1, 2, 3)", report.Succeeded, report.Failed, len(report.Batches))
	}
	if !report.Batches[0].Success || report.Batches[0].PurgeID != "ok-batch-0" {
		t.Errorf("batch 0 receipt = %+v, want success with ok-batch-0", report.Batches[0])
	}
	if report.Batches[1].Success || report.Batches[1].StatusCode != http.StatusOK || len(report.Batches[1].Errors) != 1 || report.Batches[1].Errors[0].Code != 1080 {
		t.Errorf("batch 1 receipt = %+v, want 200 success=false code=1080", report.Batches[1])
	}
	if report.Batches[2].Success || report.Batches[2].StatusCode != http.StatusBadGateway || report.Batches[2].Attempts != 3 {
		t.Errorf("batch 2 receipt = %+v, want 502 after 3 attempts", report.Batches[2])
	}

	// Verify batch 1 (200 success:false) was NOT retried while batch 2 (502) WAS retried.
	mu.Lock()
	defer mu.Unlock()
	if batchCalls["https://markets.hanzo.app/p30"] != 1 {
		t.Errorf("batch 1 calls = %d, want 1", batchCalls["https://markets.hanzo.app/p30"])
	}
	if batchCalls["https://markets.hanzo.app/p60"] != 3 {
		t.Errorf("batch 2 calls = %d, want 3", batchCalls["https://markets.hanzo.app/p60"])
	}
}

// TestLookupZoneHTTP200SuccessFalseReturnsErrorAndFallsBackToPinnedZone proves
// GET /zones HTTP 200 with {"success": false} is treated as a lookup error (not
// "zone does not exist") so a pinned zone still falls back cleanly.
func TestLookupZoneHTTP200SuccessFalseReturnsErrorAndFallsBackToPinnedZone(t *testing.T) {
	fastPurgeRetries(t)
	var purged []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/zones" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":9109,"message":"Unauthorized to access requested resource"}]}`))
			return
		}
		var body struct {
			Files []string `json:"files"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		purged = append(purged, body.Files...)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"success":true,"result":{"id":"ok-pinned"}}`))
	}))
	defer srv.Close()

	p := testEdge("tok", "pinned-zone", srv.URL, srv.Client())
	defer p.Stop()
	if err := p.PurgeURLs(context.Background(), "https://markets.hanzo.app/pricing"); err != nil {
		t.Fatalf("PurgeURLs: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(purged, []string{"https://markets.hanzo.app/pricing"}) {
		t.Fatalf("purged = %v, want fallback to pinned zone", purged)
	}
}
