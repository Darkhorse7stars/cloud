package ledger

import (
	"context"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/pubsub/stream"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/money"
	"hanzo.ai/cloud/sdk/meter"
)

// shared points the process at a throwaway hanzo-sql and returns the queue on it.
func onQueue(t *testing.T) *queue {
	t.Helper()
	sqltest.Server(t)
	resetQueue()
	t.Cleanup(resetQueue)
	q, err := sharedQueue()
	if err != nil || q == nil {
		t.Fatalf("usage queue: %v, %v", q, err)
	}
	return q
}

func drainUntilEmpty(t *testing.T, c *meter.Client, q *queue) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Drain(ctx, t.Logf); close(done) }()
	until(t, "the queue to drain", func() bool {
		n, err := q.depth(context.Background())
		return err == nil && n == 0
	})
	stop()
	<-done
}

// A debit posted with hanzo-sql configured waits in the shared queue under its Ref,
// is posted by a drain, and moves money once however many times it was enqueued or
// replayed.
func TestAQueuedDebitMovesMoneyOnce(t *testing.T) {
	c, fin := onBus(t)
	q := onQueue(t)
	ctx := context.Background()
	each, _ := money.ParseUSD("0.25")
	act := meter.Usage{User: "acme", Org: "acme", Amount: each.Unwrap(), Model: "kai"}.Seal()

	for range 3 { // a retried request enqueues the same act again
		if err := c.Post(ctx, act); err != nil {
			t.Fatalf("post: %v", err)
		}
	}
	if n, _ := q.depth(ctx); n != 1 {
		t.Fatalf("the queue holds %d rows for one act, want 1", n)
	}
	if got := pendingOnBus(t); got != 0 {
		t.Fatalf("a debit went to this pod's bus (%d) though hanzo-sql is configured", got)
	}
	if s := spent(t, fin); !s.IsZero() {
		t.Fatalf("the ledger moved %s before any drain", s)
	}

	drainUntilEmpty(t, c, q)
	if s := spent(t, fin); s.Cmp(each) != 0 {
		t.Fatalf("after the drain the ledger moved %s, want %s", s, each)
	}

	// A replay of the same act after it was posted queues again and posts again; the
	// books keep it once.
	if err := c.Post(ctx, act); err != nil {
		t.Fatal(err)
	}
	if n, _ := q.depth(ctx); n != 1 {
		t.Fatalf("the replay was not queued: %d rows", n)
	}
	drainUntilEmpty(t, c, q)
	if s := spent(t, fin); s.Cmp(each) != 0 {
		t.Fatalf("after a replay the ledger moved %s, want %s: the act was charged twice", s, each)
	}
}

// Two pods drain one queue at once and each debit still lands once.
func TestTwoDrainsPostEachDebitOnce(t *testing.T) {
	c, fin := onBus(t)
	q := onQueue(t)
	ctx := context.Background()
	each, _ := money.ParseUSD("0.000000777")
	const n = 60
	want := money.Zero()
	for range n {
		if err := c.Post(ctx, meter.Usage{User: "acme", Org: "acme", Amount: each.Unwrap(), Model: "kai"}); err != nil {
			t.Fatal(err)
		}
		want = want.Add(each)
	}
	dctx, stop := context.WithCancel(ctx)
	var done [2]chan struct{}
	for i := range done {
		done[i] = make(chan struct{})
		go func() { c.Drain(dctx, t.Logf); close(done[i]) }()
	}
	until(t, "the queue to drain", func() bool {
		d, err := q.depth(ctx)
		return err == nil && d == 0
	})
	stop()
	<-done[0]
	<-done[1]
	if s := spent(t, fin); s.Cmp(want) != 0 {
		t.Fatalf("two drains moved %s, want %s", s, want)
	}
}

// A debit a run left on this pod's bus reaches the ledger through the shared queue
// when the pod starts draining under hanzo-sql: nothing pending is lost at the move.
func TestDebitsLeftOnThePodsBusAreMovedToTheSharedQueue(t *testing.T) {
	c, fin := onBus(t)
	ctx := context.Background()
	each, _ := money.ParseUSD("0.1")
	const n = 5
	want := money.Zero()
	for range n { // before hanzo-sql is configured: the pod's own bus
		if err := c.Post(ctx, meter.Usage{User: "acme", Org: "acme", Amount: each.Unwrap(), Model: "kai"}); err != nil {
			t.Fatal(err)
		}
		want = want.Add(each)
	}
	if got := pending(t); got != n {
		t.Fatalf("the bus holds %d debits, want %d", got, n)
	}

	q := onQueue(t)
	dctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.Drain(dctx, t.Logf); close(done) }()
	until(t, "the bus to empty", func() bool { return pending(t) == 0 })
	until(t, "the ledger to hold every debit", func() bool { return spent(t, fin).Cmp(want) == 0 })
	until(t, "the queue to empty", func() bool { d, err := q.depth(ctx); return err == nil && d == 0 })
	stop()
	<-done

	// The same debits delivered from the bus again are replays the books hold.
	time.Sleep(10 * time.Millisecond)
	if s := spent(t, fin); s.Cmp(want) != 0 {
		t.Fatalf("the ledger moved %s, want %s", s, want)
	}
}

// pendingOnBus is what the pod's usage stream holds, zero when nothing ever made it.
func pendingOnBus(t *testing.T) uint64 {
	t.Helper()
	js, _, err := stream.Bus()
	if err != nil {
		t.Fatal(err)
	}
	s, err := js.Stream(context.Background(), usageStream)
	if err != nil {
		return 0
	}
	info, err := s.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return info.State.Msgs
}
