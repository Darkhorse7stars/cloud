package host

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	inthost "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/geo"
	"hanzo.ai/cloud/sdk/inflight"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/cloud/webui"
)

func TestActiveEmbeddedDNSAndSkillsDefaultAndOverrides(t *testing.T) {
	t.Run("default embeds skills, commerce, and dns once each in manifest order", func(t *testing.T) {
		for _, envVar := range []string{
			"CLOUD_COMMERCE_ADDR", "CLOUD_COMMERCE_BIN",
			"CLOUD_DNS_ADDR", "CLOUD_DNS_BIN",
			"CLOUD_SKILLS_ADDR", "CLOUD_SKILLS_BIN",
		} {
			t.Setenv(envVar, "")
		}
		set, plugins := activeEmbedded(manifest.Apps)
		counts := make(map[string]int, len(plugins))
		for _, p := range plugins {
			counts[p.Name]++
		}
		for _, name := range []string{"skills", "commerce", "dns"} {
			if !set[name] {
				t.Fatalf("expected %q in activeEmbedded set, got %v", name, set)
			}
			if counts[name] != 1 {
				t.Fatalf("expected exactly 1 embedded %q plugin, got %d", name, counts[name])
			}
		}
	})

	t.Run("CLOUD_DNS_ADDR opts dns out to external deployment without affecting skills", func(t *testing.T) {
		t.Setenv("CLOUD_DNS_ADDR", "http://127.0.0.1:8053")
		t.Setenv("CLOUD_DNS_BIN", "")
		t.Setenv("CLOUD_SKILLS_ADDR", "")
		t.Setenv("CLOUD_SKILLS_BIN", "")
		set, plugins := activeEmbedded(manifest.Apps)
		if set["dns"] {
			t.Fatalf("expected dns excluded when CLOUD_DNS_ADDR is set")
		}
		if !set["skills"] {
			t.Fatalf("expected skills to remain embedded when only CLOUD_DNS_ADDR is set")
		}
		for _, p := range plugins {
			if p.Name == "dns" {
				t.Fatalf("dns plugin must not be embedded when CLOUD_DNS_ADDR is set")
			}
		}
	})

	t.Run("CLOUD_DNS_BIN opts dns out to external binary", func(t *testing.T) {
		t.Setenv("CLOUD_DNS_ADDR", "")
		t.Setenv("CLOUD_DNS_BIN", "/usr/local/bin/dns")
		set, _ := activeEmbedded(manifest.Apps)
		if set["dns"] {
			t.Fatalf("expected dns excluded when CLOUD_DNS_BIN is set")
		}
	})

	t.Run("CLOUD_SKILLS_ADDR opts skills out to external deployment without affecting dns", func(t *testing.T) {
		t.Setenv("CLOUD_SKILLS_ADDR", "http://127.0.0.1:8054")
		t.Setenv("CLOUD_SKILLS_BIN", "")
		t.Setenv("CLOUD_DNS_ADDR", "")
		t.Setenv("CLOUD_DNS_BIN", "")
		set, plugins := activeEmbedded(manifest.Apps)
		if set["skills"] {
			t.Fatalf("expected skills excluded when CLOUD_SKILLS_ADDR is set")
		}
		if !set["dns"] {
			t.Fatalf("expected dns to remain embedded when only CLOUD_SKILLS_ADDR is set")
		}
		for _, p := range plugins {
			if p.Name == "skills" {
				t.Fatalf("skills plugin must not be embedded when CLOUD_SKILLS_ADDR is set")
			}
		}
	})

	t.Run("CLOUD_SKILLS_BIN opts skills out to external binary", func(t *testing.T) {
		t.Setenv("CLOUD_SKILLS_ADDR", "")
		t.Setenv("CLOUD_SKILLS_BIN", "/usr/local/bin/skills")
		set, _ := activeEmbedded(manifest.Apps)
		if set["skills"] {
			t.Fatalf("expected skills excluded when CLOUD_SKILLS_BIN is set")
		}
	})
}

func TestEmbeddedDNSAndSkillsMountInProcessWithZeroChildren(t *testing.T) {
	for _, envVar := range []string{
		"CLOUD_COMMERCE_ADDR", "CLOUD_COMMERCE_BIN",
		"CLOUD_DNS_ADDR", "CLOUD_DNS_BIN",
		"CLOUD_SKILLS_ADDR", "CLOUD_SKILLS_BIN",
	} {
		t.Setenv(envVar, "")
	}
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("CLOUD_PUBSUB_URL", "nats://127.0.0.1:4222")
	t.Setenv("O11Y_PROBES", "false")
	t.Setenv("O11Y_UPSTREAM", "http://127.0.0.1:1")
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	t.Setenv("CLOUD_MASTER_KEY", key)

	embeddedSet, embeddedPlugins := activeEmbedded(manifest.Apps)
	composed := []string{
		"skills", "commerce", "dns",
		"iam", "workflow", "task", "project", "billing",
		"event", "auto", "flow", "base", "flag", "settings", "allowance",
		"prompt", "webhook", "usage", "destination", "pref", "devices",
		"notify", "entitlement", "registry", "compliance", "reward", "triage",
		"o11y", "s3", "agent", "environment", "git", "transport",
		"websearch", "crawl", "research", "science", "zoo", "train", "tool", "ai",
	}
	for _, want := range composed {
		if !embeddedSet[want] {
			t.Fatalf("expected %q embedded by default", want)
		}
	}

	app := zip.New(endpointConfig())
	app.Use(zip.H(geo.Stamp))
	app.Use(zip.H(inflight.Count))
	app.Use(zip.H(func(c *zip.Ctx) error {
		if p := c.Path(); p != "" {
			if canonical := manifest.Normalize(p); canonical != p {
				c.Fiber().Path(canonical)
			}
		}
		return c.Next()
	}))

	index(app, composed)
	health(app)
	serveIndex(app, composed)
	capabilities(app, composed)
	at := locateWithEmbedded(app, embeddedSet)
	graphqlWith(app, composed, at)
	mcp := client.Use(app, manifest.MCPPath, routed(composed), at)
	serveWakeWithEmbedded(app, mcp, embeddedSet)

	emb, err := inthost.MountEmbedded(embeddedPlugins, inthost.EmbeddedOptions{
		Logger: app.Logger(),
	})
	if err != nil {
		t.Fatalf("MountEmbedded(skills, commerce, dns): %v", err)
	}
	app.Use(emb.Routes)
	app.OnShutdown(emb.Shutdown)
	if err := webui.Use(app, consoleBundle()); err != nil {
		t.Fatalf("webui.Use: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("host app.Build() with embedded plugins failed: %v", err)
	}
	shutdownDone := false
	shutdownHost := func() {
		if shutdownDone {
			return
		}
		shutdownDone = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
		for _, name := range composed {
			readiness.Clear(name)
		}
	}
	t.Cleanup(shutdownHost)

	// 1. Zero spawned child plugins in zip's process table for any embedded app.
	if got := app.Plugins(); len(got) != 0 {
		t.Fatalf("expected zero spawned child plugins, got %+v", got)
	}

	// 2. Every embedded subsystem is registered in-process on both plane and edge.
	for _, name := range composed {
		if zip.Serving(name) == nil {
			t.Fatalf("zip.Serving(%q) is nil; embedded plane must be co-resident", name)
		}
		if client.ServingEdge(name) == nil {
			t.Fatalf("client.ServingEdge(%q) is nil; embedded edge target missing", name)
		}
	}

	// 3. GET /v1/dns/health reaches the embedded dns handler directly (OwnsHealth: true
	// fails closed 401 JSON when unauthenticated, never console HTML and never 404/503).
	dnsReq := httptest.NewRequest(http.MethodGet, "/v1/dns/health", nil)
	dnsReq.Header.Set("X-Org-Id", "forged-org")
	dnsReq.Header.Set("X-User-Id", "forged-user")
	dnsResp, err := app.Test(dnsReq)
	if err != nil {
		t.Fatalf("GET /v1/dns/health: %v", err)
	}
	dnsBody, _ := io.ReadAll(dnsResp.Body)
	_ = dnsResp.Body.Close()
	if dnsResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v1/dns/health = %d, want 401 (embedded dns owns /v1/dns/health and strips forged headers): %s", dnsResp.StatusCode, dnsBody)
	}
	if strings.Contains(string(dnsBody), "<html") || !strings.Contains(string(dnsBody), `"unauthorized"`) {
		t.Fatalf("unexpected /v1/dns/health body: %s", dnsBody)
	}

	// 4. GET /.well-known/agent-skills/index.json answers 200 JSON from embedded skills.
	skillsReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent-skills/index.json", nil)
	skillsResp, err := app.Test(skillsReq)
	if err != nil {
		t.Fatalf("GET /.well-known/agent-skills/index.json: %v", err)
	}
	skillsBody, _ := io.ReadAll(skillsResp.Body)
	_ = skillsResp.Body.Close()
	if skillsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /.well-known/agent-skills/index.json = %d, want 200: %s", skillsResp.StatusCode, skillsBody)
	}
	if ct := skillsResp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("GET /.well-known/agent-skills/index.json Content-Type = %q, want application/json", ct)
	}
	var idx struct {
		Skills []struct {
			Name string `json:"name"`
		} `json:"skills"`
	}
	if err := json.Unmarshal(skillsBody, &idx); err != nil || len(idx.Skills) == 0 {
		t.Fatalf("GET /.well-known/agent-skills/index.json invalid or empty catalog (len=%d err=%v)", len(idx.Skills), err)
	}

	// 5. GET /.well-known/agent-skills/:skill/SKILL.md serves markdown verbatim.
	mdResp, err := app.Test(httptest.NewRequest(http.MethodGet, "/.well-known/agent-skills/"+idx.Skills[0].Name+"/SKILL.md", nil))
	if err != nil {
		t.Fatalf("GET SKILL.md: %v", err)
	}
	mdBody, _ := io.ReadAll(mdResp.Body)
	_ = mdResp.Body.Close()
	if mdResp.StatusCode != http.StatusOK || !strings.Contains(mdResp.Header.Get("Content-Type"), "text/markdown") || len(mdBody) == 0 {
		t.Fatalf("GET SKILL.md = %d ct=%q len=%d, want 200 text/markdown", mdResp.StatusCode, mdResp.Header.Get("Content-Type"), len(mdBody))
	}

	// 6. Direct typed Go call via zip.Here on co-resident skills plane (zero wire hop).
	cat, err := zip.Here[client.SkillCatalogIn, client.SkillCatalog](
		context.Background(), zip.Serving("skills"), client.SkillsCatalog, &client.SkillCatalogIn{},
	)
	if err != nil {
		t.Fatalf("zip.Here(%s) on embedded skills plane failed: %v", client.SkillsCatalog, err)
	}
	if cat == nil || cat.Brand != "hanzo" || len(cat.Skills) == 0 {
		t.Fatalf("zip.Here(%s) = %+v, want non-empty hanzo catalog", client.SkillsCatalog, cat)
	}

	// 7. /host/start succeeds for both dns and skills without spawning child processes.
	hostConn, err := zip.Dial(zip.SocketPath(plane.HostApp))
	if err != nil {
		t.Fatalf("dial host wake socket: %v", err)
	}
	defer func() { _ = hostConn.Close() }()
	for _, name := range []string{"dns", "skills"} {
		started, err := zip.Call[plane.StartIn, plane.Started](context.Background(), hostConn, plane.HostStart, &plane.StartIn{App: name})
		if err != nil {
			t.Fatalf("POST /host/start %s failed: %v", name, err)
		}
		if !started.Known || started.Addr != zip.SocketPath(name) {
			t.Fatalf("POST /host/start %s = %+v, want Known=true Addr=%q", name, started, zip.SocketPath(name))
		}
	}

	// 7b. Verify critical routes for newly embedded heavy plugins answer directly
	// in-process (never console HTML, never 404/503 mount-missing errors).
	for _, tc := range []struct {
		method string
		path   string
		allow  map[int]bool
	}{
		{http.MethodGet, "/v1/science/health", map[int]bool{http.StatusOK: true}},
		{http.MethodGet, "/v1/science/topology", map[int]bool{http.StatusOK: true, http.StatusUnauthorized: true}},
		{http.MethodGet, "/v1/research/correlate", map[int]bool{http.StatusOK: true, http.StatusUnauthorized: true, http.StatusForbidden: true, http.StatusBadRequest: true}},
		{http.MethodGet, "/v1/s3/health", map[int]bool{http.StatusOK: true, http.StatusServiceUnavailable: true}},
		{http.MethodGet, "/v1/o11y/health", map[int]bool{http.StatusOK: true, http.StatusBadGateway: true, http.StatusServiceUnavailable: true}},
		{http.MethodGet, "/v1/o11y/summary", map[int]bool{http.StatusOK: true, http.StatusServiceUnavailable: true}},
		{http.MethodGet, "/v1/models", map[int]bool{http.StatusOK: true, http.StatusUnauthorized: true}},
		{http.MethodPost, "/v1/chat/completions", map[int]bool{http.StatusUnauthorized: true, http.StatusForbidden: true, http.StatusBadRequest: true, http.StatusPaymentRequired: true}},
		{http.MethodGet, "/v1/git/health", map[int]bool{http.StatusOK: true}},
		{http.MethodGet, "/v1/agent/health", map[int]bool{http.StatusOK: true}},
		{http.MethodGet, "/v1/train/health", map[int]bool{http.StatusOK: true}},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !tc.allow[resp.StatusCode] {
			t.Fatalf("%s %s = %d, want one of %v: %s", tc.method, tc.path, resp.StatusCode, tc.allow, string(body))
		}
		if strings.Contains(string(body), "<html") {
			t.Fatalf("%s %s fell through to console HTML: %s", tc.method, tc.path, string(body))
		}
		if strings.Contains(string(body), "no instance running") {
			t.Fatalf("%s %s hit unmounted plugin 503: %s", tc.method, tc.path, string(body))
		}
	}

	// 8. Clean shutdown unbinds EVERY embedded plane socket (no leaked listeners).
	shutdownHost()
	for _, name := range composed {
		if zip.Serving(name) != nil {
			t.Fatalf("zip.Serving(%q) still non-nil after shutdown; plane socket leaked", name)
		}
		if client.ServingEdge(name) != nil {
			t.Fatalf("client.ServingEdge(%q) still non-nil after shutdown", name)
		}
	}
}
