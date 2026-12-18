package release

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/apps/sites"
	"hanzo.ai/cloud/sdk/object"
)

const testBucket = "bundles"

// countingStore counts object reads, and can cut a body short.
type countingStore struct {
	object.Store
	opens atomic.Int64
	cut   int // when > 0, every body ends after this many bytes
}

func (c *countingStore) Open(ctx context.Context, bucket, key string, g object.Get) (*object.Body, error) {
	c.opens.Add(1)
	b, err := c.Store.Open(ctx, bucket, key, g)
	if err != nil || c.cut == 0 {
		return b, err
	}
	b.ReadCloser = struct {
		io.Reader
		io.Closer
	}{io.LimitReader(b.ReadCloser, int64(c.cut)), b.ReadCloser}
	return b, nil
}

func newStore(t testing.TB) *countingStore {
	t.Helper()
	st := &object.Local{Dir: t.TempDir()}
	if err := st.Ensure(context.Background(), testBucket); err != nil {
		t.Fatal(err)
	}
	return &countingStore{Store: st}
}

func put(t testing.TB, st object.Store, prefix string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		if _, err := st.Put(context.Background(), testBucket, prefix+"/"+name, strings.NewReader(body), int64(len(body)), object.Put{}); err != nil {
			t.Fatal(err)
		}
	}
}

func prefixOf(id string) string { return "hanzo/.releases/hanzo-console/rel_" + id }

// publish makes the resolver name prefix as the live release.
func publish(prefix string) {
	sites.SetFallbackResolver(&stubResolver{
		site:  sites.Site{Org: "hanzo", Slug: "hanzo-console", Bucket: testBucket, Prefix: prefix, Status: "live"},
		found: true,
	})
}

func sourceOn(st object.Store, root string) *Source {
	s := New(Config{Org: "hanzo", Slug: "hanzo-console", Dir: root}, luxlog.Default())
	s.store = st
	return s
}

func slurp(t testing.TB, s *Source, name string) string {
	t.Helper()
	f, err := s.Open(name)
	if err != nil {
		t.Fatalf("Open(%s): %v", name, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func releaseDirs(t testing.TB, root string) (done, tmp []string) {
	t.Helper()
	es, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			tmp = append(tmp, e.Name())
		} else {
			done = append(done, e.Name())
		}
	}
	return done, tmp
}

func age(t testing.TB, p string, by time.Duration) {
	t.Helper()
	old := time.Now().Add(-by)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

// TestSecondSourceReusesTheDirectory: processes on one node share a directory per
// release. The second finds it complete and reads nothing from the store.
func TestSecondSourceReusesTheDirectory(t *testing.T) {
	defer sites.SetFallbackResolver(nil)
	st, root := newStore(t), t.TempDir()
	p := prefixOf("a")
	put(t, st, p, map[string]string{"index.html": "shell", "_next/a.js": "//a"})
	publish(p)

	first := sourceOn(st, root)
	if err := first.Prime(context.Background()); err != nil {
		t.Fatalf("first Prime: %v", err)
	}
	reads := st.opens.Load()
	if reads != 2 {
		t.Fatalf("first source read %d objects, want 2", reads)
	}

	second := sourceOn(st, root)
	if err := second.Prime(context.Background()); err != nil {
		t.Fatalf("second Prime: %v", err)
	}
	if got := st.opens.Load(); got != reads {
		t.Errorf("second source read %d more objects, want none — it should use the shared directory", got-reads)
	}
	if got := slurp(t, second, "_next/a.js"); got != "//a" {
		t.Errorf("second source serves %q", got)
	}
	if done, _ := releaseDirs(t, root); len(done) != 1 {
		t.Errorf("%d release directories, want one shared", len(done))
	}
	if first.cur.Load().dir != second.cur.Load().dir {
		t.Error("the two sources mounted different directories")
	}
}

// TestObjectTimesSurviveTheMount: ModTime comes from the store, not the write.
func TestObjectTimesSurviveTheMount(t *testing.T) {
	defer sites.SetFallbackResolver(nil)
	st, root := newStore(t), t.TempDir()
	p := prefixOf("a")
	put(t, st, p, map[string]string{"index.html": "shell"})
	publish(p)
	s := sourceOn(st, root)
	if err := s.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	want, err := st.Stat(context.Background(), testBucket, p+"/index.html")
	if err != nil {
		t.Fatal(err)
	}
	f, _ := s.Open("index.html")
	defer f.Close()
	info, _ := f.Stat()
	if !info.ModTime().Equal(want.Modified) {
		t.Errorf("ModTime = %v, want the object's %v", info.ModTime(), want.Modified)
	}
}

// TestLeftoverTempDirIsIgnoredAndCleaned: a crash mid-write leaves a temporary
// directory. It is never served, never mistaken for a release, and removed once
// it is old; a young one may be a sibling's live download and stays.
func TestLeftoverTempDirIsIgnoredAndCleaned(t *testing.T) {
	defer sites.SetFallbackResolver(nil)
	st, root := newStore(t), t.TempDir()
	p := prefixOf("a")
	put(t, st, p, map[string]string{"index.html": "shell"})
	publish(p)

	crashed := filepath.Join(root, tmpPrefix+"crashed")
	live := filepath.Join(root, tmpPrefix+"live")
	for _, d := range []string{crashed, live} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "index.html"), []byte("PARTIAL"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	age(t, crashed, 2*abandoned)

	s := sourceOn(st, root)
	if err := s.Prime(context.Background()); err != nil {
		t.Fatalf("Prime beside leftovers: %v", err)
	}
	if got := slurp(t, s, "index.html"); got != "shell" {
		t.Errorf("served %q — a leftover temp directory leaked into the release", got)
	}
	if _, err := os.Stat(crashed); !os.IsNotExist(err) {
		t.Error("the abandoned temp directory was not cleaned")
	}
	if _, err := os.Stat(live); err != nil {
		t.Error("a young temp directory was removed — it may be a sibling's download")
	}
}

// TestFailedMountLeavesNothingBehind: a partial read, or a bundle with no shell,
// is an error and leaves neither a release directory nor a temp one.
func TestFailedMountLeavesNothingBehind(t *testing.T) {
	defer sites.SetFallbackResolver(nil)

	t.Run("missing index.html", func(t *testing.T) {
		st, root := newStore(t), t.TempDir()
		p := prefixOf("a")
		put(t, st, p, map[string]string{"_next/a.js": "//a", "b.css": "x"})
		publish(p)
		err := sourceOn(st, root).Prime(context.Background())
		if err == nil || !strings.Contains(err.Error(), "no index.html") {
			t.Fatalf("Prime = %v, want a no index.html error", err)
		}
		if done, tmp := releaseDirs(t, root); len(done)+len(tmp) != 0 {
			t.Errorf("left behind %v %v", done, tmp)
		}
	})

	t.Run("partial read", func(t *testing.T) {
		st, root := newStore(t), t.TempDir()
		p := prefixOf("a")
		put(t, st, p, map[string]string{"index.html": "0123456789"})
		publish(p)
		st.cut = 4
		s := sourceOn(st, root)
		err := s.Prime(context.Background())
		if err == nil || !strings.Contains(err.Error(), "listing says 10") {
			t.Fatalf("Prime = %v, want a size mismatch", err)
		}
		if s.cur.Load() != nil {
			t.Error("a partial bundle was mounted")
		}
		if done, tmp := releaseDirs(t, root); len(done)+len(tmp) != 0 {
			t.Errorf("left behind %v %v", done, tmp)
		}
	})

	t.Run("unnameable object", func(t *testing.T) {
		st, root := newStore(t), t.TempDir()
		p := prefixOf("a")
		put(t, st, p, map[string]string{"index.html": "x", "a/../../escape": "y"})
		publish(p)
		if err := sourceOn(st, root).Prime(context.Background()); err == nil {
			t.Fatal("a bundle that names a path outside itself was mounted")
		}
	})
}

// TestSwapIsAtomicAcrossReleases: a swap moves every file at once, and a file
// opened before it keeps reading the release it was opened on.
func TestSwapIsAtomicAcrossReleases(t *testing.T) {
	defer sites.SetFallbackResolver(nil)
	st, root := newStore(t), t.TempDir()
	a, b := prefixOf("a"), prefixOf("b")
	put(t, st, a, map[string]string{"index.html": "A", "a.js": "//a"})
	put(t, st, b, map[string]string{"index.html": "B", "b.js": "//b"})

	s := sourceOn(st, root)
	publish(a)
	if err := s.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	held, err := s.Open("a.js")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	publish(b)
	if changed, err := s.refresh(context.Background()); err != nil || !changed {
		t.Fatalf("refresh = %v, %v, want a swap", changed, err)
	}
	if slurp(t, s, "index.html") != "B" || slurp(t, s, "b.js") != "//b" {
		t.Error("the new release is not fully mounted")
	}
	if _, err := s.Open("a.js"); err == nil {
		t.Error("the old release's asset resolves after the swap")
	}
	if body, _ := io.ReadAll(held); string(body) != "//a" {
		t.Errorf("a handle opened before the swap reads %q, want its own release", body)
	}
	if s.Release() != b || s.Stale() {
		t.Errorf("Release()=%q Stale()=%v after the swap", s.Release(), s.Stale())
	}
}

// TestSupersededReleaseIsRemoved: after a swap the current and previous releases
// stay; an older one is removed, unless a sibling marked it in use recently.
func TestSupersededReleaseIsRemoved(t *testing.T) {
	defer sites.SetFallbackResolver(nil)
	st, root := newStore(t), t.TempDir()
	ids := []string{"a", "b", "c", "d"}
	for _, id := range ids {
		put(t, st, prefixOf(id), map[string]string{"index.html": id})
	}
	s := sourceOn(st, root)
	dir := func(id string) string { return filepath.Join(root, dirName(prefixOf(id))) }
	exists := func(id string) bool { _, err := os.Stat(dir(id)); return err == nil }

	for _, id := range ids[:3] {
		publish(prefixOf(id))
		if _, err := s.refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		// Everything this source has mounted is long idle, as if the swaps were
		// hours apart; only the keep rule can save a directory.
		for _, old := range ids {
			if exists(old) {
				age(t, dir(old), 2*idle)
			}
		}
	}
	if exists("a") {
		t.Error("release a, two swaps old and idle, was not removed")
	}
	if !exists("b") || !exists("c") {
		t.Error("the previous or current release was removed")
	}

	// A sibling is still using b: it marked it just now. Mounting d must spare it.
	mark(dir("b"))
	publish(prefixOf("d"))
	if _, err := s.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !exists("b") {
		t.Error("a release a sibling marked in use was removed")
	}
	if !exists("c") || !exists("d") {
		t.Error("previous or current release missing")
	}
}

// TestUnusableDirectoryIsReplaced: a directory under a release's name that is not
// a console is replaced, not trusted.
func TestUnusableDirectoryIsReplaced(t *testing.T) {
	defer sites.SetFallbackResolver(nil)
	st, root := newStore(t), t.TempDir()
	p := prefixOf("a")
	put(t, st, p, map[string]string{"index.html": "shell"})
	publish(p)
	bad := filepath.Join(root, dirName(p))
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	s := sourceOn(st, root)
	if err := s.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := slurp(t, s, "index.html"); got != "shell" {
		t.Errorf("served %q", got)
	}
}

// TestHeapAfterLoadIsSmall: a 50 MB bundle leaves the heap where it was. The old
// in-memory mount held every byte; the files now live on disk.
func TestHeapAfterLoadIsSmall(t *testing.T) {
	defer sites.SetFallbackResolver(nil)
	st, root := newStore(t), t.TempDir()
	p := prefixOf("a")
	const files, each = 500, 100 << 10 // 50 MB
	body := bytes.Repeat([]byte("x"), each)
	for i := range files {
		name := fmt.Sprintf("_next/static/c%04d.js", i)
		if i == 0 {
			name = "index.html"
		}
		if _, err := st.Put(context.Background(), testBucket, p+"/"+name, bytes.NewReader(body), each, object.Put{}); err != nil {
			t.Fatal(err)
		}
	}
	publish(p)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	s := sourceOn(st, root)
	if err := s.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	slurp(t, s, "index.html")
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(s)

	if b := s.cur.Load(); b.bytes != files*each || b.files != files {
		t.Fatalf("mounted %d files %d bytes, want %d and %d", b.files, b.bytes, files, files*each)
	}
	grew := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("heap in use after loading 50 MB: +%.2f MB", float64(grew)/1e6)
	if grew > 5<<20 {
		t.Errorf("heap grew %d bytes loading a 50 MB bundle, want it near zero", grew)
	}
}
