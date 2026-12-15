package cloud

import (
	"math/rand/v2"
	"sync"
	"time"
)

// JitteredDuration returns base with +/-20% jitter so concurrent callers never
// synchronize retries into a thundering herd against a recovering dependency.
func JitteredDuration(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	span := (base * 2) / 5 // 40% total window around base
	if span <= 0 {
		return base
	}
	minD := base - base/5
	return minD + time.Duration(rand.Int64N(int64(span)))
}

// PeerBreaker is a lightweight per-peer circuit breaker shared across concurrent
// requests. After threshold consecutive failures, calls fast-fail until an
// exponentially-backed-off cooldown expires, at which point one half-open probe
// is permitted. A single success immediately closes the circuit.
type PeerBreaker struct {
	mu        sync.Mutex
	threshold int
	baseOpen  time.Duration
	maxOpen   time.Duration
	peers     map[string]*peerCircuitState
	nowFunc   func() time.Time
}

type peerCircuitState struct {
	failures      int
	openStreak    int
	openUntil     time.Time
	probing       bool
	probeDeadline time.Time
}

// NewPeerBreaker constructs a per-peer circuit breaker with exponential open
// cooldowns bounded by [baseOpen, maxOpen].
func NewPeerBreaker(threshold int, baseOpen, maxOpen time.Duration) *PeerBreaker {
	if threshold <= 0 {
		threshold = 3
	}
	if baseOpen <= 0 {
		baseOpen = 2 * time.Second
	}
	if maxOpen < baseOpen {
		maxOpen = 30 * time.Second
	}
	return &PeerBreaker{
		threshold: threshold,
		baseOpen:  baseOpen,
		maxOpen:   maxOpen,
		peers:     make(map[string]*peerCircuitState),
		nowFunc:   time.Now,
	}
}

// Allow reports whether a request may attempt to dial key. When the circuit is
// open and its cooldown has not elapsed, Allow returns false immediately so
// callers fail fast instead of queueing for tens of seconds against a dead peer.
// When the cooldown elapses, exactly one caller is admitted as a half-open probe.
func (b *PeerBreaker) Allow(key string) bool {
	if b == nil || key == "" {
		return true
	}
	now := b.nowFunc()
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.peers[key]
	if st == nil || st.openUntil.IsZero() {
		return true
	}
	if now.Before(st.openUntil) {
		return false
	}
	if st.probing && now.Before(st.probeDeadline) {
		return false
	}
	st.probing = true
	st.probeDeadline = now.Add(b.maxOpen)
	return true
}

// ReleaseProbe clears an in-flight half-open probe slot without changing the
// circuit's failure count or backoff state. Callers should defer ReleaseProbe
// whenever a half-open probe exits without recording a success or dial failure
// (for example on caller cancellation or a non-dial application error) so the
// circuit cannot wedge permanently open.
func (b *PeerBreaker) ReleaseProbe(key string) {
	if b == nil || key == "" {
		return
	}
	b.mu.Lock()
	if st := b.peers[key]; st != nil && st.probing {
		st.probing = false
		st.probeDeadline = time.Time{}
	}
	b.mu.Unlock()
}

// RecordSuccess immediately closes the circuit for key.
func (b *PeerBreaker) RecordSuccess(key string) {
	if b == nil || key == "" {
		return
	}
	b.mu.Lock()
	delete(b.peers, key)
	b.mu.Unlock()
}

// RecordFailure records a transport/dial failure for key and opens/extends the
// circuit once the failure threshold is reached or a half-open probe fails.
func (b *PeerBreaker) RecordFailure(key string) {
	if b == nil || key == "" {
		return
	}
	now := b.nowFunc()
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.peers[key]
	if st == nil {
		if len(b.peers) >= 1024 {
			for k, v := range b.peers {
				if !v.openUntil.IsZero() && now.After(v.openUntil.Add(b.maxOpen)) {
					delete(b.peers, k)
				}
			}
		}
		st = &peerCircuitState{}
		b.peers[key] = st
	}
	st.failures++
	wasProbing := st.probing
	st.probing = false
	st.probeDeadline = time.Time{}
	if wasProbing || st.failures >= b.threshold {
		shift := min(st.openStreak, 5)
		wait := b.baseOpen << shift
		if wait > b.maxOpen || wait <= 0 {
			wait = b.maxOpen
		}
		st.openStreak++
		st.openUntil = now.Add(JitteredDuration(wait))
	}
}

// LogLimiter rate-limits repeated identical error signatures to at most once per
// window (default 1s) per signature, returning how many duplicates were suppressed
// since the last emitted log line.
type LogLimiter struct {
	mu     sync.Mutex
	window time.Duration
	seen   map[string]*logLimiterEntry
}

type logLimiterEntry struct {
	last       time.Time
	suppressed uint64
}

// NewLogLimiter returns a per-signature log rate limiter (default 1s window).
func NewLogLimiter(window time.Duration) *LogLimiter {
	if window <= 0 {
		window = time.Second
	}
	return &LogLimiter{
		window: window,
		seen:   make(map[string]*logLimiterEntry),
	}
}

// Allow reports whether signature sig may emit a log line now, along with how
// many identical occurrences were suppressed since the previous emission.
func (l *LogLimiter) Allow(sig string) (bool, uint64) {
	if l == nil {
		return true, 0
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if ent, ok := l.seen[sig]; ok {
		if now.Sub(ent.last) < l.window {
			ent.suppressed++
			return false, 0
		}
		sup := ent.suppressed
		ent.last = now
		ent.suppressed = 0
		return true, sup
	}
	if len(l.seen) >= 4096 {
		for k, v := range l.seen {
			if now.Sub(v.last) > 5*time.Minute {
				delete(l.seen, k)
			}
		}
	}
	l.seen[sig] = &logLimiterEntry{last: now}
	return true, 0
}
