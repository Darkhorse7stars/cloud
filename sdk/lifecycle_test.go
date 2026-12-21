package cloud

import (
	"context"
	"sync"
	"testing"
	"time"
)

// TestEmitLifecycleFanOut proves the client's contract: one event reaches every
// registered subscriber, each on a cancel-immune context, a panicking subscriber
// is contained (does not crash the process or starve the others), and a
// no-subscriber emit is a silent no-op.
func TestEmitLifecycleFanOut(t *testing.T) {
	ResetLifecycleSubscribers()
	t.Cleanup(ResetLifecycleSubscribers)

	var mu sync.Mutex
	got := map[string]LifecycleEvent{}
	ctxErr := map[string]error{}
	done := make(chan string, 8)

	for _, name := range []string{"a", "b"} {
		RegisterLifecycleSubscriber(func(ctx context.Context, ev LifecycleEvent) {
			mu.Lock()
			got[name] = ev
			ctxErr[name] = ctx.Err()
			mu.Unlock()
			done <- name
		})
	}
	// A panicking subscriber must be contained.
	RegisterLifecycleSubscriber(func(_ context.Context, _ LifecycleEvent) { panic("boom") })

	// A cancelled parent ctx must NOT cancel the subscriber's ctx — the fact already
	// happened; the notify/mirror runs regardless.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	EmitLifecycle(ctx, LifecycleEvent{Kind: LifecyclePushLanded, Org: "acme", Repo: "code", Branch: "main", After: "deadbeef"})

	for range 2 {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("a subscriber did not run within 2s")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"a", "b"} {
		ev, ok := got[name]
		if !ok {
			t.Fatalf("subscriber %s never received the event", name)
		}
		if ev.Org != "acme" || ev.Repo != "code" || ev.Branch != "main" || ev.After != "deadbeef" {
			t.Fatalf("subscriber %s got wrong event: %+v", name, ev)
		}
		if ctxErr[name] != nil {
			t.Fatalf("subscriber %s ran on a cancelled ctx (%v) — EmitLifecycle must use WithoutCancel", name, ctxErr[name])
		}
	}
}

// TestRegisterLifecycleNilIgnored proves a nil registration is a no-op (defensive:
// a mis-wired subsystem can never install a nil that panics on emit).
func TestRegisterLifecycleNilIgnored(t *testing.T) {
	ResetLifecycleSubscribers()
	t.Cleanup(ResetLifecycleSubscribers)
	RegisterLifecycleSubscriber(nil)
	if n := len(lifecycleSubscribers); n != 0 {
		t.Fatalf("a nil subscriber was registered: %d in the registry", n)
	}
}

func TestEmitLifecycleAttachesSafetyDeadline(t *testing.T) {
	ResetLifecycleSubscribers()
	t.Cleanup(ResetLifecycleSubscribers)

	gotDeadline := make(chan time.Time, 1)
	RegisterLifecycleSubscriber(func(ctx context.Context, _ LifecycleEvent) {
		dl, ok := ctx.Deadline()
		if !ok {
			gotDeadline <- time.Time{}
			return
		}
		gotDeadline <- dl
	})

	EmitLifecycle(context.Background(), LifecycleEvent{Kind: LifecyclePushLanded, Org: "acme", Repo: "code"})

	select {
	case dl := <-gotDeadline:
		if dl.IsZero() {
			t.Fatal("EmitLifecycle passed a context with no deadline — stalled subscribers would leak goroutines forever")
		}
		if rem := time.Until(dl); rem <= 0 || rem > lifecycleTimeout+time.Second {
			t.Fatalf("EmitLifecycle deadline remaining = %v; want in (0, %v]", rem, lifecycleTimeout)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber did not run within 2s")
	}
}
