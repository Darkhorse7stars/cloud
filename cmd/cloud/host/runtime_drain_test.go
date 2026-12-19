// Copyright 2026 Hanzo AI, Inc. All rights reserved.

package host

import (
	"context"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/plane"
)

// Done is evaluated at the select after Drain has registered its waiter.
// Synchronizing here exercises a blocked waiter without guessing a sleep.
type drainWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *drainWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestHostDrainIgnoresOpenWireAndStreamAfterLastJob(t *testing.T) {
	st := &pluginState{}
	rt := &pluginRuntime{plugins: map[string]*pluginState{"test": st}}
	st.addActiveLocked(plane.ActivityWire, 1)
	st.addActiveLocked(plane.ActivityStream, 1)
	evict := st.drainWaitLocked()
	for _, kind := range []plane.ActivityKind{plane.ActivityJob, plane.ActivityHTTP, plane.ActivityPlane} {
		st.mu.Lock()
		st.addActiveLocked(kind, 1)
		st.mu.Unlock()
		timeout, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ctx := &drainWaitContext{Context: timeout, waiting: make(chan struct{})}
		done := make(chan error, 1)
		go func() { done <- rt.Drain(ctx) }()
		select {
		case <-ctx.waiting:
		case err := <-done:
			cancel()
			t.Fatalf("Drain did not wait for %v: %v", kind, err)
		case <-timeout.Done():
			cancel()
			t.Fatal("Drain did not register a waiter")
		}
		st.mu.Lock()
		st.addActiveLocked(kind, -1)
		st.mu.Unlock()
		err := <-done
		cancel()
		if err != nil {
			t.Fatalf("Drain after releasing %v: %v", kind, err)
		}
		select {
		case <-evict:
			t.Fatal("eviction woke with a live wire and stream")
		default:
		}
	}
	st.addActiveLocked(plane.ActivityWire, -1)
	select {
	case <-evict:
		t.Fatal("eviction woke with a live stream")
	default:
	}
	st.addActiveLocked(plane.ActivityStream, -1)
	select {
	case <-evict:
	default:
		t.Fatal("eviction did not wake after all activity stopped")
	}
}
