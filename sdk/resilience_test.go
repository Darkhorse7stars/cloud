package cloud

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestPeerBreakerOpensHalfOpensAndCloses(t *testing.T) {
	now := time.Now()
	b := NewPeerBreaker(3, 2*time.Second, 30*time.Second)
	b.nowFunc = func() time.Time { return now }

	const peer = "cloud-1:8000"
	b.RecordFailure(peer)
	if !b.Allow(peer) {
		t.Fatal("breaker opened prematurely after 1 failure")
	}
	b.RecordFailure(peer)
	if !b.Allow(peer) {
		t.Fatal("breaker opened prematurely after 2 failures")
	}
	b.RecordFailure(peer)
	if b.Allow(peer) {
		t.Fatal("breaker must fast-fail once threshold reached")
	}

	now = now.Add(3 * time.Second)
	if !b.Allow(peer) {
		t.Fatal("expected single half-open probe after cooldown")
	}
	if b.Allow(peer) {
		t.Fatal("expected concurrent caller to fast-fail while half-open probe is in flight")
	}

	b.RecordFailure(peer)
	if b.Allow(peer) {
		t.Fatal("breaker should re-open after failed probe")
	}

	now = now.Add(6 * time.Second)
	if !b.Allow(peer) {
		t.Fatal("expected second half-open probe after extended cooldown")
	}
	b.RecordSuccess(peer)
	if !b.Allow(peer) || !b.Allow(peer) {
		t.Fatal("breaker must stay closed after probe succeeds")
	}
}

func TestPeerBreakerReleasesProbeAndExpiresStuckProbe(t *testing.T) {
	now := time.Now()
	b := NewPeerBreaker(3, 2*time.Second, 30*time.Second)
	b.nowFunc = func() time.Time { return now }

	const peer = "10.0.0.235:8443"
	b.RecordFailure(peer)
	b.RecordFailure(peer)
	b.RecordFailure(peer)
	if b.Allow(peer) {
		t.Fatal("breaker must be open after threshold failures")
	}

	// Half-open probe admitted, then exits without RecordSuccess/RecordFailure
	// (e.g. caller canceled or non-dial error). ReleaseProbe must unblock next probe.
	now = now.Add(3 * time.Second)
	if !b.Allow(peer) {
		t.Fatal("expected half-open probe after cooldown")
	}
	if b.Allow(peer) {
		t.Fatal("concurrent caller must fast-fail while probe is active")
	}
	b.ReleaseProbe(peer)
	if !b.Allow(peer) {
		t.Fatal("expected next caller to probe after ReleaseProbe")
	}

	// Even if a probe never settles (e.g. long-lived stream or leaked caller),
	// probeDeadline must expire it so the breaker never wedges permanently open.
	if b.Allow(peer) {
		t.Fatal("concurrent caller must fast-fail before probeDeadline")
	}
	now = now.Add(31 * time.Second)
	if !b.Allow(peer) {
		t.Fatal("expected stuck half-open probe to expire after maxOpen")
	}
	b.RecordSuccess(peer)
	if !b.Allow(peer) || !b.Allow(peer) {
		t.Fatal("breaker must close after recovery probe succeeds")
	}
}

func TestLogLimiterCapsRepeatedSignatures(t *testing.T) {
	l := NewLogLimiter(50 * time.Millisecond)
	ok, sup := l.Allow("err.sig")
	if !ok || sup != 0 {
		t.Fatalf("first emission = (%v, %d), want (true, 0)", ok, sup)
	}
	for i := 0; i < 10; i++ {
		if ok, _ := l.Allow("err.sig"); ok {
			t.Fatalf("expected suppression on burst iteration %d", i)
		}
	}
	if ok, _ := l.Allow("other.sig"); !ok {
		t.Fatal("distinct signature must not be suppressed")
	}
	time.Sleep(60 * time.Millisecond)
	ok, sup = l.Allow("err.sig")
	if !ok || sup != 10 {
		t.Fatalf("post-window emission = (%v, %d), want (true, 10)", ok, sup)
	}
}

func TestPriceListNegativeCachesErrors(t *testing.T) {
	var calls atomic.Int32
	pl := &priceList{
		ask: func(context.Context, string) (ModelPrice, bool, error) {
			calls.Add(1)
			return ModelPrice{}, false, errors.New("ai peer unreachable")
		},
	}
	for i := 0; i < 20; i++ {
		l := pl.lookup(context.Background(), "zen-max")
		if l.ok {
			t.Fatal("expected unpriced result on error")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("ask called %d times during outage burst, want 1 (negative cached)", got)
	}
}

func TestSettleReleasesCommitmentWhenSaturated(t *testing.T) {
	for i := 0; i < cap(ledgerSem); i++ {
		ledgerSem <- struct{}{}
	}
	defer func() {
		for i := 0; i < cap(ledgerSem); i++ {
			<-ledgerSem
		}
	}()

	var posted atomic.Bool
	var ran atomic.Bool
	settle(func() { posted.Store(true) }, nil, "hanzo", "ai", func() {
		ran.Store(true)
	})
	if !posted.Load() {
		t.Fatal("settle must still release hold commitment when ledger worker semaphore is saturated")
	}
	if ran.Load() {
		t.Fatal("settle must not spawn unbounded worker when semaphore is saturated")
	}
}
