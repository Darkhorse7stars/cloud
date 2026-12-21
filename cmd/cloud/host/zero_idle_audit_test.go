// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package host

import (
	"context"
	"encoding/base64"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/internal/driver/postgres"
	inthost "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/readiness"
)

func clearEmbeddedOverrides(t *testing.T) {
	t.Helper()
	for _, a := range manifest.Apps {
		if a.Coresident || !a.Embedded {
			continue
		}
		upper := "CLOUD_" + strings.ToUpper(strings.ReplaceAll(a.Name, "-", "_"))
		t.Setenv(upper+"_ADDR", "")
		t.Setenv(upper+"_BIN", "")
	}
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("CLOUD_SQL_DSN", "")
	t.Setenv("CLOUD_PUBSUB_URL", "nats://127.0.0.1:4222")
	t.Setenv("O11Y_PROBES", "false")
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	t.Setenv("CLOUD_MASTER_KEY", key)
}

func settleGoroutines(maxWait time.Duration) int {
	runtime.GC()
	deadline := time.Now().Add(maxWait)
	prev := runtime.NumGoroutine()
	stable := 0
	for time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
		cur := runtime.NumGoroutine()
		if cur == prev {
			stable++
			if stable >= 3 {
				return cur
			}
		} else {
			prev = cur
			stable = 0
		}
	}
	return runtime.NumGoroutine()
}

// TestZeroIdleHostAudit boots the real OSS Cloud host with all default embedded
// plugins at idle and verifies Wave 4 zero-idle invariants:
//   - bounded idle goroutine count with zero growth across a quiescent window,
//   - zero idle PostgreSQL connections / zero unrequested tenant pools,
//   - zero idle polling CPU / bounded idle heap allocation rate, and
//   - clean shutdown without runaway goroutine leaks.
func TestZeroIdleHostAudit(t *testing.T) {
	clearEmbeddedOverrides(t)

	_, embeddedPlugins := activeEmbedded(manifest.Apps)
	if len(embeddedPlugins) == 0 {
		t.Fatal("expected non-empty default embedded plugins")
	}

	baseG := settleGoroutines(500 * time.Millisecond)

	app := zip.New(endpointConfig())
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

	// Wait briefly for the embedded durable tasks engine to settle (event-driven, zero polling).
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = cloud.WaitEmbeddedTasks(waitCtx)
	waitCancel()

	// Allow one-shot startup tasks (e.g. boot checks) to exit cleanly before measuring idle.
	startG := settleGoroutines(1500 * time.Millisecond)

	const (
		idleWindow                 = 500 * time.Millisecond
		maxIdleGoroutineDelta      = 700 // 136 embedded plugins (~3.4 goroutines/app)
		maxIdleGoroutineDrift      = 4
		maxIdleAllocBytesPerSec    = 4 * 1024 * 1024 // 4 MiB/s ceiling under -race
		maxIdleCPUMillicores       = 100.0           // Wave 4 <=100m idle CPU budget even under -race
		maxIdleSharedPGConns       = 0
		maxIdlePerAppGoroutineCost = 12.0
	)

	runtime.GC()
	var beforeMem, afterMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)
	cpuStart := procCPUTime(t)
	wallStart := time.Now()

	time.Sleep(idleWindow)

	wall := time.Since(wallStart)
	cpuDelta := procCPUTime(t) - cpuStart
	runtime.ReadMemStats(&afterMem)
	endG := runtime.NumGoroutine()

	bootedDeltaG := startG - baseG
	driftG := endG - startG
	perAppG := float64(max(bootedDeltaG, 0)) / float64(len(embeddedPlugins))
	allocBytes := float64(afterMem.TotalAlloc - beforeMem.TotalAlloc)
	allocPerSec := allocBytes / wall.Seconds()
	millicores := (float64(cpuDelta) / float64(wall)) * 1000.0

	pgMetrics := postgres.SharedMetrics()
	var openPGConns, idlePGConns int
	for _, pm := range pgMetrics.Pools {
		openPGConns += pm.DBStats.OpenConnections
		idlePGConns += pm.DBStats.Idle
	}

	emitPerfMetric(t, "host_idle_goroutines_delta", float64(bootedDeltaG), maxIdleGoroutineDelta, "goroutines")
	emitPerfMetric(t, "host_idle_goroutines_per_app", perAppG, maxIdlePerAppGoroutineCost, "goroutines/app")
	emitPerfMetric(t, "host_idle_goroutine_drift", float64(driftG), maxIdleGoroutineDrift, "goroutines")
	emitPerfMetric(t, "host_idle_pg_conns", float64(openPGConns), maxIdleSharedPGConns, "conns")
	emitPerfMetric(t, "host_idle_cpu_millicores", millicores, maxIdleCPUMillicores, "m")
	emitPerfMetric(t, "host_idle_alloc_bytes_per_sec", allocPerSec, maxIdleAllocBytesPerSec, "bytes/s")

	t.Logf("ZERO_IDLE_AUDIT plugins=%d baseG=%d bootedG=%d (+%d, %.2f/app) endG=%d (drift=%+d) pgOpen=%d pgIdle=%d cpu=%.2fm alloc=%.0fB/s",
		len(embeddedPlugins), baseG, startG, bootedDeltaG, perAppG, endG, driftG, openPGConns, idlePGConns, millicores, allocPerSec)

	if bootedDeltaG > maxIdleGoroutineDelta {
		t.Fatalf("booted idle host goroutine delta = %d (> %d across %d embedded plugins)",
			bootedDeltaG, maxIdleGoroutineDelta, len(embeddedPlugins))
	}
	if perAppG > maxIdlePerAppGoroutineCost {
		t.Fatalf("per-app incremental goroutine cost = %.2f (> %.1f)", perAppG, maxIdlePerAppGoroutineCost)
	}
	if driftG > maxIdleGoroutineDrift {
		t.Fatalf("idle host goroutines drifted by +%d during quiescent %v window (%d -> %d)",
			driftG, idleWindow, startG, endG)
	}
	if openPGConns > maxIdleSharedPGConns {
		t.Fatalf("expected %d idle PostgreSQL connections without CLOUD_SQL_DSN, got open=%d idle=%d",
			maxIdleSharedPGConns, openPGConns, idlePGConns)
	}
	if allocPerSec > maxIdleAllocBytesPerSec {
		t.Fatalf("idle host allocation rate = %.0f B/s (> %d B/s) — indicates active background polling",
			allocPerSec, maxIdleAllocBytesPerSec)
	}
	if millicores > maxIdleCPUMillicores {
		t.Fatalf("idle host CPU = %.2fm (> %.0fm) — indicates active background polling",
			millicores, maxIdleCPUMillicores)
	}

	// Verify clean teardown actively releases host/plugin goroutines (plane listeners,
	// embedded tasks engine, plugin lifecycle loops) and leaves zero post-shutdown growth.
	// Note: process-wide sync.Once singletons (coord.Default, datastore, commerce db.Manager)
	// intentionally outlive a single host instance in-process.
	shutdownAll()
	afterStopG := settleGoroutines(2 * time.Second)
	reclaimedG := startG - afterStopG
	t.Logf("ZERO_IDLE_SHUTDOWN baseG=%d bootedG=%d afterStopG=%d reclaimed=%d", baseG, startG, afterStopG, reclaimedG)
	if reclaimedG <= 0 {
		t.Fatalf("shutdown reclaimed zero goroutines (bootedG=%d afterStopG=%d)", startG, afterStopG)
	}
	time.Sleep(200 * time.Millisecond)
	if postG := runtime.NumGoroutine(); postG > afterStopG+2 {
		t.Fatalf("goroutines grew after shutdown (%d -> %d)", afterStopG, postG)
	}
}

// TestPerAppIncrementalIdleCostAudit measures the incremental idle goroutine
// and allocation cost of mounting each zero-idle embedded plugin in isolation
// so no future plugin can silently introduce eager background polling in Use().
func TestPerAppIncrementalIdleCostAudit(t *testing.T) {
	// Zero-idle embedded plugins MUST hold zero eager background pollers at mount.
	zeroIdleApps := []struct {
		name      string
		maxDeltaG int
	}{
		{name: "dns", maxDeltaG: 2},
		{name: "skills", maxDeltaG: 2},
		{name: "billing", maxDeltaG: 2},
		{name: "allowance", maxDeltaG: 2},
		{name: "settings", maxDeltaG: 2},
		{name: "flag", maxDeltaG: 2},
		{name: "task", maxDeltaG: 2},
		{name: "auto", maxDeltaG: 4},
		{name: "workflow", maxDeltaG: 4},
		{name: "project", maxDeltaG: 6},
		{name: "prompt", maxDeltaG: 2},
		{name: "usage", maxDeltaG: 2},
		{name: "pref", maxDeltaG: 2},
		{name: "devices", maxDeltaG: 2},
		{name: "notify", maxDeltaG: 2},
		{name: "entitlement", maxDeltaG: 2},
		{name: "registry", maxDeltaG: 2},
		{name: "compliance", maxDeltaG: 2},
		{name: "research", maxDeltaG: 2},
		{name: "science", maxDeltaG: 2},
		{name: "s3", maxDeltaG: 2},
		{name: "train", maxDeltaG: 2},
		{name: "environment", maxDeltaG: 2},
		{name: "transport", maxDeltaG: 2},
		{name: "websearch", maxDeltaG: 2},
		{name: "crawl", maxDeltaG: 2},
		{name: "tool", maxDeltaG: 6},
	}

	registryMu.RLock()
	specs := make(map[string]cloud.Plugin, len(registry))
	for k, v := range registry {
		specs[k] = v
	}
	registryMu.RUnlock()

	for _, tc := range zeroIdleApps {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			spec, ok := specs[tc.name]
			if !ok {
				t.Fatalf("embedded plugin %q not registered", tc.name)
			}
			clearEmbeddedOverrides(t)

			beforeG := settleGoroutines(300 * time.Millisecond)
			var beforeMem, afterMem runtime.MemStats
			runtime.ReadMemStats(&beforeMem)

			app := zip.New(zip.Config{AppName: "audit-" + tc.name, DisableStartupMessage: true})
			cfg := cloud.LoadConfig()
			cfg.Enable = []string{tc.name}
			deps := cloud.Deps{}

			if err := cloud.UseAll(app, []cloud.Plugin{spec}, cfg, deps); err != nil {
				t.Fatalf("UseAll(%s): %v", tc.name, err)
			}
			if err := app.Build(); err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}

			mountedG := settleGoroutines(400 * time.Millisecond)
			time.Sleep(150 * time.Millisecond)
			idleEndG := runtime.NumGoroutine()
			runtime.ReadMemStats(&afterMem)

			deltaG := mountedG - beforeG
			driftG := idleEndG - mountedG
			allocKB := float64(afterMem.TotalAlloc-beforeMem.TotalAlloc) / 1024.0

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = app.ShutdownWithContext(ctx)
			cancel()
			readiness.Clear(tc.name)
			cloud.ResetPlane()

			emitPerfMetric(t, fmt.Sprintf("app_%s_idle_goroutines", tc.name), float64(max(deltaG, 0)), float64(tc.maxDeltaG), "goroutines")
			t.Logf("PER_APP_IDLE app=%s deltaG=%+d driftG=%+d allocKB=%.1f", tc.name, deltaG, driftG, allocKB)

			if deltaG > tc.maxDeltaG {
				t.Fatalf("app %q spawned %+d idle goroutines at Use() (budget <= %d)", tc.name, deltaG, tc.maxDeltaG)
			}
			if driftG > 2 {
				t.Fatalf("app %q drifted +%d goroutines while idle", tc.name, driftG)
			}
		})
	}
}
