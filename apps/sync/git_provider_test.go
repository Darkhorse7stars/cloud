package sync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/forge"
)

// git_provider_test.go proves the git provider's resolve decision in isolation (no
// git object plane, no network): a source push drives an inbound advance only when
// the direction pulls and the repo matches; a manual run reconciles; anything else
// is a no-op. The I/O side of Reconcile is exercised by the git package's own tests
// + the webhook path — here we pin the DECISION.

func gitSync(direction string) Sync {
	return Sync{
		Kind: "git", Direction: direction, Actor: "hanzo-sync",
		Source: Endpoint{Provider: provGitHub, Locator: widgetsURL},
		Target: Endpoint{Provider: provNative, Locator: "widgets"},
	}
}

func srcPush(repo string) Event {
	return Event{Provider: provGitHub, Org: "acme", Locator: widgetsURL, Repo: repo, Ref: "refs/heads/main", After: "aaa", Actor: "octocat"}
}

func TestGitResolve(t *testing.T) {
	// both + matching source push → inbound advance.
	if a := resolve(gitSync(dirBoth), srcPush("widgets")); !a.do || !a.inbound {
		t.Fatalf("both+push want inbound, got %+v", a)
	}
	// pull also advances inbound.
	if a := resolve(gitSync(dirPull), srcPush("widgets")); !a.do || !a.inbound {
		t.Fatalf("pull+push want inbound, got %+v", a)
	}
	// push-only → inbound disabled (outbound is mirror_out's job).
	if a := resolve(gitSync(dirPush), srcPush("widgets")); a.do {
		t.Fatalf("push-only must not inbound-advance, got %+v", a)
	}
	// off → no-op.
	if a := resolve(gitSync(dirOff), srcPush("widgets")); a.do {
		t.Fatalf("off must not act, got %+v", a)
	}
	// non-matching repo → no-op.
	if a := resolve(gitSync(dirBoth), srcPush("other")); a.do {
		t.Fatalf("non-matching repo must not act, got %+v", a)
	}
	// event from the native side → never an inbound advance: there is nothing
	// upstream to bring in. A sync that sends reconciles
	// (TestAPushOnTheForgeRunsTheSyncsThatSend); one that only pulls does nothing.
	ev := srcPush("widgets")
	ev.Provider = provNative
	if a := resolve(gitSync(dirBoth), ev); a.inbound {
		t.Fatalf("native-side event must not inbound-advance, got %+v", a)
	}
	if a := resolve(gitSync(dirPull), ev); a.do {
		t.Fatalf("native-side event must not run a pull-only sync, got %+v", a)
	}
	// no branch tip → no-op.
	ev = srcPush("widgets")
	ev.After = ""
	if a := resolve(gitSync(dirBoth), ev); a.do {
		t.Fatalf("empty tip must not act, got %+v", a)
	}
	// manual run → reconcile (not inbound — a full converge toward direction).
	if a := resolve(gitSync(dirBoth), Event{Manual: true, Provider: provGitHub}); !a.do || a.inbound {
		t.Fatalf("manual want reconcile, got %+v", a)
	}
	// manual on an off sync → no-op.
	if a := resolve(gitSync(dirOff), Event{Manual: true}); a.do {
		t.Fatalf("manual on off must not act, got %+v", a)
	}
}

// TestGitTokenFallback pins the credential preference order: the event token wins;
// everything else mints NOTHING here and returns no error (a public repo needs no
// credential, so the whole reconcile must not fail because the App is absent).
//
// "Nothing" is not the same as anonymous. An empty token leaves the import with a zero
// gitCred, and the git plane then resolves the credential for the source's OWN HOST.
// This package used to name a second env var for that same secret and read it whole —
// which stopped being the same secret when the credential became per-host, leaving a
// private repo fetching anonymously while the comment claimed one path. The env var it
// read is gone, and with it the second spelling.
func TestGitTokenFallback(t *testing.T) {
	ctx := context.Background()

	// The event's own token always wins.
	if tok, err := gitToken(ctx, provGitHub, "acme", "", "event-tok", false); err != nil || tok != "event-tok" {
		t.Fatalf("event token must win, got (%q,%v)", tok, err)
	}

	// github, App not connected (integrations unmounted here, so InstallationToken
	// errors) → nothing minted, no error. The git plane resolves per host from here.
	if tok, err := gitToken(ctx, provGitHub, "acme", "", "", false); err != nil || tok != "" {
		t.Fatalf("github with no App want (\"\",nil) so the git plane resolves it, got (%q,%v)", tok, err)
	}

	// A non-github provider mints nothing here either (event-carried creds only).
	if tok, err := gitToken(ctx, provGitLab, "acme", "", "", false); err != nil || tok != "" {
		t.Fatalf("gitlab want no minted token, got (%q,%v)", tok, err)
	}
}

// The reconcile runs on a SCHEDULE, so there is no request to forward. Both
// cross-process calls it makes — the import and the inbound advance — must state
// the org they act for, or they reach the git app anonymous and are refused. This
// is what stalled the GitHub→forge mirror: "import: git import: org required".
func TestTheScheduledReconcileStatesItsTenant(t *testing.T) {
	src, err := os.ReadFile("git_provider.go")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(src)
	for _, call := range []string{"cloud.ImportGitRepo(cloud.For(ctx, owner)", "cloud.InboundGitSync(cloud.For(ctx, owner)"} {
		if !strings.Contains(s, call) {
			t.Errorf("%s… does not state a tenant; the plane call arrives anonymous", call[:34])
		}
	}
	// The org is the SYNC's own, never a field of the event being processed — an
	// inbound request wins over a stated one, so a job cannot launder an identity.
	if strings.Contains(s, "cloud.For(ctx, ev.") {
		t.Error("the tenant must come from the sync, not the event")
	}
}

// TestAnEventRunsOnlyItsOwnAccountsSync: a short name is one repository only
// within an account. An org that syncs the same name from two accounts holds two
// rows, and a push to one of them must not run the other: it would be run with
// the event's credential, which is for a different repository.
func TestAnEventRunsOnlyItsOwnAccountsSync(t *testing.T) {
	mine, theirs := gitSync(dirBoth), gitSync(dirBoth)
	theirs.Source.Locator = strings.Replace(widgetsURL, "/"+accountOf(widgetsURL)+"/", "/another-account/", 1)
	if accountOf(theirs.Source.Locator) != "another-account" {
		t.Fatalf("the second sync does not name a second account: %q", theirs.Source.Locator)
	}

	ev := srcPush("widgets")
	if !gitRepoMatches(mine, ev) {
		t.Fatal("an event did not match the sync of its own repository")
	}
	if gitRepoMatches(theirs, ev) {
		t.Fatal("an event for one account's repository matched another account's sync of the same name")
	}
	if a := resolve(theirs, ev); a.do {
		t.Fatalf("another account's sync resolved to work: %+v", a)
	}

	// An event that names no account still matches on the name, as before.
	bare := ev
	bare.Locator = "widgets"
	if !gitRepoMatches(mine, bare) || !gitRepoMatches(theirs, bare) {
		t.Fatal("an event that names no account stopped matching by name")
	}
}

// TestAPushOnTheForgeRunsTheSyncsThatSend: a merge on the forge is news to a
// sync that sends, for the repository it names, and to nothing else. This is the
// only trigger a two-way sync has for carrying the forge's own work outward.
func TestAPushOnTheForgeRunsTheSyncsThatSend(t *testing.T) {
	onTheForge := func(repo string) Event {
		return Event{
			Provider: provForge, Org: "acme", Repo: repo, Ref: "refs/heads/main", After: "bbb", Actor: "somebody",
			Locator: "https://forge.example/" + accountOf(widgetsURL) + "/" + repo + ".git",
		}
	}
	for _, dir := range []string{dirBoth, dirPush} {
		a := resolve(gitSync(dir), onTheForge("widgets"))
		if !a.do || a.inbound || !a.outbound {
			t.Errorf("%s: a push on the forge resolved to %+v, want an outbound advance of its ref", dir, a)
		}
	}
	// The forge's older provider word means the same place.
	native := onTheForge("widgets")
	native.Provider = provNative
	if a := resolve(gitSync(dirBoth), native); !a.do {
		t.Errorf("the forge under its other name resolved to %+v", a)
	}
	// A sync that only pulls sends nothing, so it has nothing to do here.
	if a := resolve(gitSync(dirPull), onTheForge("widgets")); a.do {
		t.Errorf("a pull-only sync acted on a push to the forge: %+v", a)
	}
	// Another repository's push is not this sync's.
	if a := resolve(gitSync(dirBoth), onTheForge("gadgets")); a.do {
		t.Errorf("a push to another repository ran this sync: %+v", a)
	}
	// Nor is the same name under another account.
	elsewhere := onTheForge("widgets")
	elsewhere.Locator = "https://forge.example/another-account/widgets.git"
	if a := resolve(gitSync(dirBoth), elsewhere); a.do {
		t.Errorf("another account's repository of the same name ran this sync: %+v", a)
	}
	// A delivery that names no position (a delete, a ping) moves nothing.
	blank := onTheForge("widgets")
	blank.After = ""
	if a := resolve(gitSync(dirBoth), blank); a.do {
		t.Errorf("an event with no tip resolved to work: %+v", a)
	}
}

func TestForgeRefused(t *testing.T) {
	mountSync(t)
	host := forge.Host(mounted.Load().Domain)
	cases := []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("import: %w: POST /orgs/o/repos: refused (401)", forge.ErrCredentialRejected), true},
		{errors.New("mirror out: read the forge's refs: ls-remote: exit status 128: fatal: could not read Username for 'https://" + host + "': terminal prompts disabled"), true},
		{errors.New("import: read the source's refs: ls-remote: fatal: could not read Username for 'https://github.com': terminal prompts disabled"), false},
		{fmt.Errorf("%w: POST /orgs/o/repos", forge.ErrRefused), false},
		{errors.New("sync: the forge holds no ref"), false},
	}
	for _, c := range cases {
		if got := forgeRefused(c.err); got != c.want {
			t.Errorf("forgeRefused(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// Reconciles refused together drop the held credential once: the first mint is
// the one the rest should find.
func TestInvalidateForgeDropsTheCredentialOncePerWindow(t *testing.T) {
	mountSync(t)
	s := mounted.Load()
	forgeInvalidated.Store(0)
	t.Cleanup(func() { forgeInvalidated.Store(0) })
	dropped := func() int64 { return forgeInvalidated.Load() }
	invalidateForge(s)
	first := dropped()
	if first == 0 {
		t.Fatal("the first refusal did not drop the credential")
	}
	for range 8 {
		invalidateForge(s)
	}
	if dropped() != first {
		t.Fatal("a refusal inside the window dropped the credential again")
	}
	forgeInvalidated.Store(time.Now().Add(-2 * forgeRemint).UnixNano())
	invalidateForge(s)
	if dropped() == first {
		t.Fatal("a refusal after the window did not drop the credential")
	}
}
