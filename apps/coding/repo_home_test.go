package coding

import (
	"context"
	"errors"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
)

// A REPOSITORY HELD IN HANZO GIT IS MOVED TO THE ORG'S MADE WORKSPACE ON DEMAND:
// when a made workspace misses on the forge (e.g. a project pushed directly to
// /v1/git/<org>/<repo>.git), Start asks git to home it into the org's forge
// workspace and retries resolution cleanly.
func TestMadeWorkspaceHomesNativeGitRepoOnMiss(t *testing.T) {
	w := newWorld(t)
	w.orgs["sheroes"] = "private"
	w.book.m["sheroes"] = "sheroes"
	w.repos["sheroes/sheroes-site"] = &wrepo{actions: true}
	w.repos["sheroes/sheroes-app"] = &wrepo{actions: true}

	wasHome := homeNativeRepo
	t.Cleanup(func() { homeNativeRepo = wasHome })
	var homed []string
	homeNativeRepo = func(_ context.Context, org, name string) error {
		homed = append(homed, org+"/"+name)
		w.mu.Lock()
		w.repos[org+"/"+name] = &wrepo{actions: true}
		w.mu.Unlock()
		return nil
	}

	got, err := w.startIn(t, "sheroes", client.CodingStartIn{
		Repo:    "sheroes",
		Project: "sheroes",
		Prompt:  "make it more on brand",
	})
	if err != nil {
		t.Fatalf("startIn refused after homing native repo: %v", err)
	}
	if got.Repo != "sheroes" {
		t.Fatalf("accepted repo = %q, want sheroes", got.Repo)
	}
	if len(homed) != 1 || homed[0] != "sheroes/sheroes" {
		t.Fatalf("homeNativeRepo calls = %v, want [sheroes/sheroes]", homed)
	}
}

// A MISS THAT HANZO GIT DOES NOT HOLD KEEPS THE ORIGINAL REFUSAL, and an
// estate org never calls homeNativeRepo.
func TestHomeNativeGitRepoFallbackPreservesRefusalAndSkipsEstate(t *testing.T) {
	w := newWorld(t)
	w.orgs["sheroes"] = "private"
	w.book.m["sheroes"] = "sheroes"
	w.repos["sheroes/sheroes-site"] = &wrepo{actions: true}

	wasHome := homeNativeRepo
	t.Cleanup(func() { homeNativeRepo = wasHome })
	calls := 0
	homeNativeRepo = func(context.Context, string, string) error {
		calls++
		return errors.New("not found")
	}

	_, err := w.startIn(t, "sheroes", client.CodingStartIn{
		Repo:   "sheroes",
		Prompt: "make it more on brand",
	})
	if err == nil || !strings.Contains(err.Error(), `has no repository named or serving "sheroes"`) {
		t.Fatalf("err = %v, want original missing-repo refusal", err)
	}
	if calls != 1 {
		t.Fatalf("made workspace homeNativeRepo calls = %d, want 1", calls)
	}

	// Estate org must never call homeNativeRepo even on a miss.
	calls = 0
	_, err = w.start(t, client.CodingStartIn{
		Repo:   "does-not-exist-anywhere",
		Prompt: "test",
	})
	if err == nil {
		t.Fatal("expected estate miss refusal")
	}
	if calls != 0 {
		t.Fatalf("estate org called homeNativeRepo %d times, want 0", calls)
	}
}
