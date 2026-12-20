package coding

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestMirrorCachePopulateHitAndUpdate proves that:
//  1. First clone populates the node-local bare mirror and checks out cleanly.
//  2. Second clone hits `--reference-if-able <mirror>` and picks up new commits
//     pushed upstream via `git remote update --prune`.
func TestMirrorCachePopulateHitAndUpdate(t *testing.T) {
	bare := makeBareRemote(t, "main", map[string]string{
		"README.md": "hello\n",
		"main.go":   "package main\n",
	})
	remoteURL := "file://" + bare
	cacheRoot := filepath.Join(t.TempDir(), "mirrors")
	cache := NewMirrorCache(cacheRoot)

	// 1. First clone populates the bare mirror.
	mirrorPath, populated, err := cache.Ensure(context.Background(), RunRequest{Remote: remoteURL})
	if err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if !populated {
		t.Fatal("first Ensure must report populated=true")
	}
	if !isValidBareMirror(context.Background(), mirrorPath) {
		t.Fatalf("expected valid bare mirror at %s", mirrorPath)
	}

	sbx1, work1, pod1 := realGitSandbox(t)
	req1 := RunRequest{Remote: remoteURL, BaseBranch: "main", MirrorCache: cache}
	if err := sbx1.cloneRemote(&req1); err != nil {
		t.Fatalf("first cloneRemote: %v", err)
	}
	if req1.MirrorPath != mirrorPath {
		t.Fatalf("req1.MirrorPath = %q, want %q", req1.MirrorPath, mirrorPath)
	}
	if b, err := os.ReadFile(filepath.Join(work1, "main.go")); err != nil || string(b) != "package main\n" {
		t.Fatalf("work1 missing main.go: %q (%v)", b, err)
	}
	if !podSawArg(pod1, "--reference-if-able") {
		t.Fatalf("expected cloneRemote to pass --reference-if-able; ran=%v", pod1.ran)
	}

	// Push a second commit to the upstream bare remote.
	updater := t.TempDir()
	runGit(t, updater, "clone", "-q", bare, ".")
	if err := os.WriteFile(filepath.Join(updater, "added.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, updater, "add", "added.txt")
	runGit(t, updater, "-c", "user.name=Seed", "-c", "user.email=seed@hanzo.test", "commit", "-q", "-m", "add v2")
	runGit(t, updater, "push", "-q", "origin", "main")

	// 2. Second Ensure hits existing mirror (populated=false) and fetches the new commit.
	mirrorPath2, populated2, err := cache.Ensure(context.Background(), RunRequest{Remote: remoteURL})
	if err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	if populated2 {
		t.Fatal("second Ensure must reuse existing mirror (populated=false)")
	}
	if mirrorPath2 != mirrorPath {
		t.Fatalf("mirror path drifted: %q vs %q", mirrorPath2, mirrorPath)
	}

	sbx2, work2, pod2 := realGitSandbox(t)
	req2 := RunRequest{Remote: remoteURL, BaseBranch: "main", MirrorCache: cache}
	if err := sbx2.cloneRemote(&req2); err != nil {
		t.Fatalf("second cloneRemote: %v", err)
	}
	if !podSawArg(pod2, "--reference-if-able") || !podSawArg(pod2, mirrorPath) {
		t.Fatalf("second clone must pass --reference-if-able %s; ran=%v", mirrorPath, pod2.ran)
	}
	if b, err := os.ReadFile(filepath.Join(work2, "added.txt")); err != nil || string(b) != "v2\n" {
		t.Fatalf("work2 did not receive updated commit from mirror: %q (%v)", b, err)
	}
	// Verify alternates file points at the bare mirror's objects directory.
	altBytes, err := os.ReadFile(filepath.Join(work2, ".git", "objects", "info", "alternates"))
	if err != nil || !strings.Contains(string(altBytes), mirrorPath) {
		t.Fatalf("expected .git/objects/info/alternates to reference %s, got %q (%v)", mirrorPath, string(altBytes), err)
	}
}

// TestMirrorCacheCorruptedMirrorRecoversAndFallsBack proves that:
//  1. Ensure detects a corrupted bare mirror directory and rebuilds it cleanly.
//  2. If a mirror path passed to cloneRemote is broken/unreadable, cloneRemote
//     gracefully falls back to a direct remote clone with zero breakage.
func TestMirrorCacheCorruptedMirrorRecoversAndFallsBack(t *testing.T) {
	bare := makeBareRemote(t, "main", map[string]string{"file.txt": "clean\n"})
	remoteURL := "file://" + bare
	cacheRoot := filepath.Join(t.TempDir(), "mirrors")
	cache := NewMirrorCache(cacheRoot)

	// 1. Pre-seed a corrupted mirror directory (garbage HEAD, no valid bare repo).
	corruptPath := cache.MirrorPathFor(remoteURL)
	if err := os.MkdirAll(filepath.Join(corruptPath, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptPath, "HEAD"), []byte("NOT-A-VALID-HEAD"), 0o644); err != nil {
		t.Fatal(err)
	}

	rebuiltPath, populated, err := cache.Ensure(context.Background(), RunRequest{Remote: remoteURL})
	if err != nil {
		t.Fatalf("Ensure must recover corrupted mirror, got err: %v", err)
	}
	if !populated || rebuiltPath != corruptPath || !isValidBareMirror(context.Background(), rebuiltPath) {
		t.Fatalf("expected corrupted mirror to be rebuilt cleanly: path=%q populated=%v", rebuiltPath, populated)
	}

	// 2. Simulate a broken/corrupt mirror object store at clone time (bypassing Ensure)
	// by passing a MirrorPath whose objects/pack contains garbage or invalid git dir;
	// cloneRemote must succeed cleanly via direct fallback!
	badMirror := filepath.Join(t.TempDir(), "broken.git")
	if err := os.MkdirAll(badMirror, 0o755); err != nil {
		t.Fatal(err)
	}
	// Make it a plain file at HEAD with corrupt config so git --reference-if-able
	// either warns+ignores or fails and triggers cloneRemote's direct fallback.
	if err := os.WriteFile(filepath.Join(badMirror, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badMirror, "config"), []byte("[core\n\tbroken"), 0o644); err != nil {
		t.Fatal(err)
	}

	sbx, work, _ := realGitSandbox(t)
	req := RunRequest{
		Remote:     remoteURL,
		BaseBranch: "main",
		MirrorPath: badMirror,
	}
	if err := sbx.cloneRemote(&req); err != nil {
		t.Fatalf("cloneRemote must succeed even with corrupted MirrorPath, got: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(work, "file.txt")); err != nil || string(b) != "clean\n" {
		t.Fatalf("fallback checkout missing file.txt: %q (%v)", b, err)
	}

	// 3. If Ensure fails (e.g. cache root is a regular file so mkdir fails),
	// cloneRemote still succeeds via direct clone with zero breakage.
	blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	brokenCache := NewMirrorCache(filepath.Join(blockingFile, "sub"))
	sbx2, work2, _ := realGitSandbox(t)
	req2 := RunRequest{
		Remote:      remoteURL,
		BaseBranch:  "main",
		MirrorCache: brokenCache,
	}
	if err := sbx2.cloneRemote(&req2); err != nil {
		t.Fatalf("cloneRemote must fall back cleanly when MirrorCache.Ensure errors: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(work2, "file.txt")); err != nil || string(b) != "clean\n" {
		t.Fatalf("direct fallback checkout missing file.txt: %q (%v)", b, err)
	}
}

// TestMirrorCacheConcurrentEnsureRace exercises per-repo mutex locking under
// `go test -race` with multiple goroutines cloning the same and distinct repos.
func TestMirrorCacheConcurrentEnsureRace(t *testing.T) {
	bareA := makeBareRemote(t, "main", map[string]string{"a.txt": "a\n"})
	bareB := makeBareRemote(t, "main", map[string]string{"b.txt": "b\n"})
	cache := NewMirrorCache(filepath.Join(t.TempDir(), "mirrors"), WithMaxMirrorEntries(8))

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 6 {
		remote := "file://" + bareA
		if i%2 == 1 {
			remote = "file://" + bareB
		}
		wg.Add(1)
		go func(r string) {
			defer wg.Done()
			p, _, err := cache.Ensure(context.Background(), RunRequest{Remote: r})
			if err != nil {
				errs <- err
				return
			}
			if !isValidBareMirror(context.Background(), p) {
				errs <- os.ErrInvalid
			}
		}(remote)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Ensure failed: %v", err)
	}
}

// TestMirrorCacheBoundedEviction verifies WithMaxMirrorEntries evicts the
// oldest cached bare mirrors so disk usage remains bounded.
func TestMirrorCacheBoundedEviction(t *testing.T) {
	cacheRoot := filepath.Join(t.TempDir(), "mirrors")
	cache := NewMirrorCache(cacheRoot, WithMaxMirrorEntries(2))

	remotes := []string{
		"file://" + makeBareRemote(t, "main", map[string]string{"1.txt": "1\n"}),
		"file://" + makeBareRemote(t, "main", map[string]string{"2.txt": "2\n"}),
		"file://" + makeBareRemote(t, "main", map[string]string{"3.txt": "3\n"}),
	}
	for _, r := range remotes {
		if _, _, err := cache.Ensure(context.Background(), RunRequest{Remote: r}); err != nil {
			t.Fatalf("Ensure %s: %v", r, err)
		}
	}
	entries, err := os.ReadDir(cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	gitDirs := 0
	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), ".git") {
			gitDirs++
		}
	}
	if gitDirs > 2 {
		t.Fatalf("expected bounded eviction to keep <= 2 mirrors, found %d", gitDirs)
	}
}

func podSawArg(p *pod, want string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, argv := range p.ran {
		if slices.Contains(argv, want) {
			return true
		}
	}
	return false
}
