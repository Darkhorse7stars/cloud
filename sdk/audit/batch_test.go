package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"hanzo.ai/namespace"
)

func TestAsyncBatcher_10000ConcurrentWriters_ContiguousHashChain(t *testing.T) {
	dir := t.TempDir()
	rec, err := OpenWithConfig(dir, "audit", nil, BatchConfig{
		BatchSize:     128,
		FlushInterval: 5 * time.Millisecond,
		MaxPending:    4096,
	})
	if err != nil {
		t.Fatalf("OpenWithConfig: %v", err)
	}
	defer func() { _ = rec.Close() }()

	const totalWriters = 10_000
	ctx := context.Background()
	errs := make([]error, totalWriters)

	var wg sync.WaitGroup
	wg.Add(totalWriters)
	for i := range totalWriters {
		go func(idx int) {
			defer wg.Done()
			r := sampleRecord("POST /v1/agents/turns")
			r.RequestID = fmt.Sprintf("req-%05d", idx)
			errs[idx] = rec.AppendAsync(ctx, r)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("AppendAsync[%d] failed: %v", i, err)
		}
	}

	if err := rec.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	iv, err := rec.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if iv.Verdict != Intact || iv.Count != totalWriters || iv.BrokenAt != -1 {
		t.Fatalf("Verify = %+v, want Intact count=%d brokenAt=-1", iv, totalWriters)
	}

	// Verify every single request ID landed exactly once with gapless seq 0..9999.
	seen := make(map[string]bool, totalWriters)
	var expectSeq uint64
	for offset := uint64(0); offset < totalWriters; {
		recs, err := page(ctx, rec.db, offset)
		if err != nil {
			t.Fatalf("page(%d): %v", offset, err)
		}
		if len(recs) == 0 {
			break
		}
		for _, r := range recs {
			if r.Seq != expectSeq {
				t.Fatalf("seq gap: got %d, want %d", r.Seq, expectSeq)
			}
			expectSeq++
			if seen[r.RequestID] {
				t.Fatalf("duplicate record for RequestID %s", r.RequestID)
			}
			seen[r.RequestID] = true
		}
		offset += uint64(len(recs))
	}
	if len(seen) != totalWriters {
		t.Fatalf("unique RequestIDs = %d, want %d", len(seen), totalWriters)
	}

	stats := rec.BatchStats()
	if stats.Enqueued != totalWriters || stats.Flushed != totalWriters || stats.Pending != 0 {
		t.Fatalf("BatchStats = %+v, want Enqueued=%d Flushed=%d Pending=0", stats, totalWriters, totalWriters)
	}
	if stats.Batches >= totalWriters/2 {
		t.Fatalf("expected batching across 10,000 writers, got %d batches", stats.Batches)
	}

	// Ensure no leftover WAL segment files remain after flush.
	walPrefix, err := namespace.Path(dir, namespace.System(), "audit")
	if err != nil {
		t.Fatalf("namespace.Path: %v", err)
	}
	segs, err := listWALSegments(walPrefix)
	if err != nil {
		t.Fatalf("listWALSegments: %v", err)
	}
	if len(segs) != 0 {
		t.Fatalf("expected 0 remaining WAL segments after Flush, got %d", len(segs))
	}
}

func TestAsyncBatcher_FlushAndCloseZeroDrops(t *testing.T) {
	dir := t.TempDir()
	// Long FlushInterval ensures records are only flushed by Flush/Sync/Close.
	rec, err := OpenWithConfig(dir, "audit", nil, BatchConfig{
		BatchSize:     512,
		FlushInterval: 10 * time.Second,
		MaxPending:    2048,
	})
	if err != nil {
		t.Fatalf("OpenWithConfig: %v", err)
	}
	ctx := context.Background()

	for i := range 50 {
		r := sampleRecord("GET /v1/kms/secrets")
		r.RequestID = fmt.Sprintf("flush-%d", i)
		if err := rec.AppendAsync(ctx, r); err != nil {
			t.Fatalf("AppendAsync flush-%d: %v", i, err)
		}
	}
	if err := rec.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if c, _ := rec.Head(); c != 50 {
		t.Fatalf("after Flush: head count = %d, want 50", c)
	}

	for i := range 50 {
		r := sampleRecord("GET /v1/kms/secrets")
		r.RequestID = fmt.Sprintf("sync-%d", i)
		if err := rec.AppendAsync(ctx, r); err != nil {
			t.Fatalf("AppendAsync sync-%d: %v", i, err)
		}
	}
	if err := rec.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if c, _ := rec.Head(); c != 100 {
		t.Fatalf("after Sync: head count = %d, want 100", c)
	}

	// Enqueue 73 records and immediately Close without calling Flush.
	for i := range 73 {
		r := sampleRecord("POST /v1/agents/turns")
		r.RequestID = fmt.Sprintf("close-%d", i)
		if err := rec.AppendAsync(ctx, r); err != nil {
			t.Fatalf("AppendAsync close-%d: %v", i, err)
		}
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify all 173 records survived shutdown with an intact chain.
	again, err := Open(dir, "audit", nil)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = again.Close() }()

	iv, err := again.Verify(ctx)
	if err != nil || iv.Verdict != Intact || iv.Count != 173 {
		t.Fatalf("reopened Verify = %+v, %v; want Intact count=173", iv, err)
	}
}

func TestAsyncBatcher_CrashRecovery(t *testing.T) {
	t.Run("UncommittedWALSegments", func(t *testing.T) {
		dir := t.TempDir()
		ctx := context.Background()

		// Seed 5 committed records first.
		rec, err := Open(dir, "audit", nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := range 5 {
			r := sampleRecord("POST /v1/seed")
			r.RequestID = fmt.Sprintf("seed-%d", i)
			if _, err := rec.Append(ctx, r); err != nil {
				t.Fatalf("seed append %d: %v", i, err)
			}
		}
		if err := rec.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Simulate SIGKILL after AppendAsync wrote two WAL segments before DB commit.
		walPrefix, err := namespace.Path(dir, namespace.System(), "audit")
		if err != nil {
			t.Fatalf("namespace.Path: %v", err)
		}
		writeSeg := func(id uint64, count int, tag string) {
			seg, err := openWALSegment(walPrefix, id)
			if err != nil {
				t.Fatalf("openWALSegment(%d): %v", id, err)
			}
			for i := range count {
				r := sampleRecord("POST /v1/crash/" + tag)
				r.Time = time.Now().UTC().Add(time.Duration(id*1000+uint64(i)) * time.Microsecond)
				r.RequestID = fmt.Sprintf("%s-%02d", tag, i)
				payload, err := canonicalBytes(r)
				if err != nil {
					t.Fatalf("canonicalBytes: %v", err)
				}
				if err := seg.appendFrame(payload); err != nil {
					t.Fatalf("appendFrame: %v", err)
				}
			}
			if err := seg.close(); err != nil {
				t.Fatalf("seg.close: %v", err)
			}
		}
		writeSeg(1, 15, "seg1")
		writeSeg(2, 12, "seg2")

		// Reopen — WAL recovery must replay seg1 then seg2 onto seq 5..31.
		reopened, err := Open(dir, "audit", nil)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		if got := reopened.BatchStats().Recovered; got != 27 {
			t.Fatalf("Recovered = %d, want 27", got)
		}
		iv, err := reopened.Verify(ctx)
		if err != nil || iv.Verdict != Intact || iv.Count != 32 {
			t.Fatalf("Verify after crash recovery = %+v, %v; want Intact count=32", iv, err)
		}
		// Confirm exact segment ordering: seq 5 is seg1-00, seq 20 is seg2-00.
		rows, _, err := reopened.Query(ctx, Filter{Limit: 100})
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		bySeq := make(map[uint64]Record, len(rows))
		for _, r := range rows {
			bySeq[r.Seq] = r
		}
		if bySeq[5].RequestID != "seg1-00" || bySeq[19].RequestID != "seg1-14" ||
			bySeq[20].RequestID != "seg2-00" || bySeq[31].RequestID != "seg2-11" {
			t.Fatalf("recovered ordering mismatch: seq5=%s seq19=%s seq20=%s seq31=%s",
				bySeq[5].RequestID, bySeq[19].RequestID, bySeq[20].RequestID, bySeq[31].RequestID)
		}
		segs, _ := listWALSegments(walPrefix)
		if len(segs) != 0 {
			t.Fatalf("expected 0 WAL segments after recovery, got %d", len(segs))
		}
	})

	t.Run("TornTailFrameRecoveredCleanly", func(t *testing.T) {
		dir := t.TempDir()
		ctx := context.Background()

		// Initialize empty DB and close cleanly.
		rec, err := Open(dir, "audit", nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := rec.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		walPrefix, err := namespace.Path(dir, namespace.System(), "audit")
		if err != nil {
			t.Fatalf("namespace.Path: %v", err)
		}
		seg, err := openWALSegment(walPrefix, 1)
		if err != nil {
			t.Fatalf("openWALSegment: %v", err)
		}
		for i := range 10 {
			r := sampleRecord("GET /v1/kms/secrets")
			r.Time = time.Now().UTC().Add(time.Duration(i) * time.Microsecond)
			r.RequestID = fmt.Sprintf("valid-%d", i)
			payload, _ := canonicalBytes(r)
			if err := seg.appendFrame(payload); err != nil {
				t.Fatalf("appendFrame: %v", err)
			}
		}
		// Append a partial/corrupted tail frame simulating power loss mid-write.
		if _, err := seg.file.Write([]byte{0x00, 0x00, 0x01, 0x00, 0xde, 0xad, 0xbe, 0xef, '{', '"', 'x'}); err != nil {
			t.Fatalf("write torn tail: %v", err)
		}
		_ = seg.close()

		reopened, err := Open(dir, "audit", nil)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		if got := reopened.BatchStats().Recovered; got != 10 {
			t.Fatalf("Recovered = %d, want 10", got)
		}
		iv, err := reopened.Verify(ctx)
		if err != nil || iv.Verdict != Intact || iv.Count != 10 {
			t.Fatalf("Verify = %+v, %v; want Intact count=10", iv, err)
		}
	})

	t.Run("PostCommitOrphanWALDeduplicated", func(t *testing.T) {
		dir := t.TempDir()
		ctx := context.Background()

		rec, err := Open(dir, "audit", nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		committed := make([]Record, 8)
		for i := range 8 {
			r := sampleRecord("POST /v1/agents/turns")
			r.Time = time.Now().UTC().Add(time.Duration(i) * time.Microsecond)
			r.RequestID = fmt.Sprintf("dup-%d", i)
			out, err := rec.Append(ctx, r)
			if err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
			committed[i] = out
		}
		if err := rec.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Simulate SIGKILL right after tx.Commit() before os.Remove(segPath).
		walPrefix, err := namespace.Path(dir, namespace.System(), "audit")
		if err != nil {
			t.Fatalf("namespace.Path: %v", err)
		}
		seg, err := openWALSegment(walPrefix, 1)
		if err != nil {
			t.Fatalf("openWALSegment: %v", err)
		}
		for _, r := range committed {
			payload, _ := canonicalBytes(r)
			if err := seg.appendFrame(payload); err != nil {
				t.Fatalf("appendFrame: %v", err)
			}
		}
		_ = seg.close()

		reopened, err := Open(dir, "audit", nil)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		if got := reopened.BatchStats().Recovered; got != 0 {
			t.Fatalf("Recovered = %d, want 0 (already committed)", got)
		}
		iv, err := reopened.Verify(ctx)
		if err != nil || iv.Verdict != Intact || iv.Count != 8 {
			t.Fatalf("Verify = %+v, %v; want Intact count=8", iv, err)
		}
		segs, _ := listWALSegments(walPrefix)
		if len(segs) != 0 {
			t.Fatalf("orphan WAL segment was not cleaned up")
		}
	})
}

func TestAsyncBatcher_BackpressureBounded(t *testing.T) {
	rec, err := OpenWithConfig(t.TempDir(), "audit", nil, BatchConfig{
		BatchSize:     4,
		FlushInterval: 5 * time.Millisecond,
		MaxPending:    8,
	})
	if err != nil {
		t.Fatalf("OpenWithConfig: %v", err)
	}
	defer func() { _ = rec.Close() }()

	// Stall the DB writer by holding rec.mu so the async queue fills to MaxPending.
	rec.mu.Lock()
	for i := range 8 {
		r := sampleRecord("POST /v1/agents/turns")
		r.RequestID = fmt.Sprintf("bp-%d", i)
		if err := rec.AppendAsync(context.Background(), r); err != nil {
			rec.mu.Unlock()
			t.Fatalf("AppendAsync %d: %v", i, err)
		}
	}
	// 9th enqueue with bounded timeout must fail closed with ErrQueueFull.
	bpCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err = rec.AppendAsync(bpCtx, sampleRecord("POST /v1/agents/turns"))
	cancel()
	if !errors.Is(err, ErrQueueFull) {
		rec.mu.Unlock()
		t.Fatalf("9th AppendAsync err = %v, want ErrQueueFull", err)
	}
	if b := rec.Behind(); b <= 0 {
		rec.mu.Unlock()
		t.Fatalf("Behind() = %v while stalled, want > 0", b)
	}
	// Release DB writer — queued records drain and new appends succeed.
	rec.mu.Unlock()

	if err := rec.AppendAsync(context.Background(), sampleRecord("POST /v1/agents/turns")); err != nil {
		t.Fatalf("AppendAsync after release: %v", err)
	}
	if err := rec.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	iv, err := rec.Verify(context.Background())
	if err != nil || iv.Verdict != Intact || iv.Count != 9 {
		t.Fatalf("Verify = %+v, %v; want Intact count=9", iv, err)
	}
}

func TestAsyncBatcher_StrictSyncEscapeHatchAndFIFO(t *testing.T) {
	rec, err := OpenWithConfig(t.TempDir(), "audit", nil, BatchConfig{
		BatchSize:     256,
		FlushInterval: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("OpenWithConfig: %v", err)
	}
	defer func() { _ = rec.Close() }()
	ctx := context.Background()

	for i := range 5 {
		r := sampleRecord("GET /v1/kms/secrets")
		r.RequestID = fmt.Sprintf("async-%d", i)
		if err := rec.AppendAsync(ctx, r); err != nil {
			t.Fatalf("AppendAsync %d: %v", i, err)
		}
	}

	// Critical security mutation via AppendSync must flush async-0..4 first so
	// strict FIFO ordering is preserved and the critical record is immediately durable.
	crit := sampleRecord("POST /v1/kms/sign")
	crit.RequestID = "crit-sync"
	sealed, err := rec.AppendSync(ctx, crit)
	if err != nil {
		t.Fatalf("AppendSync: %v", err)
	}
	if sealed.Seq != 5 {
		t.Fatalf("critical sync record seq = %d, want 5 (after 5 async records)", sealed.Seq)
	}
	iv, err := rec.Verify(ctx)
	if err != nil || iv.Verdict != Intact || iv.Count != 6 {
		t.Fatalf("Verify = %+v, %v; want Intact count=6", iv, err)
	}
}

func TestAsyncBatcher_InvalidRecordRejectedSynchronously(t *testing.T) {
	rec, err := Open(t.TempDir(), "audit", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = rec.Close() }()
	ctx := context.Background()

	badNul := sampleRecord("POST /v1/bad\x00path")
	if err := rec.AppendAsync(ctx, badNul); err == nil {
		t.Fatal("expected error for record with NUL byte")
	}

	badJSON := sampleRecord("POST /v1/badjson")
	badJSON.Before = json.RawMessage("{not-json")
	if err := rec.AppendAsync(ctx, badJSON); err == nil {
		t.Fatal("expected error for record with invalid Before JSON")
	}

	// Subsequent valid record lands cleanly at seq 0.
	if err := rec.AppendAsync(ctx, sampleRecord("POST /v1/ok")); err != nil {
		t.Fatalf("valid AppendAsync failed: %v", err)
	}
	iv, err := rec.Verify(ctx)
	if err != nil || iv.Verdict != Intact || iv.Count != 1 {
		t.Fatalf("Verify = %+v, %v; want Intact count=1", iv, err)
	}
}

func TestAsyncBatcher_AppendAfterCloseFailsClosed(t *testing.T) {
	rec, err := Open(t.TempDir(), "audit", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := rec.AppendAsync(context.Background(), sampleRecord("POST /v1/x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("AppendAsync after Close = %v, want ErrClosed", err)
	}
	if _, err := rec.Append(context.Background(), sampleRecord("POST /v1/x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Append after Close = %v, want ErrClosed", err)
	}
}

func TestAsyncBatcher_PeriodicFlushWithinInterval(t *testing.T) {
	rec, err := OpenWithConfig(t.TempDir(), "audit", nil, BatchConfig{
		BatchSize:     256,
		FlushInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("OpenWithConfig: %v", err)
	}
	defer func() { _ = rec.Close() }()

	for i := range 3 {
		r := sampleRecord("GET /v1/kms/secrets")
		r.RequestID = fmt.Sprintf("tick-%d", i)
		if err := rec.AppendAsync(context.Background(), r); err != nil {
			t.Fatalf("AppendAsync %d: %v", i, err)
		}
	}

	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		st := rec.BatchStats()
		if st.Flushed == 3 && st.Pending == 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("records did not auto-flush within interval: %+v", rec.BatchStats())
}
