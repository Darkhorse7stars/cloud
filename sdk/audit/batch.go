package audit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Default async durable WAL batcher tuning.
const (
	defaultBatchSize     = 128
	defaultFlushInterval = 5 * time.Millisecond
	defaultMaxPending    = maxQueue
)

// ErrClosed is returned by Append / AppendAsync / Flush after Recorder.Close
// has begun, preserving AU-5 fail-closed behavior at shutdown.
var ErrClosed = errors.New("audit: recorder closed")

// BatchConfig tunes the asynchronous durable WAL audit batcher. Zero values
// select safe production defaults (BatchSize=128, FlushInterval=5ms,
// MaxPending=4096, WAL enabled when a local data directory is present).
type BatchConfig struct {
	// BatchSize is the record count that triggers an immediate background
	// commit (default 128, clamped to [1, maxBatch]).
	BatchSize int
	// FlushInterval is the maximum delay before an enqueued async record is
	// committed to the database (default 5ms).
	FlushInterval time.Duration
	// MaxPending bounds total buffered + in-flight async records before
	// AppendAsync applies backpressure / fails closed with ErrQueueFull
	// (default 4096).
	MaxPending int
	// DisableWAL disables writing async records to local append-only WAL
	// segments prior to database commit. Leave false in production.
	DisableWAL bool
}

func (c BatchConfig) normalized() BatchConfig {
	if c.BatchSize <= 0 {
		c.BatchSize = defaultBatchSize
	}
	if c.BatchSize > maxBatch {
		c.BatchSize = maxBatch
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = defaultFlushInterval
	}
	if c.MaxPending <= 0 {
		c.MaxPending = defaultMaxPending
	}
	return c
}

// BatchStats reports cumulative async batcher counters for observability and tests.
type BatchStats struct {
	Enqueued  uint64
	Flushed   uint64
	Batches   uint64
	Recovered uint64
	Pending   uint64
}

type pendingEntry struct {
	rec Record
	at  time.Time
	gen uint64
}

type walBatch struct {
	entries []pendingEntry
	segPath string
}

type flushWaiter struct {
	target uint64
	ch     chan error
}

// asyncBatcher owns the single-writer background goroutine and segmented local
// WAL for a Recorder. Lock discipline: b.mu is a strict leaf lock — it is never
// held while acquiring r.mu or performing SQL I/O.
type asyncBatcher struct {
	rec       *Recorder
	walPrefix string
	cfg       BatchConfig

	mu           sync.Mutex
	cur          []pendingEntry
	curSeg       *walSegment
	ready        []walBatch
	committingAt time.Time
	nextSegID    uint64
	enqueuedGen  uint64
	committedGen uint64
	inFlight     int
	flushWaiters []*flushWaiter
	spaceCh      chan struct{}
	closed       bool
	closeErr     error

	pendingAtomic atomic.Int64
	closedAtomic  atomic.Bool
	enqueued      atomic.Uint64
	flushed       atomic.Uint64
	batches       atomic.Uint64
	recovered     atomic.Uint64

	wakeCh   chan struct{}
	closedCh chan struct{}
	doneCh   chan struct{}
}

func newAsyncBatcher(rec *Recorder, walPrefix string, startSegID uint64, recovered uint64, cfg BatchConfig) *asyncBatcher {
	cfg = cfg.normalized()
	if startSegID == 0 {
		startSegID = 1
	}
	b := &asyncBatcher{
		rec:       rec,
		walPrefix: walPrefix,
		cfg:       cfg,
		nextSegID: startSegID,
		spaceCh:   make(chan struct{}),
		wakeCh:    make(chan struct{}, 1),
		closedCh:  make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	b.recovered.Store(recovered)
	go b.run()
	return b
}

func (b *asyncBatcher) wake() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *asyncBatcher) hasPending() bool {
	return b != nil && b.pendingAtomic.Load() > 0
}

func (b *asyncBatcher) isClosed() bool {
	return b != nil && b.closedAtomic.Load()
}

func (b *asyncBatcher) behind() time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.committingAt.IsZero() {
		return time.Since(b.committingAt)
	}
	if len(b.ready) > 0 && len(b.ready[0].entries) > 0 {
		return time.Since(b.ready[0].entries[0].at)
	}
	if len(b.cur) > 0 {
		return time.Since(b.cur[0].at)
	}
	return 0
}

func (b *asyncBatcher) stats() BatchStats {
	if b == nil {
		return BatchStats{}
	}
	p := b.pendingAtomic.Load()
	if p < 0 {
		p = 0
	}
	return BatchStats{
		Enqueued:  b.enqueued.Load(),
		Flushed:   b.flushed.Load(),
		Batches:   b.batches.Load(),
		Recovered: b.recovered.Load(),
		Pending:   uint64(p),
	}
}

// enqueue validates rec, appends it to the active WAL segment (if enabled) and
// in-memory batch buffer, applying bounded backpressure if MaxPending is full.
func (b *asyncBatcher) enqueue(ctx context.Context, rec Record) error {
	if err := texts(rec); err != nil {
		return fmt.Errorf("audit: seal: %w", err)
	}
	// Pre-marshal outside b.mu so JSON encoding runs in parallel across request
	// goroutines and never contends on the batcher lock. Also verifies Before/After
	// JSON validity synchronously before accepting the record.
	var payload []byte
	if b.walPrefix != "" {
		var err error
		payload, err = canonicalBytes(rec)
		if err != nil {
			return fmt.Errorf("audit: seal: %w", err)
		}
	} else {
		if _, err := canonicalBytes(rec); err != nil {
			return fmt.Errorf("audit: seal: %w", err)
		}
	}

	now := time.Now()
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return ErrClosed
		}
		if b.inFlight >= b.cfg.MaxPending {
			waitCh := b.spaceCh
			b.mu.Unlock()
			b.wake()
			select {
			case <-waitCh:
				continue
			case <-b.closedCh:
				return ErrClosed
			case <-ctx.Done():
				return fmt.Errorf("%w: %v", ErrQueueFull, ctx.Err())
			}
		}

		// Write to local append-only WAL segment while holding b.mu so WAL order
		// matches in-memory batch order identically.
		if b.walPrefix != "" {
			if b.curSeg == nil {
				seg, err := openWALSegment(b.walPrefix, b.nextSegID)
				if err != nil {
					b.mu.Unlock()
					return err
				}
				b.nextSegID++
				b.curSeg = seg
			}
			if err := b.curSeg.appendFrame(payload); err != nil {
				b.mu.Unlock()
				return err
			}
		}

		b.enqueuedGen++
		gen := b.enqueuedGen
		b.cur = append(b.cur, pendingEntry{rec: rec, at: now, gen: gen})
		b.inFlight++
		b.pendingAtomic.Store(int64(b.inFlight))
		b.enqueued.Add(1)

		shouldWake := false
		if len(b.cur) >= b.cfg.BatchSize {
			shouldWake = true
			// Only force-rotate on the hot path if cur reaches maxBatch before
			// the background writer wakes, avoiding unnecessary open/close churn.
			if len(b.cur) >= maxBatch {
				b.sealCurrentLocked()
			}
		}
		b.mu.Unlock()

		if shouldWake {
			b.wake()
		}
		return nil
	}
}

// sealCurrentLocked moves b.cur (and closes b.curSeg) onto b.ready as one
// atomic batch of <= BatchSize records. Caller holds b.mu.
func (b *asyncBatcher) sealCurrentLocked() {
	if len(b.cur) == 0 {
		return
	}
	var segPath string
	if b.curSeg != nil {
		segPath = b.curSeg.path
		_ = b.curSeg.close()
		b.curSeg = nil
	}
	b.ready = append(b.ready, walBatch{
		entries: b.cur,
		segPath: segPath,
	})
	b.cur = nil
}

// takeNextLocked pops the oldest ready batch (or seals cur if none ready).
// Caller holds b.mu.
func (b *asyncBatcher) takeNextLocked() (walBatch, bool) {
	if len(b.ready) == 0 {
		b.sealCurrentLocked()
	}
	if len(b.ready) == 0 {
		return walBatch{}, false
	}
	wb := b.ready[0]
	b.ready[0] = walBatch{}
	b.ready = b.ready[1:]
	return wb, true
}

// flush forces immediate commit of all records enqueued at or before the call
// and waits until they are durable in audit_log (or ctx expires / commit fails).
func (b *asyncBatcher) flush(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	target := b.enqueuedGen
	if b.committedGen >= target && b.inFlight == 0 {
		b.mu.Unlock()
		return nil
	}
	if b.closed {
		b.mu.Unlock()
		select {
		case <-b.doneCh:
			b.mu.Lock()
			err := b.closeErr
			b.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	fw := &flushWaiter{target: target, ch: make(chan error, 1)}
	b.flushWaiters = append(b.flushWaiters, fw)
	b.mu.Unlock()

	b.wake()

	select {
	case err := <-fw.ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// close stops accepting new async records, drains all buffered records into
// audit_log, and waits for the background writer goroutine to exit.
func (b *asyncBatcher) close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		b.closedAtomic.Store(true)
		close(b.closedCh)
		b.sealCurrentLocked()
	}
	b.mu.Unlock()

	b.wake()
	<-b.doneCh

	b.mu.Lock()
	err := b.closeErr
	b.mu.Unlock()
	return err
}

// run is the single-writer background goroutine that drains batches into
// audit_log on batch-size wakeup, periodic flush tick, explicit Flush, or Close.
func (b *asyncBatcher) run() {
	defer close(b.doneCh)
	ticker := time.NewTicker(b.cfg.FlushInterval)
	defer ticker.Stop()

	for {
		drainedAll := b.drainAll()

		b.mu.Lock()
		done := b.closed && (drainedAll || b.closeErr != nil)
		if done && b.curSeg != nil {
			_ = b.curSeg.close()
			b.curSeg = nil
		}
		b.mu.Unlock()
		if done {
			return
		}

		select {
		case <-b.wakeCh:
		case <-ticker.C:
		case <-b.closedCh:
		}
	}
}

// drainAll commits queued batches sequentially until the queue is empty or a
// commit fails. Returns true if the queue became empty.
func (b *asyncBatcher) drainAll() bool {
	for {
		b.mu.Lock()
		wb, ok := b.takeNextLocked()
		if ok && len(wb.entries) > 0 {
			b.committingAt = wb.entries[0].at
		}
		b.mu.Unlock()
		if !ok {
			return true
		}

		err := b.rec.commitAsyncBatch(context.Background(), wb.entries)
		if err != nil {
			b.handleCommitFailure(wb, err)
			return false
		}

		if wb.segPath != "" {
			_ = os.Remove(wb.segPath)
		}

		lastGen := wb.entries[len(wb.entries)-1].gen
		n := len(wb.entries)
		b.mu.Lock()
		b.committingAt = time.Time{}
		if lastGen > b.committedGen {
			b.committedGen = lastGen
		}
		b.inFlight -= n
		b.pendingAtomic.Store(int64(b.inFlight))
		b.flushed.Add(uint64(n))
		b.batches.Add(1)
		b.notifyFlushWaitersLocked(b.committedGen, nil)
		close(b.spaceCh)
		b.spaceCh = make(chan struct{})
		b.mu.Unlock()
	}
}

func (b *asyncBatcher) handleCommitFailure(wb walBatch, err error) {
	lastGen := wb.entries[len(wb.entries)-1].gen
	b.mu.Lock()
	defer b.mu.Unlock()
	b.committingAt = time.Time{}
	// Keep failed batch at the front of ready (and its WAL segment on disk) so
	// no record is ever dropped and FIFO ordering is preserved on retry.
	b.ready = append([]walBatch{wb}, b.ready...)
	b.notifyFlushWaitersLocked(lastGen, err)
	if b.closed {
		b.closeErr = err
		// Fail any remaining flush waiters so Shutdown never hangs.
		b.notifyFlushWaitersLocked(^uint64(0), err)
	}
}

func (b *asyncBatcher) notifyFlushWaitersLocked(upToGen uint64, err error) {
	if len(b.flushWaiters) == 0 {
		return
	}
	kept := b.flushWaiters[:0]
	for _, fw := range b.flushWaiters {
		if fw.target <= upToGen {
			fw.ch <- err
		} else {
			kept = append(kept, fw)
		}
	}
	b.flushWaiters = kept
}

// commitAsyncBatch seals and inserts entries in one atomic DB transaction under
// r.mu and dispatches the best-effort OLAP mirror asynchronously.
func (r *Recorder) commitAsyncBatch(ctx context.Context, entries []pendingEntry) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commitWithin)
	defer cancel()

	waiters := make([]*waiter, len(entries))
	for i, e := range entries {
		waiters[i] = &waiter{rec: e.rec, at: e.at, done: make(chan written, 1)}
	}

	r.mu.Lock()
	sealed, _, err := r.write(ctx, waiters)
	r.mu.Unlock()
	if err != nil {
		return fmt.Errorf("audit: persist: %w", err)
	}
	r.dispatchMirror(sealed)
	return nil
}

// recoverWAL replays any surviving local WAL segments on Open in ascending
// segment order, preserving gapless hash-chain integrity with idempotent tail
// deduplication if a crash occurred between DB commit and WAL unlink.
func (r *Recorder) recoverWAL(ctx context.Context, walPrefix string) (nextSegID uint64, recovered uint64, err error) {
	segs, err := listWALSegments(walPrefix)
	if err != nil {
		return 1, 0, err
	}
	nextSegID = 1
	for _, seg := range segs {
		if seg.id >= nextSegID {
			nextSegID = seg.id + 1
		}
		recs, err := readWALSegment(seg.path)
		if err != nil {
			return nextSegID, recovered, err
		}
		if len(recs) == 0 {
			_ = os.Remove(seg.path)
			continue
		}
		dup, err := r.tailMatches(ctx, recs)
		if err != nil {
			return nextSegID, recovered, err
		}
		if dup {
			_ = os.Remove(seg.path)
			continue
		}
		for len(recs) > 0 {
			n := min(len(recs), maxBatch)
			chunk := recs[:n]
			entries := make([]pendingEntry, len(chunk))
			now := time.Now()
			for i, rec := range chunk {
				entries[i] = pendingEntry{rec: rec, at: now}
			}
			if err := r.commitAsyncBatch(ctx, entries); err != nil {
				return nextSegID, recovered, fmt.Errorf("audit: wal recovery commit %s: %w", seg.path, err)
			}
			recovered += uint64(len(chunk))
			recs = recs[n:]
		}
		_ = os.Remove(seg.path)
	}
	return nextSegID, recovered, nil
}

// tailMatches reports whether the last len(recs) rows of audit_log match recs
// in exact order (ignoring chain-assigned Seq/PrevHash/Hash).
func (r *Recorder) tailMatches(ctx context.Context, recs []Record) (bool, error) {
	if len(recs) == 0 {
		return false, nil
	}
	rs, err := r.db.QueryContext(ctx,
		`SELECT `+selectCols+` FROM audit_log ORDER BY seq DESC LIMIT $1`, len(recs))
	if err != nil {
		return false, fmt.Errorf("audit: wal recovery tail check: %w", err)
	}
	defer func() { _ = rs.Close() }()

	tail := make([]Record, 0, len(recs))
	for rs.Next() {
		rec, scanErr := scanRecord(rs)
		if scanErr != nil {
			return false, fmt.Errorf("audit: wal recovery tail scan: %w", scanErr)
		}
		tail = append(tail, rec)
	}
	if err := rs.Err(); err != nil {
		return false, fmt.Errorf("audit: wal recovery tail rows: %w", err)
	}
	if len(tail) != len(recs) {
		return false, nil
	}
	// tail is DESC (newest first); reverse-compare against recs (oldest first).
	for i, rec := range recs {
		dbRec := tail[len(tail)-1-i]
		if !canonicalContentEqual(rec, dbRec) {
			return false, nil
		}
	}
	return true, nil
}

// AppendAsync enqueues rec into the durable local WAL and single-writer batch
// queue, returning immediately (<100 µs) without blocking on a database
// transaction or lock. The background writer seals every record into the
// monotonic SHA-256 hash chain and commits batches every <= FlushInterval
// (default 5ms) or BatchSize (default 128).
//
// AppendAsync still fails closed (AU-5): invalid records are rejected
// synchronously, a closed recorder returns ErrClosed, and a saturated queue
// applies bounded backpressure returning ErrQueueFull if ctx expires.
// For critical security mutations requiring immediate database durability
// before returning, use Append / AppendSync or call Flush / Sync.
func (r *Recorder) AppendAsync(ctx context.Context, rec Record) error {
	if rec.Time.IsZero() {
		rec.Time = time.Now().UTC()
	} else {
		rec.Time = rec.Time.UTC()
	}
	if rec.Actor.Act.Sub == "" && r.acting != nil {
		rec.Actor.Act = r.acting(ctx)
	}
	if r.owner != nil {
		_, err := r.owner.Append(ctx, rec)
		return err
	}
	if r.batcher == nil {
		_, err := r.Append(ctx, rec)
		return err
	}
	return r.batcher.enqueue(ctx, rec)
}

// AppendSync seals rec and commits it synchronously to the database before
// returning. Identical to Append; provided as an explicit escape hatch for
// critical security mutations (e.g. KMS key import/signing, SuperAdmin policy
// changes).
func (r *Recorder) AppendSync(ctx context.Context, rec Record) (Record, error) {
	return r.Append(ctx, rec)
}

// Flush forces an immediate durable commit of all currently enqueued async
// audit records into audit_log and blocks until the commit completes or ctx is
// cancelled. No-op when nothing is pending or on a Remote recorder.
func (r *Recorder) Flush(ctx context.Context) error {
	if r == nil || r.owner != nil || r.batcher == nil {
		return nil
	}
	return r.batcher.flush(ctx)
}

// Sync is an alias for Flush, forcing immediate durable commit of all queued
// async records to the underlying hash-chained audit_log table.
func (r *Recorder) Sync(ctx context.Context) error {
	return r.Flush(ctx)
}

// BatchStats returns async WAL batcher metrics for this Recorder.
func (r *Recorder) BatchStats() BatchStats {
	if r == nil || r.batcher == nil {
		return BatchStats{}
	}
	return r.batcher.stats()
}
