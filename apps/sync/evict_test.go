package sync

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Only what a transfer wrote is released: an older pack in the same repository
// is left alone, and so is anything outside objects/.
func TestWrittenIsWhatTheTransferWrote(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "objects", "pack", "old.pack")
	fresh := filepath.Join(dir, "objects", "pack", "new.pack")
	loose := filepath.Join(dir, "objects", "ab", "cdef")
	other := filepath.Join(dir, "HEAD")
	for _, p := range []string{old, fresh, loose, other} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	since := time.Now().Add(-time.Minute)
	past := since.Add(-time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range written(dir, since) {
		got[p] = true
	}
	if len(got) != 2 || !got[fresh] || !got[loose] {
		t.Fatalf("written = %v, want exactly the new pack and the loose object", got)
	}
	evict(dir, since) // must not fail or touch contents
	if b, err := os.ReadFile(fresh); err != nil || string(b) != "x" {
		t.Fatalf("evict changed %s: %q %v", fresh, b, err)
	}
}
