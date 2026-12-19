// Copyright 2026 Hanzo AI, Inc. All rights reserved.

package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/plane"
)

// fakeClock is a goroutine-safe deterministic clock for runtime eviction tests.
type fakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{cur: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

// fakeBackend implements pluginBackend with controlled start latency, RSS,
// and an optional onUnload hook so tests can assert eviction invariants.
type fakeBackend struct {
	mu          sync.Mutex
	running     map[string]bool
	disabled    map[string]bool
	rss         map[string]int64
	startDelay  map[string]time.Duration
	startCalls  map[string]int
	reloadCalls map[string]int
	unloadCalls map[string]int
	unloadOrder []string
	onUnload    func(name string)
}

func newFakeBackend(names ...string) *fakeBackend {
	b := &fakeBackend{
		running:     make(map[string]bool, len(names)),
		disabled:    make(map[string]bool, len(names)),
		rss:         make(map[string]int64, len(names)),
		startDelay:  make(map[string]time.Duration, len(names)),
		startCalls:  make(map[string]int, len(names)),
		reloadCalls: make(map[string]int, len(names)),
		unloadCalls: make(map[string]int, len(names)),
	}
	return b
}

func (b *fakeBackend) Start(name string) (string, error) {
	b.mu.Lock()
	if b.disabled[name] {
		b.mu.Unlock()
		return "", fmt.Errorf("zip: Start(%s): unloaded — Reload brings it back", name)
	}
	if b.running[name] {
		b.mu.Unlock()
		return "/tmp/" + name + ".sock", nil
	}
	delay := b.startDelay[name]
	b.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.disabled[name] {
		return "", fmt.Errorf("zip: Start(%s): unloaded — Reload brings it back", name)
	}
	if !b.running[name] {
		b.running[name] = true
		b.startCalls[name]++
	}
	return "/tmp/" + name + ".sock", nil
}

func (b *fakeBackend) Reload(name string, _ zip.Plugin) error {
	b.mu.Lock()
	delay := b.startDelay[name]
	b.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.disabled[name] = false
	b.running[name] = true
	b.reloadCalls[name]++
	return nil
}

func (b *fakeBackend) Unload(name string) error {
	b.mu.Lock()
	hook := b.onUnload
	b.running[name] = false
	b.disabled[name] = true
	b.unloadCalls[name]++
	b.unloadOrder = append(b.unloadOrder, name)
	b.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	return nil
}

func (b *fakeBackend) Plugins() []zip.Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	names := make(map[string]struct{})
	for k := range b.running {
		names[k] = struct{}{}
	}
	for k := range b.rss {
		names[k] = struct{}{}
	}
	out := make([]zip.Status, 0, len(names))
	for name := range names {
		out = append(out, zip.Status{
			Name:     name,
			Running:  b.running[name],
			Disabled: b.disabled[name],
			Source:   "path",
			Usage:    zip.Usage{RSS: b.rss[name]},
		})
	}
	return out
}

func (b *fakeBackend) isRunning(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running[name]
}

// TestRuntimeAdaptiveRetentionTiersAndDecay verifies exact tier transitions
// (Unused -> OneOff 2m -> Occasional 5m -> Regular 15m -> Frequent 60m) and
// sliding-window decay once old hits age out.
func TestRuntimeAdaptiveRetentionTiersAndDecay(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	backend := newFakeBackend("svc")
	apps := []manifest.App{{Name: "svc", Prefixes: []string{"/v1/svc"}}}
	rt := newPluginRuntime(backend, apps, nil, runtimeOptions{
		Warm:      10,
		Now:       clk.Now,
		MemReader: func() (int64, int64, bool) { return 0, 0, false },
	})

	// Never used: stays cold, never initialized.
	snap, _ := rt.Snapshot("svc")
	if snap.Started || snap.Tier != manifest.TierUnused {
		t.Fatalf("unused snap = %+v, want Started=false Tier=unused", snap)
	}
	if n := rt.EvictPass(); n != 0 {
		t.Fatalf("EvictPass on unused = %d, want 0", n)
	}

	// Tier 1: One-off (1 hit -> 2m).
	rel, err := rt.Acquire(context.Background(), "svc", plane.ActivityHTTP)
	if err != nil {
		t.Fatalf("Acquire one-off: %v", err)
	}
	rel()
	snap, _ = rt.Snapshot("svc")
	if snap.Tier != manifest.TierOneOff || snap.RetentionTTL != 2*time.Minute {
		t.Fatalf("1-hit tier = %s (%v), want one-off (2m)", snap.Tier, snap.RetentionTTL)
	}
	clk.Advance(119 * time.Second)
	if n := rt.EvictPass(); n != 0 || !backend.isRunning("svc") {
		t.Fatalf("one-off evicted prematurely at 1m59s (n=%d running=%v)", n, backend.isRunning("svc"))
	}
	clk.Advance(2 * time.Second)
	if n := rt.EvictPass(); n != 1 || backend.isRunning("svc") {
		t.Fatalf("one-off not evicted at 2m01s (n=%d running=%v)", n, backend.isRunning("svc"))
	}

	// Tier 2: Occasional (2 hits -> 5m); also verifies waking after eviction via Reload.
	for range 2 {
		rel, err = rt.Acquire(context.Background(), "svc", plane.ActivityPlane)
		if err != nil {
			t.Fatalf("Acquire occasional: %v", err)
		}
		rel()
	}
	snap, _ = rt.Snapshot("svc")
	if snap.Tier != manifest.TierOccasional || snap.RetentionTTL != 5*time.Minute {
		t.Fatalf("occasional tier = %s (%v), want occasional (5m)", snap.Tier, snap.RetentionTTL)
	}
	clk.Advance(4*time.Minute + 59*time.Second)
	if n := rt.EvictPass(); n != 0 || !backend.isRunning("svc") {
		t.Fatalf("occasional evicted prematurely at 4m59s")
	}
	clk.Advance(2 * time.Second)
	if n := rt.EvictPass(); n != 1 || backend.isRunning("svc") {
		t.Fatalf("occasional not evicted at 5m01s")
	}

	// Tier 3: Regular (5+ hits -> 15m).
	for range 5 {
		rel, err = rt.Acquire(context.Background(), "svc", plane.ActivityHTTP)
		if err != nil {
			t.Fatalf("Acquire regular: %v", err)
		}
		rel()
	}
	snap, _ = rt.Snapshot("svc")
	if snap.Tier != manifest.TierRegular || snap.RetentionTTL != 15*time.Minute {
		t.Fatalf("regular tier = %s (%v), want regular (15m)", snap.Tier, snap.RetentionTTL)
	}
	clk.Advance(14*time.Minute + 59*time.Second)
	if n := rt.EvictPass(); n != 0 || !backend.isRunning("svc") {
		t.Fatalf("regular evicted prematurely at 14m59s")
	}
	clk.Advance(2 * time.Second)
	if n := rt.EvictPass(); n != 1 || backend.isRunning("svc") {
		t.Fatalf("regular not evicted at 15m01s")
	}

	// Tier 4: Frequent (20+ hits -> 60m).
	for range 20 {
		rel, err = rt.Acquire(context.Background(), "svc", plane.ActivityPlane)
		if err != nil {
			t.Fatalf("Acquire frequent: %v", err)
		}
		rel()
	}
	snap, _ = rt.Snapshot("svc")
	if snap.Tier != manifest.TierFrequent || snap.RetentionTTL != 60*time.Minute {
		t.Fatalf("frequent tier = %s (%v), want frequent (60m)", snap.Tier, snap.RetentionTTL)
	}
	clk.Advance(59*time.Minute + 59*time.Second)
	if n := rt.EvictPass(); n != 0 || !backend.isRunning("svc") {
		t.Fatalf("frequent evicted prematurely at 59m59s")
	}
	clk.Advance(2 * time.Second)
	if n := rt.EvictPass(); n != 1 || backend.isRunning("svc") {
		t.Fatalf("frequent not evicted at 60m01s")
	}

	// Decay: once all old hits age past the 60m window, a single new hit starts
	// back at TierOneOff (2m).
	clk.Advance(61 * time.Minute)
	rel, err = rt.Acquire(context.Background(), "svc", plane.ActivityHTTP)
	if err != nil {
		t.Fatalf("Acquire after decay: %v", err)
	}
	rel()
	snap, _ = rt.Snapshot("svc")
	if snap.Tier != manifest.TierOneOff || snap.RetentionTTL != 2*time.Minute {
		t.Fatalf("post-decay tier = %s (%v), want one-off (2m)", snap.Tier, snap.RetentionTTL)
	}
}

// TestRuntimeActiveWireConnectionPinnedAcrossTwoMinuteIdleTier verifies the
// critical lifecycle invariant: an open Wire TCP connection (Kafka/AMQP) holds
// a live refcount pin independently of any keepalive timer, so even under the
// shortest 2m one-off idle tier and with ZERO keepalive ticks, eviction NEVER
// terminates an active connection.
func TestRuntimeActiveWireConnectionPinnedAcrossTwoMinuteIdleTier(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	backend := newFakeBackend("kafka")
	apps := []manifest.App{{Name: "kafka", Prefixes: []string{"/v1/kafka"}, Wire: 9092}}

	var pressureOn atomic.Bool
	rt := newPluginRuntime(backend, apps, nil, runtimeOptions{
		Warm: 10,
		Now:  clk.Now,
		MemReader: func() (int64, int64, bool) {
			if pressureOn.Load() {
				return 950 << 20, 1000 << 20, true
			}
			return 100 << 20, 1000 << 20, true
		},
	})

	wireApp := &lazyApp{sock: filepath.Join(short(t), "k.sock")}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := newDoor("kafka", ln, func(name string) (string, error) {
		if _, err := rt.EnsureRunning(context.Background(), name); err != nil {
			return "", err
		}
		return wireApp.start(name)
	}, luxlog.NewNoOpLogger())
	d.pin = func(name string) func() { return rt.Pin(name, plane.ActivityWire) }
	// Deliberately DO NOT start d.keep() ticker: active pin alone MUST prevent eviction!
	go d.accept()
	t.Cleanup(func() { _ = d.close(nil) })

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	echo(t, conn, "hello-wire")

	// Advance 10 minutes (> 2m one-off tier AND > old 3m45s keepalive) AND turn
	// on 95% memory pressure: active wire connection MUST keep kafka pinned!
	clk.Advance(10 * time.Minute)
	pressureOn.Store(true)
	if n := rt.EvictPass(); n != 0 || !backend.isRunning("kafka") {
		t.Fatalf("active wire connection was evicted! n=%d running=%v", n, backend.isRunning("kafka"))
	}
	snap, _ := rt.Snapshot("kafka")
	if snap.ActiveWire != 1 {
		t.Fatalf("ActiveWire = %d, want 1", snap.ActiveWire)
	}
	// Connection is still live and responsive.
	echo(t, conn, "still-alive")

	// Close the wire connection and wait for relay goroutine to release the pin.
	_ = conn.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		snap, _ = rt.Snapshot("kafka")
		if snap.ActiveWire == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ActiveWire stayed %d after TCP close", snap.ActiveWire)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Once the connection closes, memory pressure reclaims immediately.
	if n := rt.EvictPass(); n != 1 || backend.isRunning("kafka") {
		t.Fatalf("closed wire plugin was not reclaimed under pressure (n=%d running=%v)", n, backend.isRunning("kafka"))
	}
}

// TestRuntimeActiveStreamsAndDurableJobsProtectedFromIdleAndPressure verifies
// active SSE/WebSocket/ZAP streams and active durable Tasks/jobs pin their
// plugins across both idle windows and memory pressure.
func TestRuntimeActiveStreamsAndDurableJobsProtectedFromIdleAndPressure(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	backend := newFakeBackend("stream-svc", "studio", "idle-svc")
	apps := []manifest.App{
		{Name: "stream-svc", Prefixes: []string{"/v1/stream"}},
		{Name: "studio", Prefixes: []string{"/v1/studio"}},
		{Name: "idle-svc", Prefixes: []string{"/v1/idle"}},
	}
	var pressureOn atomic.Bool
	rt := newPluginRuntime(backend, apps, nil, runtimeOptions{
		Warm: 10,
		Now:  clk.Now,
		MemReader: func() (int64, int64, bool) {
			if pressureOn.Load() {
				return 950 << 20, 1000 << 20, true // 95% memory pressure
			}
			return 100 << 20, 1000 << 20, true
		},
	})
	unreg := rt.InstallHook()
	defer unreg()

	// Start all three plugins under normal memory.
	for _, name := range []string{"stream-svc", "studio", "idle-svc"} {
		if _, err := rt.EnsureRunning(context.Background(), name); err != nil {
			t.Fatalf("EnsureRunning(%s): %v", name, err)
		}
	}

	// Pin stream-svc via TrackStream and studio via TrackJob (through unified hook).
	endStream := plane.TrackStream(context.Background(), "stream-svc")
	endJob := plane.TrackJob(context.Background(), "studio")

	// Advance 2 hours (past max 60m tier) under 95% memory pressure.
	clk.Advance(2 * time.Hour)
	pressureOn.Store(true)
	if n := rt.EvictPass(); n != 1 {
		t.Fatalf("EvictPass reclaimed %d plugins, want 1 (idle-svc only)", n)
	}
	if backend.isRunning("idle-svc") {
		t.Fatal("idle-svc should have been evicted")
	}
	if !backend.isRunning("stream-svc") {
		t.Fatal("stream-svc was evicted while stream was active")
	}
	if !backend.isRunning("studio") {
		t.Fatal("studio was evicted while durable job was active")
	}

	// Release both pins -> next sweep reclaims them immediately under pressure.
	endStream()
	endJob()
	if n := rt.EvictPass(); n != 2 {
		t.Fatalf("EvictPass after release reclaimed %d, want 2", n)
	}
	if backend.isRunning("stream-svc") || backend.isRunning("studio") {
		t.Fatal("released plugins should have been reclaimed")
	}
}

// TestRuntimeMemoryPressureWeightedLRUProtectsVitalAndActive verifies immediate
// weighted-LRU reclamation under memory pressure: heavier/colder/faster-restart
// inactive plugins are reclaimed first, reclamation stops once target headroom
// is restored, and Vital, Pinned, and active plugins are never touched.
func TestRuntimeMemoryPressureWeightedLRUProtectsVitalAndActive(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	backend := newFakeBackend("ai", "kms", "active", "heavy-cold", "light-hot", "slow-start")
	backend.rss["ai"] = 300 << 20
	backend.rss["kms"] = 100 << 20
	backend.rss["active"] = 250 << 20
	backend.rss["heavy-cold"] = 400 << 20
	backend.rss["light-hot"] = 50 << 20
	backend.rss["slow-start"] = 80 << 20

	apps := []manifest.App{
		{Name: "ai", Prefixes: []string{"/v1"}, Vital: true},
		{Name: "kms", Prefixes: []string{"/v1/kms"}, Eager: true},
		{Name: "active", Prefixes: []string{"/v1/active"}},
		{Name: "heavy-cold", Prefixes: []string{"/v1/heavy"}},
		{Name: "light-hot", Prefixes: []string{"/v1/light"}},
		{Name: "slow-start", Prefixes: []string{"/v1/slow"}},
	}

	// Budget = 1000 MiB, pressure at 80% (800 MiB), target at 70% (700 MiB).
	// Start under normal memory (200 MiB), then raise pressure to 900 MiB:
	// reclaiming heavy-cold (400 MiB) drops est usage to 500 MiB (< 700 MiB
	// target), so light-hot and slow-start are preserved!
	var usedBytes atomic.Int64
	usedBytes.Store(200 << 20)
	const budgetBytes = int64(1000 << 20)
	rt := newPluginRuntime(backend, apps, nil, runtimeOptions{
		Warm:          10,
		PressureRatio: 0.80,
		TargetRatio:   0.70,
		Now:           clk.Now,
		MemReader: func() (int64, int64, bool) {
			return usedBytes.Load(), budgetBytes, true
		},
	})

	for _, a := range apps {
		if _, err := rt.EnsureRunning(context.Background(), a.Name); err != nil {
			t.Fatalf("EnsureRunning(%s): %v", a.Name, err)
		}
	}
	// Make light-hot frequently accessed, slow-start have high restart latency,
	// and active have an active plane call.
	for range 25 {
		rel, _ := rt.Acquire(context.Background(), "light-hot", plane.ActivityHTTP)
		rel()
	}
	rt.plugins["slow-start"].mu.Lock()
	rt.plugins["slow-start"].restartLatency = 8 * time.Second
	rt.plugins["slow-start"].mu.Unlock()
	relActive, err := rt.Acquire(context.Background(), "active", plane.ActivityPlane)
	if err != nil {
		t.Fatal(err)
	}
	defer relActive()

	// All idle for 30s (below 2m one-off tier), then trigger 90% memory pressure.
	clk.Advance(30 * time.Second)
	usedBytes.Store(900 << 20)
	if n := rt.EvictPass(); n != 1 {
		t.Fatalf("EvictPass under pressure evicted %d plugins, want 1 (heavy-cold)", n)
	}
	if backend.isRunning("heavy-cold") {
		t.Fatal("heavy-cold should have been evicted first under memory pressure")
	}
	for _, keep := range []string{"ai", "kms", "active", "light-hot", "slow-start"} {
		if !backend.isRunning(keep) {
			t.Fatalf("%s should NOT have been evicted", keep)
		}
	}

	// Extreme 99% pressure: reclaims remaining inactive plugins (light-hot, slow-start),
	// but NEVER touches Vital (ai), Pinned (kms), or active!
	usedBytes.Store(990 << 20)
	if n := rt.EvictPass(); n != 2 {
		t.Fatalf("extreme pressure evicted %d plugins, want 2", n)
	}
	for _, protected := range []string{"ai", "kms", "active"} {
		if !backend.isRunning(protected) {
			t.Fatalf("protected plugin %s was evicted under extreme pressure!", protected)
		}
	}
}

// TestRuntimeSingleFlightColdStartAndGracefulDrain verifies that concurrent
// callers trigger exactly one cold start, DrainAndEvict waits for in-flight
// work (aborting cleanly on deadline without killing work), and host Drain
// waits for all in-flight HTTP/plane/job work before shutdown.
func TestRuntimeSingleFlightColdStartAndGracefulDrain(t *testing.T) {
	backend := newFakeBackend("cold")
	backend.startDelay["cold"] = 60 * time.Millisecond
	apps := []manifest.App{{Name: "cold", Prefixes: []string{"/v1/cold"}}}
	rt := newPluginRuntime(backend, apps, nil, runtimeOptions{
		Warm:      10,
		MemReader: func() (int64, int64, bool) { return 0, 0, false },
	})

	// 1. Single-flight cold start across 32 concurrent callers.
	const callers = 32
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := rt.Acquire(context.Background(), "cold", plane.ActivityPlane)
			if err != nil {
				errs <- err
				return
			}
			rel()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Acquire error: %v", err)
	}
	backend.mu.Lock()
	starts := backend.startCalls["cold"]
	backend.mu.Unlock()
	if starts != 1 {
		t.Fatalf("cold start count = %d across %d concurrent callers, want 1 (single-flight)", starts, callers)
	}

	// 2. Graceful drain on eviction: aborts if work doesn't finish before timeout.
	rel, err := rt.Acquire(context.Background(), "cold", plane.ActivityPlane)
	if err != nil {
		t.Fatal(err)
	}
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelShort()
	if err := rt.DrainAndEvict(shortCtx, "cold", "test_timeout"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DrainAndEvict with active work = %v, want context.DeadlineExceeded", err)
	}
	if !backend.isRunning("cold") {
		t.Fatal("DrainAndEvict stopped plugin despite active work timing out")
	}

	// 3. Release work while DrainAndEvict is waiting -> completes cleanly.
	doneDrain := make(chan error, 1)
	go func() {
		doneDrain <- rt.DrainAndEvict(context.Background(), "cold", "test_graceful")
	}()
	time.Sleep(30 * time.Millisecond)
	if !backend.isRunning("cold") {
		t.Fatal("plugin stopped before in-flight work released")
	}
	rel()
	if err := <-doneDrain; err != nil {
		t.Fatalf("DrainAndEvict after release: %v", err)
	}
	if backend.isRunning("cold") {
		t.Fatal("plugin still running after DrainAndEvict completed")
	}

	// 4. Host Drain waits for in-flight jobs before returning.
	relJob, err := rt.Acquire(context.Background(), "cold", plane.ActivityJob)
	if err != nil {
		t.Fatal(err)
	}
	hostDrainDone := make(chan error, 1)
	go func() {
		hostDrainDone <- rt.Drain(context.Background())
	}()
	select {
	case err := <-hostDrainDone:
		t.Fatalf("Drain returned early while job was active: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	relJob()
	select {
	case err := <-hostDrainDone:
		if err != nil {
			t.Fatalf("Drain after job release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Drain hung after job released")
	}
}

// TestRuntimePlaneCallKeepsPluginAliveAndPreventsMidCallEviction exercises the
// full real cross-process wire: real *zip.App + real re-exec child plugin +
// real /host/start + real /host/activity unix socket + real plane.Call!
func TestRuntimePlaneCallKeepsPluginAliveAndPreventsMidCallEviction(t *testing.T) {
	const name = "sleepy"
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	plane.Unbind()
	t.Cleanup(plane.Unbind)
	cloud.ResetPlane()

	clk := newFakeClock(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	app := zip.New(zip.Config{AppName: "cloud", Logger: luxlog.NewNoOpLogger()})
	leaf, err := zip.Load(zip.Plugin{
		Name: name, Path: os.Args[0], Lazy: true, IdleAfter: 0,
		Env:   []string{wakeChildEnv + "=" + name, "ZIP_RUNTIME_DIR=" + os.Getenv("ZIP_RUNTIME_DIR")},
		Start: 60 * time.Second,
	}, "/v1/"+name)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	app.Use(leaf)
	t.Cleanup(func() { _ = app.Shutdown() })

	rt := newPluginRuntime(app, []manifest.App{{Name: name, Prefixes: []string{"/v1/" + name}}}, nil, runtimeOptions{
		Warm:      10,
		Now:       clk.Now,
		MemReader: func() (int64, int64, bool) { return 100 << 20, 1000 << 20, true },
	})
	// Deliberately DO NOT install the in-process hook so plane.Call exercises the
	// actual cross-process unix socket POST /host/activity endpoint!
	serveWakeWithRuntime(app, client.Use(app, manifest.MCPPath, routed([]string{name}), locateWithRuntime(app, nil, rt)), nil, rt)
	waitFor(t, zip.SocketPath(plane.HostApp))

	// 1. Cold wake via plane.Call.
	out, err := plane.Call[struct{}, plane.Started](context.Background(), name, "wake_alive", &struct{}{})
	if err != nil || out == nil || out.Addr != name {
		t.Fatalf("initial plane.Call failed: out=%+v err=%v", out, err)
	}

	// 2. Start a slow plane.Call (250ms) and hammer EvictPass mid-call after
	//    advancing clock past the 2m one-off tier: eviction MUST be blocked!
	callDone := make(chan error, 1)
	go func() {
		_, err := plane.Call[struct{}, plane.Started](context.Background(), name, "wake_slow", &struct{}{})
		callDone <- err
	}()

	// Wait until host observes PlaneInFlight == 1 over /host/activity.
	deadline := time.Now().Add(2 * time.Second)
	for {
		snap, _ := rt.Snapshot(name)
		if snap.PlaneInFlight >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("host never observed PlaneInFlight >= 1 over /host/activity (snap=%+v)", snap)
		}
		time.Sleep(5 * time.Millisecond)
	}

	clk.Advance(10 * time.Minute)
	if n := rt.EvictPass(); n != 0 {
		t.Fatalf("EvictPass evicted %d plugins mid-plane.Call!", n)
	}

	if err := <-callDone; err != nil {
		t.Fatalf("slow plane.Call failed mid-flight: %v", err)
	}

	// 3. After completion, PlaneInFlight drops back to 0 and idle eviction succeeds.
	snap, _ := rt.Snapshot(name)
	if snap.PlaneInFlight != 0 {
		t.Fatalf("PlaneInFlight after call = %d, want 0", snap.PlaneInFlight)
	}
	clk.Advance(10 * time.Minute)
	if n := rt.EvictPass(); n != 1 {
		t.Fatalf("EvictPass after idle = %d, want 1", n)
	}

	// Wait briefly for zip's async Unload to stop the child before waking again.
	for range 200 {
		if up, _ := plane.Listening(zip.SocketPath(name)); !up {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 4. Subsequent plane.Call transparently wakes the evicted child via /host/start.
	out, err = plane.Call[struct{}, plane.Started](context.Background(), name, "wake_alive", &struct{}{})
	if err != nil || out == nil || out.Addr != name {
		t.Fatalf("post-eviction plane.Call wake failed: out=%+v err=%v", out, err)
	}
}

// TestRuntimeConcurrentAcquireEvictAndCancellationRace hammers concurrent
// Acquire, mid-flight cancellation, wire/stream/job pinning, EvictPass, and
// DrainAndEvict under -race to verify zero races, zero mid-call evictions, and
// zero refcount leaks.
func TestRuntimeConcurrentAcquireEvictAndCancellationRace(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	apps := []manifest.App{
		{Name: "alpha", Prefixes: []string{"/v1/alpha"}},
		{Name: "beta", Prefixes: []string{"/v1/beta"}},
		{Name: "gamma", Prefixes: []string{"/v1/gamma"}},
	}
	backend := newFakeBackend("alpha", "beta", "gamma")
	backend.startDelay["alpha"] = 2 * time.Millisecond
	backend.startDelay["beta"] = 2 * time.Millisecond
	backend.startDelay["gamma"] = 2 * time.Millisecond

	var rt *pluginRuntime
	var midFlightViolation atomic.Int64
	backend.onUnload = func(name string) {
		if snap, ok := rt.Snapshot(name); ok && snap.ActiveTotal > 0 {
			midFlightViolation.Add(1)
		}
	}

	rt = newPluginRuntime(backend, apps, nil, runtimeOptions{
		Warm: 2,
		Now:  clk.Now,
		MemReader: func() (int64, int64, bool) {
			return 900 << 20, 1000 << 20, true
		},
	})
	stopReaper := rt.StartReaper(2 * time.Millisecond)
	defer stopReaper()

	var wg sync.WaitGroup
	names := []string{"alpha", "beta", "gamma"}

	// 12 worker goroutines hammering Acquire, cancellation, Pin, and RecordActivity.
	for w := range 12 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 30 {
				name := names[(id+i)%len(names)]
				ctx, cancel := context.WithCancel(context.Background())
				if i%5 == 0 {
					// Cancel concurrently mid-flight to test race-free cleanup.
					go func() {
						time.Sleep(time.Millisecond)
						cancel()
					}()
				}
				switch i % 4 {
				case 0:
					if rel, err := rt.Acquire(ctx, name, plane.ActivityPlane); err == nil {
						time.Sleep(time.Millisecond)
						rel()
					}
				case 1:
					rel := rt.Pin(name, plane.ActivityWire)
					time.Sleep(time.Millisecond)
					rel()
				case 2:
					rel := rt.Pin(name, plane.ActivityStream)
					time.Sleep(time.Millisecond)
					rel()
				case 3:
					rt.RecordActivity(plane.ActivityIn{App: name, Kind: plane.ActivityJob, Delta: 1})
					time.Sleep(time.Millisecond)
					rt.RecordActivity(plane.ActivityIn{App: name, Kind: plane.ActivityJob, Delta: -1})
				}
				cancel()
			}
		}(w)
	}

	// 3 concurrent evictor goroutines advancing the clock and calling EvictPass / DrainAndEvict.
	for e := range 3 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				clk.Advance(3 * time.Minute)
				rt.EvictPass()
				dctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
				_ = rt.DrainAndEvict(dctx, names[(id+i)%len(names)], "stress")
				cancel()
			}
		}(e)
	}

	wg.Wait()
	stopReaper()

	if v := midFlightViolation.Load(); v != 0 {
		t.Fatalf("detected %d evictions while plugin had ActiveTotal > 0", v)
	}
	for _, name := range names {
		snap, _ := rt.Snapshot(name)
		if snap.ActiveTotal != 0 {
			t.Fatalf("plugin %s leaked active refcount: %+v", name, snap)
		}
	}
}

func TestRuntimePostEvictionEnsureRunningRefreshesIdleTimer(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC))
	apps := []manifest.App{{Name: "worker", Prefixes: []string{"/v1/worker"}}}
	backend := newFakeBackend("worker")
	rt := newPluginRuntime(backend, apps, nil, runtimeOptions{
		Warm: 8,
		Now:  clk.Now,
	})

	if _, err := rt.EnsureRunning(context.Background(), "worker"); err != nil {
		t.Fatalf("initial EnsureRunning: %v", err)
	}
	clk.Advance(manifest.IdleOneOff + time.Second)
	if n := rt.EvictPass(); n != 1 {
		t.Fatalf("expected worker evicted after IdleOneOff, got %d", n)
	}

	// Restart later via EnsureRunning (e.g. /host/start); lastActivity must refresh
	// so the very next reaper pass does not immediately re-evict the freshly started worker.
	clk.Advance(10 * time.Minute)
	if _, err := rt.EnsureRunning(context.Background(), "worker"); err != nil {
		t.Fatalf("post-eviction EnsureRunning: %v", err)
	}
	clk.Advance(30 * time.Second)
	if n := rt.EvictPass(); n != 0 {
		t.Fatalf("freshly restarted worker was evicted after 30s (want 0, got %d)", n)
	}
	// Once IdleOneOff elapses from restart time, it must be reclaimed cleanly.
	clk.Advance(manifest.IdleOneOff)
	if n := rt.EvictPass(); n != 1 {
		t.Fatalf("expected restarted worker evicted after IdleOneOff, got %d", n)
	}
}
