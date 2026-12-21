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
// requests, delegating each peer's state machine to the canonical Breaker.
type PeerBreaker struct {
	mu        sync.Mutex
	threshold int
	baseOpen  time.Duration
	maxOpen   time.Duration
	peers     map[string]*Breaker
	nowFunc   func() time.Time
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
		peers:     make(map[string]*Breaker),
		nowFunc:   time.Now,
	}
}

// Allow reports whether a request may attempt to dial key.
func (b *PeerBreaker) Allow(key string) bool {
	if b == nil || key == "" {
		return true
	}
	b.mu.Lock()
	pb := b.peers[key]
	b.mu.Unlock()
	if pb == nil {
		return true
	}
	ok, _ := pb.Allow()
	return ok
}

// ReleaseProbe clears an in-flight half-open probe slot without changing the
// circuit's failure count or backoff state.
func (b *PeerBreaker) ReleaseProbe(key string) {
	if b == nil || key == "" {
		return
	}
	b.mu.Lock()
	pb := b.peers[key]
	b.mu.Unlock()
	pb.ReleaseProbe()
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
	pb := b.peers[key]
	if pb == nil {
		if len(b.peers) >= 1024 {
			for k, v := range b.peers {
				if until := v.OpenUntil(); !until.IsZero() && now.After(until.Add(b.maxOpen)) {
					delete(b.peers, k)
				}
			}
		}
		pb = NewBreaker(BreakerConfig{
			Threshold:    b.threshold,
			BaseCooldown: b.baseOpen,
			MaxCooldown:  b.maxOpen,
			ProbeTimeout: b.maxOpen,
			JitterRatio:  0.20,
			MaxShift:     5,
			Now:          func() time.Time { return b.nowFunc() },
		})
		b.peers[key] = pb
	}
	b.mu.Unlock()
	pb.RecordFailure()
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
