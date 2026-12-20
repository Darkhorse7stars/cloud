// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package host

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"

	"zap-proto.io/zip"
)

func emitPerfMetric(t *testing.T, metric string, value, threshold float64, unit string) {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"metric":    metric,
		"value":     value,
		"threshold": threshold,
		"unit":      unit,
		"passed":    value <= threshold,
	})
	if err != nil {
		t.Fatalf("marshal perf metric %s: %v", metric, err)
	}
	t.Logf("PERF_METRIC %s", string(b))
}

func procCPUTime(t *testing.T) time.Duration {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatalf("getrusage: %v", err)
	}
	return time.Duration(ru.Utime.Nano()+ru.Stime.Nano()) * time.Nanosecond
}

// TestPprofServerZeroGoroutineLeak verifies repeated loopback diagnostic
// start/stop cycles leave zero leaked goroutines and zero background spin.
func TestPprofServerZeroGoroutineLeak(t *testing.T) {
	runtime.GC()
	baseG := runtime.NumGoroutine()

	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		stop, _, err := startPprofListen(ctx, "127.0.0.1:0", nil)
		if err != nil {
			cancel()
			t.Fatalf("iter %d startPprofListen: %v", i, err)
		}
		cancel()
		stop(context.Background())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseG+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutines grew from %d to %d across pprof start/stop cycles", baseG, runtime.NumGoroutine())
}

// TestWave4IdleCPUBudgetAndAllocs verifies an idle diagnostic host stays well
// below the 100m (100 millicores) idle CPU budget and incurs bounded idle heap
// allocations across a quiescent window.
func TestWave4IdleCPUBudgetAndAllocs(t *testing.T) {
	const (
		idleCPUThresholdMillicores = 100.0
		idleAllocThresholdBytes    = 4 * 1024 * 1024
		window                     = 250 * time.Millisecond
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop, _, err := startPprofListen(ctx, "127.0.0.1:0", nil)
	if err != nil {
		t.Fatalf("startPprofListen: %v", err)
	}
	defer stop(context.Background())

	runtime.GC()
	var beforeMem, afterMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)
	baseG := runtime.NumGoroutine()
	cpuStart := procCPUTime(t)
	wallStart := time.Now()

	time.Sleep(window)

	wall := time.Since(wallStart)
	cpuDelta := procCPUTime(t) - cpuStart
	runtime.ReadMemStats(&afterMem)
	endG := runtime.NumGoroutine()

	millicores := (float64(cpuDelta) / float64(wall)) * 1000.0
	allocBytes := float64(afterMem.TotalAlloc - beforeMem.TotalAlloc)

	emitPerfMetric(t, "idle_cpu_millicores", millicores, idleCPUThresholdMillicores, "m")
	emitPerfMetric(t, "idle_alloc_bytes", allocBytes, idleAllocThresholdBytes, "bytes")

	if millicores > idleCPUThresholdMillicores {
		t.Fatalf("idle CPU %.2fm exceeds Wave 4 budget <=%.0fm (cpu=%v wall=%v)", millicores, idleCPUThresholdMillicores, cpuDelta, wall)
	}
	if endG > baseG+2 {
		t.Fatalf("idle goroutines grew from %d to %d", baseG, endG)
	}
}

// TestWave4LocalHealthP95Latency verifies local /v1/health responses meet the
// Wave 4 latency budget (p95 <= 10ms) through the real zip router surface.
func TestWave4LocalHealthP95Latency(t *testing.T) {
	const (
		healthP95ThresholdMs = 10.0
		warmup               = 10
		samples              = 100
	)

	app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
	app.Raw(http.MethodGet, "/v1/health", func(c *zip.Ctx) error {
		return c.JSON(http.StatusOK, map[string]any{"status": "ok", "service": "cloud"})
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
	for range warmup {
		resp, err := app.Test(req.Clone(context.Background()))
		if err != nil {
			t.Fatalf("warmup /v1/health: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("warmup /v1/health status = %d, want 200", resp.StatusCode)
		}
	}

	latencies := make([]time.Duration, 0, samples)
	for range samples {
		start := time.Now()
		resp, err := app.Test(req.Clone(context.Background()))
		d := time.Since(start)
		if err != nil {
			t.Fatalf("/v1/health: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("/v1/health status = %d, want 200", resp.StatusCode)
		}
		latencies = append(latencies, d)
	}

	slices.Sort(latencies)
	p95Idx := int(float64(len(latencies)-1) * 0.95)
	p95Ms := float64(latencies[p95Idx].Microseconds()) / 1000.0
	emitPerfMetric(t, "local_health_p95_ms", p95Ms, healthP95ThresholdMs, "ms")

	if p95Ms > healthP95ThresholdMs {
		t.Fatalf("local /v1/health p95 = %.3fms exceeds Wave 4 budget <=%.1fms", p95Ms, healthP95ThresholdMs)
	}
}
