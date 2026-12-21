package host

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/apps/commerce"
	"hanzo.ai/cloud/client"
	inthost "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/geo"
	"hanzo.ai/cloud/sdk/inflight"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/cloud/webui"
)

func TestActiveEmbeddedCommerceDefaultAndOverrides(t *testing.T) {
	t.Run("default embeds commerce once in-process", func(t *testing.T) {
		t.Setenv("CLOUD_COMMERCE_ADDR", "")
		t.Setenv("CLOUD_COMMERCE_BIN", "")
		set, plugins := activeEmbedded(manifest.Apps)
		if !set["commerce"] {
			t.Fatalf("expected commerce in activeEmbedded set, got %v", set)
		}
		var count int
		for _, p := range plugins {
			if p.Name == "commerce" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("expected exactly 1 embedded commerce plugin, got %d", count)
		}
	})

	t.Run("CLOUD_COMMERCE_ADDR opts out to remote distributed deployment", func(t *testing.T) {
		t.Setenv("CLOUD_COMMERCE_ADDR", "http://127.0.0.1:8001")
		t.Setenv("CLOUD_COMMERCE_BIN", "")
		set, plugins := activeEmbedded(manifest.Apps)
		if set["commerce"] {
			t.Fatalf("expected commerce excluded when CLOUD_COMMERCE_ADDR is set")
		}
		for _, p := range plugins {
			if p.Name == "commerce" {
				t.Fatalf("commerce plugin must not be embedded when CLOUD_COMMERCE_ADDR is set")
			}
		}
	})

	t.Run("CLOUD_COMMERCE_BIN opts out to external binary", func(t *testing.T) {
		t.Setenv("CLOUD_COMMERCE_ADDR", "")
		t.Setenv("CLOUD_COMMERCE_BIN", "/usr/local/bin/commerce")
		set, _ := activeEmbedded(manifest.Apps)
		if set["commerce"] {
			t.Fatalf("expected commerce excluded when CLOUD_COMMERCE_BIN is set")
		}
	})
}

func TestEmbeddedCommerceMountsOnceServesAllOrgsInProcess(t *testing.T) {
	t.Setenv("CLOUD_COMMERCE_ADDR", "")
	t.Setenv("CLOUD_COMMERCE_BIN", "")
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("CLOUD_PUBSUB_URL", "nats://127.0.0.1:4222")
	t.Setenv("O11Y_PROBES", "false")
	// Deterministic 32-byte test master key so encrypted SQLite stores boot cleanly.
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	t.Setenv("CLOUD_MASTER_KEY", key)

	embeddedSet, embeddedPlugins := activeEmbedded(manifest.Apps)
	if !embeddedSet["commerce"] || len(embeddedPlugins) == 0 {
		t.Fatalf("expected commerce embedded by default")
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

	composed := []string{"commerce"}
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
		t.Fatalf("MountEmbedded(commerce): %v", err)
	}
	app.Use(emb.Routes)
	app.OnShutdown(emb.Shutdown)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = emb.Shutdown(ctx)
		_ = app.ShutdownWithContext(ctx)
		readiness.Clear("commerce")
	})
	if err := webui.Use(app, consoleBundle()); err != nil {
		t.Fatalf("webui.Use: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("host app.Build() with embedded commerce failed: %v", err)
	}

	// 1. Zero separate Commerce child plugin in zip's process table.
	for _, p := range app.Plugins() {
		if p.Name == "commerce" {
			t.Fatalf("commerce must be native in-process, found spawned plugin entry: %+v", p)
		}
	}

	// 2. Direct in-process registries populated (plane + edge).
	planeApp := zip.Serving("commerce")
	if planeApp == nil {
		t.Fatal("zip.Serving(\"commerce\") is nil; embedded commerce plane must be co-resident")
	}
	if client.ServingEdge("commerce") == nil {
		t.Fatal("client.ServingEdge(\"commerce\") is nil; embedded edge MCP/GraphQL target missing")
	}

	// 3. /v1/commerce/health answers 200 JSON from the in-process plugin (never SPA shell).
	req := httptest.NewRequest(http.MethodGet, "/v1/commerce/health", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("GET /v1/commerce/health: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/commerce/health = %d, want 200: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"commerce"`) {
		t.Fatalf("unexpected /v1/commerce/health body: %s", body)
	}

	// 4. /.well-known/acp.json and /.well-known/ucp route to embedded commerce, not console HTML.
	for _, wk := range []string{"/.well-known/acp.json", "/.well-known/ucp"} {
		r, err := app.Test(httptest.NewRequest(http.MethodGet, wk, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", wk, err)
		}
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if strings.Contains(string(b), "<html") {
			t.Fatalf("GET %s fell through to console HTML instead of embedded commerce", wk)
		}
	}

	// 5. Host /healthz and /v1/openapi.json coexist cleanly with embedded commerce.
	hz, err := app.Test(httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	hzBody, _ := io.ReadAll(hz.Body)
	_ = hz.Body.Close()
	if hz.StatusCode != http.StatusOK || !strings.Contains(string(hzBody), `"status":"ok"`) {
		t.Fatalf("GET /healthz = %d %s, want 200 ok", hz.StatusCode, hzBody)
	}

	// 6. Concurrent multi-tenant execution across Hanzo, Solar, and Carbon District
	// through ONE embedded commerce instance + direct typed in-process calls.
	orgs := []string{"hanzo", "solar", "carbon-district"}
	inProc := commerce.InProcessClient()
	var wg sync.WaitGroup
	errs := make(chan error, len(orgs)*2)
	for _, org := range orgs {
		org := org
		wg.Add(2)
		go func() {
			defer wg.Done()
			ent, err := inProc.CheckEntitlement(context.Background(), org, "ai", "")
			if err != nil {
				errs <- err
				return
			}
			if ent == nil || ent.Active {
				errs <- errors.New("expected non-nil inactive entitlement for unsubscribed org " + org)
			}
		}()
		go func() {
			defer wg.Done()
			// Forged org/admin headers MUST be stripped by SanitizeIdentity on a real
			// authenticated commerce route (/v1/commerce/cart -> 401/403, never 200 or 404).
			r := httptest.NewRequest(http.MethodGet, "/v1/commerce/cart", nil)
			r.Header.Set("X-Org-Id", org)
			r.Header.Set("X-User-Id", "forged-admin")
			r.Header.Set("X-User-IsAdmin", "true")
			res, err := app.Test(r)
			if err != nil {
				errs <- err
				return
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized && res.StatusCode != http.StatusForbidden {
				errs <- errors.New("expected 401/403 on forged /v1/commerce/cart for org " + org + ", got " + http.StatusText(res.StatusCode))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	// 6b. Host /v1/mcp dispatches to client.ServingEdge("commerce") in memory and
	// surfaces embedded Commerce tools (e.g. listCarts) without spawning a child.
	mcpReq := httptest.NewRequest(http.MethodPost, manifest.MCPPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpResp, err := app.Test(mcpReq)
	if err != nil {
		t.Fatalf("POST %s: %v", manifest.MCPPath, err)
	}
	mcpBody, _ := io.ReadAll(mcpResp.Body)
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusOK || !strings.Contains(string(mcpBody), "listCarts") {
		t.Fatalf("POST %s = %d, expected listCarts tool in body: %s", manifest.MCPPath, mcpResp.StatusCode, mcpBody)
	}

	// 7. Direct typed Go call via zip.Here on co-resident commerce plane (zero wire hop),
	// verifying both fail-closed org authorization and direct typed Go execution.
	if _, err := zip.Here[cloud.Unit, client.PlanRows](
		zip.WithCaller(context.Background(), zip.Caller{Org: "solar", User: "u-solar"}),
		planeApp, client.BillingPlanRows, &cloud.Unit{},
	); err == nil {
		t.Fatalf("zip.Here(%s) allowed non-admin tenant caller; must fail closed", client.BillingPlanRows)
	}
	planRows, err := zip.Here[cloud.Unit, client.PlanRows](
		zip.WithCaller(context.Background(), zip.Caller{Org: principal.Reserved}),
		planeApp, client.BillingPlanRows, &cloud.Unit{},
	)
	if err != nil {
		t.Fatalf("zip.Here(%s) on embedded commerce plane failed: %v", client.BillingPlanRows, err)
	}
	if planRows == nil {
		t.Fatalf("zip.Here(%s) returned nil response", client.BillingPlanRows)
	}

	// 8. #1212 / #1217 immunity: POST /host/start for "commerce" succeeds directly
	// without Start/Unload/Reload, and fails closed 503 if degraded.
	hostConn, err := zip.Dial(zip.SocketPath(plane.HostApp))
	if err != nil {
		t.Fatalf("dial host wake socket: %v", err)
	}
	defer func() { _ = hostConn.Close() }()

	started, err := zip.Call[plane.StartIn, plane.Started](context.Background(), hostConn, plane.HostStart, &plane.StartIn{App: "commerce"})
	if err != nil {
		t.Fatalf("POST /host/start commerce failed: %v", err)
	}
	if !started.Known || started.Addr != zip.SocketPath("commerce") {
		t.Fatalf("POST /host/start commerce = %+v, want Known=true Addr=%q", started, zip.SocketPath("commerce"))
	}

	// Simulate degraded commerce: /host/start fails closed (503), census reports it,
	// and /healthz stays 200 so non-financial routes remain usable.
	readiness.Degraded("commerce", errors.New("simulated ledger fault"))
	defer readiness.Clear("commerce")

	if _, err := zip.Call[plane.StartIn, plane.Started](context.Background(), hostConn, plane.HostStart, &plane.StartIn{App: "commerce"}); err == nil {
		t.Fatal("POST /host/start commerce succeeded while degraded; must fail closed")
	}
	absent, _ := census(app)
	if !strings.Contains(absent["commerce"], "simulated ledger fault") {
		t.Fatalf("census absent = %v, want commerce degradation", absent)
	}
	hz2, err := app.Test(httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if err != nil {
		t.Fatalf("GET /healthz while degraded: %v", err)
	}
	var out probeOut
	_ = json.NewDecoder(hz2.Body).Decode(&out)
	_ = hz2.Body.Close()
	if hz2.StatusCode != http.StatusOK || out.Status != "ok" || out.Absent["commerce"] == "" {
		t.Fatalf("GET /healthz while degraded = %d %+v, want 200 ok with absent[commerce]", hz2.StatusCode, out)
	}
}
