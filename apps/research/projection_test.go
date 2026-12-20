package research

// These tests hold the write path to answering before the warehouse does.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
)

// blockedSink is a warehouse that does not answer until it is released.
type blockedSink struct {
	release  chan struct{}
	calls    atomic.Int32
	deadline atomic.Pointer[time.Time]
}

func (b *blockedSink) wait(ctx context.Context) error {
	b.calls.Add(1)
	if d, ok := ctx.Deadline(); ok {
		b.deadline.Store(&d)
	}
	<-b.release
	return nil
}
func (b *blockedSink) rollUp(ctx context.Context, _, _ string, _ []Experiment, _ []Attempt, _ time.Time) error {
	return b.wait(ctx)
}
func (b *blockedSink) rollUpRuns(ctx context.Context, _, _ string, _ []Run, _ time.Time) error {
	return b.wait(ctx)
}
func (b *blockedSink) rollUpArtifact(ctx context.Context, _, _ string, _ ResearchArtifact, _ time.Time) error {
	return b.wait(ctx)
}

// The warehouse is a projection of the store: a write is answered once it has
// committed and shipped, never when a slow or absent datastore has caught up, and
// a datastore that stops answering is bounded, not accumulated.
func TestAWriteIsAnsweredWithoutWaitingOnTheWarehouse(t *testing.T) {
	sink := &blockedSink{release: make(chan struct{})}
	o := ops{s: &cloud.Service[state]{Base: cloud.Base{Log: luxlog.New("test")}, State: state{wh: &projector{sink: sink}}}}
	hand := func() {
		o.mirror("acme", "artifact", func(ctx context.Context, w RollupSink) error {
			return w.rollUpArtifact(ctx, "acme", "p", ResearchArtifact{}, time.Now())
		})
	}

	answered := make(chan struct{})
	go func() { hand(); close(answered) }()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("the write was not answered while the warehouse was blocked")
	}
	for deadline := time.Now().Add(5 * time.Second); sink.calls.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the projection never reached the warehouse")
		}
	}

	// More than the limit in flight: the rest are dropped, not queued behind it.
	for i := 0; i < projectionLimit+10; i++ {
		hand()
	}
	time.Sleep(50 * time.Millisecond)
	if n := o.s.State.wh.inflight.Load(); n != projectionLimit {
		t.Errorf("%d projections in flight, want the limit %d", n, projectionLimit)
	}
	if n := sink.calls.Load(); n > projectionLimit {
		t.Errorf("%d projections reached the warehouse, want at most %d", n, projectionLimit)
	}

	close(sink.release)
	for deadline := time.Now().Add(5 * time.Second); o.s.State.wh.inflight.Load() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("projections never finished")
		}
	}
	if until := sink.deadline.Load(); until == nil || time.Until(*until) > projectionBudget {
		t.Errorf("a projection ran on a context with no deadline within %s: %v", projectionBudget, until)
	}
}
