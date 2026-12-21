// Copyright © 2026 Hanzo AI. MIT License.

package breaker

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBreaker_LifecycleAndSingleHalfOpenProbe(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	b := New(Config{
		Threshold:    2,
		BaseCooldown: time.Second,
		MaxCooldown:  8 * time.Second,
		ProbeTimeout: 5 * time.Second,
		Now:          func() time.Time { return now },
	})

	if ok, _ := b.Allow(); !ok || b.State() != Closed {
		t.Fatalf("initial Allow = %v state=%s, want true/closed", ok, b.State())
	}

	if tripped, _ := b.RecordFailure(); tripped || b.State() != Closed {
		t.Fatalf("1st failure should stay closed: tripped=%v state=%s", tripped, b.State())
	}
	tripped, cd := b.RecordFailure()
	if !tripped || cd != time.Second || b.State() != Open {
		t.Fatalf("2nd failure: tripped=%v cd=%s state=%s, want true/1s/open", tripped, cd, b.State())
	}

	if ok, wait := b.Allow(); ok || wait <= 0 {
		t.Fatalf("open breaker must reject with positive wait: ok=%v wait=%s", ok, wait)
	}

	// Advance past cooldown -> exactly 1 half-open probe admitted concurrently.
	now = now.Add(2 * time.Second)
	var admitted atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := b.Allow(); ok {
				admitted.Add(1)
			}
		}()
	}
	wg.Wait()
	if admitted.Load() != 1 || b.State() != HalfOpen {
		t.Fatalf("half-open admitted=%d state=%s, want 1/half-open", admitted.Load(), b.State())
	}

	// Releasing probe lets next caller probe without bumping failure count.
	b.ReleaseProbe()
	if ok, _ := b.Allow(); !ok {
		t.Fatal("expected probe admission after ReleaseProbe")
	}

	// Stuck probe expires after ProbeTimeout.
	now = now.Add(6 * time.Second)
	if ok, _ := b.Allow(); !ok {
		t.Fatal("expected probe admission after ProbeTimeout")
	}

	// Failed probe doubles cooldown to 2s.
	tripped, cd = b.RecordFailure()
	if !tripped || cd != 2*time.Second {
		t.Fatalf("failed probe: tripped=%v cd=%s, want true/2s", tripped, cd)
	}

	// Recovery closes and resets failure count.
	b.RecordSuccess()
	if b.State() != Closed || b.Failures() != 0 {
		t.Fatalf("after success: state=%s failures=%d", b.State(), b.Failures())
	}
}
