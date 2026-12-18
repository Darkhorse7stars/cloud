// Copyright 2026 Hanzo AI, Inc. All rights reserved.

package manifest

import (
	"slices"
	"testing"
	"time"
)

func TestAdaptiveRetentionTiers(t *testing.T) {
	cases := []struct {
		hits     int
		wantTier RetentionTier
		wantTTL  time.Duration
	}{
		{-1, TierUnused, 0},
		{0, TierUnused, 0},
		{1, TierOneOff, 2 * time.Minute},
		{2, TierOccasional, 5 * time.Minute},
		{4, TierOccasional, 5 * time.Minute},
		{5, TierRegular, 15 * time.Minute},
		{19, TierRegular, 15 * time.Minute},
		{20, TierFrequent, 60 * time.Minute},
		{1000, TierFrequent, 60 * time.Minute},
	}
	for _, tc := range cases {
		tier, ttl := ClassifyRetention(tc.hits)
		if tier != tc.wantTier || ttl != tc.wantTTL {
			t.Errorf("ClassifyRetention(%d) = (%s, %v), want (%s, %v)",
				tc.hits, tier, ttl, tc.wantTier, tc.wantTTL)
		}
		if got := IdleFor(tier); got != tc.wantTTL {
			t.Errorf("IdleFor(%s) = %v, want %v", tier, got, tc.wantTTL)
		}
	}
}

func TestWireKeepaliveIsStrictlyShorterThanShortestIdleTier(t *testing.T) {
	ka := WireKeepaliveInterval()
	if ka <= 0 || ka >= IdleOneOff {
		t.Fatalf("WireKeepaliveInterval() = %v, must be in (0, %v)", ka, IdleOneOff)
	}
	if ka > IdleOneOff/2 {
		t.Fatalf("WireKeepaliveInterval() = %v, should leave at least 2x margin under IdleOneOff (%v)", ka, IdleOneOff)
	}
}

func TestEvictionScoreWeighting(t *testing.T) {
	base := EvictionCandidate{
		Name:           "base",
		Idle:           2 * time.Minute,
		RSSBytes:       100 << 20,
		RecentHits:     5,
		RestartLatency: 500 * time.Millisecond,
	}

	// 1. Longer idle duration raises eviction priority (LRU).
	older := base
	older.Idle = 10 * time.Minute
	if EvictionScore(older) <= EvictionScore(base) {
		t.Fatalf("older idle (%v) score %.2f <= base (%v) score %.2f",
			older.Idle, EvictionScore(older), base.Idle, EvictionScore(base))
	}

	// 2. Higher measured RSS raises eviction priority under memory pressure.
	heavy := base
	heavy.RSSBytes = 400 << 20
	if EvictionScore(heavy) <= EvictionScore(base) {
		t.Fatalf("heavy RSS score %.2f <= base score %.2f", EvictionScore(heavy), EvictionScore(base))
	}

	// 3. Higher access frequency lowers eviction priority (protects hot plugins).
	hot := base
	hot.RecentHits = 50
	if EvictionScore(hot) >= EvictionScore(base) {
		t.Fatalf("hot frequency score %.2f >= base score %.2f", EvictionScore(hot), EvictionScore(base))
	}

	// 4. Higher restart latency lowers eviction priority (avoids thrashing slow startups).
	slowStart := base
	slowStart.RestartLatency = 5 * time.Second
	if EvictionScore(slowStart) >= EvictionScore(base) {
		t.Fatalf("slow restart score %.2f >= base score %.2f", EvictionScore(slowStart), EvictionScore(base))
	}
}

func TestAuditedEagerSetMatchesJustifiedSubsystems(t *testing.T) {
	wantEager := []string{
		"agent",
		"destination",
		"kms",
		"notify",
		"o11y",
		"platform",
		"pubsub",
		"reward",
		"s3",
		"webhook",
	}
	var gotEager []string
	for _, a := range Apps {
		if a.Eager {
			gotEager = append(gotEager, a.Name)
		}
	}
	slices.Sort(gotEager)
	if !slices.Equal(gotEager, wantEager) {
		t.Fatalf("Eager apps = %v, want audited set %v", gotEager, wantEager)
	}
	for _, demoted := range []string{"project", "sync", "auto", "studio", "triage"} {
		a, ok := Named(demoted)
		if !ok {
			t.Fatalf("expected app %q in manifest", demoted)
		}
		if a.Eager {
			t.Errorf("%s should be lazy/on-demand, not Eager", demoted)
		}
	}
}
