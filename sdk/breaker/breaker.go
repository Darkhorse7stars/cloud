// Copyright © 2026 Hanzo AI. MIT License.

// Package breaker provides the single canonical, zero-dependency circuit
// breaker (closed -> open -> half-open -> closed) shared across peer dialing,
// datastore availability, and degraded-plugin recovery.
package breaker

import (
	"math/rand/v2"
	"sync"
	"time"
)

// State describes a circuit breaker's lifecycle state.
type State string

const (
	Closed   State = "closed"
	Open     State = "open"
	HalfOpen State = "half-open"
)

// Config configures a Breaker.
type Config struct {
	// Threshold is the number of consecutive failures required to trip from
	// closed to open (default: 1).
	Threshold int
	// BaseCooldown is the initial open duration after tripping (default: 1s).
	BaseCooldown time.Duration
	// MaxCooldown caps exponential open cooldown growth (default: 30s).
	MaxCooldown time.Duration
	// MinCooldown optionally clamps jittered cooldowns from below.
	MinCooldown time.Duration
	// ProbeTimeout, when > 0, expires a wedged half-open probe so another caller
	// can probe after ProbeTimeout elapses.
	ProbeTimeout time.Duration
	// HalfOpenRetryWait is the wait hint returned to concurrent callers while a
	// half-open probe is already in flight (default: 250ms).
	HalfOpenRetryWait time.Duration
	// JitterRatio applies symmetric ±JitterRatio jitter to open cooldowns when
	// in (0, 0.9].
	JitterRatio float64
	// MaxShift caps the exponential bit shift on consecutive trips (default: 10).
	MaxShift int
	// Now overrides time.Now for deterministic testing.
	Now func() time.Time
}

// Breaker is a concurrency-safe, zero-dependency circuit breaker with jittered
// exponential cooldowns and single-probe half-open admission.
type Breaker struct {
	mu  sync.Mutex
	cfg Config

	state         State
	failures      int
	openStreak    int
	openUntil     time.Time
	probing       bool
	probeDeadline time.Time
}

// New constructs a Breaker from cfg with safe defaults.
func New(cfg Config) *Breaker {
	if cfg.Threshold <= 0 {
		cfg.Threshold = 1
	}
	if cfg.BaseCooldown <= 0 {
		cfg.BaseCooldown = time.Second
	}
	if cfg.MaxCooldown < cfg.BaseCooldown {
		cfg.MaxCooldown = max(30*time.Second, cfg.BaseCooldown)
	}
	if cfg.HalfOpenRetryWait <= 0 {
		cfg.HalfOpenRetryWait = 250 * time.Millisecond
	}
	if cfg.JitterRatio < 0 || cfg.JitterRatio > 0.9 {
		cfg.JitterRatio = 0
	}
	if cfg.MaxShift <= 0 {
		cfg.MaxShift = 10
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Breaker{
		cfg:   cfg,
		state: Closed,
	}
}

// Allow reports whether a caller may proceed. When rejected, wait indicates how
// long the caller should cool down before retrying.
func (b *Breaker) Allow() (bool, time.Duration) {
	if b == nil {
		return true, 0
	}
	now := b.cfg.Now()

	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case Closed:
		return true, 0
	case Open:
		if now.Before(b.openUntil) {
			return false, b.openUntil.Sub(now)
		}
		b.state = HalfOpen
		b.probing = true
		if b.cfg.ProbeTimeout > 0 {
			b.probeDeadline = now.Add(b.cfg.ProbeTimeout)
		} else {
			b.probeDeadline = time.Time{}
		}
		return true, 0
	case HalfOpen:
		if b.probing && !b.probeDeadline.IsZero() && !now.Before(b.probeDeadline) {
			b.probeDeadline = now.Add(b.cfg.ProbeTimeout)
			return true, 0
		}
		if !b.probing {
			b.probing = true
			if b.cfg.ProbeTimeout > 0 {
				b.probeDeadline = now.Add(b.cfg.ProbeTimeout)
			}
			return true, 0
		}
		wait := b.openUntil.Sub(now)
		if wait <= 0 {
			wait = b.cfg.HalfOpenRetryWait
		}
		return false, wait
	default:
		return true, 0
	}
}

// ReleaseProbe releases an in-flight half-open probe slot without changing the
// breaker's failure count or backoff state.
func (b *Breaker) ReleaseProbe() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.probing {
		b.probing = false
		b.probeDeadline = time.Time{}
		if b.state == HalfOpen {
			b.state = Open
		}
	}
	b.mu.Unlock()
}

// RecordSuccess immediately closes the circuit and resets failure counters.
func (b *Breaker) RecordSuccess() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.state = Closed
	b.failures = 0
	b.openStreak = 0
	b.openUntil = time.Time{}
	b.probing = false
	b.probeDeadline = time.Time{}
	b.mu.Unlock()
}

// RecordFailure records a failure and opens (or extends) the circuit once
// Threshold is reached or a half-open probe fails.
func (b *Breaker) RecordFailure() (tripped bool, cooldown time.Duration) {
	if b == nil {
		return false, 0
	}
	now := b.cfg.Now()

	b.mu.Lock()
	defer b.mu.Unlock()

	b.failures++
	wasProbing := b.probing || b.state == HalfOpen
	b.probing = false
	b.probeDeadline = time.Time{}

	if wasProbing || b.failures >= b.cfg.Threshold {
		cooldown = b.nextCooldownLocked()
		b.openStreak++
		b.state = Open
		b.openUntil = now.Add(cooldown)
		return true, cooldown
	}
	return false, 0
}

// State returns the current breaker State.
func (b *Breaker) State() State {
	if b == nil {
		return Closed
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Failures returns the consecutive failure count since the last success.
func (b *Breaker) Failures() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failures
}

// OpenUntil returns the current cooldown deadline (zero when closed).
func (b *Breaker) OpenUntil() time.Time {
	if b == nil {
		return time.Time{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openUntil
}

func (b *Breaker) nextCooldownLocked() time.Duration {
	shift := min(b.openStreak, b.cfg.MaxShift)
	d := b.cfg.BaseCooldown << shift
	if d > b.cfg.MaxCooldown || d <= 0 {
		d = b.cfg.MaxCooldown
	}
	if b.cfg.JitterRatio > 0 {
		delta := float64(d) * b.cfg.JitterRatio
		d = time.Duration(float64(d) + (rand.Float64()*2-1)*delta)
		if b.cfg.MinCooldown > 0 && d < b.cfg.MinCooldown {
			d = b.cfg.MinCooldown
		}
		if d > b.cfg.MaxCooldown {
			d = b.cfg.MaxCooldown
		}
	}
	return d
}
