// Copyright 2026 Hanzo AI, Inc. All rights reserved.

package manifest

import (
	"math"
	"os"
	"time"
)

// RetentionTier classifies a lazy subsystem's idle retention window from its
// recent access frequency across all execution paths (HTTP, internal plane,
// streams, wire connections, and durable tasks).
type RetentionTier int

const (
	// TierUnused means the subsystem has never been activated; it stays cold
	// and consumes zero runtime resources.
	TierUnused RetentionTier = iota
	// TierOneOff covers a single hit or isolated cold burst (2m).
	TierOneOff
	// TierOccasional covers low repeat access (5m).
	TierOccasional
	// TierRegular covers steady interactive or service usage (15m).
	TierRegular
	// TierFrequent covers sustained high-reuse traffic (60m).
	TierFrequent
)

// String returns the canonical label for telemetry and logs.
func (t RetentionTier) String() string {
	switch t {
	case TierUnused:
		return "unused"
	case TierOneOff:
		return "one-off"
	case TierOccasional:
		return "occasional"
	case TierRegular:
		return "regular"
	case TierFrequent:
		return "frequent"
	default:
		return "unknown"
	}
}

// Adaptive idle retention durations per tier.
const (
	IdleOneOff     = 2 * time.Minute
	IdleOccasional = 5 * time.Minute
	IdleRegular    = 15 * time.Minute
	IdleFrequent   = 60 * time.Minute

	// RetentionWindow is the sliding observation window used to classify a
	// subsystem's recent access frequency.
	RetentionWindow = IdleFrequent

	// Hit thresholds promoting a lazy subsystem across retention tiers within
	// RetentionWindow.
	occasionalMinHits = 2
	regularMinHits    = 5
	frequentMinHits   = 20

	// DefaultMemoryPressureRatio triggers immediate reclamation of inactive
	// evictable plugins when resident usage reaches 80% of budget.
	DefaultMemoryPressureRatio = 0.80
	// DefaultMemoryTargetRatio is the reclamation target (70% of budget) that
	// restores headroom without thrashing active or hot subsystems.
	DefaultMemoryTargetRatio = 0.70

	defaultRestartLatency = 500 * time.Millisecond
)

// IdleFor returns the idle eviction duration for tier. TierUnused returns 0
// because an unused subsystem is never started.
func IdleFor(tier RetentionTier) time.Duration {
	switch tier {
	case TierOneOff:
		return IdleOneOff
	case TierOccasional:
		return IdleOccasional
	case TierRegular:
		return IdleRegular
	case TierFrequent:
		return IdleFrequent
	default:
		return 0
	}
}

// ClassifyRetention maps a subsystem's recent hit count (within RetentionWindow)
// to its adaptive retention tier and idle timeout.
func ClassifyRetention(recentHits int) (RetentionTier, time.Duration) {
	switch {
	case recentHits <= 0:
		return TierUnused, 0
	case recentHits < occasionalMinHits:
		return TierOneOff, IdleOneOff
	case recentHits < regularMinHits:
		return TierOccasional, IdleOccasional
	case recentHits < frequentMinHits:
		return TierRegular, IdleRegular
	default:
		return TierFrequent, IdleFrequent
	}
}

// WireKeepaliveInterval returns the secondary heartbeat cadence for host-owned
// Wire TCP doors (e.g. Kafka, AMQP). Active wire connections are primarily
// pinned by live refcount independently of timers; this cadence stays strictly
// below the shortest idle tier (IdleOneOff) so belt-and-suspenders timestamps
// never lag behind adaptive retention.
func WireKeepaliveInterval() time.Duration {
	return IdleOneOff / 4 // 30s
}

// MemoryBudgetBytes returns the pod's effective memory reservation in bytes,
// read from CLOUD_MEMORY_REQUEST_MIB (falling back to defaultRequestMiB when
// unset or malformed).
func MemoryBudgetBytes() int64 {
	return int64(requestMiB(os.Getenv(memoryRequestEnv))) * 1024 * 1024
}

// DefaultChildRSSBytes returns the measured mean resident memory of one child
// plugin process, used when per-PID RSS is unavailable on the host OS.
func DefaultChildRSSBytes() int64 {
	return int64(perChildMiB) * 1024 * 1024
}

// HostOverheadBytes returns the baseline resident memory reserved for the host
// router itself.
func HostOverheadBytes() int64 {
	return int64(hostMiB) * 1024 * 1024
}

// EvictionCandidate describes one inactive, evictable plugin considered for
// reclamation under memory pressure or the Warm process ceiling.
type EvictionCandidate struct {
	Name           string
	Idle           time.Duration
	RSSBytes       int64
	RecentHits     int
	RestartLatency time.Duration
}

// EvictionScore ranks inactive evictable plugins for immediate reclamation.
// Higher scores are reclaimed FIRST:
//   - longer idle duration increases score (LRU),
//   - higher measured RSS increases score (reclaim memory-heavy idle plugins first),
//   - higher recent access frequency decreases score (protect hot plugins),
//   - higher measured restart latency decreases score (avoid thrashing slow starts).
func EvictionScore(c EvictionCandidate) float64 {
	idleSec := c.Idle.Seconds()
	if idleSec < 1.0 {
		idleSec = 1.0
	}
	rssBytes := c.RSSBytes
	if rssBytes <= 0 {
		rssBytes = DefaultChildRSSBytes()
	}
	rssMiB := float64(rssBytes) / (1024.0 * 1024.0)
	if rssMiB < 1.0 {
		rssMiB = 1.0
	}
	hits := c.RecentHits
	if hits < 0 {
		hits = 0
	}
	freqWeight := 1.0 + math.Log2(1.0+float64(hits))

	restart := c.RestartLatency
	if restart <= 0 {
		restart = defaultRestartLatency
	}
	restartWeight := 1.0 + restart.Seconds()

	return (idleSec * rssMiB) / (freqWeight * restartWeight)
}
