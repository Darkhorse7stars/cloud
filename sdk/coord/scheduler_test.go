package coord

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunAsLeader_EventDrivenSingleLeader(t *testing.T) {
	kv := newMem()
	st := newCAS()
	a := pod(t, kv, "pod-a", true, st)
	b := pod(t, kv, "pod-b", true, st)

	wakeA := make(chan struct{}, 1)
	wakeB := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var runsA, runsB atomic.Int32
	doneA := make(chan struct{})
	doneB := make(chan struct{})

	go func() {
		defer close(doneA)
		a.RunAsLeader(ctx, "sched:event", wakeA, 0, func(context.Context) {
			runsA.Add(1)
		})
	}()
	go func() {
		defer close(doneB)
		b.RunAsLeader(ctx, "sched:event", wakeB, 0, func(context.Context) {
			runsB.Add(1)
		})
	}()

	// Wait until one pod holds the lease cleanly.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a.Lead("sched:event").Hold(ctx) == nil || b.Lead("sched:event").Hold(ctx) == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Send wake signals to both replicas: strictly ONE leader executes.
	Wake(wakeA)
	Wake(wakeB)

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && runsA.Load()+runsB.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	total := runsA.Load() + runsB.Load()
	if total != 1 {
		t.Fatalf("total runs across 2 replicas = %d (a=%d, b=%d), want strictly 1", total, runsA.Load(), runsB.Load())
	}

	cancel()
	select {
	case <-doneA:
	case <-time.After(time.Second):
		t.Fatal("pod-a did not exit on cancel")
	}
	select {
	case <-doneB:
	case <-time.After(time.Second):
		t.Fatal("pod-b did not exit on cancel")
	}
}

func TestRunAsLeader_SafetyFallbackAndResetOnWake(t *testing.T) {
	m := NewMemory()
	p := m.Pod("solo")
	t.Cleanup(func() { p.Close(context.Background()) })

	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var runs atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunAsLeader(ctx, p, "sched:safety", wake, 60*time.Millisecond, func(context.Context) {
			runs.Add(1)
		})
	}()

	// Trigger immediately via wake before the 60ms safety timer fires.
	Wake(wake)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && runs.Load() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	if runs.Load() < 1 {
		t.Fatal("wake did not trigger leader pass")
	}

	// Let safety timer fire once while idle.
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) && runs.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if runs.Load() < 2 {
		t.Fatalf("safety fallback did not fire while idle (runs=%d)", runs.Load())
	}

	cancel()
	<-done
}

func TestRunAsLeader_NoOpWhenNoTriggers(t *testing.T) {
	m := NewMemory()
	p := m.Pod("noop")
	t.Cleanup(func() { p.Close(context.Background()) })

	// Must return immediately without blocking or leaking.
	RunAsLeader(context.Background(), p, "sched:noop", nil, 0, func(context.Context) {
		t.Fatal("must not run when wake=nil and safetyInterval=0")
	})

	// Closed wake channel with no safetyInterval returns immediately.
	closed := make(chan struct{})
	close(closed)
	RunAsLeader(context.Background(), p, "sched:closed", closed, 0, func(context.Context) {
		t.Fatal("must not run on closed wake channel")
	})

	// Wake on nil or full channel never blocks.
	Wake(nil)
	ch := make(chan struct{}, 1)
	Wake(ch)
	Wake(ch)
}
