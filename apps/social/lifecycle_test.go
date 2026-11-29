package social

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hanzoai/authz"

	"github.com/hanzoai/cloud/client"
	"github.com/hanzoai/cloud/internal/kmstest"
	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/hanzoai/cloud/sdk"
)

// The post lifecycle is one path for every org. These tests drive the REAL publish
// edge (nativePublisher) against a stand-in for post.hanzo.ai, with a KMS that admits
// a tenant ref only to a call acting for that tenant, so they prove what production
// would do: which key leaves, what state the provider's answer earns, and that the
// same post is never sent twice.

// relaySeen is what the stand-in relay received on one call.
type relaySeen struct {
	auth        string
	integration string
}

// fakeRelay stands in for post.hanzo.ai's /v1/post. status/body are its answer.
type fakeRelay struct {
	mu     sync.Mutex
	seen   []relaySeen
	status int
	body   string
}

func (f *fakeRelay) calls() []relaySeen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]relaySeen(nil), f.seen...)
}

func startRelay(t *testing.T, f *fakeRelay) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/post" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Posts []struct {
				Integration struct {
					ID string `json:"id"`
				} `json:"integration"`
			} `json:"posts"`
		}
		_ = json.Unmarshal(raw, &body)
		s := relaySeen{auth: r.Header.Get("Authorization")}
		if len(body.Posts) > 0 {
			s.integration = body.Posts[0].Integration.ID
		}
		f.mu.Lock()
		f.seen = append(f.seen, s)
		status, answer := f.status, f.body
		f.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	old := postizBase
	postizBase = srv.URL
	t.Cleanup(func() { postizBase = old })
}

// relayService is a service whose publisher is the real edge over k.
func relayService(t *testing.T, k *kmstest.Mem) *cloud.Service[state] {
	t.Helper()
	store := testStore(t)
	b := cloud.NewBase(cloud.Deps{KMS: k}, "social")
	return &cloud.Service[state]{Base: b, State: state{store: store, pub: nativePublisher{kms: k}}}
}

// sealRelayKey seals org's own post relay key where the publish edge reads it.
func sealRelayKey(t *testing.T, k *kmstest.Mem, org, key string) {
	t.Helper()
	if err := k.PutSecret(cloud.For(context.Background(), org), postizRelayRef(org, postizAPIKeySecretName), []byte(key)); err != nil {
		t.Fatalf("seal %s relay key: %v", org, err)
	}
}

// relayAccount is a channel connected through post.hanzo.ai for org.
func relayAccount(t *testing.T, s *cloud.Service[state], org, id string, refreshNeeded bool) {
	t.Helper()
	if _, err := s.State.store.UpsertSyncedChannel(context.Background(), socialAccount{
		ID: id, Org: org, Provider: "facebook", Handle: "Carbon District", Status: "connected",
		ExternalID: "postiz:" + id, RefreshNeeded: refreshNeeded, CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
}

func draft(t *testing.T, s *cloud.Service[state], org, id, accountID string) {
	t.Helper()
	if _, err := s.State.store.CreatePost(context.Background(), socialPost{
		ID: id, Org: org, Content: "New carbon bonnet for the GR Yaris", Channel: "facebook",
		Status: statusDraft, AccountID: accountID, CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("seed post: %v", err)
	}
}

// A non-hanzo org's connected account publishes through the one path, with that
// org's OWN key — never the admin workspace key — and the post records what the
// relay answered: it was accepted for delivery (submitted), not that it is live.
func TestLifecycle_NonHanzoOrgPublishesThroughTheOnePath(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		relay := &fakeRelay{status: http.StatusCreated, body: `[{"postId":"pz_carbon_1","integration":"int_carbon_fb"}]`}
		startRelay(t, relay)
		k := kmstest.New()
		sealRelayKey(t, k, "carbon", "carbon-relay-key")
		sealRelayKey(t, k, authz.AdminOrg, "admin-relay-key")
		s := relayService(t, k)
		relayAccount(t, s, "carbon", "int_carbon_fb", false)
		draft(t, s, "carbon", "post_c1", "int_carbon_fb")

		got, err := publishPost(context.Background(), s, "carbon", "post_c1")
		if err != nil {
			t.Fatalf("publish: %v (post=%+v)", err, got)
		}
		calls := relay.calls()
		if len(calls) != 1 {
			t.Fatalf("relay calls = %d, want 1", len(calls))
		}
		if calls[0].auth != "carbon-relay-key" {
			t.Fatalf("relay saw key %q; carbon must publish with its own key", calls[0].auth)
		}
		if calls[0].integration != "int_carbon_fb" {
			t.Fatalf("relay integration = %q", calls[0].integration)
		}
		if got.Status != statusSubmitted || got.ExternalID != "pz_carbon_1" {
			t.Fatalf("post = %s/%q, want submitted/pz_carbon_1", got.Status, got.ExternalID)
		}
	})
}

// A missing credential, an expired one, one the relay refuses, and a 2xx that names
// no post all end the attempt as failed. None is ever published.
func TestLifecycle_CredentialProblemsNeverPublish(t *testing.T) {
	cases := []struct {
		name      string
		seal      bool
		refresh   bool
		status    int
		body      string
		wantCalls int
		want503   bool
	}{
		{name: "no key sealed for the org", seal: false, want503: true},
		{name: "account needs reconnecting", seal: true, refresh: true, status: 201, body: `[{"postId":"pz"}]`},
		{name: "relay refuses the key", seal: true, status: 401, body: `{"msg":"Invalid API key"}`, wantCalls: 1},
		{name: "relay answers 2xx with no post id", seal: true, status: 200, body: `{}`, wantCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
				relay := &fakeRelay{status: tc.status, body: tc.body}
				startRelay(t, relay)
				k := kmstest.New()
				if tc.seal {
					sealRelayKey(t, k, "carbon", "carbon-relay-key")
				}
				s := relayService(t, k)
				relayAccount(t, s, "carbon", "int_carbon_fb", tc.refresh)
				draft(t, s, "carbon", "post_c1", "int_carbon_fb")

				got, err := publishPost(context.Background(), s, "carbon", "post_c1")
				if tc.want503 != errors.Is(err, errProviderNotConfigured) {
					t.Fatalf("err = %v, want unavailable=%v", err, tc.want503)
				}
				if got.Status != statusFailed {
					t.Fatalf("status = %q, want failed (error %q)", got.Status, got.Error)
				}
				if got.Error == "" {
					t.Fatal("a failed post must say why")
				}
				if n := len(relay.calls()); n != tc.wantCalls {
					t.Fatalf("relay calls = %d, want %d", n, tc.wantCalls)
				}
			})
		})
	}
}

// A caller cannot declare a post published: only the provider's answer sets that.
func TestLifecycle_CallerCannotSetPublished(t *testing.T) {
	for _, st := range []string{statusPublished, statusSubmitted, statusFailed, statusRejected} {
		if _, err := postFrom("p", "carbon", "hi", "facebook", st, 0, nil); err == nil {
			t.Errorf("status %q was accepted from a caller", st)
		}
	}
}

// The same schedule sent twice is one post, sent once.
func TestLifecycle_DuplicateScheduleDoesNotDoublePost(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		relay := &fakeRelay{status: http.StatusCreated, body: `[{"postId":"pz_carbon_1"}]`}
		startRelay(t, relay)
		k := kmstest.New()
		sealRelayKey(t, k, "carbon", "carbon-relay-key")
		s := relayService(t, k)
		relayAccount(t, s, "carbon", "int_carbon_fb", false)
		old := mounted
		mounted = s
		t.Cleanup(func() { mounted = old })
		ctx := cloud.For(context.Background(), "carbon")

		in := &client.PlanePostCreateIn{
			Content: "Bonnet drop Friday", AccountID: "int_carbon_fb",
			Status: "now", IdempotencyKey: "content/SocialPost/bonnet-drop",
		}
		first, err := planePostCreate(ctx, in)
		if err != nil {
			t.Fatalf("first create: %v", err)
		}
		second, err := planePostCreate(ctx, in)
		if err != nil {
			t.Fatalf("second create: %v", err)
		}
		if first.ID != second.ID {
			t.Fatalf("two posts for one schedule: %s and %s", first.ID, second.ID)
		}
		if len(second.Existing) != 1 || second.Existing[0] != first.ID {
			t.Fatalf("the replay must say the post already existed: %+v", second.Existing)
		}
		if n := len(relay.calls()); n != 1 {
			t.Fatalf("relay calls = %d, want 1", n)
		}
		rows, _ := s.State.store.ListPosts(context.Background(), "carbon", "", 10)
		if len(rows) != 1 {
			t.Fatalf("rows = %d, want 1", len(rows))
		}
		// Rescheduling a post that already went out would send it again.
		if _, err := planePostUpdate(ctx, &client.PlanePostUpdateIn{
			ID: first.ID, Content: "Bonnet drop Friday", Status: statusScheduled,
		}); err == nil {
			t.Fatal("a sent post was put back on the schedule")
		}
		sweepDue(s)
		if n := len(relay.calls()); n != 1 {
			t.Fatalf("relay calls after sweep = %d, want 1", n)
		}
	})
}

// The relay later reports the post live; that report moves OUR row to published
// rather than adding a second, mirrored copy of the same post.
func TestLifecycle_ProviderReportFinishesTheSamePost(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		s := testService(t, &fakePublisher{})
		if _, err := s.State.store.CreatePost(ctx, socialPost{
			ID: "post_h1", Org: "hanzo", Content: "hello", Channel: "x", Status: statusDraft, CreatedAt: 1, UpdatedAt: 1,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.State.store.MarkSent(ctx, "hanzo", "post_h1", statusSubmitted, "int_x", "pz_h1", "", 2); err != nil {
			t.Fatal(err)
		}
		got, _, err := s.State.store.UpsertMirrored(ctx, socialPost{
			ID: "mirror_x", Org: "hanzo", Content: "hello", Channel: "x", Status: statusMirrored, Origin: "postiz",
			ExternalIDPostiz: "pz_h1", ExternalIntegrationId: "int_x", ReleaseURL: "https://x.com/hanzo/status/1",
			ProviderState: "PUBLISHED", CreatedAt: 3, UpdatedAt: 3,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != "post_h1" || got.Status != statusPublished || got.ReleaseURL == "" {
			t.Fatalf("report landed as %+v", got)
		}
		rows, _ := s.State.store.ListPosts(ctx, "hanzo", "", 10)
		if len(rows) != 1 {
			t.Fatalf("rows = %d, want 1 (the post exists once)", len(rows))
		}
	})
}

// The admin workspace took the old special case; a 2xx from its relay that names
// no post was recorded as published under an id we made up. It is a failure.
func TestLifecycle_RelayAnswerWithoutAPostIsNotPublished(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		relay := &fakeRelay{status: http.StatusOK, body: `{}`}
		startRelay(t, relay)
		k := kmstest.New()
		sealRelayKey(t, k, authz.AdminOrg, "admin-relay-key")
		s := relayService(t, k)
		relayAccount(t, s, authz.AdminOrg, "int_admin_x", false)
		draft(t, s, authz.AdminOrg, "post_a1", "int_admin_x")

		got, _ := publishPost(context.Background(), s, authz.AdminOrg, "post_a1")
		if got.Status == statusPublished || got.ExternalID != "" {
			t.Fatalf("an empty answer became %s/%q", got.Status, got.ExternalID)
		}
	})
}

// A caller whose deadline passes mid-send must not strand the claim: the send runs to
// its answer and the answer is recorded, so the post is never reset to a retryable
// failure after the relay took it (red review B2).
func TestLifecycle_CallerDeadlineDoesNotStrandTheSend(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		relay := &fakeRelay{status: http.StatusCreated, body: `[{"postId":"pz_slow"}]`}
		startRelay(t, relay)
		k := kmstest.New()
		sealRelayKey(t, k, "carbon", "carbon-relay-key")
		s := relayService(t, k)
		relayAccount(t, s, "carbon", "int_carbon_fb", false)
		draft(t, s, "carbon", "post_c1", "int_carbon_fb")

		ctx, cancel := context.WithCancel(context.Background())
		cancel() // the caller has already given up
		_, _ = publishPost(ctx, s, "carbon", "post_c1")
		got, _ := s.State.store.GetPost(context.Background(), "carbon", "post_c1")
		if got.Status != statusSubmitted || got.ExternalID != "pz_slow" {
			t.Fatalf("post = %s/%q, want submitted/pz_slow", got.Status, got.ExternalID)
		}
	})
}

// A relay that is only busy (429, 408, 409) has not refused the post: it is failed
// and retryable, never rejected (red review should-fix 4).
func TestLifecycle_BusyRelayIsNotARejection(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusRequestTimeout, http.StatusConflict} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
				startRelay(t, &fakeRelay{status: code, body: `{"msg":"slow down"}`})
				k := kmstest.New()
				sealRelayKey(t, k, "carbon", "carbon-relay-key")
				s := relayService(t, k)
				relayAccount(t, s, "carbon", "int_carbon_fb", false)
				draft(t, s, "carbon", "post_c1", "int_carbon_fb")
				got, _ := publishPost(context.Background(), s, "carbon", "post_c1")
				if got.Status != statusFailed {
					t.Fatalf("%d: status = %q, want failed", code, got.Status)
				}
			})
		})
	}
}

// A late ERROR report never takes a published post back to a retryable state
// (red review should-fix 3).
func TestLifecycle_ReportNeverDowngradesPublished(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		s := testService(t, &fakePublisher{})
		if _, err := s.State.store.CreatePost(ctx, socialPost{ID: "post_h1", Org: "hanzo", Content: "hi", Channel: "x", Status: statusDraft, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			t.Fatal(err)
		}
		if err := s.State.store.MarkSent(ctx, "hanzo", "post_h1", statusPublished, "int_x", "pz_h1", "", 2); err != nil {
			t.Fatal(err)
		}
		got, _, err := s.State.store.UpsertMirrored(ctx, socialPost{
			ID: "mirror_x", Org: "hanzo", Content: "hi", Channel: "x", Status: statusMirrored, Origin: "postiz",
			ExternalIDPostiz: "pz_h1", ExternalIntegrationId: "int_x", ProviderState: "ERROR", CreatedAt: 3, UpdatedAt: 3,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != statusPublished {
			t.Fatalf("a late ERROR report turned a published post into %q", got.Status)
		}
	})
}

// An org with no name has no relay key: local mode never reads an unscoped ref.
func TestLifecycle_EmptyOrgHasNoRelayKey(t *testing.T) {
	k := kmstest.New()
	_ = k.PutSecret(context.Background(), "/"+postizAPIKeySecretName+"@default", []byte("stray"))
	if _, err := relayKey(context.Background(), k, ""); !errors.Is(err, errProviderNotConfigured) {
		t.Fatalf("empty org read a key: %v", err)
	}
}
