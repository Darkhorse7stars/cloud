package sync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// collab_identity_test.go proves who the collab sync is on the platform's forge:
// the deployment's own forge client ([platformForge]), confined to the namespaces
// the org owns, and never a token from the environment or an event.

// seen records what reached a stand-in forge.
type seen struct {
	mu   sync.Mutex
	reqs []string // "<Authorization> <path>"
}

func (s *seen) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reqs...)
}

// forgeAPI serves an empty issue list and records each request.
func forgeAPI(t *testing.T) (*httptest.Server, *seen) {
	t.Helper()
	rec := &seen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.reqs = append(rec.reqs, r.Header.Get("Authorization")+" "+r.URL.Path)
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// platform mounts the app against a stand-in forge at the deployment's forge host,
// with a token in the environment and one on the event that must both go unused.
func platform(t *testing.T) *seen {
	t.Helper()
	srv, rec := forgeAPI(t)
	mountForge(t)
	t.Setenv("CLOUD_FACTORY_HOST", srv.URL)
	t.Setenv("FORGE_TOKEN", "env-forge-token")
	t.Setenv("HANZO_FORGE_TOKEN", "env-hanzo-forge-token")
	return rec
}

var eventToken = Event{Provider: provForge, Token: "event-token"}

func TestForgeCollabCallsAsTheDeployment(t *testing.T) {
	rec := platform(t)
	ctx := context.Background()
	for _, owner := range []string{forgeOwner, "hanzo-apps"} {
		c, repo, err := defaultCollabClient(ctx, forgeOrg, Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/" + owner + "/widgets"}, eventToken)
		if err != nil {
			t.Fatalf("%s: %v", owner, err)
		}
		if _, err := c.ListIssues(ctx, repo); err != nil {
			t.Fatalf("%s: ListIssues: %v", owner, err)
		}
	}
	want := []string{
		"token " + forgeToken + " /v1/repos/hanzoai/widgets/issues",
		"token " + forgeToken + " /v1/repos/hanzo-apps/widgets/issues",
	}
	if got := rec.list(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the forge saw\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestForgeCollabStaysInTheOrgsNamespaces(t *testing.T) {
	rec := platform(t)
	ctx := context.Background()
	for _, owner := range []string{"zooai", "luxfi", "somebody", "hanzo-sync"} {
		if _, _, err := defaultCollabClient(ctx, forgeOrg, Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/" + owner + "/widgets"}, eventToken); err == nil {
			t.Errorf("%s/widgets: the sync of %s reached a namespace it does not own", owner, forgeOrg)
		}
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("the forge was called: %q", got)
	}
}

func TestForgeCollabNeverCallsAnotherHost(t *testing.T) {
	rec := platform(t)
	other, elsewhere := forgeAPI(t)
	_, _, err := defaultCollabClient(context.Background(), forgeOrg, Endpoint{Provider: provForge, Locator: other.URL + "/hanzoai/widgets"}, eventToken)
	if err == nil {
		t.Fatal("a forge endpoint on another host was accepted")
	}
	if got := append(rec.list(), elsewhere.list()...); len(got) != 0 {
		t.Fatalf("a credential left: %q", got)
	}
}

// A locator a tenant writes, aimed past the namespace check: another namespace
// through an escaped or dotted path, another host by any spelling, or a "." or
// ".." where a name goes. Each is refused before the forge is called.
func TestForgeCollabRefusesLocatorEdges(t *testing.T) {
	rec := platform(t)
	ctx := context.Background()
	for _, loc := range []string{
		"https://forge.hanzo.ai/hanzoai%2F..%2Fzooai/widgets",
		"https://forge.hanzo.ai/zooai/../hanzoai/widgets",
		"https://forge.hanzo.ai/hanzoai/../zooai/widgets",
		"hanzoai/../zooai/widgets",
		"https://forge.hanzo.ai./hanzoai/widgets",
		"https://evil.example/hanzoai/widgets",
		"https://forge.hanzo.ai@evil.example/hanzoai/widgets",
		"https://evil.example\\@forge.hanzo.ai/hanzoai/widgets",
		"https://xn--forge-.hanzo.ai/hanzoai/widgets",
		"https://git.hanzo.ai/hanzoai/..",
		"https://forge.hanzo.ai/hanzoai/.",
		"https://forge.hanzo.ai/hanzoai/..git",
		"https://forge.hanzo.ai/./widgets",
		"hanzoai/.",
		"hanzoai/..",
		"./widgets",
		"native:hanzoai/x",
	} {
		if _, _, err := defaultCollabClient(ctx, forgeOrg, Endpoint{Provider: provForge, Locator: loc}, eventToken); err == nil {
			t.Errorf("accepted %q", loc)
		}
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("the forge was called: %q", got)
	}

	// The org's own namespace in another case is the same namespace.
	c, repo, err := defaultCollabClient(ctx, forgeOrg, Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/HANZOAI/widgets"}, eventToken)
	if err != nil {
		t.Fatalf("HANZOAI/widgets: %v", err)
	}
	if _, err := c.ListIssues(ctx, repo); err != nil {
		t.Fatalf("ListIssues: %v", err)
	}
	if got, want := rec.list(), []string{"token " + forgeToken + " /v1/repos/HANZOAI/widgets/issues"}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the forge saw %q, want %q", got, want)
	}
}

// A sync whose endpoint is refused says so on its row, and the next reconcile
// that reaches both endpoints clears it.
func TestForgeCollabRefusalIsOnTheSyncRow(t *testing.T) {
	rec := platform(t)
	ctx := context.Background()
	st, err := storeFor(mounted.Load(), forgeOrg)
	if err != nil {
		t.Fatalf("storeFor: %v", err)
	}
	now := time.Now().Unix()
	put := func(id, target, refused string) Sync {
		t.Helper()
		sy := Sync{
			ID: id, Org: forgeOrg, Kind: kindCollab, Direction: dirPull, Trigger: "manual",
			Source:    Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/hanzoai/widgets"},
			Target:    Endpoint{Provider: provForge, Locator: target},
			CreatedAt: now, UpdatedAt: now, Refused: refused,
		}
		if err := st.Upsert(ctx, sy); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
		got, err := st.Get(ctx, forgeOrg, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		return got
	}
	run := func(sy Sync) Sync {
		t.Helper()
		runOne(ctx, st, sy, Event{Provider: provForge, Org: forgeOrg, Manual: true})
		got, err := st.Get(ctx, forgeOrg, sy.ID)
		if err != nil {
			t.Fatalf("get %s: %v", sy.ID, err)
		}
		return got
	}

	foreign := run(put("sync_foreign", "https://forge.hanzo.ai/zooai/widgets", ""))
	if want := "target: the forge namespace is not the org's"; foreign.Refused != want {
		t.Fatalf("refused = %q, want %q", foreign.Refused, want)
	}
	if foreign.UpdatedAt != now {
		t.Fatalf("a refused sync reads as synced at %d", foreign.UpdatedAt)
	}
	if v := syncToView(foreign); v.Refused != foreign.Refused {
		t.Fatalf("the view says %q", v.Refused)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("the forge was called: %q", got)
	}

	// A re-declaration does not clear it; only a reconcile that reaches both does.
	if again := put("sync_foreign", "https://forge.hanzo.ai/zooai/widgets", ""); again.Refused != foreign.Refused {
		t.Fatalf("re-declaring cleared the refusal: %q", again.Refused)
	}
	if ok := run(put("sync_own", "https://forge.hanzo.ai/hanzo-apps/widgets", "stale")); ok.Refused != "" {
		t.Fatalf("refused = %q after a reconcile that reached both endpoints", ok.Refused)
	}
}

// Each refusal reaches the row as one of a fixed set of sentences, whatever the
// error that carried it says.
func TestForgeCollabRefusalIsAFixedSentence(t *testing.T) {
	platform(t)
	ctx := context.Background()
	for loc, want := range map[string]string{
		"https://forge.hanzo.ai/zooai/widgets": "the forge namespace is not the org's",
		"https://evil.example/hanzoai/widgets": "the locator names a host other than this deployment's forge",
		"hanzoai/..":                           "the locator's owner or repository is not one path segment",
		"widgets":                              "the locator is not owner/repo or an https URL of one",
	} {
		_, _, err := defaultCollabClient(ctx, forgeOrg, Endpoint{Provider: provForge, Locator: loc}, eventToken)
		if err == nil {
			t.Fatalf("%q accepted", loc)
		}
		if got := refusal(err); got != want {
			t.Errorf("%q: refusal = %q, want %q", loc, got, want)
		}
	}
	_, _, err := defaultCollabClient(ctx, forgeOrg, Endpoint{Provider: "svn", Locator: "hanzoai/widgets"}, eventToken)
	if got, want := refusal(err), "the provider is not github, gitlab or forge"; got != want {
		t.Errorf("provider: refusal = %q, want %q", got, want)
	}
}

// An error that names the deployment's internals reaches the log, never the row
// every member of the org reads.
func TestForgeCollabRefusalKeepsTheDeploymentsInternals(t *testing.T) {
	platform(t)
	ctx := context.Background()
	const internals = "kms:/hanzo/forge/token https://iam.internal/v1/token dial tcp 10.0.0.19:443"
	setCollabClientFactory(func(context.Context, string, Endpoint, Event) (collabClient, collabRepo, error) {
		return nil, collabRepo{}, fmt.Errorf("sync: the forge is unreachable: %w", errors.New(internals))
	})
	t.Cleanup(func() { setCollabClientFactory(nil) })
	st, err := storeFor(mounted.Load(), forgeOrg)
	if err != nil {
		t.Fatalf("storeFor: %v", err)
	}
	now := time.Now().Unix()
	sy := Sync{
		ID: "sync_down", Org: forgeOrg, Kind: kindCollab, Direction: dirPull, Trigger: "manual",
		Source:    Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/hanzoai/widgets"},
		Target:    Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/hanzo-apps/widgets"},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := st.Upsert(ctx, sy); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	_, rerr := reconcileCollab(ctx, sy, Event{Provider: provForge, Org: forgeOrg, Manual: true}, false)
	if rerr == nil || !strings.Contains(rerr.Error(), internals) {
		t.Fatalf("the error for the log lost its cause: %v", rerr)
	}
	got, err := st.Get(ctx, forgeOrg, sy.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if want := "source: the endpoint could not be reached"; got.Refused != want {
		t.Fatalf("refused = %q, want %q", got.Refused, want)
	}
}
