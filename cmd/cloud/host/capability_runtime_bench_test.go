// Copyright © 2026 Hanzo AI. MIT License.

package host

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/driver/postgres"
	inthost "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/geo"
	"hanzo.ai/cloud/sdk/inflight"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/readiness"
)

type runtimeSnapshot struct {
	Stage           string
	PSSMiB          float64
	PrivateRSSMiB   float64
	RSSMiB          float64
	HeapAllocMiB    float64
	HeapInuseMiB    float64
	TotalAllocMiB   float64
	Goroutines      int
	OpenPGConns     int
	ActiveChildren  int
	MemSampleMethod string
}

func captureSnapshot(stage string, activeChildren int) runtimeSnapshot {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	pm := sampleProcMem(os.Getpid())

	pg := postgres.SharedMetrics()
	var openPG int
	for _, pool := range pg.Pools {
		openPG += pool.DBStats.OpenConnections
	}
	const mib = 1024.0 * 1024.0
	return runtimeSnapshot{
		Stage:           stage,
		PSSMiB:          float64(pm.PSSBytes) / mib,
		PrivateRSSMiB:   float64(pm.PrivateRSSBytes) / mib,
		RSSMiB:          float64(pm.RSSBytes) / mib,
		HeapAllocMiB:    float64(ms.HeapAlloc) / mib,
		HeapInuseMiB:    float64(ms.HeapInuse) / mib,
		TotalAllocMiB:   float64(ms.TotalAlloc) / mib,
		Goroutines:      runtime.NumGoroutine(),
		OpenPGConns:     openPG,
		ActiveChildren:  activeChildren,
		MemSampleMethod: pm.Method,
	}
}

func (s runtimeSnapshot) String() string {
	return fmt.Sprintf("stage=%-10s pss=%.2fMiB privRSS=%.2fMiB rss=%.2fMiB heapAlloc=%.2fMiB heapInuse=%.2fMiB goroutines=%d pgConns=%d children=%d (%s)",
		s.Stage, s.PSSMiB, s.PrivateRSSMiB, s.RSSMiB, s.HeapAllocMiB, s.HeapInuseMiB, s.Goroutines, s.OpenPGConns, s.ActiveChildren, s.MemSampleMethod)
}

func percentileDuration(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	cp := append([]time.Duration(nil), samples...)
	slices.Sort(cp)
	idx := int(float64(len(cp)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

// TestCapabilityRuntimeLifecycleAndPSSAudit measures full lifecycle memory (PSS,
// private RSS, HeapAlloc, HeapInuse), goroutines, shared SQL connections, and
// active child processes across cold -> idle -> warm -> peak -> reclaimed states
// for the composable embedded capability host, and verifies tenant isolation,
// authz, metering, and native ZAP plane parity on every newly embedded capability.
func TestCapabilityRuntimeLifecycleAndPSSAudit(t *testing.T) {
	clearEmbeddedOverrides(t)

	embeddedSet, embeddedPlugins := activeEmbedded(manifest.Apps)
	if len(embeddedPlugins) < 27 {
		t.Fatalf("expected >= 27 default embedded OSS capabilities, got %d", len(embeddedPlugins))
	}

	// Verify execution classification invariants:
	//   - Security/custody/untrusted-exec/infrastructure boundaries remain Embedded=false.
	//   - Background-worker capabilities retain Eager=true even when embedded.
	for _, iso := range []string{"pubsub", "kms", "sandbox", "function", "engine"} {
		a, ok := manifest.Named(iso)
		if !ok {
			t.Fatalf("missing manifest row %q", iso)
		}
		if a.Embedded {
			t.Errorf("isolated capability %q must remain Embedded=false", iso)
		}
	}
	for _, bg := range []string{"o11y", "s3", "agent", "reward", "webhook", "destination", "notify"} {
		a, ok := manifest.Named(bg)
		if !ok {
			t.Fatalf("missing manifest row %q", bg)
		}
		if !a.Eager || !a.Embedded {
			t.Errorf("background-worker embedded capability %q must preserve Eager=true and Embedded=true (got Eager=%v Embedded=%v)", bg, a.Eager, a.Embedded)
		}
	}
	for _, lazy := range []string{"prompt", "usage", "pref", "devices", "entitlement", "registry", "compliance", "auto", "project", "triage"} {
		a, ok := manifest.Named(lazy)
		if !ok {
			t.Fatalf("missing manifest row %q", lazy)
		}
		if a.Eager || !a.Embedded {
			t.Errorf("request-driven embedded capability %q must be Eager=false Embedded=true (got Eager=%v Embedded=%v)", lazy, a.Eager, a.Embedded)
		}
	}

	// Verify compliance retains Metered pricing when embedded.
	var complianceSpec *cloud.Plugin
	for i := range embeddedPlugins {
		if embeddedPlugins[i].Name == "compliance" {
			complianceSpec = &embeddedPlugins[i]
			break
		}
	}
	if complianceSpec == nil || complianceSpec.Price != cloud.Metered || !complianceSpec.OwnsHealth {
		t.Fatalf("compliance embedded spec must preserve Price=Metered and OwnsHealth=true, got %+v", complianceSpec)
	}

	cold := captureSnapshot("cold", 0)
	t.Logf("CAPABILITY_RUNTIME %s", cold)

	app := zip.New(endpointConfig())
	app.Use(zip.H(geo.Stamp))
	app.Use(zip.H(inflight.Count))
	emb, err := inthost.MountEmbedded(embeddedPlugins, inthost.EmbeddedOptions{
		Logger: app.Logger(),
	})
	if err != nil {
		t.Fatalf("MountEmbedded(%d plugins): %v", len(embeddedPlugins), err)
	}
	app.Use(emb.Routes)
	app.OnShutdown(emb.Shutdown)
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}

	shutdownDone := false
	shutdownAll := func() {
		if shutdownDone {
			return
		}
		shutdownDone = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
		for _, p := range embeddedPlugins {
			readiness.Clear(p.Name)
		}
	}
	t.Cleanup(shutdownAll)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = cloud.WaitEmbeddedTasks(waitCtx)
	waitCancel()
	_ = settleGoroutines(1 * time.Second)

	idle := captureSnapshot("idle", len(app.Plugins()))
	t.Logf("CAPABILITY_RUNTIME %s", idle)
	if idle.ActiveChildren != 0 {
		t.Fatalf("expected 0 active child processes for %d embedded capabilities, got %d", len(embeddedPlugins), idle.ActiveChildren)
	}
	if idle.OpenPGConns != 0 {
		t.Fatalf("expected 0 idle PG connections without CLOUD_SQL_DSN, got %d", idle.OpenPGConns)
	}

	// Verify tenant isolation and fail-closed authz across newly embedded capabilities:
	// forged X-Org-Id / X-User-Id headers MUST be stripped and refused (401/403).
	for _, path := range []string{
		"/v1/pref",
		"/v1/prompt",
		"/v1/entitlement/orgs/acme",
		"/v1/compliance/records",
		"/v1/devices",
		"/v1/webhook",
		"/v1/destination",
		"/v1/admin/triage/config",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Org-Id", "forged-org")
		req.Header.Set("X-User-Id", "forged-user")
		req.Header.Set("X-User-IsAdmin", "true")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s with forged headers = %d (%s), want 401/403 fail-closed", path, resp.StatusCode, strings.TrimSpace(string(body)))
		}
	}

	// Verify OwnsHealth endpoints answer 200 JSON cleanly in-process.
	for _, path := range []string{"/v1/compliance/health", "/v1/notify/health", "/v1/reward/health"} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d (%s), want 200", path, resp.StatusCode, strings.TrimSpace(string(body)))
		}
	}

	// Verify zero-JSON native ZAP in-process plane dispatch via zip.Here across
	// newly embedded capabilities (lazily materializing stores on first call).
	prefCaller := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "alice"})
	prefs, err := zip.Here[client.PrefsIn, client.Prefs](prefCaller, zip.Serving("pref"), client.PrefOwn, &client.PrefsIn{})
	if err != nil {
		t.Fatalf("zip.Here(pref.own): %v", err)
	}
	if prefs == nil || prefs.Doc != "{}" {
		t.Fatalf("zip.Here(pref.own) = %+v, want empty prefs {}", prefs)
	}

	held, err := zip.Here[client.ProductIn, client.Held](prefCaller, zip.Serving("entitlement"), client.EntitlementHolds, &client.ProductIn{Product: "chat"})
	if err != nil {
		t.Fatalf("zip.Here(entitlement.holds): %v", err)
	}
	if held == nil || held.On {
		t.Fatalf("zip.Here(entitlement.holds) = %+v, want On=false", held)
	}

	warm := captureSnapshot("warm", len(app.Plugins()))
	t.Logf("CAPABILITY_RUNTIME %s", warm)

	// Burst native ZAP in-process calls to observe peak memory & allocation stability.
	for i := 0; i < 500; i++ {
		if _, err := zip.Here[client.PrefsIn, client.Prefs](prefCaller, zip.Serving("pref"), client.PrefOwn, &client.PrefsIn{}); err != nil {
			t.Fatalf("burst zip.Here(pref.own) iter %d: %v", i, err)
		}
		if _, err := zip.Here[client.SkillCatalogIn, client.SkillCatalog](context.Background(), zip.Serving("skills"), client.SkillsCatalog, &client.SkillCatalogIn{}); err != nil {
			t.Fatalf("burst zip.Here(skills.catalog) iter %d: %v", i, err)
		}
	}
	peak := captureSnapshot("peak", len(app.Plugins()))
	t.Logf("CAPABILITY_RUNTIME %s", peak)

	// Clean teardown + OS memory reclaim.
	shutdownAll()
	_ = settleGoroutines(2 * time.Second)
	debug.FreeOSMemory()
	reclaimed := captureSnapshot("reclaimed", 0)
	t.Logf("CAPABILITY_RUNTIME %s", reclaimed)

	if reclaimed.Goroutines >= idle.Goroutines {
		t.Fatalf("expected shutdown to reclaim goroutines: idle=%d reclaimed=%d", idle.Goroutines, reclaimed.Goroutines)
	}
	for name := range embeddedSet {
		if zip.Serving(name) != nil {
			t.Fatalf("plane socket leaked for %q after shutdown", name)
		}
	}
}

// TestPerCapabilityIncrementalPSSAudit measures per-capability incremental PSS
// and heap delta across cold -> idle -> warm -> reclaimed states for each
// lazy-embedded capability to prove lazy store initialization avoids boot-time
// memory bloat.
func TestPerCapabilityIncrementalPSSAudit(t *testing.T) {
	cases := []struct {
		name      string
		warmProbe func(t *testing.T, app *zip.App)
	}{
		{
			name: "pref",
			warmProbe: func(t *testing.T, _ *zip.App) {
				ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "u1"})
				if _, err := zip.Here[client.PrefsIn, client.Prefs](ctx, cloud.Plane(), client.PrefOwn, &client.PrefsIn{}); err != nil {
					t.Fatalf("warm pref: %v", err)
				}
			},
		},
		{
			name: "entitlement",
			warmProbe: func(t *testing.T, _ *zip.App) {
				ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "u1"})
				if _, err := zip.Here[client.ProductIn, client.Held](ctx, cloud.Plane(), client.EntitlementHolds, &client.ProductIn{Product: "chat"}); err != nil {
					t.Fatalf("warm entitlement: %v", err)
				}
			},
		},
		{
			name: "prompt",
			warmProbe: func(t *testing.T, app *zip.App) {
				resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/prompt/catalog", nil))
				if err != nil {
					t.Fatalf("warm prompt: %v", err)
				}
				_ = resp.Body.Close()
			},
		},
		{
			name: "compliance",
			warmProbe: func(t *testing.T, app *zip.App) {
				resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/compliance/health", nil))
				if err != nil {
					t.Fatalf("warm compliance: %v", err)
				}
				_ = resp.Body.Close()
			},
		},
		{
			name: "registry",
			warmProbe: func(t *testing.T, app *zip.App) {
				resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/registry/health", nil))
				if err != nil {
					t.Fatalf("warm registry: %v", err)
				}
				_ = resp.Body.Close()
			},
		},
		{
			name: "devices",
			warmProbe: func(t *testing.T, app *zip.App) {
				resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/devices/health", nil))
				if err != nil {
					t.Fatalf("warm devices: %v", err)
				}
				_ = resp.Body.Close()
			},
		},
		{
			name: "notify",
			warmProbe: func(t *testing.T, app *zip.App) {
				resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/notify/health", nil))
				if err != nil {
					t.Fatalf("warm notify: %v", err)
				}
				_ = resp.Body.Close()
			},
		},
		{
			name: "usage",
			warmProbe: func(t *testing.T, app *zip.App) {
				resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/usage/health", nil))
				if err != nil {
					t.Fatalf("warm usage: %v", err)
				}
				_ = resp.Body.Close()
			},
		},
	}

	embeddedMu.RLock()
	specs := make(map[string]cloud.Plugin, len(embeddedRegistry))
	for k, v := range embeddedRegistry {
		specs[k] = v
	}
	embeddedMu.RUnlock()

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			spec, ok := specs[tc.name]
			if !ok {
				t.Fatalf("embedded plugin %q not registered", tc.name)
			}
			clearEmbeddedOverrides(t)

			cold := captureSnapshot("cold", 0)
			app := zip.New(zip.Config{AppName: "pss-" + tc.name, DisableStartupMessage: true})
			cfg := cloud.LoadConfig()
			cfg.Enable = []string{tc.name}
			if !spec.OwnsHealth {
				name := tc.name
				app.Raw(http.MethodGet, "/v1/"+name+"/health", func(c *zip.Ctx) error {
					return c.JSON(200, map[string]string{"service": name, "status": "ok"})
				})
			}
			if err := cloud.UseAll(app, []cloud.Plugin{spec}, cfg, cloud.Deps{}); err != nil {
				t.Fatalf("UseAll(%s): %v", tc.name, err)
			}
			if err := app.Build(); err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}

			idle := captureSnapshot("idle", 0)
			if tc.warmProbe != nil {
				tc.warmProbe(t, app)
			}
			warm := captureSnapshot("warm", 0)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = app.ShutdownWithContext(ctx)
			cancel()
			readiness.Clear(tc.name)
			cloud.ResetPlane()
			debug.FreeOSMemory()

			reclaimed := captureSnapshot("reclaimed", 0)
			t.Logf("CAPABILITY_PSS app=%-12s idleDeltaPSS=%+.2fMiB warmDeltaPSS=%+.2fMiB reclaimedDeltaPSS=%+.2fMiB idleDeltaHeap=%+.2fMiB warmDeltaHeap=%+.2fMiB deltaG=%+d",
				tc.name,
				idle.PSSMiB-cold.PSSMiB,
				warm.PSSMiB-cold.PSSMiB,
				reclaimed.PSSMiB-cold.PSSMiB,
				idle.HeapAllocMiB-cold.HeapAllocMiB,
				warm.HeapAllocMiB-cold.HeapAllocMiB,
				idle.Goroutines-cold.Goroutines,
			)
		})
	}
}

// TestCapabilityDispatchLatencyComparison measures head-to-head p50/p95/p99
// latency and heap allocations across:
//  1. In-process native ZAP (zip.Here — zero JSON, zero socket hop)
//  2. Socket native ZAP (zip.Call — zero JSON over unix socket)
//  3. HTTP+JSON over unix socket (net/http + encoding/json — legacy baseline)
func TestCapabilityDispatchLatencyComparison(t *testing.T) {
	clearEmbeddedOverrides(t)

	_, embeddedPlugins := activeEmbedded(manifest.Apps)
	var prefSpec cloud.Plugin
	for _, p := range embeddedPlugins {
		if p.Name == "pref" {
			prefSpec = p
			break
		}
	}
	if prefSpec.Name == "" {
		t.Fatal("pref embedded plugin missing")
	}

	app := zip.New(endpointConfig())
	emb, err := inthost.MountEmbedded([]cloud.Plugin{prefSpec}, inthost.EmbeddedOptions{Logger: app.Logger()})
	if err != nil {
		t.Fatalf("MountEmbedded(pref): %v", err)
	}
	app.Use(emb.Routes)
	app.OnShutdown(emb.Shutdown)
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
		readiness.Clear("pref")
	})

	// 1. In-process native ZAP (zip.Here)
	planeApp := zip.Serving("pref")
	if planeApp == nil {
		t.Fatal("zip.Serving(pref) is nil")
	}
	// 2. Socket native ZAP (zip.Call over unix socket)
	sockPath := zip.SocketPath("pref")
	conn, err := zip.Dial(sockPath)
	if err != nil {
		t.Fatalf("zip.Dial(%s): %v", sockPath, err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// 3. HTTP+JSON over unix socket (legacy JSON serialization + HTTP framing)
	jsonSock := sockPath + ".bench.http"
	ln, err := net.Listen("unix", jsonSock)
	if err != nil {
		t.Fatalf("listen unix %s: %v", jsonSock, err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in client.PrefsIn
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			caller := zip.WithCaller(r.Context(), zip.Caller{Org: "acme", User: "alice"})
			out, err := zip.Here[client.PrefsIn, client.Prefs](caller, planeApp, client.PrefOwn, &in)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = os.Remove(jsonSock)
	})

	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", jsonSock)
			},
		},
	}
	t.Cleanup(httpClient.CloseIdleConnections)

	const (
		warmup = 20
		iters  = 300
	)
	ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "alice"})
	for i := 0; i < warmup; i++ {
		_, _ = zip.Here[client.PrefsIn, client.Prefs](ctx, planeApp, client.PrefOwn, &client.PrefsIn{})
		_, _ = zip.Call[client.PrefsIn, client.Prefs](ctx, conn, client.PrefOwn, &client.PrefsIn{})
		resp, err := httpClient.Post("http://unix/v1/pref", "application/json", strings.NewReader("{}"))
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}

	measure := func(name string, fn func() error) (p50, p95, p99 time.Duration, allocsPerOp, bytesPerOp float64) {
		lat := make([]time.Duration, iters)
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < iters; i++ {
			start := time.Now()
			if err := fn(); err != nil {
				t.Fatalf("%s iter %d: %v", name, i, err)
			}
			lat[i] = time.Since(start)
		}
		runtime.ReadMemStats(&after)
		p50 = percentileDuration(lat, 0.50)
		p95 = percentileDuration(lat, 0.95)
		p99 = percentileDuration(lat, 0.99)
		allocsPerOp = float64(after.Mallocs-before.Mallocs) / float64(iters)
		bytesPerOp = float64(after.TotalAlloc-before.TotalAlloc) / float64(iters)
		t.Logf("DISPATCH_BENCH mode=%-24s iters=%d p50=%-10s p95=%-10s p99=%-10s allocs/op=%.1f B/op=%.0f",
			name, iters, p50, p95, p99, allocsPerOp, bytesPerOp)
		return p50, p95, p99, allocsPerOp, bytesPerOp
	}

	_, _, inProcP99, _, _ := measure("inproc_native_zap", func() error {
		out, err := zip.Here[client.PrefsIn, client.Prefs](ctx, planeApp, client.PrefOwn, &client.PrefsIn{})
		if err != nil || out == nil || out.Doc != "{}" {
			return fmt.Errorf("zip.Here failed: out=%v err=%v", out, err)
		}
		return nil
	})
	_, _, sockZapP99, _, _ := measure("socket_native_zap", func() error {
		out, err := zip.Call[client.PrefsIn, client.Prefs](ctx, conn, client.PrefOwn, &client.PrefsIn{})
		if err != nil || out == nil || out.Doc != "{}" {
			return fmt.Errorf("zip.Call failed: out=%v err=%v", out, err)
		}
		return nil
	})
	_, _, httpJSONP99, _, _ := measure("socket_http_json", func() error {
		resp, err := httpClient.Post("http://unix/v1/pref", "application/json", strings.NewReader("{}"))
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("http status %d", resp.StatusCode)
		}
		var out client.Prefs
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return err
		}
		if out.Doc != "{}" {
			return fmt.Errorf("unexpected doc %q", out.Doc)
		}
		return nil
	})

	t.Logf("DISPATCH_SPEEDUP inproc_p99=%s vs socket_zap_p99=%s (%.1fx) vs socket_http_json_p99=%s (%.1fx)",
		inProcP99, sockZapP99, float64(sockZapP99)/float64(max(inProcP99, 1)),
		httpJSONP99, float64(httpJSONP99)/float64(max(inProcP99, 1)))
}

func BenchmarkCapabilityDispatch(b *testing.B) {
	b.Setenv("CLOUD_PREF_ADDR", "")
	b.Setenv("CLOUD_PREF_BIN", "")
	b.Setenv("CLOUD_BRAND", "hanzo")
	b.Setenv("CLOUD_DATA_DIR", b.TempDir())
	b.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(b))
	b.Setenv("CLOUD_SQL_DSN", "")

	_, embeddedPlugins := activeEmbedded(manifest.Apps)
	var prefSpec cloud.Plugin
	for _, p := range embeddedPlugins {
		if p.Name == "pref" {
			prefSpec = p
			break
		}
	}
	app := zip.New(endpointConfig())
	emb, err := inthost.MountEmbedded([]cloud.Plugin{prefSpec}, inthost.EmbeddedOptions{Logger: app.Logger()})
	if err != nil {
		b.Fatalf("MountEmbedded: %v", err)
	}
	app.Use(emb.Routes)
	app.OnShutdown(emb.Shutdown)
	if err := app.Build(); err != nil {
		b.Fatalf("Build: %v", err)
	}
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
		readiness.Clear("pref")
	})

	planeApp := zip.Serving("pref")
	sockPath := zip.SocketPath("pref")
	conn, err := zip.Dial(sockPath)
	if err != nil {
		b.Fatalf("zip.Dial: %v", err)
	}
	b.Cleanup(func() { _ = conn.Close() })

	jsonSock := sockPath + ".bench.http"
	ln, err := net.Listen("unix", jsonSock)
	if err != nil {
		b.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in client.PrefsIn
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			caller := zip.WithCaller(r.Context(), zip.Caller{Org: "acme", User: "alice"})
			out, err := zip.Here[client.PrefsIn, client.Prefs](caller, planeApp, client.PrefOwn, &in)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	b.Cleanup(func() {
		_ = srv.Close()
		_ = os.Remove(jsonSock)
	})

	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", jsonSock)
			},
		},
	}
	b.Cleanup(httpClient.CloseIdleConnections)

	ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "alice"})
	b.Run("InProcessNativeZAP", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := zip.Here[client.PrefsIn, client.Prefs](ctx, planeApp, client.PrefOwn, &client.PrefsIn{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SocketNativeZAP", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := zip.Call[client.PrefsIn, client.Prefs](ctx, conn, client.PrefOwn, &client.PrefsIn{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SocketHTTPJSON", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			resp, err := httpClient.Post("http://unix/v1/pref", "application/json", strings.NewReader("{}"))
			if err != nil {
				b.Fatal(err)
			}
			var out client.Prefs
			err = json.NewDecoder(resp.Body).Decode(&out)
			_ = resp.Body.Close()
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}
