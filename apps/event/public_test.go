// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// See the License for the specific language governing permissions and
// limitations under the License.

package event

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

// ── harness ─────────────────────────────────────────────────────────────────

// postAnon issues an ANONYMOUS POST — no X-User-Id, no X-Org-Id, no key of any kind —
// with optional extra headers, returning the status and body. This is exactly the
// shape a logged-out marketing page emits.
// postAnon drives the PROJECTED lane. Since the keyless lane was deleted, the one
// caller that reaches publicIngest is a REDUCED principal — a team guest, which holds
// a credential proving its org but not its capability. It carries a guest token so
// these tests exercise the projection, the bounds and the opt-out gate through the
// endpoint that still reaches them.
func postAnon(t *testing.T, app *zip.App, path, body string, hdr map[string]string) (int, []byte) {
	t.Helper()
	withKey(t, "a-real-team-secret")
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+teamToken(t, "acme", "a-real-team-secret",
		map[string]any{"role": "guest"}, time.Now().Add(time.Hour).Unix()))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test POST %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// refusedGuest is refusedAnon's signed twin: on the reduced lane the caller HAS a
// credential, so a request that stored nothing is 403 insufficient_capability — it
// needs capability, not another key.
func refusedGuest(t *testing.T, what string, status int, body []byte) bool {
	t.Helper()
	return refused(t, what, status, body, http.StatusForbidden, "insufficient_capability")
}

// receipt decodes the {accepted,dropped} contract.
func receipt(t *testing.T, body []byte) CaptureResult {
	t.Helper()
	var r CaptureResult
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("receipt not valid json: %v (%s)", err, body)
	}
	return r
}

// Rate limiting for public event ingest is enforced exclusively at hanzoai/gateway.

// The marketing wire: @hanzo/event batches {batch:[…]} and a logged-out page sends it
// with no credentials at all.
const anonPageview = `{"batch":[{"type":"pageview","event":"$pageview","distinctId":"anon-1",` +
	`"sessionId":"s1","product":"site","url":"https://hanzo.ai/cloud","path":"/cloud",` +
	`"referrer":"https://google.com/","utm":{"source":"google","medium":"organic"},` +
	`"library":"@hanzo/event","libraryVersion":"0.3.58","properties":{"consent":"analytics"}}]}`

// ── admitPublic: the pure capability decision ───────────────────────────────

// TestAdmitPublic_CannotReachAttribution is the ISOLATION PROOF, and it is now a
// compile-time one: admitPublic's signature is ([]CaptureEvent) → ([]CaptureEvent,int).
// It takes no *zip.Ctx AND no org, so there is no header, query, body field, or caller
// argument through which attribution could be influenced from inside the projection —
// not a check that can be bypassed, but an argument list that cannot express the
// alternative. WHERE a row lands is the endpoint's decision (publicIngest's org); this
// function only decides WHAT may be stored.
//
// What is left to assert at runtime is that the projection's OUTPUT can never name an
// org either — so whatever tenant the endpoint supplies, no admitted event carries a
// competing claim into the row.
func TestAdmitPublic_CannotReachAttribution(t *testing.T) {
	hostile := [][]CaptureEvent{
		{{Type: "pageview"}},
		{{Type: "pageview", GroupID: "maxpower"}},
		{{Type: "pageview", PersonID: "victim-person"}},
		{{Type: "error", GroupID: "maxpower", PersonID: "victim", Error: &Exception{Message: "boom"}}},
		{{Type: "pageview", Properties: map[string]any{"org": "maxpower", "tenant_id": "maxpower"}}},
		{},
		nil,
	}
	for i, evs := range hostile {
		out, _ := admitPublic(evs)
		for j, e := range out {
			if e.GroupID != "" || e.PersonID != "" || len(e.Properties) != 0 {
				t.Fatalf("case %d event %d: an org-naming field survived the projection: %+v", i, j, e)
			}
		}
	}
}

// TestAdmitPublic_EndpointOwnsTheTenant pins the two-endpoint reality after the fix, through
// the REAL normalizer — the one function that stamps tenant_id. Whichever tenant the
// endpoint supplies, the row carries EXACTLY that and never the org the body named:
//
//   - the org is always the one the CREDENTIAL resolved to (handle, event.go), and
//     never a body claim. There is no reserved anonymous tenant any more, so both
//     cases here are real orgs.
func TestAdmitPublic_EndpointOwnsTheTenant(t *testing.T) {
	for _, endpointOrg := range []string{"acme", "yadota"} {
		out, _ := admitPublic([]CaptureEvent{{
			Type: "pageview", GroupID: "maxpower", PersonID: "victim",
			Properties: map[string]any{"org": "maxpower", "tenant_id": "maxpower"},
		}})
		if len(out) != 1 {
			t.Fatalf("endpoint %q: want 1 admitted event", endpointOrg)
		}
		f, ok := normalize(endpointOrg, time.Now(), out[0])
		if !ok {
			t.Fatalf("endpoint %q: want routable", endpointOrg)
		}
		if f.org != endpointOrg {
			t.Fatalf("fact org = %q, want the endpoint's %q", f.org, endpointOrg)
		}
		if f.attributes["group_id"] != "" || f.person != "" || len(f.attributes) != 0 {
			t.Fatalf("endpoint %q: a body claim reached the fact: group=%q person=%q attrs=%v",
				endpointOrg, f.attributes["group_id"], f.person, f.attributes)
		}
	}
}

// TestAdmitPublic_ForeignOrgFieldsDropped: a foreign org can be NAMED in a body, and
// the projection must not carry it forward. groupId (a group/org) and personId (a
// person) are the two fields that bind an event to someone else's identity.
func TestAdmitPublic_ForeignOrgFieldsDropped(t *testing.T) {
	out, _ := admitPublic([]CaptureEvent{{
		Type:       "pageview",
		GroupID:    "maxpower",
		PersonID:   "victim-person",
		RefCode:    "r1",
		Channel:    "paid",
		SignupWeek: "2026-W30",
		ProductID:  "prod_1",
		Quantity:   7,
		Revenue:    999.99,
		Currency:   "USD",
		Properties: map[string]any{"org": "maxpower", "email": "v@example.com"},
	}})
	if len(out) != 1 {
		t.Fatalf("want 1 admitted event, got %d", len(out))
	}
	got := out[0]
	if got.GroupID != "" || got.PersonID != "" {
		t.Fatalf("identity fields survived the projection: groupId=%q personId=%q", got.GroupID, got.PersonID)
	}
	if got.Revenue != 0 || got.ProductID != "" || got.Quantity != 0 || got.Currency != "" {
		t.Fatalf("commerce fields survived: %+v", got)
	}
	if got.RefCode != "" || got.Channel != "" || got.SignupWeek != "" {
		t.Fatalf("attribution/cohort fields survived: %+v", got)
	}
	if len(got.Properties) != 0 {
		t.Fatalf("client property bag survived the projection: %v", got.Properties)
	}
}

// TestAdmitPublic_ForeignOrgNeverStamped drives the projection through the REAL
// normalizer — the one function that stamps the fact's org — and proves the stored
// fact carries the public tenant, not the org the body named.
func TestAdmitPublic_ForeignOrgNeverStamped(t *testing.T) {
	out, _ := admitPublic([]CaptureEvent{{Type: "pageview", GroupID: "maxpower"}})
	// "acme" is the org every /v1 endpoint hands this lane (handle, event.go).
	f, ok := normalize("acme", time.Now(), out[0])
	if !ok {
		t.Fatal("want routable")
	}
	if f.org != "acme" {
		t.Fatalf("fact org = %q, want %q — an anonymous write must never land in a real org", f.org, "acme")
	}
	if f.org == "maxpower" || f.attributes["group_id"] == "maxpower" {
		t.Fatalf("the body-named org reached the fact: org=%q group=%q", f.org, f.attributes["group_id"])
	}
}

// TestAdmitPublic_KindAllowlist: pageview and error are admitted on their KIND alone,
// whatever the body says; identify, group, and a custom event that names itself are
// dropped and counted. This is an allowlist, not a denylist — an unknown type folds to
// "event" (canonicalType), which admits nothing by itself.
//
// `event` appears in the dropped set carrying the name "whatever", and the name is the
// point: that kind is admitted ONLY for the closed autocapture vocabulary
// (publicNames), which anon_autocapture_test.go pins from both sides.
func TestAdmitPublic_KindAllowlist(t *testing.T) {
	for _, kind := range []string{"pageview", "page", "error"} {
		out, dropped := admitPublic([]CaptureEvent{{Type: kind, Error: &Exception{Message: "m"}}})
		if len(out) != 1 || dropped != 0 {
			t.Fatalf("kind %q must be admitted, got out=%d dropped=%d", kind, len(out), dropped)
		}
	}
	for _, kind := range []string{"identify", "group", "event", "", "purchase", "metering", "BILLING"} {
		out, dropped := admitPublic([]CaptureEvent{{Type: kind, Event: "whatever"}})
		if len(out) != 0 || dropped != 1 {
			t.Fatalf("kind %q must be dropped, got out=%d dropped=%d", kind, len(out), dropped)
		}
	}
}

// TestAdmitPublic_NameIsServerChosen: on the KIND family the name is the ROUTE's, so a
// caller naming a pageview or an error changes nothing — the projection drops `event`
// and resolveEventName supplies the reserved one. (The autocapture family closes the
// same hole the other way, by resolving the name through a server-owned table;
// TestAnonAutocapture_NameIsTheServersNotTheCallers pins that half.) Between them a
// caller cannot introduce a new event name into the read lenses, nor unbounded
// cardinality into the warehouse's keys.
func TestAdmitPublic_NameIsServerChosen(t *testing.T) {
	cases := []struct{ kind, sent, want string }{
		{"pageview", "attacker_chosen_name", "$pageview"},
		{"pageview", "", "$pageview"},
		{"error", strings.Repeat("x", 4096), "$error"},
		{"error", "", "$error"},
	}
	for _, c := range cases {
		out, _ := admitPublic([]CaptureEvent{{Type: c.kind, Event: c.sent}})
		if len(out) != 1 {
			t.Fatalf("kind %q: want 1 admitted", c.kind)
		}
		if got := resolveEventName(out[0]); got != c.want {
			t.Fatalf("kind %q sent name %q ⇒ stored %q, want %q", c.kind, truncate(c.sent), got, c.want)
		}
	}
}

func truncate(s string) string {
	if len(s) > 24 {
		return text.Cut(s, 24) + "…"
	}
	return s
}

// TestAdmitPublic_OnlyServerProperties: an anonymous fact's ATTRIBUTES are exactly what
// the SERVER put there — the $exception the shared tail folds and the $source the write
// core stamps. No key the caller chose can reach that map. This walks the SAME
// composition the handler does: admitPublic (projection) → foldException
// (ingestDecoded's tail) → withSource (write core) → normalize (the fact).
//
// The bag deliberately includes an ANNOTATION key ($el), the one family the projection
// does carry, because that is the case the invariant has to survive: annotationOf lifts
// those keys OUT into the `el` tuple and attributesOf skips exactly the same set, so
// admitting them adds nothing to the Map(LowCardinality(String), String) dictionary that
// an unbounded anonymous property bag would attack. Attributes stay {$exception,$source}.
func TestAdmitPublic_OnlyServerProperties(t *testing.T) {
	out, _ := admitPublic([]CaptureEvent{{
		Type:       "error",
		Error:      &Exception{Type: "TypeError", Message: "x is not a function"},
		Properties: map[string]any{"password": "hunter2", "custom": "junk", "$release": "v1", "$el": "nav/button[cta]"},
	}})
	if len(out) != 1 {
		t.Fatal("want 1 admitted error event")
	}
	// The projection keeps the annotation and NOTHING else: every caller-chosen key is
	// gone, and the one key that crossed is a key this server declares.
	if len(out[0].Properties) != 1 || out[0].Properties["$el"] != "nav/button[cta]" {
		t.Fatalf("projected properties = %v, want exactly the $el annotation", out[0].Properties)
	}
	// The shared tail folds the typed error, and nothing else appears: the annotation
	// it copied forward plus the $exception it stamped.
	folded := foldException(out[0])
	if len(folded.Properties) != 2 {
		t.Fatalf("after the shared fold, properties must hold $el + $exception, got %v", folded.Properties)
	}
	if _, ok := folded.Properties["$exception"]; !ok {
		t.Fatalf("the typed error must be folded to $exception, got %v", folded.Properties)
	}
	// Through the real normalizer the stored attributes carry $exception + $source,
	// nothing else. (The typed error itself also fills the fault body — the error
	// fact's first-class message/class/group — but the attributes map is the one
	// place a caller-chosen KEY could survive, so it is the map that is pinned.)
	f, ok := normalize("acme", time.Now(), CaptureEvent{
		Type: folded.Type, Error: folded.Error, Properties: withSource(folded.Properties, sourceEvent),
	})
	if !ok {
		t.Fatal("want routable")
	}
	if len(f.attributes) != 2 || f.attributes["$source"] != "event" || f.attributes["$exception"] == "" {
		t.Fatalf("stored attributes = %v, want exactly {$exception,$source}", f.attributes)
	}
	// And the annotation landed where it belongs — the `el` tuple, off the dictionary.
	if f.el.label != "nav/button[cta]" {
		t.Fatalf("el.label = %q, want the annotation lifted out of the bag", f.el.label)
	}
}

// ── the route: POST /v1/event with no credential at all ─────────────────────
//
// Observable proxy, as everywhere in this package: 403 ⇒ refused at the gate; 503 ⇒
// ADMITTED and reached requireDatastore (no warehouse in the harness). A 200 means the
// endpoint answered without needing the warehouse — an all-dropped batch or an opt-out.

// TestPublic_AnonymousPageviewAccepted is the headline: the exact logged-out marketing
// wire, no bearer and no key, is ADMITTED. Before this change it was 403 and every
// marketing pageview was lost.
func TestPublic_AnonymousPageviewAccepted(t *testing.T) {
	app := mountApp(t)
	code, body := postAnon(t, app, "/v1/event", anonPageview, nil)
	if code == http.StatusForbidden {
		t.Fatalf("anonymous pageview must be admitted on the canonical endpoint, got 403 (%s)", body)
	}
	if code != http.StatusServiceUnavailable {
		t.Fatalf("anonymous pageview want 503 (admitted, datastore down), got %d (%s)", code, body)
	}
}

// TestPublic_AnonymousErrorAccepted: the other half of what marketing needs — a browser
// error from a logged-out page.
func TestPublic_AnonymousErrorAccepted(t *testing.T) {
	app := mountApp(t)
	code, body := postAnon(t, app, "/v1/event",
		`{"batch":[{"type":"error","error":{"type":"TypeError","message":"boom"},"path":"/cloud"}]}`, nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("anonymous error want 503 (admitted, datastore down), got %d (%s)", code, body)
	}
}

// TestPublic_ForeignOrgClaimBuysNothing: an anonymous caller that names a foreign org
// EVERY way the wire allows — the X-Org-Id header, a body org/tenant field, groupId —
// is not refused at the GATE (it is anonymous traffic) but gains nothing: the only kind
// it sent is non-allowlisted, so nothing is stored, the endpoint answers 403, and no row
// exists to carry `maxpower`. The tenant it would have landed under is proven by
// TestAdmitPublic_ForeignOrgNeverStamped.
func TestPublic_ForeignOrgClaimBuysNothing(t *testing.T) {
	app := mountApp(t)
	code, body := postAnon(t, app, "/v1/event",
		`{"org":"maxpower","tenant_id":"maxpower","batch":[{"type":"event","event":"steal","groupId":"maxpower"}]}`,
		map[string]string{"X-Org-Id": "maxpower"})
	refusedGuest(t, "forged-org guest batch", code, body)
}

// TestPublic_NonAllowlistedKindRejected: a custom/product/billing event is refused
// storage on the reduced lane and the endpoint says so (403). A mixed batch keeps its
// allowlisted events and drops the rest — and still 200s, which is why marketing
// telemetry lands while the arbitrary surface stays shut.
func TestPublic_NonAllowlistedKindRejected(t *testing.T) {
	app := mountApp(t)
	for _, body := range []string{
		`{"batch":[{"type":"event","event":"order_completed","revenue":99.5}]}`,
		`{"batch":[{"type":"identify","distinctId":"victim"}]}`,
		`{"batch":[{"type":"group","groupId":"maxpower"}]}`,
	} {
		code, got := postAnon(t, app, "/v1/event", body, nil)
		refusedGuest(t, "non-allowlisted kind "+body, code, got)
	}
	// Mixed batch: the pageview survives (so the request reaches the warehouse → 503),
	// the custom event does not.
	code, got := postAnon(t, app, "/v1/event",
		`{"batch":[{"type":"pageview","properties":{"consent":"analytics"}},{"type":"event","event":"order_completed"}]}`, nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("mixed batch want 503 (the pageview is admitted), got %d (%s)", code, got)
	}
}

// TestPublic_OversizedRejected: both bounds REFUSE rather than truncate — a body past
// maxPublicBytes is 413 and a batch past maxPublicBatch is 400. Neither is silently
// trimmed, so the receipt can never overstate what was stored.
func TestPublic_OversizedRejected(t *testing.T) {
	app := mountApp(t)

	// Over the BYTE cap: one event whose URL alone exceeds maxPublicBytes.
	huge := `{"batch":[{"type":"pageview","url":"` + strings.Repeat("a", maxPublicBytes+1024) + `"}]}`
	if len(huge) <= maxPublicBytes {
		t.Fatalf("test body must exceed maxPublicBytes (%d), got %d", maxPublicBytes, len(huge))
	}
	code, body := postAnon(t, app, "/v1/event", huge, nil)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized anonymous body want 413, got %d (%s)", code, body)
	}

	// Over the COUNT cap, while staying comfortably under the byte cap: many tiny events.
	evs := make([]string, maxPublicBatch+1)
	for i := range evs {
		evs[i] = `{"type":"pageview"}`
	}
	many := `{"batch":[` + strings.Join(evs, ",") + `]}`
	if len(many) > maxPublicBytes {
		t.Fatalf("count-cap body must stay under the byte cap, got %d", len(many))
	}
	code, body = postAnon(t, app, "/v1/event", many, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("over-long anonymous batch want 400, got %d (%s)", code, body)
	}

	// At the caps the request is admitted, so the bounds are not off by one.
	ok := make([]string, maxPublicBatch)
	for i := range ok {
		ok[i] = `{"type":"pageview","properties":{"consent":"analytics"}}`
	}
	code, body = postAnon(t, app, "/v1/event", `{"batch":[`+strings.Join(ok, ",")+`]}`, nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("batch AT the cap want 503 (admitted), got %d (%s)", code, body)
	}
}

// TestPublic_OptOutStillLands: DNT / Sec-GPC on the wire refuses the third parties and
// not the first-party stream, so the projected lane admits the view as it would any
// other — here to a warehouse that is down, which is the honest 503.
func TestPublic_OptOutStillLands(t *testing.T) {
	app := mountApp(t)
	for _, h := range []map[string]string{{"DNT": "1"}, {"Sec-GPC": "1"}, {"DNT": "0"}} {
		if code, body := postAnon(t, app, "/v1/event", anonPageview, h); code != http.StatusServiceUnavailable {
			t.Fatalf("opt-out %v want 503 (admitted, no warehouse), got %d (%s)", h, code, body)
		}
	}
}

// TestPublic_PresentedKeyStillFailsClosed: the anonymous lane is for a caller that
// presented NOTHING. A presented-but-unresolvable ingest key is still refused, never
// downgraded into the public bucket — a misconfigured key must not silently file its
// events where its owner cannot read them.
func TestPublic_PresentedKeyStillFailsClosed(t *testing.T) {
	app := mountApp(t)
	stubResolver(t, func(string) (string, bool) { return "", false })
	if code := postKeyed(t, app, "/v1/event", "hanzo.ai",
		`{"api_key":"sk-bad","batch":[{"type":"pageview"}]}`, nil); code != http.StatusForbidden {
		t.Fatalf("presented-but-unresolvable api_key want 403 (fail closed, not anonymous), got %d", code)
	}
	// Same for a publishable key IAM cannot resolve, on the sendBeacon-friendly carriers.
	if code := postKeyed(t, app, "/v1/event", "hanzo.ai", anonPageview,
		map[string]string{"x-hanzo-ingest-key": "pk-nosuch"}); code != http.StatusForbidden {
		t.Fatalf("presented-but-unresolvable pk- want 403 (fail closed, not anonymous), got %d", code)
	}
	if code := postKeyed(t, app, "/v1/event?ingest_key=pk-nosuch", "hanzo.ai", anonPageview,
		nil); code != http.StatusForbidden {
		t.Fatalf("presented-but-unresolvable ?ingest_key= want 403 (fail closed, not anonymous), got %d", code)
	}
}

// ── the authenticated lane is UNCHANGED ─────────────────────────────────────

// TestAuthenticated_KeepsFullCapability is the additivity proof. Every restriction the
// anonymous lane imposes — the kind allowlist, the batch cap, the field projection —
// must NOT reach a validated principal. Each case below is refused or trimmed
// anonymously and admitted whole with a bearer.
func TestAuthenticated_KeepsFullCapability(t *testing.T) {
	app := mountApp(t)

	// A custom product event with commerce fields and a property bag: dropped
	// anonymously, admitted (503, datastore down) for a real principal.
	commerce := `{"batch":[{"type":"event","event":"order_completed","revenue":99.5,` +
		`"productId":"prod_1","quantity":2,"currency":"USD","groupId":"acme-team",` +
		`"personId":"p1","properties":{"consent":"analytics","plan":"pro"}}]}`
	if code, body := postAnon(t, app, "/v1/event", commerce, nil); code != http.StatusForbidden {
		t.Fatalf("precondition: the commerce event must be dropped on the reduced lane (403), got %d (%s)", code, body)
	}
	if code, body := doBody(t, app, http.MethodPost, "/v1/event", "user-dave", "acme", commerce); code != http.StatusServiceUnavailable {
		t.Fatalf("bearer commerce event want 503 (admitted, full capability), got %d (%s)", code, body)
	}

	// identify/group name a person and a group: dropped anonymously, admitted with a bearer.
	for _, body := range []string{
		`{"batch":[{"type":"identify","distinctId":"u1","personId":"p1","properties":{"consent":"analytics"}}]}`,
		`{"batch":[{"type":"group","groupId":"acme-team","properties":{"consent":"analytics"}}]}`,
	} {
		if code, got := postAnon(t, app, "/v1/event", body, nil); code != http.StatusForbidden {
			t.Fatalf("precondition: %s must be dropped on the reduced lane (403), got %d (%s)", body, code, got)
		}
		if code, got := doBody(t, app, http.MethodPost, "/v1/event", "user-dave", "acme", body); code != http.StatusServiceUnavailable {
			t.Fatalf("bearer %s want 503 (admitted), got %d (%s)", body, code, got)
		}
	}

	// The public batch cap is NOT the authenticated cap: maxPublicBatch+1 events are
	// 400 anonymously and admitted with a bearer (the authenticated bound is maxBatch).
	evs := make([]string, maxPublicBatch+1)
	for i := range evs {
		evs[i] = `{"type":"pageview","properties":{"consent":"analytics"}}`
	}
	over := `{"batch":[` + strings.Join(evs, ",") + `]}`
	if code, _ := postAnon(t, app, "/v1/event", over, nil); code != http.StatusBadRequest {
		t.Fatalf("precondition: over-cap batch must be 400 anonymously, got %d", code)
	}
	if code, got := doBody(t, app, http.MethodPost, "/v1/event", "user-dave", "acme", over); code != http.StatusServiceUnavailable {
		t.Fatalf("bearer over-public-cap batch want 503 (public cap does not apply), got %d (%s)", code, got)
	}
}

// TestAuthenticated_OptOutStillLands: GPC and DNT are a refusal of the third parties
// on every lane. A signed-in product client sending the header has its page views,
// sign-ins and errors admitted like anyone's — here to a warehouse that is down.
func TestAuthenticated_OptOutStillLands(t *testing.T) {
	app := mountApp(t)
	for _, body := range []string{
		anonPageview,
		`{"batch":[{"type":"event","event":"login_completed","distinctId":"user-dave","url":"https://hanzo.ai/","properties":{"consent":"analytics"}}]}`,
		`{"batch":[{"type":"error","url":"https://hanzo.ai/","error":{"type":"TypeError","message":"x"}}]}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/event", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-User-Id", "user-dave")
		req.Header.Set("X-Org-Id", "acme")
		req.Header.Set("DNT", "1")
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("bearer + DNT: %s = %d (%s), want 503 (admitted, no warehouse)", body, resp.StatusCode, b)
		}
	}
}

// ── the fan-out client delivers to the org that owns the write ────────────────

// TestFanOut_ProjectedWriteReachesItsOwnOrg: a write that landed fans out to the org
// that owns it, which is the client an org's connected ad platforms hang off.
//
// It asked something else once — that the reserved `$public` tenant never reached a
// destination, because destinations take the RAW pre-scrub event. That tenant is
// retired: the endpoint attributes a site's events to the key its project minted or
// refuses them (688ac687a), so there is no unattested org left to keep out and the
// property is held by construction rather than by a check here.
//
// What replaced it fanned out the SAME org twice and never emptied the recorder
// between, so the second assertion counted the first delivery too and raced between
// one and two — green alone, red under a full-package run, which is the shape that
// turns a gate red for reasons no diff explains. One org, one delivery, once.
func TestFanOut_ProjectedWriteReachesItsOwnOrg(t *testing.T) {
	// fanOut dispatches on a goroutine, so the recorder is shared across goroutines and
	// must be guarded — the sink WRITES from the dispatch goroutine while the assertions
	// below READ from the test goroutine. Without this the test is itself a data race
	// (caught by -race), which would make its verdict unreliable.
	var mu sync.Mutex
	var gotOrgs []string
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), gotOrgs...)
	}
	remove := AddSink(func(org string, _ []SinkEvent) {
		mu.Lock()
		gotOrgs = append(gotOrgs, org)
		mu.Unlock()
	})
	t.Cleanup(remove)

	fanOut("acme", sourceEvent, []CaptureEvent{{Type: "pageview", Event: "$pageview"}})

	// WAITED FOR, never slept past: the dispatch is a goroutine, so a fixed sleep
	// either wastes the time or is too short on a loaded machine. Poll until the
	// delivery lands, then assert the WHOLE recorder — one org, exactly once.
	deadline := time.Now().Add(2 * time.Second)
	for len(seen()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := seen(); len(got) != 1 || got[0] != "acme" {
		t.Fatalf("a projected write must fan out to its own org exactly once, got %v", got)
	}
}

// ── the anonymous lane's IDENTITY ───────────────────────────────────────────

// TestAnonSubject_NamespacedNotTheCallersName: nobody signed for an anonymous row, so the
// id it carries may not be a name that identifies a person. An unattested
// `victim@corp.com` must not land as the SAME distinct_id the org's identified rows use —
// that is what would pin fabricated interactions on a named user in every person-level
// lens. The visitor is still counted: one browser is still one id.
func TestAnonSubject_NamespacedNotTheCallersName(t *testing.T) {
	const victim = "victim@corp.com"
	out, _ := admitPublic([]CaptureEvent{{
		Type: "event", Event: "$click", DistinctID: victim, AnonymousID: victim,
	}})
	if len(out) != 1 {
		t.Fatalf("want 1 admitted, got %d", len(out))
	}
	if out[0].DistinctID == victim || out[0].AnonymousID == victim {
		t.Fatalf("an unattested caller pinned a row on %q verbatim: distinct=%q anonymous=%q",
			victim, out[0].DistinctID, out[0].AnonymousID)
	}
	want := anonymousSubject + victim
	if out[0].DistinctID != want || out[0].AnonymousID != want {
		t.Fatalf("subject = (%q,%q), want both %q", out[0].DistinctID, out[0].AnonymousID, want)
	}
	// The reserved prefix is the disjointness proof: an IAM subject and an app's person
	// id are never spelled with it, so no join can cross.
	if !strings.HasPrefix(out[0].DistinctID, "$") {
		t.Fatalf("an anonymous subject must lie outside the identified namespace, got %q", out[0].DistinctID)
	}
	// Two browsers stay two visitors — the count uniqExact(distinct_id) reads is intact.
	two, _ := admitPublic([]CaptureEvent{
		{Type: "pageview", DistinctID: "a-1"},
		{Type: "pageview", DistinctID: "a-2"},
	})
	if two[0].DistinctID == two[1].DistinctID {
		t.Fatalf("namespacing collapsed two visitors into one: %q", two[0].DistinctID)
	}
}

// TestAnonSubject_EmptyAndOversized: empty in, empty out — a beacon from a browser with
// no storage carries no subject, and a bare prefix would be a subject naming nothing. An
// over-long one is not an id at all: distinct_id is what uniqExact counts, so its bytes
// are bounded like every other value this lane stores.
func TestAnonSubject_EmptyAndOversized(t *testing.T) {
	out, _ := admitPublic([]CaptureEvent{
		{Type: "pageview"},
		{Type: "pageview", DistinctID: "   "},
		{Type: "pageview", DistinctID: strings.Repeat("x", maxSubject+1)},
		{Type: "pageview", DistinctID: strings.Repeat("x", maxSubject)},
	})
	if len(out) != 4 {
		t.Fatalf("want 4 admitted, got %d", len(out))
	}
	for i, e := range out[:3] {
		if e.DistinctID != "" {
			t.Fatalf("case %d: want no subject, got %q", i, truncate(e.DistinctID))
		}
	}
	if out[3].DistinctID != anonymousSubject+strings.Repeat("x", maxSubject) {
		t.Fatalf("an id at the bound is kept, got %q", truncate(out[3].DistinctID))
	}
}

// TestAttribute_StillOwnsTheSignedIdentity: the signed lane is unchanged. attribute runs
// AFTER the projection, so a space token's own subject replaces the namespaced one
// and the alias is cleared — the reduced-capability contract the endpoint documents.
func TestAttribute_StillOwnsTheSignedIdentity(t *testing.T) {
	out, _ := admitPublic([]CaptureEvent{{Type: "pageview", DistinctID: "victim@corp.com", AnonymousID: "a-1"}})
	got := attribute(out, "signer@corp.com")
	if got[0].DistinctID != "signer@corp.com" || got[0].AnonymousID != "" {
		t.Fatalf("signed identity = (%q,%q), want (signer@corp.com, \"\")", got[0].DistinctID, got[0].AnonymousID)
	}
}
