package audit

import (
	"context"
	"testing"
	"time"
)

// BenchmarkAppendSync_Sequential measures the legacy synchronous Append path
// (one SQLite transaction per audit event, as hit on sequential L3/L8b writes).
func BenchmarkAppendSync_Sequential(b *testing.B) {
	rec, err := Open(b.TempDir(), "audit", nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = rec.Close() }()
	ctx := context.Background()
	sample := sampleRecord("POST /v1/agents/turns")

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := rec.Append(ctx, sample); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}

// BenchmarkAppendSync_FullFsync measures synchronous Append under full disk
// fsync durability (PRAGMA synchronous=FULL; PRAGMA fullfsync=ON), matching
// real ext4/EBS fsync latency on production single-server deployments.
func BenchmarkAppendSync_FullFsync(b *testing.B) {
	rec, err := Open(b.TempDir(), "audit", nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = rec.Close() }()
	if _, err := rec.db.Exec(`PRAGMA synchronous=FULL; PRAGMA fullfsync=ON`); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	sample := sampleRecord("POST /v1/agents/turns")

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := rec.Append(ctx, sample); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}

// BenchmarkAppendSync_Parallel measures concurrent synchronous Append calls
// sharing group commit.
func BenchmarkAppendSync_Parallel(b *testing.B) {
	rec, err := Open(b.TempDir(), "audit", nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = rec.Close() }()
	ctx := context.Background()
	sample := sampleRecord("POST /v1/agents/turns")

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := rec.Append(ctx, sample); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
}

// BenchmarkAppendAsync_WAL_HotPath measures hot-path AppendAsync enqueue
// latency with durable local WAL enabled (no backpressure saturation, matching
// real request/turn latency where background SQLite flushes every <= 5ms).
func BenchmarkAppendAsync_WAL_HotPath(b *testing.B) {
	rec, err := OpenWithConfig(b.TempDir(), "audit", nil, BatchConfig{
		BatchSize:     128,
		FlushInterval: 5 * time.Millisecond,
		MaxPending:    4096,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = rec.Close() }()
	ctx := context.Background()
	sample := sampleRecord("POST /v1/agents/turns")

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if err := rec.AppendAsync(ctx, sample); err != nil {
			b.Fatal(err)
		}
		// Keep queue below backpressure cap while excluding drain time from
		// hot-path per-request measurement.
		if (i+1)%2048 == 0 {
			b.StopTimer()
			if err := rec.Flush(ctx); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	}
	b.StopTimer()
	if err := rec.Flush(ctx); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkAppendAsync_WAL_FullFsync_HotPath measures hot-path AppendAsync
// enqueue latency with durable local WAL enabled while the background SQLite
// connection runs full disk fsync (PRAGMA synchronous=FULL; PRAGMA fullfsync=ON).
func BenchmarkAppendAsync_WAL_FullFsync_HotPath(b *testing.B) {
	rec, err := OpenWithConfig(b.TempDir(), "audit", nil, BatchConfig{
		BatchSize:     128,
		FlushInterval: 5 * time.Millisecond,
		MaxPending:    4096,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = rec.Close() }()
	if _, err := rec.db.Exec(`PRAGMA synchronous=FULL; PRAGMA fullfsync=ON`); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	sample := sampleRecord("POST /v1/agents/turns")

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if err := rec.AppendAsync(ctx, sample); err != nil {
			b.Fatal(err)
		}
		if (i+1)%2048 == 0 {
			b.StopTimer()
			if err := rec.Flush(ctx); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	}
	b.StopTimer()
	if err := rec.Flush(ctx); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkAppendAsync_Mem_HotPath measures hot-path AppendAsync enqueue
// latency with DisableWAL=true (e.g. Postgres / memory-buffered batch mode).
func BenchmarkAppendAsync_Mem_HotPath(b *testing.B) {
	rec, err := OpenWithConfig(b.TempDir(), "audit", nil, BatchConfig{
		BatchSize:     128,
		FlushInterval: 5 * time.Millisecond,
		MaxPending:    4096,
		DisableWAL:    true,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = rec.Close() }()
	ctx := context.Background()
	sample := sampleRecord("POST /v1/agents/turns")

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if err := rec.AppendAsync(ctx, sample); err != nil {
			b.Fatal(err)
		}
		if (i+1)%2048 == 0 {
			b.StopTimer()
			if err := rec.Flush(ctx); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	}
	b.StopTimer()
	if err := rec.Flush(ctx); err != nil {
		b.Fatal(err)
	}
}
