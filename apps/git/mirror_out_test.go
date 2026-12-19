package git

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/gitcred"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// github stands in for api.github.com and records each token revoked with itself.
func github(t *testing.T) (revoked func() []string) {
	t.Helper()
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
			got = append(got, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	was := api
	api = srv.URL
	t.Cleanup(func() { api = was })
	return func() []string { return got }
}

// grants stands in for the provider process's mint and records who asked for what.
func grants(t *testing.T, mint func(in *client.GitHubGrantIn) (*client.GitHubGrant, error)) (asked func() []string) {
	t.Helper()
	var got []string
	was := askGrant
	askGrant = func(ctx context.Context, in *client.GitHubGrantIn) (*client.GitHubGrant, error) {
		got = append(got, zip.CallerOf(ctx).Org+" "+in.Owner+"/"+in.Repo)
		return mint(in)
	}
	t.Cleanup(func() { askGrant = was })
	return func() []string { return got }
}

func basic(user, tok string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + tok))
}

// A push to GitHub carries a token the provider process minted for that one
// repository, asked for as the pushing org, and the token is revoked once the push
// is done — not before.
func TestAGitHubMirrorPushCarriesItsOrgsOwnGrant(t *testing.T) {
	revoked := github(t)
	asked := grants(t, func(in *client.GitHubGrantIn) (*client.GitHubGrant, error) {
		return &client.GitHubGrant{Token: "ghs_acme", Owner: in.Owner, Repo: in.Repo}, nil
	})
	t.Setenv(gitcred.Env("github.com"), "shared")

	hdr, end := mirrorCredential(context.Background(), "acme", MirrorTarget{Org: "acme", Repo: "widgets", Host: "github.com", URL: "https://github.com/acme-gh/widgets.git"})
	if hdr != basic("x-access-token", "ghs_acme") {
		t.Fatalf("header = %q, want the org's own grant, not the shared token", hdr)
	}
	if got := asked(); len(got) != 1 || got[0] != "acme acme-gh/widgets" {
		t.Fatalf("asked %v, want one grant for acme-gh/widgets as org acme", got)
	}
	if got := revoked(); len(got) != 0 {
		t.Fatalf("revoked %v before the push ended", got)
	}
	end()
	if got := revoked(); len(got) != 1 || got[0] != "ghs_acme" {
		t.Fatalf("revoked %v, want the minted token once", got)
	}
}

// A target is a URL the org declared, so with no grant of its own — the account
// is not connected, or no provider answers — the push carries nothing, whatever
// this deployment holds for the host. A private remote then fails closed.
func TestADeclaredTargetNeverCarriesTheDeploymentCredential(t *testing.T) {
	revoked := github(t)
	grants(t, func(*client.GitHubGrantIn) (*client.GitHubGrant, error) {
		return nil, errors.New("github grant: no connected account")
	})
	t.Setenv(gitcred.Env("github.com"), "deployment")
	t.Setenv(gitcred.Env("gitlab.com"), "deployment")

	for host, target := range map[string]string{
		"github.com": "https://github.com/someone-else/widgets.git",
		"gitlab.com": "https://gitlab.com/someone-else/widgets.git",
	} {
		hdr, end := mirrorCredential(context.Background(), "acme", MirrorTarget{Org: "acme", Repo: "widgets", Host: host, URL: target})
		end()
		if hdr != "" {
			t.Errorf("%s: a declared target carried %q", target, hdr)
		}
	}
	if got := revoked(); len(got) != 0 {
		t.Fatalf("revoked %v, but no grant was minted", got)
	}
}

// The community replica is the deployment's own repository, on its own account,
// at the name derived from the org and the project: the one target the
// deployment's credential reaches, and no grant is asked for it. Another org's
// replica slot is a declared target like any other.
func TestOnlyTheOrgsOwnReplicaCarriesTheDeploymentCredential(t *testing.T) {
	github(t)
	asked := grants(t, func(*client.GitHubGrantIn) (*client.GitHubGrant, error) {
		return nil, errors.New("github grant: no connected account")
	})
	t.Setenv(gitcred.Env("github.com"), "deployment")

	hdr, end := mirrorCredential(context.Background(), "acme", MirrorTarget{Org: "acme", Repo: "widgets", Host: "github.com", URL: "https://github.com/hanzo-community/acme_widgets.git"})
	end()
	if hdr != basic("x-access-token", "deployment") {
		t.Fatalf("the org's own replica got %q, want the deployment's credential", hdr)
	}
	if got := asked(); len(got) != 0 {
		t.Fatalf("asked %v for the deployment's own replica", got)
	}
	hdr, end = mirrorCredential(context.Background(), "acme", MirrorTarget{Org: "acme", Repo: "widgets", Host: "github.com", URL: "https://github.com/hanzo-community/globex_widgets.git"})
	end()
	if hdr != "" {
		t.Fatalf("another org's replica slot carried %q", hdr)
	}
}

// Only GitHub is asked for a grant; a GitLab target has none to carry, and a
// host off the outbound allowlist gets no credential at all.
func TestOnlyGitHubIsAskedForAGrant(t *testing.T) {
	github(t)
	asked := grants(t, func(in *client.GitHubGrantIn) (*client.GitHubGrant, error) {
		return &client.GitHubGrant{Token: "ghs_x", Owner: in.Owner, Repo: in.Repo}, nil
	})
	t.Setenv(gitcred.Env("gitlab.com"), "lab")
	t.Setenv(gitcred.Env("git.hanzo.ai"), "forge")

	if hdr, end := mirrorCredential(context.Background(), "acme", MirrorTarget{Org: "acme", Repo: "widgets", Host: "gitlab.com", URL: "https://gitlab.com/acme/widgets.git"}); hdr != "" {
		t.Fatalf("gitlab header = %q, want nothing: no grant is minted there", hdr)
	} else {
		end()
	}
	if hdr, end := mirrorCredential(context.Background(), "acme", MirrorTarget{Org: "acme", Repo: "widgets", Host: "git.hanzo.ai", URL: "https://git.hanzo.ai/acme/widgets.git"}); hdr != "" {
		t.Fatalf("a host off the allowlist got a credential: %q", hdr)
	} else {
		end()
	}
	if got := asked(); len(got) != 0 {
		t.Fatalf("asked %v, want no grant for a non-GitHub host", got)
	}
}

// A target names the org's own replica only when it is exactly the URL the
// deployment provisioned for that repository: an encoded path, or a name under
// the org's prefix that was never provisioned, is a declared target like any
// other.
func TestOwnReplicaIsAnExactMatch(t *testing.T) {
	widgets := func(url string) MirrorTarget {
		return MirrorTarget{Org: "acme", Repo: "widgets", Host: "github.com", URL: url}
	}
	for _, target := range []MirrorTarget{
		widgets("https://github.com/hanzo-community/acme_x%2f..%2fattacker%2frepo.git"),
		widgets("https://github.com/hanzo-community/acme_x%2f..%2fglobex%5fsecret.git"),
		widgets("https://github.com/hanzo-community/acme_neverprovisioned.git"),
		widgets("https://github.com/HANZO-COMMUNITY/acme_widgets.git"),
		widgets("https://github.com/hanzo-community/acme_widgets.git/"),
		{Org: "acme", Project: "site", Repo: "widgets", Host: "github.com", URL: "https://github.com/hanzo-community/acme_widgets.git"},
	} {
		if ownReplica("acme", target) {
			t.Errorf("%+v was taken for acme's own replica", target)
		}
	}
	if !ownReplica("acme", widgets("https://github.com/hanzo-community/acme_widgets.git")) {
		t.Error("acme's provisioned replica was not recognized")
	}
}

// When the org holds no GitHub App installation for the target repository but
// the caller context carries an authenticated user, mirrorCredential falls back
// to IntegrationsGitHubRun so a user who connected their personal GitHub account
// can push to repositories their account reaches, and revokes the minted token
// once the push completes.
func TestMirrorCredentialFallsBackToUserRunToken(t *testing.T) {
	revoked := github(t)
	grants(t, func(*client.GitHubGrantIn) (*client.GitHubGrant, error) {
		return nil, errors.New("github grant: no org installation")
	})
	var runAsked []string
	wasRun := askRun
	askRun = func(ctx context.Context, in *client.GitHubRunIn) (*client.GitHubRun, error) {
		who := zip.CallerOf(ctx)
		runAsked = append(runAsked, who.Org+":"+who.User+" "+in.Owner+"/"+in.Repo)
		return &client.GitHubRun{Token: "ghs_user_scoped", Owner: in.Owner, Repo: in.Repo}, nil
	}
	t.Cleanup(func() { askRun = wasRun })

	ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "alice"})
	hdr, end := mirrorCredential(ctx, "acme", MirrorTarget{
		Org: "acme", Repo: "widgets", Host: "github.com", URL: "https://github.com/octo-alice/widgets.git",
	})
	if hdr != basic("x-access-token", "ghs_user_scoped") {
		t.Fatalf("header = %q, want user-run fallback token", hdr)
	}
	if len(runAsked) != 1 || runAsked[0] != "acme:alice octo-alice/widgets" {
		t.Fatalf("runAsked = %v, want [acme:alice octo-alice/widgets]", runAsked)
	}
	end()
	if got := revoked(); len(got) != 1 || got[0] != "ghs_user_scoped" {
		t.Fatalf("revoked = %v, want [ghs_user_scoped]", got)
	}
}

// Attaching a GitHub mirror target to a repository that already has commits on
// its default branch immediately triggers a best-effort initial push (both via
// POST /v1/git/repos/:name/targets and via EnsureMirror), while attaching to an
// empty repository does nothing.
func TestAttachTargetKicksInitialMirrorPushForNonEmptyRepo(t *testing.T) {
	app := mountApp(t)
	base := liveServer(t, app)

	type pushed struct {
		url    string
		branch string
		org    string
	}
	var calls []pushed
	wasHook := initialMirrorPushHook
	initialMirrorPushHook = func(_ *cloud.Service[state], _ context.Context, target MirrorTarget, branch string) {
		calls = append(calls, pushed{url: target.URL, branch: branch, org: target.Org})
	}
	t.Cleanup(func() { initialMirrorPushHook = wasHook })

	// 1. Empty repo: attaching a mirror target must NOT kick off a push.
	if code, b := do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "empty"}); code != 201 {
		t.Fatalf("create empty: %d %s", code, b)
	}
	if code, b := do(t, app, http.MethodPost, "/v1/git/repos/empty/targets", "acme",
		map[string]any{"url": "https://github.com/acme/empty.git"}); code != 201 {
		t.Fatalf("attach empty target: %d %s", code, b)
	}
	if len(calls) != 0 {
		t.Fatalf("empty repo must not trigger initial mirror push, got %+v", calls)
	}

	// 2. Non-empty repo with commits on main: attaching via POST /targets triggers initial push.
	if code, b := do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "seeded"}); code != 201 {
		t.Fatalf("create seeded: %d %s", code, b)
	}
	pushCommit(t, base, "acme", "seeded", "main", "initial commit")
	if code, b := do(t, app, http.MethodPost, "/v1/git/repos/seeded/targets", "acme",
		map[string]any{"url": "https://github.com/acme/seeded.git"}); code != 201 {
		t.Fatalf("attach seeded target: %d %s", code, b)
	}
	if len(calls) != 1 || calls[0].url != "https://github.com/acme/seeded.git" || calls[0].branch != "main" || calls[0].org != "acme" {
		t.Fatalf("POST /targets initial push = %+v, want main -> https://github.com/acme/seeded.git", calls)
	}

	// 3. EnsureMirror (used by POST /v1/provider/github/repos with link_repo) also triggers initial push.
	if err := (gitMirrorController{}).EnsureMirror(context.Background(), "acme", "", "seeded", "https://gitlab.com/acme/seeded.git", true); err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	if len(calls) != 2 || calls[1].url != "https://gitlab.com/acme/seeded.git" || calls[1].branch != "main" {
		t.Fatalf("EnsureMirror initial push = %+v", calls)
	}
}

func downstreamTagRefs(t *testing.T, bare string) map[string]string {
	t.Helper()
	out := gitOut(t, bare, "for-each-ref", "--format=%(refname) %(objectname)", "refs/tags/")
	refs := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if sp := strings.IndexByte(line, ' '); sp > 0 {
			refs[line[:sp]] = line[sp+1:]
		}
	}
	return refs
}

func TestPushTagToMirrorRejectsInvalidTagName(t *testing.T) {
	target := MirrorTarget{ID: "mir_bad", Org: "acme", Repo: "code", Host: "github.com", URL: "https://github.com/acme/code.git"}
	for _, bad := range []string{"", "../evil", "-flag", "v1..v2", "refs/tags/v1"} {
		if err := pushTagToMirror(context.Background(), "acme", t.TempDir(), target, bad); err == nil {
			t.Errorf("pushTagToMirror(%q) = nil, want invalid tag error", bad)
		}
	}
}

// mirrorOutbound replicates newly pushed tags additively (non-force
// refs/tags/<tag>:refs/tags/<tag>) to downstream mirrors, supports both
// lightweight and annotated tags, never overwrites an existing downstream tag,
// respects Origin loop-prevention, and fires automatically on smart-HTTP tag push.
func TestMirrorOutboundPushesTagsAdditivelyWithoutOverwriting(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		base := liveServer(t, app)
		if code, b := do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "tags-demo"}); code != 201 {
			t.Fatalf("create repo: %d %s", code, b)
		}

		// Seed source repo with two commits, lightweight tag v1.0.0, annotated tag v1.1.0,
		// and a loop-test tag v1.3.0.
		work := t.TempDir()
		gitRun(t, work, "init", "-q", "-b", "main")
		writeFile(t, work, "a.txt", "one")
		gitRun(t, work, "add", "-A")
		gitRun(t, work, "commit", "-q", "-m", "first")
		c1 := gitOut(t, work, "rev-parse", "HEAD")
		gitRun(t, work, "tag", "v1.0.0", c1)

		writeFile(t, work, "b.txt", "two")
		gitRun(t, work, "add", "-A")
		gitRun(t, work, "commit", "-q", "-m", "second")
		c2 := gitOut(t, work, "rev-parse", "HEAD")
		gitRun(t, work, "tag", "-a", "v1.1.0", "-m", "release v1.1.0", c2)
		annOID := gitOut(t, work, "rev-parse", "refs/tags/v1.1.0")
		gitRun(t, work, "tag", "v1.2.0", c2)
		gitRun(t, work, "tag", "v1.3.0", c2)
		seeded(t, "acme", "tags-demo", work)

		// Writable downstream bare repo served over HTTP.
		downRoot := t.TempDir()
		downBare := filepath.Join(downRoot, "down.git")
		gitRun(t, "", "init", "-q", "--bare", downBare)
		gitRun(t, downBare, "config", "http.receivepack", "true")
		downBase := serveGitHTTP(t, downRoot)
		downURL := downBase + "/down.git"

		store, err := storeFor(mounted.Load(), "acme")
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		if err := store.CreateMirror(context.Background(), MirrorTarget{
			ID: "mir_tags", Org: "acme", Repo: "tags-demo", Host: "127.0.0.1", URL: downURL, CreatedAt: time.Now().Unix(),
		}); err != nil {
			t.Fatalf("create mirror: %v", err)
		}
		accepted("mir_tags")

		// 1. Lightweight tag via LifecycleEvent.Tag pushes additively.
		mirrorOutbound(mounted.Load(), context.Background(), cloud.LifecycleEvent{
			Kind: cloud.LifecyclePushLanded, Org: "acme", Repo: "tags-demo", Tag: "v1.0.0", After: c1,
		})
		tags := downstreamTagRefs(t, downBare)
		if tags["refs/tags/v1.0.0"] != c1 {
			t.Fatalf("downstream v1.0.0 = %q, want %q", tags["refs/tags/v1.0.0"], c1)
		}
		if _, ok := tags["refs/tags/v1.1.0"]; ok {
			t.Fatalf("downstream unexpectedly received unrequested tag v1.1.0")
		}

		// 2. Annotated tag via refs/tags/ prefix in Branch also pushes additively.
		mirrorOutbound(mounted.Load(), context.Background(), cloud.LifecycleEvent{
			Kind: cloud.LifecyclePushLanded, Org: "acme", Repo: "tags-demo", Branch: "refs/tags/v1.1.0", After: annOID,
		})
		tags = downstreamTagRefs(t, downBare)
		if tags["refs/tags/v1.1.0"] != annOID {
			t.Fatalf("downstream annotated v1.1.0 = %q, want %q", tags["refs/tags/v1.1.0"], annOID)
		}

		// 3. Non-force safety: even if v1.0.0 is moved locally to c2, downstream v1.0.0
		// MUST stay at c1 and NOT be overwritten — and the mirror target must NOT be paused.
		gitRun(t, work, "tag", "-f", "v1.0.0", c2)
		seeded(t, "acme", "tags-demo", work)
		mirrorOutbound(mounted.Load(), context.Background(), cloud.LifecycleEvent{
			Kind: cloud.LifecyclePushLanded, Org: "acme", Repo: "tags-demo", Tag: "v1.0.0", After: c2,
		})
		tags = downstreamTagRefs(t, downBare)
		if tags["refs/tags/v1.0.0"] != c1 {
			t.Fatalf("non-force violated: downstream v1.0.0 overwritten to %q, want original %q", tags["refs/tags/v1.0.0"], c1)
		}
		if paused("mir_tags", time.Now()) {
			t.Fatalf("existing-tag rejection must not put mirror target into refusal backoff")
		}

		// 4. Subsequent new tag push (v1.2.0) succeeds immediately after skipped duplicate.
		mirrorOutbound(mounted.Load(), context.Background(), cloud.LifecycleEvent{
			Kind: cloud.LifecyclePushLanded, Org: "acme", Repo: "tags-demo", Tag: "v1.2.0", After: c2,
		})
		if got := downstreamTagRefs(t, downBare)["refs/tags/v1.2.0"]; got != c2 {
			t.Fatalf("downstream v1.2.0 = %q, want %q", got, c2)
		}

		// 5. Loop prevention: tag event with Origin == target.Host is suppressed.
		mirrorOutbound(mounted.Load(), context.Background(), cloud.LifecycleEvent{
			Kind: cloud.LifecyclePushLanded, Org: "acme", Repo: "tags-demo", Tag: "v1.3.0", After: c2, Origin: "127.0.0.1",
		})
		if _, ok := downstreamTagRefs(t, downBare)["refs/tags/v1.3.0"]; ok {
			t.Fatalf("loop-prevention failed: v1.3.0 mirrored back to origin host")
		}

		// 6. End-to-end smart-HTTP push of a brand-new tag emits LifecyclePushLanded{Tag: "v2.0.0"}
		// and mirrors it automatically to downstream.
		gitRun(t, work, "remote", "add", "cloud", base+"/v1/git/acme/tags-demo.git")
		gitRun(t, work, "tag", "v2.0.0", c2)
		gitRun(t, work, append(orgHeaderArgs("acme"), "push", "-q", "cloud", "refs/tags/v2.0.0")...)

		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if downstreamTagRefs(t, downBare)["refs/tags/v2.0.0"] == c2 {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("end-to-end smart-HTTP tag push did not mirror refs/tags/v2.0.0 to downstream; got %v", downstreamTagRefs(t, downBare))
	})
}
