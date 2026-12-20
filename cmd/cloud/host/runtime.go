// Copyright 2026 Hanzo AI, Inc. All rights reserved.

package host

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/plane"
)

// pluginBackend is the process-lifecycle surface satisfied by *zip.App.
type pluginBackend interface {
	Start(name string) (string, error)
	Reload(name string, to zip.Plugin) error
	Unload(name string) error
	Plugins() []zip.Status
}

// memoryReader reports current container/host memory usage and budget in bytes.
type memoryReader func() (usedBytes, budgetBytes int64, ok bool)

// pluginSnapshot captures one plugin's live accounting state for inspection
// and deterministic testing.
type pluginSnapshot struct {
	Name           string
	Pinned         bool
	Vital          bool
	Embedded       bool
	Started        bool
	Evicted        bool
	HTTPInFlight   int64
	PlaneInFlight  int64
	ActiveStreams  int64
	ActiveWire     int64
	ActiveJobs     int64
	ActiveTotal    int64
	RecentHits     int
	Tier           manifest.RetentionTier
	RetentionTTL   time.Duration
	LastActivity   time.Time
	RestartLatency time.Duration
	LastRSS        int64
	Evictions      int64
}

type pluginState struct {
	name     string
	pinned   bool
	vital    bool
	embedded bool

	// initMu serializes cold start, reload, and eviction transitions for this
	// plugin (single-flight initialization + race-free eviction).
	initMu sync.Mutex

	// mu is a leaf lock protecting activity counters, sliding hit history,
	// eviction flags, and drain notifications. Never call backend methods or
	// acquire another lock while holding mu.
	mu             sync.Mutex
	started        bool
	booting        bool
	evicted        bool
	evicting       bool
	httpInFlight   int64
	planeInFlight  int64
	activeStreams  int64
	activeWire     int64
	activeJobs     int64
	lastActivity   time.Time
	hits           []time.Time
	restartLatency time.Duration
	lastRSS        int64
	lastPID        int
	evictions      int64
	drainCh        chan struct{}
	hostDrainCh    chan struct{}
}

func (s *pluginState) evictableLocked() bool {
	return !s.vital && !s.pinned && !s.embedded && s.started && !s.evicted
}

func (s *pluginState) activeCountLocked() int64 {
	return s.httpInFlight + s.planeInFlight + s.activeStreams + s.activeWire + s.activeJobs
}

func (s *pluginState) drainableCountLocked() int64 {
	return s.httpInFlight + s.planeInFlight + s.activeJobs
}

func (s *pluginState) addActiveLocked(kind plane.ActivityKind, delta int64) int64 {
	clamp := func(v *int64) {
		*v += delta
		if *v < 0 {
			*v = 0
		}
	}
	switch kind {
	case plane.ActivityHTTP:
		clamp(&s.httpInFlight)
	case plane.ActivityPlane:
		clamp(&s.planeInFlight)
	case plane.ActivityStream:
		clamp(&s.activeStreams)
	case plane.ActivityWire:
		clamp(&s.activeWire)
	case plane.ActivityJob:
		clamp(&s.activeJobs)
	default:
		clamp(&s.planeInFlight)
	}
	s.notifyDrainsLocked()
	return s.activeCountLocked()
}

// Host shutdown waits for requests and jobs. Eviction also waits for open
// wires and streams. Notify each waiter only when its predicate is satisfied.
func (s *pluginState) notifyDrainsLocked() {
	if s.hostDrainCh != nil && s.drainableCountLocked() == 0 {
		close(s.hostDrainCh)
		s.hostDrainCh = nil
	}
	if s.drainCh != nil && s.activeCountLocked() == 0 {
		close(s.drainCh)
		s.drainCh = nil
	}
}

func (s *pluginState) drainWaitLocked() <-chan struct{} {
	if s.drainCh == nil {
		s.drainCh = make(chan struct{})
	}
	return s.drainCh
}

const maxTrackedHits = 64

func (s *pluginState) pruneHitsLocked(now time.Time) {
	cutoff := now.Add(-manifest.RetentionWindow)
	idx := 0
	for idx < len(s.hits) && s.hits[idx].Before(cutoff) {
		idx++
	}
	if idx > 0 {
		copy(s.hits, s.hits[idx:])
		s.hits = s.hits[:len(s.hits)-idx]
	}
}

func (s *pluginState) recordHitLocked(now time.Time) {
	s.pruneHitsLocked(now)
	if len(s.hits) >= maxTrackedHits {
		// Retain the most recent window samples without unbounded growth.
		copy(s.hits, s.hits[1:])
		s.hits[len(s.hits)-1] = now
		return
	}
	s.hits = append(s.hits, now)
}

func (s *pluginState) retentionLocked(now time.Time) (manifest.RetentionTier, time.Duration, int) {
	s.pruneHitsLocked(now)
	hits := len(s.hits)
	if hits == 0 && s.started {
		// Started directly (e.g. cold boot or first start before a hit was recorded)
		// falls into the one-off retention tier until repeat traffic promotes it.
		return manifest.TierOneOff, manifest.IdleOneOff, 1
	}
	tier, ttl := manifest.ClassifyRetention(hits)
	return tier, ttl, hits
}

type prefixRoute struct {
	prefix string
	app    string
}

// pluginRuntime is the host's unified capability lifecycle controller. It tracks
// activity across every execution path (HTTP, internal ZAP plane calls, streams,
// wire connections, and durable jobs), enforces single-flight initialization,
// manages adaptive idle retention tiers (2m/5m/15m/60m), reclaims inactive
// plugins immediately under memory pressure via weighted LRU, and drains
// in-flight work gracefully before stopping any process.
type pluginRuntime struct {
	backend       pluginBackend
	log           luxlog.Logger
	warm          int
	pressureRatio float64
	targetRatio   float64
	now           func() time.Time
	memReader     memoryReader

	plugins map[string]*pluginState
	routes  []prefixRoute
}

type runtimeOptions struct {
	Warm          int
	PressureRatio float64
	TargetRatio   float64
	Now           func() time.Time
	MemReader     memoryReader
	Logger        luxlog.Logger
}

func newPluginRuntime(backend pluginBackend, apps []manifest.App, embedded map[string]bool, opts runtimeOptions) *pluginRuntime {
	warm := opts.Warm
	if warm <= 0 {
		warm = manifest.Warm()
	}
	pressureRatio := opts.PressureRatio
	if pressureRatio <= 0 || pressureRatio > 1 {
		pressureRatio = configuredPressureRatio()
	}
	targetRatio := opts.TargetRatio
	if targetRatio <= 0 || targetRatio >= pressureRatio {
		targetRatio = min(manifest.DefaultMemoryTargetRatio, pressureRatio-0.05)
		if targetRatio <= 0 {
			targetRatio = pressureRatio * 0.85
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	log := opts.Logger
	if log == nil {
		log = luxlog.NewNoOpLogger()
	}

	rt := &pluginRuntime{
		backend:       backend,
		log:           log,
		warm:          warm,
		pressureRatio: pressureRatio,
		targetRatio:   targetRatio,
		now:           nowFn,
		plugins:       make(map[string]*pluginState, len(apps)),
	}
	if opts.MemReader != nil {
		rt.memReader = opts.MemReader
	} else {
		rt.memReader = rt.defaultMemoryUsage
	}

	for _, a := range apps {
		if a.Coresident {
			continue
		}
		isEmbedded := embedded[a.Name]
		rt.plugins[a.Name] = &pluginState{
			name:     a.Name,
			pinned:   a.Pinned(),
			vital:    a.Vital,
			embedded: isEmbedded,
			started:  isEmbedded,
		}
		if !isEmbedded {
			for _, pre := range a.Prefixes {
				if pre != "" {
					rt.routes = append(rt.routes, prefixRoute{prefix: pre, app: a.Name})
				}
			}
		}
	}
	// Longest prefix first so deeper static prefixes always match before /v1.
	slices.SortFunc(rt.routes, func(a, b prefixRoute) int {
		if d := cmp.Compare(len(b.prefix), len(a.prefix)); d != 0 {
			return d
		}
		return cmp.Compare(a.prefix, b.prefix)
	})
	return rt
}

func configuredPressureRatio() float64 {
	raw := strings.TrimSpace(os.Getenv("CLOUD_MEMORY_PRESSURE_RATIO"))
	if raw == "" {
		return manifest.DefaultMemoryPressureRatio
	}
	if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0.50 && v <= 0.98 {
		return v
	}
	return manifest.DefaultMemoryPressureRatio
}

// InstallHook registers this runtime as the in-process plane activity hook so
// host-local plane.Call, TrackStream, and TrackJob calls account directly with
// zero unix-socket overhead.
func (rt *pluginRuntime) InstallHook() func() {
	return plane.RegisterActivityHook(rt.RecordActivity)
}

// routeOwner maps a canonical request path to its owning out-of-process plugin,
// skipping host-owned endpoints so probes and discovery never wake lazy plugins.
func (rt *pluginRuntime) routeOwner(path string) string {
	if isHostPath(path) {
		return ""
	}
	for _, r := range rt.routes {
		if matchesPrefix(path, r.prefix) {
			return r.app
		}
	}
	return ""
}

func matchesPrefix(path, prefix string) bool {
	if strings.Contains(prefix, ":") {
		// Parameterized prefix such as /:org/.well-known/jwks
		pSegs := strings.Split(strings.Trim(path, "/"), "/")
		rSegs := strings.Split(strings.Trim(prefix, "/"), "/")
		if len(pSegs) < len(rSegs) {
			return false
		}
		for i, seg := range rSegs {
			if strings.HasPrefix(seg, ":") {
				if pSegs[i] == "" {
					return false
				}
				continue
			}
			if pSegs[i] != seg {
				return false
			}
		}
		return true
	}
	if path == prefix {
		return true
	}
	if strings.HasPrefix(path, prefix) {
		return strings.HasSuffix(prefix, "/") || path[len(prefix)] == '/'
	}
	return false
}

// Middleware tracks every host-routed HTTP/SSE/WebSocket request against the
// owning plugin, wakes runtime-evicted plugins single-flightedly, and pins the
// plugin while the request executes.
func (rt *pluginRuntime) Middleware() zip.Handler {
	return func(c *zip.Ctx) error {
		name := rt.routeOwner(c.Path())
		if name == "" {
			return c.Next()
		}
		kind := plane.ActivityHTTP
		if isHostStreamRequest(c) {
			kind = plane.ActivityStream
		}
		release, err := rt.Acquire(c.Context(), name, kind)
		if err != nil {
			// Preserve zip's honest 503 semantics when a lazy child fails to
			// start or was deliberately unloaded by an operator.
			return zip.Errorf(503, "mount %s: no instance running", name)
		}
		defer release()
		return c.Next()
	}
}

func isHostStreamRequest(c *zip.Ctx) bool {
	if c == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(c.Header("Upgrade")), "websocket") ||
		strings.Contains(strings.ToLower(c.Header("Connection")), "upgrade") {
		return true
	}
	return strings.Contains(strings.ToLower(c.Header("Accept")), "text/event-stream")
}

// EnsureRunning brings a cold or runtime-evicted plugin up via single-flight
// initialization. Deliberately operator-unloaded plugins stay down.
func (rt *pluginRuntime) EnsureRunning(ctx context.Context, name string) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	st, ok := rt.plugins[name]
	if !ok {
		return rt.backend.Start(name)
	}
	if st.embedded {
		return zip.SocketPath(name), nil
	}

	// Fast path: already started and not evicted/evicting.
	st.mu.Lock()
	fastReady := st.started && !st.evicted && !st.evicting
	st.mu.Unlock()
	if fastReady {
		return rt.backend.Start(name)
	}

	// Single-flight cold start / post-eviction reload.
	st.initMu.Lock()
	defer st.initMu.Unlock()

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}

	st.mu.Lock()
	if st.started && !st.evicted {
		st.mu.Unlock()
		return rt.backend.Start(name)
	}
	wasEvicted := st.evicted
	st.mu.Unlock()

	// Enforce Warm ceiling and memory pressure BEFORE spawning another child.
	rt.makeRoomFor(name)

	st.mu.Lock()
	st.booting = true
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		st.booting = false
		st.mu.Unlock()
	}()

	startTime := rt.now()
	if wasEvicted {
		if err := rt.backend.Reload(name, zip.Plugin{}); err != nil {
			return "", err
		}
	}
	addr, err := rt.backend.Start(name)
	if err != nil {
		return "", err
	}
	elapsed := rt.now().Sub(startTime)
	if elapsed < 0 {
		elapsed = 0
	}
	now := rt.now()

	st.mu.Lock()
	st.started = true
	st.evicted = false
	st.restartLatency = elapsed
	if st.lastActivity.IsZero() || wasEvicted {
		st.lastActivity = now
	}
	st.mu.Unlock()
	return addr, nil
}

// Acquire ensures name is running and pins it for kind until the returned
// release function is called. Linearizable against concurrent eviction and safe
// under context cancellation.
func (rt *pluginRuntime) Acquire(ctx context.Context, name string, kind plane.ActivityKind) (func(), error) {
	st, ok := rt.plugins[name]
	if !ok {
		if _, err := rt.backend.Start(name); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	if st.embedded {
		return rt.Pin(name, kind), nil
	}

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		now := rt.now()
		st.mu.Lock()
		if st.started && !st.evicted && !st.evicting {
			st.recordHitLocked(now)
			st.addActiveLocked(kind, 1)
			st.lastActivity = now
			st.mu.Unlock()
			return rt.releaseFunc(st, kind), nil
		}
		st.mu.Unlock()

		if _, err := rt.EnsureRunning(ctx, name); err != nil {
			return nil, err
		}
	}
}

// Pin increments the active reference count for kind immediately (independently
// of timers or start state) and returns an idempotent release function. Used by
// Wire TCP connections, active streams, and durable jobs so active work prevents
// eviction regardless of how short the idle tier is.
//
// If an eviction is mid-stop (st.evicting), Pin waits on st.initMu until the
// unload finishes so ActiveTotal remains strictly zero across backend.Unload.
func (rt *pluginRuntime) Pin(name string, kind plane.ActivityKind) func() {
	st, ok := rt.plugins[name]
	if !ok {
		return func() {}
	}
	for {
		st.mu.Lock()
		if !st.evicting {
			now := rt.now()
			st.recordHitLocked(now)
			st.addActiveLocked(kind, 1)
			st.lastActivity = now
			st.mu.Unlock()
			return rt.releaseFunc(st, kind)
		}
		st.mu.Unlock()
		st.initMu.Lock()
		st.initMu.Unlock()
	}
}

func (rt *pluginRuntime) releaseFunc(st *pluginState, kind plane.ActivityKind) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			now := rt.now()
			st.mu.Lock()
			st.addActiveLocked(kind, -1)
			st.lastActivity = now
			st.mu.Unlock()
		})
	}
}

// RecordActivity processes a unified activity event from in-process hooks or
// the remote /host/activity plane endpoint.
//
// Positive deltas (begin) wait if an eviction is mid-stop so ActiveTotal is
// strictly zero across backend.Unload and NeedsWake accurately triggers a
// post-eviction wake. Negative deltas (end) never block on initMu so
// DrainAndEvict can always drain without deadlocking.
func (rt *pluginRuntime) RecordActivity(in plane.ActivityIn) plane.ActivityAck {
	st, ok := rt.plugins[in.App]
	if !ok {
		return plane.ActivityAck{Known: false}
	}
	if in.Delta > 0 {
		for {
			st.mu.Lock()
			if !st.evicting {
				now := rt.now()
				st.recordHitLocked(now)
				st.addActiveLocked(in.Kind, int64(in.Delta))
				st.lastActivity = now
				running := st.embedded || (st.started && !st.evicted)
				needsWake := !st.embedded && (!st.started || st.evicted)
				active := st.activeCountLocked()
				st.mu.Unlock()
				return plane.ActivityAck{
					Known:     true,
					Running:   running,
					NeedsWake: needsWake,
					Active:    active,
				}
			}
			st.mu.Unlock()
			st.initMu.Lock()
			st.initMu.Unlock()
		}
	}

	now := rt.now()
	st.mu.Lock()
	defer st.mu.Unlock()

	if in.Delta == 0 {
		st.recordHitLocked(now)
	} else {
		st.addActiveLocked(in.Kind, int64(in.Delta))
	}
	st.lastActivity = now

	running := st.embedded || (st.started && !st.evicted && !st.evicting)
	needsWake := !st.embedded && (!st.started || st.evicted || st.evicting)
	return plane.ActivityAck{
		Known:     true,
		Running:   running,
		NeedsWake: needsWake,
		Active:    st.activeCountLocked(),
	}
}

// Booting returns the names of out-of-process plugins currently inside a
// cold start or post-eviction reload. Used by session peer identification to
// disambiguate booting children when multiple plugins share one executable.
func (rt *pluginRuntime) Booting() []string {
	if rt == nil {
		return nil
	}
	var out []string
	for name, st := range rt.plugins {
		st.mu.Lock()
		b := st.booting
		st.mu.Unlock()
		if b {
			out = append(out, name)
		}
	}
	return out
}

// Snapshot returns a point-in-time view of one plugin's runtime accounting.
func (rt *pluginRuntime) Snapshot(name string) (pluginSnapshot, bool) {
	st, ok := rt.plugins[name]
	if !ok {
		return pluginSnapshot{}, false
	}
	now := rt.now()
	st.mu.Lock()
	defer st.mu.Unlock()
	tier, ttl, hits := st.retentionLocked(now)
	return pluginSnapshot{
		Name:           st.name,
		Pinned:         st.pinned,
		Vital:          st.vital,
		Embedded:       st.embedded,
		Started:        st.started,
		Evicted:        st.evicted,
		HTTPInFlight:   st.httpInFlight,
		PlaneInFlight:  st.planeInFlight,
		ActiveStreams:  st.activeStreams,
		ActiveWire:     st.activeWire,
		ActiveJobs:     st.activeJobs,
		ActiveTotal:    st.activeCountLocked(),
		RecentHits:     hits,
		Tier:           tier,
		RetentionTTL:   ttl,
		LastActivity:   st.lastActivity,
		RestartLatency: st.restartLatency,
		LastRSS:        st.lastRSS,
		Evictions:      st.evictions,
	}, true
}

// syncFromBackend refreshes live RSS, PID, and running state from zip.Plugins()
// and returns the count of running out-of-process children.
func (rt *pluginRuntime) syncFromBackend() int {
	if rt.backend == nil {
		return 0
	}
	now := rt.now()
	live := 0
	for _, s := range rt.backend.Plugins() {
		if s.Running && s.Source != "remote" {
			live++
		}
		st, ok := rt.plugins[s.Name]
		if !ok || st.embedded {
			continue
		}
		st.mu.Lock()
		if s.Running {
			if !st.started {
				st.started = true
				if st.lastActivity.IsZero() {
					st.lastActivity = now
				}
			}
			if s.Usage.RSS > 0 {
				st.lastRSS = s.Usage.RSS
			}
			// If a child PID crashed and was replaced by zip's supervisor, drop
			// any stale child-reported stream/job refs owned by the dead PID.
			if st.lastPID != 0 && s.PID != 0 && st.lastPID != s.PID {
				st.activeStreams = 0
				st.activeJobs = 0
				st.notifyDrainsLocked()
			}
			if s.PID != 0 {
				st.lastPID = s.PID
			}
		}
		st.mu.Unlock()
	}
	return live
}

// makeRoomFor reclaims inactive evictable plugins ahead of starting starter
// whenever the host is at/over Warm or under memory pressure.
func (rt *pluginRuntime) makeRoomFor(starter string) {
	now := rt.now()
	live := rt.syncFromBackend()

	// 1. Memory pressure reclamation first.
	if used, budget, ok := rt.memReader(); ok && budget > 0 {
		threshold := int64(float64(budget) * rt.pressureRatio)
		target := int64(float64(budget) * rt.targetRatio)
		if used >= threshold {
			reclaimed, freed := rt.reclaimPressure(starter, now, used, target)
			live -= reclaimed
			used -= freed
			if used >= threshold {
				rt.log.Warn("memory pressure: no additional inactive plugins to reclaim",
					"usedBytes", used, "budgetBytes", budget, "starter", starter)
			}
		}
	}

	// 2. Warm process ceiling enforcement.
	if rt.warm > 0 && live >= rt.warm {
		need := live - rt.warm + 1
		rt.reclaimWeighted(starter, now, need, "warm")
	}
}

// EvictPass runs one deterministic sweep pass:
//  1. Memory-pressure immediate reclamation (weighted LRU),
//  2. Adaptive idle retention eviction (2m / 5m / 15m / 60m),
//  3. Warm process ceiling reclamation (weighted LRU).
//
// Vital, Pinned, Embedded, and any plugin with active work (HTTP, plane calls,
// streams, wire connections, or durable jobs) are never evicted.
func (rt *pluginRuntime) EvictPass() int {
	now := rt.now()
	live := rt.syncFromBackend()
	stopped := 0

	// 1. Memory pressure: reclaim inactive evictable plugins immediately.
	if used, budget, ok := rt.memReader(); ok && budget > 0 {
		threshold := int64(float64(budget) * rt.pressureRatio)
		target := int64(float64(budget) * rt.targetRatio)
		if used >= threshold {
			n, _ := rt.reclaimPressure("", now, used, target)
			stopped += n
			live -= n
		}
	}

	// 2. Adaptive idle retention tiers.
	for name, st := range rt.plugins {
		st.mu.Lock()
		if !st.evictableLocked() || st.activeCountLocked() > 0 {
			st.mu.Unlock()
			continue
		}
		tier, ttl, _ := st.retentionLocked(now)
		idle := now.Sub(st.lastActivity)
		st.mu.Unlock()
		if ttl > 0 && idle >= ttl {
			if rt.tryEvict(name, "idle:"+tier.String(), now, false) {
				stopped++
				live--
			}
		}
	}

	// 3. Warm ceiling.
	if rt.warm > 0 && live > rt.warm {
		stopped += rt.reclaimWeighted("", now, live-rt.warm, "warm")
	}
	return stopped
}

type scoredCandidate struct {
	cand  manifest.EvictionCandidate
	score float64
	last  time.Time
}

func (rt *pluginRuntime) rankedCandidates(exclude string, now time.Time) []scoredCandidate {
	var out []scoredCandidate
	for name, st := range rt.plugins {
		if name == exclude {
			continue
		}
		st.mu.Lock()
		if !st.evictableLocked() || st.activeCountLocked() > 0 {
			st.mu.Unlock()
			continue
		}
		_, _, hits := st.retentionLocked(now)
		idle := now.Sub(st.lastActivity)
		if idle < 0 {
			idle = 0
		}
		cand := manifest.EvictionCandidate{
			Name:           name,
			Idle:           idle,
			RSSBytes:       st.lastRSS,
			RecentHits:     hits,
			RestartLatency: st.restartLatency,
		}
		last := st.lastActivity
		st.mu.Unlock()
		out = append(out, scoredCandidate{
			cand:  cand,
			score: manifest.EvictionScore(cand),
			last:  last,
		})
	}
	// Highest eviction score first; deterministic tie-breakers by oldest activity, then name.
	slices.SortFunc(out, func(a, b scoredCandidate) int {
		if d := cmp.Compare(b.score, a.score); d != 0 {
			return d
		}
		if !a.last.Equal(b.last) {
			if a.last.Before(b.last) {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.cand.Name, b.cand.Name)
	})
	return out
}

func (rt *pluginRuntime) reclaimPressure(exclude string, now time.Time, usedBytes, targetBytes int64) (stopped int, freedBytes int64) {
	cands := rt.rankedCandidates(exclude, now)
	estUsed := usedBytes
	for _, c := range cands {
		if estUsed <= targetBytes {
			break
		}
		if rt.tryEvict(c.cand.Name, "memory_pressure", now, true) {
			stopped++
			rss := c.cand.RSSBytes
			if rss <= 0 {
				rss = manifest.DefaultChildRSSBytes()
			}
			freedBytes += rss
			estUsed -= rss
		}
	}
	return stopped, freedBytes
}

func (rt *pluginRuntime) reclaimWeighted(exclude string, now time.Time, count int, reason string) int {
	if count <= 0 {
		return 0
	}
	cands := rt.rankedCandidates(exclude, now)
	stopped := 0
	for _, c := range cands {
		if stopped >= count {
			break
		}
		if rt.tryEvict(c.cand.Name, reason, now, true) {
			stopped++
		}
	}
	return stopped
}

func (rt *pluginRuntime) tryEvict(name, reason string, now time.Time, force bool) bool {
	st, ok := rt.plugins[name]
	if !ok {
		return false
	}
	if !st.initMu.TryLock() {
		return false
	}
	defer st.initMu.Unlock()

	st.mu.Lock()
	if !st.evictableLocked() || st.activeCountLocked() > 0 {
		st.mu.Unlock()
		return false
	}
	if !force {
		_, ttl, _ := st.retentionLocked(now)
		if ttl <= 0 || now.Sub(st.lastActivity) < ttl {
			st.mu.Unlock()
			return false
		}
	}
	idle := now.Sub(st.lastActivity)
	st.evicting = true
	st.mu.Unlock()

	err := rt.backend.Unload(name)

	st.mu.Lock()
	st.evicting = false
	if err == nil {
		st.evicted = true
		st.evictions++
		st.lastPID = 0
	}
	st.mu.Unlock()

	if err != nil {
		return false
	}
	rt.log.Info("capability plugin evicted", "name", name, "reason", reason, "idle", idle.Round(time.Second).String())
	return true
}

// DrainAndEvict gracefully drains in-flight work on name until its active count
// reaches zero (or ctx expires) before stopping its process. Vital, Pinned, and
// Embedded plugins are refused; if ctx cancels while work is still active,
// eviction aborts cleanly without interrupting in-flight work.
func (rt *pluginRuntime) DrainAndEvict(ctx context.Context, name, reason string) error {
	st, ok := rt.plugins[name]
	if !ok {
		return fmt.Errorf("runtime: unknown plugin %q", name)
	}
	st.initMu.Lock()
	defer st.initMu.Unlock()

	st.mu.Lock()
	if st.vital || st.pinned || st.embedded {
		st.mu.Unlock()
		return fmt.Errorf("runtime: plugin %q is protected and cannot be evicted", name)
	}
	if !st.started || st.evicted {
		st.mu.Unlock()
		return nil
	}
	st.evicting = true
	for st.activeCountLocked() > 0 {
		ch := st.drainWaitLocked()
		st.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			st.mu.Lock()
			st.evicting = false
			st.mu.Unlock()
			return ctx.Err()
		}
		st.mu.Lock()
	}
	st.mu.Unlock()

	err := rt.backend.Unload(name)

	st.mu.Lock()
	st.evicting = false
	if err == nil {
		st.evicted = true
		st.evictions++
		st.lastPID = 0
	}
	st.mu.Unlock()
	if err != nil {
		return err
	}
	rt.log.Info("capability plugin drained and evicted", "name", name, "reason", reason)
	return nil
}

// Drain waits until all in-flight HTTP requests, direct plane calls, and active
// durable jobs across all tracked plugins finish, or ctx expires.
func (rt *pluginRuntime) Drain(ctx context.Context) error {
	for {
		var waitCh <-chan struct{}
		for _, st := range rt.plugins {
			st.mu.Lock()
			if st.drainableCountLocked() > 0 {
				if st.hostDrainCh == nil {
					st.hostDrainCh = make(chan struct{})
				}
				waitCh = st.hostDrainCh
				st.mu.Unlock()
				break
			}
			st.mu.Unlock()
		}
		if waitCh == nil {
			return nil
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// StartReaper runs EvictPass on every tick until the returned stop function is
// called. Stop is synchronous and idempotent (zero leaked goroutines).
func (rt *pluginRuntime) StartReaper(every time.Duration) (stop func()) {
	if every <= 0 {
		every = 30 * time.Second
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				rt.EvictPass()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(done) })
		<-finished
	}
}

// defaultMemoryUsage reads cgroup v2/v1 container memory usage against the
// effective budget (min of CLOUD_MEMORY_REQUEST_MIB and cgroup limit). Outside
// Linux cgroups it estimates usage from measured child RSS plus host overhead.
func (rt *pluginRuntime) defaultMemoryUsage() (usedBytes, budgetBytes int64, ok bool) {
	budget := manifest.MemoryBudgetBytes()
	cgUsed, cgLimit, hasCG := readCgroupMemory()
	if hasCG {
		if cgLimit > 0 && (budget <= 0 || cgLimit < budget) {
			budget = cgLimit
		}
		return cgUsed, budget, budget > 0
	}
	if budget <= 0 {
		return 0, 0, false
	}
	est := manifest.HostOverheadBytes()
	for _, st := range rt.plugins {
		st.mu.Lock()
		running := !st.embedded && st.started && !st.evicted
		rss := st.lastRSS
		st.mu.Unlock()
		if !running {
			continue
		}
		if rss <= 0 {
			rss = manifest.DefaultChildRSSBytes()
		}
		est += rss
	}
	return est, budget, true
}

func readCgroupMemory() (used, limit int64, ok bool) {
	// cgroup v2
	if u, err := readInt64File("/sys/fs/cgroup/memory.current"); err == nil && u > 0 {
		lim, _ := readCgroupLimitFile("/sys/fs/cgroup/memory.max")
		return workingSet(u, "/sys/fs/cgroup/memory.stat", "inactive_file"), lim, true
	}
	// cgroup v1
	if u, err := readInt64File("/sys/fs/cgroup/memory/memory.usage_in_bytes"); err == nil && u > 0 {
		lim, _ := readCgroupLimitFile("/sys/fs/cgroup/memory/memory.limit_in_bytes")
		return workingSet(u, "/sys/fs/cgroup/memory/memory.stat", "total_inactive_file"), lim, true
	}
	return 0, 0, false
}

// workingSet is a cgroup's usage less the file pages the kernel can drop on its
// own, which is the figure the kubelet holds against a request. Stopping a plugin
// returns its anonymous memory and none of the page cache its reads left behind,
// so counting the cache as pressure evicts every idle plugin and relieves nothing.
func workingSet(usage int64, statPath, key string) int64 {
	b, err := os.ReadFile(statPath)
	if err != nil {
		return usage
	}
	return usage - min(inactiveFile(string(b), key), usage)
}

// inactiveFile reads one counter out of a memory.stat body; 0 when it is absent.
func inactiveFile(stat, key string) int64 {
	for _, line := range strings.Split(stat, "\n") {
		if k, v, ok := strings.Cut(line, " "); ok && k == key {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil || n < 0 {
				return 0
			}
			return n
		}
	}
	return 0
}

func readInt64File(path string) (int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
}

func readCgroupLimitFile(path string) (int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	raw := strings.TrimSpace(string(b))
	if raw == "" || raw == "max" {
		return 0, errors.New("unlimited")
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 || v >= 1<<60 {
		return 0, errors.New("unlimited")
	}
	return v, nil
}
