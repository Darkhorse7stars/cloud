package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// merge_test.go proves [work.join] adds a commit that holds both sides, and
// never moves a ref backwards to do it. Like advance_test.go it runs against two
// real git hosts: the refusals and the joins here are git's own.

// commitFile publishes a commit that adds or changes one named file.
func commitFile(t *testing.T, w *tree, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(w.dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, w.dir, "add", "-A")
	git(t, w.dir, "commit", "--quiet", "-m", "change "+name)
	git(t, w.dir, "push", "--quiet", "origin", "main")
	return git(t, w.dir, "rev-parse", "HEAD")
}

// diverged runs an advance that answers a divergence and returns it.
func diverged(t *testing.T, w *work, from, to remote) outcome {
	t.Helper()
	oc := run(t, w, from, to, mainRef)
	if !oc.Conflict || oc.Ahead {
		t.Fatalf("the sides were set up to diverge, advance said %+v", oc)
	}
	return oc
}

// ancestor reports whether commit is in the history of tip in the bare repository.
func ancestor(t *testing.T, bare, commit, tip string) bool {
	t.Helper()
	cmd, err := gitCmd(t.Context(), nil, nil, "--git-dir="+bare, "merge-base", "--is-ancestor", commit, tip)
	if err != nil {
		t.Fatal(err)
	}
	return cmd.Run() == nil
}

// TestJoinKeepsBothSidesWhenTheyTouchedDifferentFiles: the destination holds its
// own commit, the source holds another, and the join lands both.
func TestJoinKeepsBothSidesWhenTheyTouchedDifferentFiles(t *testing.T) {
	src, dst, srcWork, dstWork, w := pair(t)
	from, to := ends(src, dst)
	dstBare := dst.bare("forge", "widgets")

	kept := commitFile(t, dstWork, "forge.txt", "the destination's work")
	lost := commitFile(t, srcWork, "source.txt", "the source's work")
	oc := diverged(t, w, from, to)

	joined, err := w.join(t.Context(), to, mainRef, oc)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if !joined.Applied || joined.Before != kept {
		t.Fatalf("join: %+v, want applied from %s", joined, kept)
	}
	if got := tip(t, dstBare, mainRef); got != joined.After {
		t.Fatalf("destination main = %q, want the join %q", got, joined.After)
	}
	for name, c := range map[string]string{"the destination's commit": kept, "the source's commit": lost} {
		if !ancestor(t, dstBare, c, joined.After) {
			t.Errorf("%s is not in the join's history", name)
		}
	}
	files := git(t, "", "--git-dir="+dstBare, "ls-tree", "--name-only", joined.After)
	for _, f := range []string{"forge.txt", "source.txt"} {
		if !strings.Contains(files, f) {
			t.Errorf("the join lacks %s: %q", f, files)
		}
	}

	// The join descends from the source's tip, so it travels back as a plain
	// fast-forward and the two hosts converge.
	back := run(t, w, to, from, mainRef)
	if !back.Applied || back.After != joined.After {
		t.Fatalf("the join did not fast-forward back to the source: %+v", back)
	}
}

// TestJoinLeavesAnEditedLineToAPerson: both sides changed the same file, so git
// cannot choose, and the destination is exactly as it was.
func TestJoinLeavesAnEditedLineToAPerson(t *testing.T) {
	src, dst, srcWork, dstWork, w := pair(t)
	from, to := ends(src, dst)
	dstBare := dst.bare("forge", "widgets")

	kept := dstWork.commit("the destination's line")
	srcWork.commit("the source's line")
	oc := diverged(t, w, from, to)

	joined, err := w.join(t.Context(), to, mainRef, oc)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if joined.Applied || !joined.Conflict {
		t.Fatalf("a same-line edit must stay a Conflict, got %+v", joined)
	}
	if got := tip(t, dstBare, mainRef); got != kept {
		t.Fatalf("THE DESTINATION MOVED: main = %q, want %q", got, kept)
	}
}

// TestJoinLeavesUnrelatedHistoriesAlone: two repositories that share no commit
// are not one repository that split, and no join is made.
func TestJoinLeavesUnrelatedHistoriesAlone(t *testing.T) {
	src, dst := newHost(t), newHost(t)
	src.seed("up", "widgets", "source root")
	dst.seed("forge", "widgets", "destination root")
	w, err := openTransit(t.Context(), t.TempDir(), "org", "widgets")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	from, to := ends(src, dst)
	dstBare := dst.bare("forge", "widgets")
	before := tip(t, dstBare, mainRef)

	oc := diverged(t, w, from, to)
	joined, err := w.join(t.Context(), to, mainRef, oc)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if joined.Applied || !joined.Conflict {
		t.Fatalf("unrelated histories must stay a Conflict, got %+v", joined)
	}
	if got := tip(t, dstBare, mainRef); got != before {
		t.Fatalf("THE DESTINATION MOVED: main = %q, want %q", got, before)
	}
}
