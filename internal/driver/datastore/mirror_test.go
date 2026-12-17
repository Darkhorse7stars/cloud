package datastore

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/pq"
	"hanzo.ai/cloud/sdk/audit"
)

func TestMirrorBatchesAndFlushesOnClose(t *testing.T) {
	var mu sync.Mutex
	var batches [][]uint64

	m := newMirrorWithConfig(nil, "hanzo.audit_log", nil, func(_ context.Context, recs []audit.Record) error {
		seqs := make([]uint64, len(recs))
		for i, r := range recs {
			seqs[i] = r.Seq
		}
		mu.Lock()
		batches = append(batches, seqs)
		mu.Unlock()
		return nil
	}, mirrorConfig{flushEvery: 50 * time.Millisecond})

	for i := uint64(1); i <= 5; i++ {
		if err := m.Append(context.Background(), audit.Record{Seq: i, Time: time.Now()}); err != nil {
			t.Fatalf("Append(%d): %v", i, err)
		}
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	total := 0
	for _, b := range batches {
		total += len(b)
	}
	if total != 5 {
		t.Fatalf("flushed total = %d, want 5 (batches=%v)", total, batches)
	}
	if len(batches) > 2 {
		t.Fatalf("expected batched flushes, got %d separate batches: %v", len(batches), batches)
	}

	// Post-close Append is a safe non-panicking no-op.
	if err := m.Append(context.Background(), audit.Record{Seq: 6}); err != nil {
		t.Fatalf("post-close Append: %v", err)
	}
}

func TestMirrorDropsNonBlockinglyWhenQueueFull(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	m := newMirrorWithConfig(nil, "hanzo.audit_log", nil, func(_ context.Context, _ []audit.Record) error {
		once.Do(func() {
			close(started)
			<-release
		})
		return nil
	}, mirrorConfig{flushEvery: time.Millisecond, batchMax: 1})

	// Trigger the blocking flush on the first record.
	_ = m.Append(context.Background(), audit.Record{Seq: 1})
	<-started

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := uint64(2); i <= mirrorQueueSize+20; i++ {
			_ = m.Append(context.Background(), audit.Record{Seq: i})
		}
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("Append blocked when mirror queue was full")
	}

	if got := m.dropped.Load(); got == 0 {
		close(release)
		t.Fatal("expected dropped > 0 when mirror queue was saturated")
	}

	close(release)
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMirrorNewFailsClosedWhenRequirePQWithoutTLS(t *testing.T) {
	t.Setenv("CLOUD_AUDIT_DATASTORE_ADDR", "127.0.0.1:9000")
	t.Setenv("CLOUD_AUDIT_DATASTORE_TLS", "")
	t.Setenv(pq.RequirePQEnv, "true")
	if _, err := New(nil); !errors.Is(err, pq.ErrPQRequired) {
		t.Fatalf("New() without TLS when RequirePQ=true: err=%v, want pq.ErrPQRequired", err)
	}
}
