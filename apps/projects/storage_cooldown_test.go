package projects

import (
	"context"
	"errors"
	"iter"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/object"
)

type countingStore struct {
	object.Store
	listCalls *atomic.Int32
}

func (c *countingStore) List(ctx context.Context, bucket string, o object.List) iter.Seq2[object.Info, error] {
	c.listCalls.Add(1)
	return c.Store.List(ctx, bucket, o)
}

func TestRefreshCooldownSkipsRepeatedS3Listings(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		var listCalls atomic.Int32
		cs := &countingStore{Store: f, listCalls: &listCalls}
		was := objects
		objects = func() object.Store { return cs }
		t.Cleanup(func() { objects = was })

		_ = mountSites(t, nil, "")
		f.seed(mounted.State.blob.bucket, "acme/site/index.html", "hi")

		now := time.Unix(1_700_000_000, 0)
		h := newHoldings(t.Context())
		h.now = func() time.Time { return now }
		mounted.State.held = h
		t.Cleanup(h.wait)

		// First refresh performs one List scan.
		refresh(mounted, "acme")
		h.wg.Wait()
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("first refresh List calls = %d, want 1", got)
		}

		// Subsequent refresh within cooldown skips S3 List.
		now = now.Add(2 * time.Minute)
		refresh(mounted, "acme")
		h.wg.Wait()
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("within cooldown List calls = %d, want 1", got)
		}

		// After cooldown elapses, refresh scans again.
		now = now.Add(minRefreshInterval)
		refresh(mounted, "acme")
		h.wg.Wait()
		if got := listCalls.Load(); got != 2 {
			t.Fatalf("after cooldown List calls = %d, want 2", got)
		}
	})
}

type failingListStore struct {
	object.Store
	listCalls *atomic.Int32
	fail      *atomic.Bool
}

func (f *failingListStore) List(ctx context.Context, bucket string, o object.List) iter.Seq2[object.Info, error] {
	f.listCalls.Add(1)
	if f.fail.Load() {
		return func(yield func(object.Info, error) bool) {
			yield(object.Info{}, context.DeadlineExceeded)
		}
	}
	return f.Store.List(ctx, bucket, o)
}

func TestRefreshFailureBackoffPreventsRetryStorm(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		var listCalls atomic.Int32
		var fail atomic.Bool
		fail.Store(true)
		fs := &failingListStore{Store: f, listCalls: &listCalls, fail: &fail}
		was := objects
		objects = func() object.Store { return fs }
		t.Cleanup(func() { objects = was })

		_ = mountSites(t, nil, "")
		now := time.Unix(1_700_000_000, 0)
		h := newHoldings(t.Context())
		h.now = func() time.Time { return now }
		mounted.State.held = h
		t.Cleanup(h.wait)

		// First attempt fails and sets exponential failure backoff (30s).
		refresh(mounted, "acme")
		h.wg.Wait()
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("first failing refresh List calls = %d, want 1", got)
		}

		// Immediate retry within backoff window is suppressed.
		now = now.Add(10 * time.Second)
		refresh(mounted, "acme")
		h.wg.Wait()
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("within failure backoff List calls = %d, want 1", got)
		}

		// After 30s backoff elapses and S3 recovers, refresh succeeds and clears streak.
		fail.Store(false)
		now = now.Add(refreshFailBase)
		refresh(mounted, "acme")
		h.wg.Wait()
		if got := listCalls.Load(); got != 2 {
			t.Fatalf("after failure backoff List calls = %d, want 2", got)
		}
	})
}

type prefixCountingStore struct {
	object.Store
	orgListCalls *atomic.Int32
}

func (c *prefixCountingStore) List(ctx context.Context, bucket string, o object.List) iter.Seq2[object.Info, error] {
	if o.Prefix == "acme/" {
		c.orgListCalls.Add(1)
	}
	return c.Store.List(ctx, bucket, o)
}

func TestPublishAndDeleteAccountStorageWithoutS3ListStorm(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		var orgListCalls atomic.Int32
		cs := &prefixCountingStore{Store: f, orgListCalls: &orgListCalls}
		was := objects
		objects = func() object.Store { return cs }
		t.Cleanup(func() { objects = was })

		app := mountSites(t, nil, "")
		ctx := t.Context()

		firstContent := "<!doctype html><title>v1</title><p>hello world</p>"
		if code, body := doSite(t, app, "POST", "/v1/project/sites/deploy", "acme", map[string]any{
			"slug":  "shop",
			"files": []map[string]string{{"path": "index.html", "content": firstContent}},
		}); code != 200 {
			t.Fatalf("first publish want 200, got %d (%s)", code, body)
		}
		h1, err := mounted.State.store.Holding(ctx, "acme")
		if err != nil {
			t.Fatal(err)
		}
		want1 := f.bytesUnder(mounted.State.blob.bucket + "/acme/shop/")
		if h1.Bytes != want1 || h1.MeasuredNS == 0 {
			t.Fatalf("after first publish holding = %+v, want bytes=%d", h1, want1)
		}
		if got := orgListCalls.Load(); got != 0 {
			t.Fatalf("publish triggered %d full-org ListObjects calls, want 0", got)
		}

		// Republish with larger content updates holding incrementally, still 0 full-org List calls.
		secondContent := firstContent + " extra bytes for v2"
		if code, body := doSite(t, app, "POST", "/v1/project/sites/deploy", "acme", map[string]any{
			"slug":  "shop",
			"files": []map[string]string{{"path": "index.html", "content": secondContent}},
		}); code != 200 {
			t.Fatalf("second publish want 200, got %d (%s)", code, body)
		}
		h2, err := mounted.State.store.Holding(ctx, "acme")
		if err != nil {
			t.Fatal(err)
		}
		want2 := f.bytesUnder(mounted.State.blob.bucket + "/acme/shop/")
		if h2.Bytes != want2 || want2 <= want1 {
			t.Fatalf("after republish holding bytes = %d, want %d (> %d)", h2.Bytes, want2, want1)
		}
		if got := orgListCalls.Load(); got != 0 {
			t.Fatalf("republish triggered %d full-org ListObjects calls, want 0", got)
		}

		// Deleting the project decrements holding back to 0 without any full-org List call.
		if code, body := doSite(t, app, "DELETE", "/v1/project/shop", "acme", nil); code != 204 {
			t.Fatalf("delete want 204, got %d (%s)", code, body)
		}
		h3, err := mounted.State.store.Holding(ctx, "acme")
		if err != nil {
			t.Fatal(err)
		}
		if h3.Bytes != 0 {
			t.Fatalf("after delete holding bytes = %d, want 0", h3.Bytes)
		}
		if got := orgListCalls.Load(); got != 0 {
			t.Fatalf("delete triggered %d full-org ListObjects calls, want 0", got)
		}
	})
}

type blockingListStore struct {
	object.Store
	listCalls *atomic.Int32
	entered   chan struct{}
	release   chan struct{}
}

func (b *blockingListStore) List(ctx context.Context, bucket string, o object.List) iter.Seq2[object.Info, error] {
	b.listCalls.Add(1)
	return func(yield func(object.Info, error) bool) {
		select {
		case b.entered <- struct{}{}:
		default:
		}
		select {
		case <-b.release:
		case <-ctx.Done():
			yield(object.Info{}, ctx.Err())
			return
		}
		for info, err := range b.Store.List(ctx, bucket, o) {
			if !yield(info, err) {
				return
			}
		}
	}
}

func TestReconcileOrgDeduplicatesAgainstRefreshAndReusesCache(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		var listCalls atomic.Int32
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		bs := &blockingListStore{Store: f, listCalls: &listCalls, entered: entered, release: release}
		was := objects
		objects = func() object.Store { return bs }
		t.Cleanup(func() { objects = was })

		_ = mountSites(t, nil, "")
		f.seed(mounted.State.blob.bucket, "acme/site/index.html", "hello")

		now := time.Unix(1_700_000_000, 0)
		h := newHoldings(t.Context())
		h.now = func() time.Time { return now }
		mounted.State.held = h
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			h.wait()
		})

		// Seed a prior incremental holding so sweep can reuse it while refresh is inflight.
		if err := mounted.State.store.Measured(t.Context(), "acme", 5, now.UnixNano()); err != nil {
			t.Fatal(err)
		}

		// Start a background refresh and wait until it enters S3 List.
		refresh(mounted, "acme")
		<-entered

		// Concurrent reconcileOrg (hourly sweep) deduplicates against inflight refresh: 0 extra List calls!
		gotBytes, err := reconcileOrg(mounted, t.Context(), "acme")
		if err != nil || gotBytes != 5 {
			t.Fatalf("concurrent reconcileOrg = (%d, %v), want (5, nil)", gotBytes, err)
		}
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("concurrent reconcileOrg triggered extra List calls: got %d, want 1", got)
		}

		// Let refresh complete; reconcileOrg within reconcileInterval reuses cached holding.
		close(release)
		h.wg.Wait()
		now = now.Add(time.Hour)
		gotBytes, err = reconcileOrg(mounted, t.Context(), "acme")
		if err != nil || gotBytes != 5 {
			t.Fatalf("cached reconcileOrg = (%d, %v), want (5, nil)", gotBytes, err)
		}
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("cached reconcileOrg triggered List call: got %d, want 1", got)
		}

		// Once reconcileInterval elapses, reconcileOrg performs one authoritative S3 walk.
		now = now.Add(reconcileInterval)
		gotBytes, err = reconcileOrg(mounted, t.Context(), "acme")
		if err != nil || gotBytes != 5 {
			t.Fatalf("post-interval reconcileOrg = (%d, %v), want (5, nil)", gotBytes, err)
		}
		if got := listCalls.Load(); got != 2 {
			t.Fatalf("post-interval reconcileOrg List calls = %d, want 2", got)
		}
	})
}

func TestReconcileOrgEnforcesPerOrgTimeout(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		var listCalls atomic.Int32
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		defer close(release)
		bs := &blockingListStore{Store: f, listCalls: &listCalls, entered: entered, release: release}
		was := objects
		objects = func() object.Store { return bs }
		t.Cleanup(func() { objects = was })

		oldTimeout := orgListTimeout
		orgListTimeout = 40 * time.Millisecond
		t.Cleanup(func() { orgListTimeout = oldTimeout })

		_ = mountSites(t, nil, "")
		h := newHoldings(t.Context())
		mounted.State.held = h
		t.Cleanup(h.wait)

		start := time.Now()
		_, err := reconcileOrg(mounted, t.Context(), "acme")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled reconcileOrg err = %v, want context.DeadlineExceeded", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("stalled reconcileOrg took %v, expected fast per-org timeout", time.Since(start))
		}
	})
}
