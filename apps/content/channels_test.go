package content

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzoai/cloud/apps/framework"
	"github.com/hanzoai/cloud/client"
	"github.com/zap-proto/zip"
)

// channels_test.go proves the REAL Distributor (channels.go) end-to-end against an
// in-memory social: the publish fan-out targets the right channels, records social's
// post ids for reconciliation, handles partial channel failure honestly, distinguishes
// schedule vs now, fails closed when social is absent or the brand has no channels,
// acts for the caller's org (tenancy), keys every post so a repeat never double-posts,
// and the channels endpoint lists the brand's connected channels.

// ── social stand-in ─────────────────────────────────────────────────────────────

// socialStub is an in-memory social plane with social's own rules: one post per
// idempotency key (a repeat returns it, marked Existing), a channel in failFor answers
// failed, a now-post answers published and a scheduled one scheduled. It records the
// org of every call so a test can assert tenancy.
type socialStub struct {
	mu       sync.Mutex
	integs   []socialIntegration
	failFor  map[string]bool // channel id → social records the post failed
	authSeen []string        // the org every call acted for
	posts    []client.PlanePostCreateIn
	byKey    map[string]*client.PlanePost
	byID     map[string]*client.PlanePost
	n        int
}

func newSocialStub(t *testing.T, integs []socialIntegration) *socialStub {
	t.Helper()
	return &socialStub{integs: integs, failFor: map[string]bool{}, byKey: map[string]*client.PlanePost{}, byID: map[string]*client.PlanePost{}}
}

func (s *socialStub) Channels(_ context.Context, org string) ([]client.PlaneChannel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authSeen = append(s.authSeen, "key-for-"+org)
	out := make([]client.PlaneChannel, 0, len(s.integs))
	for _, i := range s.integs {
		out = append(out, client.PlaneChannel{ID: i.ID, Name: i.Name, Provider: i.Identifier, Status: "connected", Disabled: i.Disabled})
	}
	return out, nil
}

func (s *socialStub) Create(_ context.Context, org string, in *client.PlanePostCreateIn) (*client.PlanePostCreateOut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authSeen = append(s.authSeen, "key-for-"+org)
	if p, ok := s.byKey[org+"\x00"+in.IdempotencyKey]; ok && in.IdempotencyKey != "" {
		return &client.PlanePostCreateOut{PlanePost: *p, Existing: []string{p.ID}}, nil
	}
	s.posts = append(s.posts, *in)
	s.n++
	p := &client.PlanePost{ID: "sp_" + in.AccountID + "_" + itoa(s.n), Content: in.Content, AccountID: in.AccountID, Media: in.Media, ScheduleAt: in.ScheduleAt}
	switch {
	case s.failFor[in.AccountID]:
		p.Status, p.Error = "failed", "provider rejected the post"
	case in.Status == "scheduled":
		p.Status = "scheduled"
	default:
		p.Status = "published"
	}
	if in.IdempotencyKey != "" {
		s.byKey[org+"\x00"+in.IdempotencyKey] = p
	}
	s.byID[p.ID] = p
	return &client.PlanePostCreateOut{PlanePost: *p}, nil
}


func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// useStub points the mounted content subsystem's distributor at the stub, with a
// per-org api-key resolver (so a test can both reach the stub AND assert tenancy).
func useStub(t *testing.T, stub *socialStub) {
	t.Helper()
	if mounted == nil {
		t.Fatal("content not mounted")
	}
	mounted.State.dist = socialDistributor{social: stub}
}

// createSocialPost creates a draft SocialPost through the framework surface and returns
// its name. fields overrides/adds document fields (channels, caption, media, ...).
func createSocialPost(t *testing.T, app *zip.App, org string, fields map[string]any) string {
	t.Helper()
	body := map[string]any{"title": "Post"}
	maps.Copy(body, fields)
	code, b := req(t, app, http.MethodPost, "/v1/framework/"+DocTypeSocialPost.String(), org, body)
	if code != http.StatusCreated {
		t.Fatalf("create SocialPost: %d %s", code, b)
	}
	var created struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(b, &created)
	if created.Name == "" {
		t.Fatalf("SocialPost has no name: %s", b)
	}
	return created.Name
}

func installMarketing(t *testing.T, app *zip.App, org string) {
	t.Helper()
	if code, b := req(t, app, http.MethodPost, "/v1/framework/modules/marketing/install", org, nil); code != http.StatusOK {
		t.Fatalf("install marketing (%s): %d %s", org, code, b)
	}
}

func docExternalIDs(t *testing.T, org, name string) map[string]any {
	t.Helper()
	doc, err := framework.Get(context.Background(), org, DocTypeSocialPost, name)
	if err != nil {
		t.Fatalf("framework.Get: %v", err)
	}
	m, _ := doc.Data["external_ids"].(map[string]any)
	return m
}

var threeChannels = []socialIntegration{
	{ID: "int_x", Name: "Brand on X", Identifier: "x", Disabled: false},
	{ID: "int_ig", Name: "Brand on IG", Identifier: "instagram", Disabled: false},
	{ID: "int_tt", Name: "Brand on TikTok", Identifier: "tiktok", Disabled: true},
}

// ── unit: channel resolution ─────────────────────────────────────────────────────

func TestResolveTargets(t *testing.T) {
	// Empty request → every ENABLED channel (the disabled tiktok is excluded).
	tg, unk := resolveTargets(threeChannels, nil)
	if len(tg) != 2 || len(unk) != 0 {
		t.Fatalf("empty request should target both enabled channels: %+v unknown=%v", tg, unk)
	}
	// By provider identifier.
	tg, unk = resolveTargets(threeChannels, []string{"instagram"})
	if len(tg) != 1 || tg[0].ID != "int_ig" || len(unk) != 0 {
		t.Fatalf("provider match wrong: %+v unknown=%v", tg, unk)
	}
	// By exact integration id.
	tg, _ = resolveTargets(threeChannels, []string{"int_x"})
	if len(tg) != 1 || tg[0].ID != "int_x" {
		t.Fatalf("id match wrong: %+v", tg)
	}
	// A disabled channel named explicitly is NOT targeted → reported unknown.
	tg, unk = resolveTargets(threeChannels, []string{"tiktok"})
	if len(tg) != 0 || len(unk) != 1 || unk[0] != "tiktok" {
		t.Fatalf("disabled channel must be unknown, not targeted: %+v unknown=%v", tg, unk)
	}
	// Unknown token surfaces honestly; a duplicate id is de-duplicated.
	tg, unk = resolveTargets(threeChannels, []string{"int_x", "int_x", "nope"})
	if len(tg) != 1 || len(unk) != 1 || unk[0] != "nope" {
		t.Fatalf("dedupe+unknown wrong: %+v unknown=%v", tg, unk)
	}
}

// ── integration: publish fan-out over the stub ───────────────────────────────────

func TestPublishFanOutRecordsExternalIDs(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, threeChannels)
	useStub(t, stub)

	name := createSocialPost(t, app, org, map[string]any{
		"caption":  "spring launch is live",
		"channels": "x,instagram",
		"media":    []any{map[string]any{"url": "https://cdn.test/orgs/acme/output/hero.png", "alt": "hero"}},
	})

	code, b := req(t, app, http.MethodPost, "/v1/content/publish", org,
		map[string]any{"doctype": DocTypeSocialPost.String(), "name": name})
	if code != http.StatusOK {
		t.Fatalf("publish: %d %s", code, b)
	}
	var pr PublishResult
	if err := json.Unmarshal(b, &pr); err != nil {
		t.Fatalf("decode PublishResult: %v", err)
	}
	if pr.Status != "distributed" {
		t.Fatalf("expected distributed, got %q: %s", pr.Status, b)
	}
	if len(pr.Results) != 2 {
		t.Fatalf("expected 2 per-channel results, got %d: %s", len(pr.Results), b)
	}
	for _, r := range pr.Results {
		if r.Status != "distributed" || r.ExternalID == "" {
			t.Fatalf("channel %s not distributed: %+v", r.Channel, r)
		}
	}
	// external_ids: both integration ids → their social post ids, both in the RESULT
	// and PERSISTED on the document for reconciliation.
	if pr.ExternalIDs["int_x"] == "" || pr.ExternalIDs["int_ig"] == "" {
		t.Fatalf("result external ids incomplete: %+v", pr.ExternalIDs)
	}
	stored := docExternalIDs(t, org, name)
	if stored["int_x"] != pr.ExternalIDs["int_x"] || stored["int_ig"] != pr.ExternalIDs["int_ig"] {
		t.Fatalf("external_ids not persisted onto the doc: stored=%v result=%v", stored, pr.ExternalIDs)
	}
	// The disabled tiktok channel was never posted to.
	if _, ok := pr.ExternalIDs["int_tt"]; ok {
		t.Fatalf("disabled channel must not be posted: %+v", pr.ExternalIDs)
	}
	// The stub actually received two posts carrying the caption + media.
	if len(stub.posts) != 2 {
		t.Fatalf("stub should have received 2 posts, got %d", len(stub.posts))
	}
	p0 := stub.posts[0]
	if p0.Status != "now" {
		t.Fatalf("expected status now, got %q", p0.Status)
	}
	if got := p0.Content; got != "spring launch is live" {
		t.Fatalf("caption not forwarded: %q", got)
	}
	if len(p0.Media) != 1 || p0.Media[0] != "https://cdn.test/orgs/acme/output/hero.png" {
		t.Fatalf("media not forwarded: %+v", p0.Media)
	}
	if p0.IdempotencyKey == "" {
		t.Fatal("every post content asks for must carry its idempotency key")
	}
}

func TestPublishScheduleVsNow(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, threeChannels)
	useStub(t, stub)

	name := createSocialPost(t, app, org, map[string]any{"caption": "later", "channels": "x"})

	const when = "2026-08-01T12:00:00Z"
	code, b := req(t, app, http.MethodPost, "/v1/content/publish", org,
		map[string]any{"doctype": DocTypeSocialPost.String(), "name": name, "scheduleAt": when})
	if code != http.StatusOK {
		t.Fatalf("schedule publish: %d %s", code, b)
	}
	var pr PublishResult
	_ = json.Unmarshal(b, &pr)
	if pr.Status != "scheduled" {
		t.Fatalf("expected scheduled, got %q: %s", pr.Status, b)
	}
	wantAt, _ := time.Parse(time.RFC3339, when)
	if len(stub.posts) != 1 || stub.posts[0].Status != "scheduled" || stub.posts[0].ScheduleAt != wantAt.Unix() {
		t.Fatalf("schedule not forwarded: %+v", stub.posts)
	}
}

func TestPublishPartialFailure(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, threeChannels)
	stub.failFor["int_ig"] = true // instagram is down
	useStub(t, stub)

	name := createSocialPost(t, app, org, map[string]any{"caption": "mixed", "channels": "x,instagram"})

	code, b := req(t, app, http.MethodPost, "/v1/content/publish", org,
		map[string]any{"doctype": DocTypeSocialPost.String(), "name": name})
	// Partial failure is NEVER a 5xx — it is a 200 with the honest per-channel truth.
	if code != http.StatusOK {
		t.Fatalf("partial failure must be 200, got %d %s", code, b)
	}
	var pr PublishResult
	_ = json.Unmarshal(b, &pr)
	if pr.Status != "distributed" {
		t.Fatalf("some channels succeeded → distributed, got %q: %s", pr.Status, b)
	}
	byChan := map[string]ChannelResult{}
	for _, r := range pr.Results {
		byChan[r.Channel] = r
	}
	if byChan["int_x"].Status != "distributed" || byChan["int_x"].ExternalID == "" {
		t.Fatalf("x should have succeeded: %+v", byChan["int_x"])
	}
	if byChan["int_ig"].Status != "failed" || byChan["int_ig"].Error == "" {
		t.Fatalf("instagram should have failed with a reason: %+v", byChan["int_ig"])
	}
	// Only the successful channel is recorded for reconciliation.
	if _, ok := pr.ExternalIDs["int_ig"]; ok {
		t.Fatalf("failed channel must not record an external id: %+v", pr.ExternalIDs)
	}
	if got := docExternalIDs(t, org, name); got["int_x"] == "" || got["int_ig"] != nil {
		t.Fatalf("persisted external_ids should hold only the success: %v", got)
	}
}

func TestPublishAllChannelsFail(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, threeChannels)
	stub.failFor["int_x"] = true
	useStub(t, stub)

	name := createSocialPost(t, app, org, map[string]any{"caption": "doomed", "channels": "x"})
	code, b := req(t, app, http.MethodPost, "/v1/content/publish", org,
		map[string]any{"doctype": DocTypeSocialPost.String(), "name": name})
	if code != http.StatusOK {
		t.Fatalf("total channel failure must still be 200 (honest), got %d %s", code, b)
	}
	var pr PublishResult
	_ = json.Unmarshal(b, &pr)
	if pr.Status != "failed" || len(pr.ExternalIDs) != 0 {
		t.Fatalf("nothing went out → failed with no external ids, got %q %+v", pr.Status, pr.ExternalIDs)
	}
}

func TestPublishUnknownChannelIsHonest(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, threeChannels)
	useStub(t, stub)

	name := createSocialPost(t, app, org, map[string]any{"caption": "typo", "channels": "x,mastodon"})
	code, b := req(t, app, http.MethodPost, "/v1/content/publish", org,
		map[string]any{"doctype": DocTypeSocialPost.String(), "name": name})
	if code != http.StatusOK {
		t.Fatalf("publish: %d %s", code, b)
	}
	var pr PublishResult
	_ = json.Unmarshal(b, &pr)
	var mastodon *ChannelResult
	for i := range pr.Results {
		if pr.Results[i].Channel == "mastodon" {
			mastodon = &pr.Results[i]
		}
	}
	if mastodon == nil || mastodon.Status != "failed" || !strings.Contains(mastodon.Error, "not connected") {
		t.Fatalf("unknown channel must be reported failed/not-connected: %+v", pr.Results)
	}
}

// ── fail-closed (the scaffold contract) ──────────────────────────────────────────

// The REAL plane client with no social app in the deployment: an honest 503, and
// nothing is posted anywhere.
func TestPublishFailClosedNoSocial(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	mounted.State.dist = socialDistributor{social: askSocial{}}

	name := createSocialPost(t, app, org, map[string]any{"caption": "no social", "channels": "x"})
	if code, b := req(t, app, http.MethodPost, "/v1/content/publish", org,
		map[string]any{"doctype": DocTypeSocialPost.String(), "name": name}); code != http.StatusServiceUnavailable {
		t.Fatalf("no social must be 503, got %d %s", code, b)
	}
	if got := docExternalIDs(t, org, name); len(got) != 0 {
		t.Fatalf("nothing is on record without social: %v", got)
	}
}

func TestPublishFailClosedNoChannels(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, []socialIntegration{}) // connected, but zero channels
	useStub(t, stub)

	name := createSocialPost(t, app, org, map[string]any{"caption": "nowhere", "channels": "x"})
	if code, b := req(t, app, http.MethodPost, "/v1/content/publish", org,
		map[string]any{"doctype": DocTypeSocialPost.String(), "name": name}); code != http.StatusServiceUnavailable {
		t.Fatalf("zero channels must be 503 not_configured, got %d %s", code, b)
	}
}

func TestTransitionFailClosedRecordsNotConfigured(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, []socialIntegration{})
	useStub(t, stub)

	name := createSocialPost(t, app, org, map[string]any{"caption": "walk", "channels": "x"})
	tpath := "/v1/content/" + DocTypeSocialPost.String() + "/" + name + "/transition"
	for _, to := range []string{StatusInReview, StatusApproved, StatusPublished} {
		code, b := req(t, app, http.MethodPost, tpath, org, map[string]any{"to": to})
		if code != http.StatusOK {
			t.Fatalf("transition →%s: %d %s", to, code, b)
		}
		if to == StatusPublished {
			var tr TransitionResult
			_ = json.Unmarshal(b, &tr)
			// The status change SUCCEEDS; distribution honestly reports not_configured.
			if tr.To != StatusPublished || tr.Distribution == nil || tr.Distribution.Status != "not_configured" {
				t.Fatalf("published must record not_configured distribution, got: %s", b)
			}
		}
	}
}

// ── channels endpoint + tenancy ──────────────────────────────────────────────────

func TestChannelsEndpointListsIntegrations(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, threeChannels)
	useStub(t, stub)

	code, b := req(t, app, http.MethodGet, "/v1/content/channels", org, nil)
	if code != http.StatusOK {
		t.Fatalf("channels: %d %s", code, b)
	}
	var out struct {
		Data []Channel `json:"data"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("decode channels: %v", err)
	}
	if len(out.Data) != 3 {
		t.Fatalf("expected 3 channels, got %d: %s", len(out.Data), b)
	}
	byID := map[string]Channel{}
	for _, c := range out.Data {
		byID[c.ID] = c
	}
	if byID["int_ig"].Provider != "instagram" || !byID["int_tt"].Disabled {
		t.Fatalf("channel mapping wrong: %+v", out.Data)
	}
}

// TestPublishCarriesPerBrandKey proves every call into social acts for the brand that
// published (the stand-in records the org as "key-for-<org>"), and org A's publish never
// rides org B's identity — tenancy at the social boundary.
func TestPublishCarriesPerBrandKey(t *testing.T) {
	app := mountContent(t)
	stub := newSocialStub(t, threeChannels)
	useStub(t, stub) // apiKey resolves "key-for-<org>"

	for _, org := range []string{"acme", "globex"} {
		installMarketing(t, app, org)
		name := createSocialPost(t, app, org, map[string]any{"caption": "hi", "channels": "x"})
		if code, b := req(t, app, http.MethodPost, "/v1/content/publish", org,
			map[string]any{"doctype": DocTypeSocialPost.String(), "name": name}); code != http.StatusOK {
			t.Fatalf("publish %s: %d %s", org, code, b)
		}
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	sawAcme, sawGlobex, leak := false, false, false
	for _, a := range stub.authSeen {
		switch a {
		case "key-for-acme":
			sawAcme = true
		case "key-for-globex":
			sawGlobex = true
		default:
			leak = true
		}
	}
	if !sawAcme || !sawGlobex || leak {
		t.Fatalf("per-brand key propagation wrong: %v", stub.authSeen)
	}
}

// ── one lifecycle: the post lives in social, once ────────────────────────────────

// The HARD GATE window: a second publisher whose skip-set is empty (a stolen lease, a
// lost external_ids write) asks again for every channel. Social's idempotency key
// answers with the post that exists, so the item is still posted ONCE per channel.
func TestPublishRepeatWithEmptySkipSetDoesNotDoublePost(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, threeChannels)
	useStub(t, stub)

	name := createSocialPost(t, app, org, map[string]any{"caption": "once", "channels": "x,instagram"})
	ctx := context.Background()
	first, err := mounted.State.dist.Publish(ctx, org, DistributeRequest{Key: "content/SocialPost/" + name, Content: "once", Channels: []string{"x", "instagram"}})
	if err != nil {
		t.Fatal(err)
	}
	// Same item, skip-set lost: Distributed is empty.
	second, err := mounted.State.dist.Publish(ctx, org, DistributeRequest{Key: "content/SocialPost/" + name, Content: "once", Channels: []string{"x", "instagram"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.posts) != 2 {
		t.Fatalf("social received %d posts for 2 channels, want 2", len(stub.posts))
	}
	for ch, id := range first.ExternalIDs {
		if second.ExternalIDs[ch] != id {
			t.Fatalf("channel %s: second publish answered %q, want the same post %q", ch, second.ExternalIDs[ch], id)
		}
	}
}

// A post the relay only accepted is "submitted" — never reported as distributed.
func TestPublishSubmittedIsNotDistributed(t *testing.T) {
	res := DistributeResult{Channels: []ChannelResult{{Channel: "int_x", Status: "submitted", ExternalID: "post_1"}}}
	if got := overallStatus(res, map[string]string{"int_x": "post_1"}); got != "submitted" {
		t.Fatalf("headline = %q, want submitted", got)
	}
	if r := channelResult(socialIntegration{ID: "int_x"}, client.PlanePost{ID: "post_1", Status: "submitted"}); r.Status != "submitted" || r.ExternalID != "post_1" {
		t.Fatalf("channel = %+v", r)
	}
	for _, st := range []string{"failed", "rejected", "draft"} {
		if r := channelResult(socialIntegration{ID: "int_x"}, client.PlanePost{ID: "post_1", Status: st}); r.ExternalID != "" {
			t.Fatalf("%s post was put on record: %+v", st, r)
		}
	}
}

// Content never sends a failed post again on its own: social may not know whether a
// failed send reached the network (a timeout, a 5xx after queueing). The channel is
// reported failed, naming social's post, and the retry is social's publish, made on
// purpose (red review B2). A post still being sent is not put on record either, so
// the next publish reads its real state (red review should-fix 6).
func TestPublishNeverResendsAFailedPost(t *testing.T) {
	app := mountContent(t)
	const org = "acme"
	installMarketing(t, app, org)
	stub := newSocialStub(t, threeChannels)
	stub.failFor["int_x"] = true
	useStub(t, stub)

	name := createSocialPost(t, app, org, map[string]any{"caption": "once", "channels": "x"})
	body := map[string]any{"doctype": DocTypeSocialPost.String(), "name": name}
	for i := 0; i < 2; i++ {
		if code, b := req(t, app, http.MethodPost, "/v1/content/publish", org, body); code != http.StatusOK {
			t.Fatalf("publish %d: %d %s", i, code, b)
		}
	}
	if stub.n != 1 {
		t.Fatalf("social was asked to send %d times, want 1", stub.n)
	}
	if r := channelResult(socialIntegration{ID: "int_x"}, client.PlanePost{ID: "post_1", Status: "publishing"}); r.ExternalID != "" {
		t.Fatalf("a post mid-send was put on record: %+v", r)
	}
	if r := channelResult(socialIntegration{ID: "int_x"}, client.PlanePost{ID: "post_9", Status: "failed", Error: "boom"}); !strings.Contains(r.Error, "post_9") {
		t.Fatalf("a failed channel must name social's post: %+v", r)
	}
}

// Content stopping waiting is not a failure: social finishes the send. The channel
// reads "publishing", nothing is put on record, and the headline is in_progress — so
// nobody reads "failed" and posts it again by hand (red re-review should-fix 2).
func TestPublishSlowSocialIsInProgressNotFailed(t *testing.T) {
	d := socialDistributor{social: slowSocial{}}
	res, err := d.Publish(context.Background(), "acme", DistributeRequest{Key: "content/SocialPost/a", Content: "hi", Channels: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Channels) != 1 || res.Channels[0].Status != "publishing" || res.Channels[0].ExternalID != "" {
		t.Fatalf("channels = %+v", res.Channels)
	}
	if got := overallStatus(res, map[string]string{}); got != statusInProgress {
		t.Fatalf("headline = %q, want %q", got, statusInProgress)
	}
}

// slowSocial lists one channel and never answers a create inside the deadline.
type slowSocial struct{}

func (slowSocial) Channels(context.Context, string) ([]client.PlaneChannel, error) {
	return []client.PlaneChannel{{ID: "int_x", Provider: "x", Status: "connected"}}, nil
}

func (slowSocial) Create(context.Context, string, *client.PlanePostCreateIn) (*client.PlanePostCreateOut, error) {
	return nil, socialErr(context.DeadlineExceeded)
}
