package link

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"zap-proto.io/zip"
)

// pilot mounts the link app with the pilot on for acme and an audit trail.
func pilot(t *testing.T) (*zip.App, *audit.Recorder) {
	t.Helper()
	t.Setenv(activityPilotEnv, "acme")
	trail, err := audit.Open(t.TempDir(), "audit", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = trail.Close() })
	return mountLinkWith(t, cloud.Deps{Audit: trail}), trail
}

// consent records the person's consent, as they do before any import.
func consent(t *testing.T, app *zip.App, org, user string) {
	t.Helper()
	if code, body := req(t, app, http.MethodPost, "/v1/link/activity/consent", org, user, nil); code != http.StatusCreated {
		t.Fatalf("consent %s/%s status=%d body=%s", org, user, code, body)
	}
}

func TestActivityPilotDisabledByDefault(t *testing.T) {
	t.Setenv(activityPilotEnv, "")
	app := mountLink(t)
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/v1/link/activity/summary"},
		{http.MethodPost, "/v1/link/activity"},
	} {
		code, body := req(t, app, r.method, r.path, "acme", "alice", nil)
		if code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
			t.Fatalf("disabled pilot %s %s: %d %s", r.method, r.path, code, body)
		}
	}
}

func TestActivityPilotTwoDevices(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := pilot(t)
		consent(t, app, "acme", "alice")
		consent(t, app, "acme", "bob")
		makeLink := func(machine, owner string) string {
			t.Helper()
			code, body := req(t, app, http.MethodPost, "/v1/link", "acme", owner,
				map[string]any{"machine": machine, "provider": "muse", "account": "shared-muse-account"})
			var link linkView
			if code != http.StatusCreated || json.Unmarshal(body, &link) != nil || link.ID == "" {
				t.Fatalf("link status=%d body=%s", code, body)
			}
			return link.ID
		}
		first, second := makeLink("device-a", "alice"), makeLink("device-b", "alice")
		bob := makeLink("device-c", "bob")
		now := time.Now().UnixMilli()
		path := fmt.Sprintf("/v1/link/activity/summary?start=%d&end=%d", now-1000, now+1000)
		batch := func(link, event, session string) activityBatch {
			return activityBatch{LinkID: link, Consent: true, Events: []activityEvent{{EventID: event, SessionID: session, OccurredMS: now}}}
		}
		const ingest = "/v1/link/activity"
		sync := func(batch activityBatch, org, user string, want int) activityReceipt {
			t.Helper()
			code, body := req(t, app, http.MethodPost, ingest, org, user, batch)
			if code != want {
				t.Fatalf("sync status=%d want=%d body=%s", code, want, body)
			}
			var result activityReceipt
			if want == http.StatusCreated {
				if err := json.Unmarshal(body, &result); err != nil {
					t.Fatal(err)
				}
			}
			return result
		}
		summary := func(path, user string) activitySummary {
			t.Helper()
			code, body := req(t, app, http.MethodGet, path, "acme", user, nil)
			var result activitySummary
			if code != http.StatusOK || json.Unmarshal(body, &result) != nil {
				t.Fatalf("summary status=%d body=%s", code, body)
			}
			return result
		}
		a := sync(batch(first, "inference-1", "session-1"), "acme", "alice", http.StatusCreated)
		b := sync(batch(second, "inference-1", "session-1"), "acme", "alice", http.StatusCreated)
		retry := sync(batch(second, "inference-1", "session-1"), "acme", "alice", http.StatusCreated)
		if a.Inserted != 1 || b.Inserted != 0 || b.Duplicate != 1 || retry.Duplicate != 1 {
			t.Fatalf("expected exactly one insert across devices and retry: %+v %+v %+v", a, b, retry)
		}
		fixed := fmt.Sprintf("%s&watermark=%d", path, b.Watermark)
		sync(batch(second, "inference-2", "session-1"), "acme", "alice", http.StatusCreated)
		zero := summary(path+"&watermark=0", "alice")
		if zero.HasCoverage || zero.Watermark != 0 || zero.Events != 0 {
			t.Fatalf("explicit zero is not the current watermark: %+v", zero)
		}
		code, body := req(t, app, http.MethodGet, path+"&watermark=not-a-number", "acme", "alice", nil)
		if code != http.StatusBadRequest {
			t.Fatalf("malformed watermark status=%d body=%s", code, body)
		}
		before := summary(fixed, "alice")
		if !before.HasCoverage || before.Watermark != b.Watermark || before.Events != 1 || before.Sessions != 1 || before.Devices != 2 {
			t.Fatalf("snapshot before second event: %+v", before)
		}
		current := summary(path, "alice")
		if current.Events != 2 || current.Sessions != 1 || current.Devices != 2 {
			t.Fatalf("new distinct event must increment once: %+v", current)
		}
		sync(batch(second, "inference-1", "not-the-original-session"), "acme", "alice", http.StatusConflict)
		sync(batch(first, "inference-1", "session-1"), "acme", "bob", http.StatusNotFound)
		sync(batch(first, "inference-1", "session-1"), "other-org", "alice", http.StatusNotFound)
		code, body = req(t, app, http.MethodGet, path, "other-org", "alice", nil)
		if code != http.StatusNotFound {
			t.Fatalf("other org read %d %s", code, body)
		}
		sync(batch(first, "inference-1", "session-1"), "acme", "", http.StatusUnauthorized)
		if got := summary(path, "bob"); got.HasCoverage || got.Events != 0 {
			t.Fatalf("another subject must not see Alice's rows: %+v", got)
		}
		sync(batch(bob, "inference-1", "session-1"), "acme", "bob", http.StatusCreated)
		if got := summary(fixed, "alice"); got != before {
			t.Fatalf("fixed watermark changed: before %+v, after %+v", before, got)
		}

		code, body = req(t, app, http.MethodPost, ingest, "acme", "alice", map[string]any{
			"linkId": first, "consent": true, "events": []map[string]any{
				{"eventId": "inference-3", "sessionId": "session-1", "occurredMs": now, "prompt": "synthetic fixture"},
			},
		})
		if code != http.StatusBadRequest {
			t.Fatalf("unknown prompt field not refused: %d %s", code, body)
		}
		// A batch's own consent flag decides nothing: alice's is recorded, so a batch
		// that says false is taken.
		denied := batch(first, "inference-1", "session-1")
		denied.Consent = false
		sync(denied, "acme", "alice", http.StatusCreated)
		current = summary(path, "alice") // a duplicate import still advances the watermark
		code, body = req(t, app, http.MethodDelete, "/v1/link/"+first, "acme", "alice", nil)
		if code != http.StatusOK {
			t.Fatalf("revoke status=%d body=%s", code, body)
		}
		sync(batch(first, "inference-5", "session-1"), "acme", "alice", http.StatusNotFound)
		if got := summary(path, "alice"); got != current {
			t.Fatalf("failed writes changed snapshot: before %+v, after %+v", current, got)
		}
	})
}

// Consent is the server's record, never a batch's claim: without it an import is refused
// however the batch is flagged, and granting it is audited, once, by the person themselves.
func TestActivityConsentIsServerSide(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, trail := pilot(t)
		code, body := req(t, app, http.MethodPost, "/v1/link", "acme", "alice",
			map[string]any{"machine": "device-a", "provider": "muse", "account": "acct"})
		var link linkView
		if code != http.StatusCreated || json.Unmarshal(body, &link) != nil {
			t.Fatalf("link status=%d body=%s", code, body)
		}
		now := time.Now().UnixMilli()
		batch := activityBatch{LinkID: link.ID, Consent: true, Events: []activityEvent{{EventID: "e1", SessionID: "s1", OccurredMS: now}}}
		if code, body := req(t, app, http.MethodPost, "/v1/link/activity", "acme", "alice", batch); code != http.StatusForbidden {
			t.Fatalf("a batch that asserts consent was taken without a record: %d %s", code, body)
		}
		// A support session is a SuperAdmin acting as alice: it cannot consent for her.
		if code, body := reqWith(t, app, http.MethodPost, "/v1/link/activity/consent", "acme", "alice",
			map[string]string{zip.HeaderActedBy: "u-admin"}, nil); code != http.StatusForbidden {
			t.Fatalf("a support session consented for the person: %d %s", code, body)
		}
		if code, body := req(t, app, http.MethodPost, "/v1/link/activity/consent", "other-org", "alice", nil); code != http.StatusNotFound {
			t.Fatalf("consent outside the pilot org: %d %s", code, body)
		}
		if code, body := req(t, app, http.MethodPost, "/v1/link/activity/consent", "acme", "", nil); code != http.StatusUnauthorized {
			t.Fatalf("anonymous consent: %d %s", code, body)
		}
		consent(t, app, "acme", "alice")
		consent(t, app, "acme", "alice")
		batch.Consent = false
		if code, body := req(t, app, http.MethodPost, "/v1/link/activity", "acme", "alice", batch); code != http.StatusCreated {
			t.Fatalf("an import with consent on record was refused: %d %s", code, body)
		}
		// Bob has not consented, whatever alice did.
		if code, body := req(t, app, http.MethodPost, "/v1/link/activity", "acme", "bob", batch); code == http.StatusCreated {
			t.Fatalf("alice's consent covered bob: %d %s", code, body)
		}
		rows, _, err := trail.Query(context.Background(), audit.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		var granted int
		for _, r := range rows {
			if r.Action == "link.activity.consent" {
				granted++
				if r.Actor.Org != "acme" || r.Actor.Sub != "alice" {
					t.Fatalf("consent audited under %+v", r.Actor)
				}
			}
		}
		if granted != 2 {
			t.Fatalf("want 2 audited consent records (one per grant), got %d", granted)
		}
	})
}

// Nothing is kept past retention: reads stop seeing an event at 90 days from storing, and the
// purge removes it with its device observations; younger events stay.
func TestActivityRetention(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := pilot(t)
		consent(t, app, "acme", "alice")
		code, body := req(t, app, http.MethodPost, "/v1/link", "acme", "alice",
			map[string]any{"machine": "device-a", "provider": "muse", "account": "acct"})
		var link linkView
		if code != http.StatusCreated || json.Unmarshal(body, &link) != nil {
			t.Fatalf("link status=%d body=%s", code, body)
		}
		st := mounted.State.store
		now := time.Now()
		occurred := now.UnixMilli() - 1000
		store := func(id string, storedAgo time.Duration) {
			t.Helper()
			ev := []activityEvent{{EventID: id, SessionID: "s-" + id, OccurredMS: occurred}}
			if _, err := st.writeActivity(context.Background(), "acme", "alice", link.ID, ev, now.Add(-storedAgo)); err != nil {
				t.Fatal(err)
			}
		}
		store("old", activityRetention+time.Hour)
		store("young", activityRetention-time.Hour)
		path := fmt.Sprintf("/v1/link/activity/summary?start=%d&end=%d", occurred-1000, occurred+5000)
		read := func() activitySummary {
			t.Helper()
			code, body := req(t, app, http.MethodGet, path, "acme", "alice", nil)
			var out activitySummary
			if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
				t.Fatalf("summary status=%d body=%s", code, body)
			}
			return out
		}
		if got := read(); got.Events != 1 {
			t.Fatalf("an event past retention was still read: %+v", got)
		}
		n, err := st.purgeActivity(context.Background(), now.Add(-activityRetention))
		if err != nil || n != 1 {
			t.Fatalf("purge removed %d events, err %v; want 1", n, err)
		}
		var events, devices int
		_ = st.db.QueryRow(`SELECT count(*) FROM link_activity_event`).Scan(&events)
		_ = st.db.QueryRow(`SELECT count(*) FROM link_activity_device`).Scan(&devices)
		if events != 1 || devices != 1 {
			t.Fatalf("after purge: %d events, %d device rows; want 1 and 1", events, devices)
		}
		if got := read(); got.Events != 1 {
			t.Fatalf("the young event was lost: %+v", got)
		}
	})
}

// A person erases their own imports and consent, audited with the counts, and nobody else's.
func TestActivityErase(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, trail := pilot(t)
		now := time.Now().UnixMilli()
		importFor := func(user string) string {
			t.Helper()
			consent(t, app, "acme", user)
			code, body := req(t, app, http.MethodPost, "/v1/link", "acme", user,
				map[string]any{"machine": "device-" + user, "provider": "muse", "account": "acct-" + user})
			var link linkView
			if code != http.StatusCreated || json.Unmarshal(body, &link) != nil {
				t.Fatalf("link status=%d body=%s", code, body)
			}
			batch := activityBatch{LinkID: link.ID, Events: []activityEvent{
				{EventID: "e1", SessionID: "s1", OccurredMS: now}, {EventID: "e2", SessionID: "s1", OccurredMS: now}}}
			if code, body := req(t, app, http.MethodPost, "/v1/link/activity", "acme", user, batch); code != http.StatusCreated {
				t.Fatalf("import %s status=%d body=%s", user, code, body)
			}
			return link.ID
		}
		aliceLink := importFor("alice")
		importFor("bob")
		path := fmt.Sprintf("/v1/link/activity/summary?start=%d&end=%d", now-1000, now+1000)
		events := func(user string) int64 {
			t.Helper()
			code, body := req(t, app, http.MethodGet, path, "acme", user, nil)
			var out activitySummary
			if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
				t.Fatalf("summary %s status=%d body=%s", user, code, body)
			}
			return out.Events
		}
		for _, c := range []struct {
			org, user string
			hdr       map[string]string
			want      int
		}{
			{"acme", "", nil, http.StatusUnauthorized},
			{"other-org", "alice", nil, http.StatusNotFound},
			{"acme", "alice", map[string]string{zip.HeaderActedBy: "u-admin"}, http.StatusForbidden},
		} {
			if code, body := reqWith(t, app, http.MethodDelete, "/v1/link/activity", c.org, c.user, c.hdr, nil); code != c.want {
				t.Fatalf("erase %+v: status=%d want=%d body=%s", c, code, c.want, body)
			}
		}
		if events("alice") != 2 || events("bob") != 2 {
			t.Fatal("a refused erase removed data")
		}
		code, body := req(t, app, http.MethodDelete, "/v1/link/activity", "acme", "alice", nil)
		var out activityErasure
		if code != http.StatusOK || json.Unmarshal(body, &out) != nil || out.Events != 2 || out.Devices != 2 {
			t.Fatalf("erase status=%d body=%s", code, body)
		}
		if events("alice") != 0 || events("bob") != 2 {
			t.Fatalf("erase reached the wrong rows: alice=%d bob=%d", events("alice"), events("bob"))
		}
		batch := activityBatch{LinkID: aliceLink, Events: []activityEvent{{EventID: "e9", SessionID: "s9", OccurredMS: now}}}
		if code, body := req(t, app, http.MethodPost, "/v1/link/activity", "acme", "alice", batch); code != http.StatusForbidden {
			t.Fatalf("an import after erasure was taken without fresh consent: %d %s", code, body)
		}
		if code, body := req(t, app, http.MethodDelete, "/v1/link/activity", "acme", "alice", nil); code != http.StatusOK {
			t.Fatalf("a second erase: %d %s", code, body)
		}
		rows, _, err := trail.Query(context.Background(), audit.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		var erased []audit.Record
		for _, r := range rows {
			if r.Action == "link.activity.erase" {
				erased = append(erased, r)
			}
		}
		if len(erased) != 2 || erased[0].Actor.Sub != "alice" || erased[0].Actor.Org != "acme" {
			t.Fatalf("want two erase records under alice@acme, got %+v", erased)
		}
	})
}

// With no audit trail, neither consent nor erasure is made.
func TestActivityNeedsAnAuditTrail(t *testing.T) {
	t.Setenv(activityPilotEnv, "acme")
	app := mountLink(t)
	for _, r := range []struct{ method, path string }{
		{http.MethodPost, "/v1/link/activity/consent"}, {http.MethodDelete, "/v1/link/activity"}} {
		if code, body := req(t, app, r.method, r.path, "acme", "alice", nil); code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s without a trail: %d %s", r.method, r.path, code, body)
		}
	}
	var n int
	_ = mounted.State.store.db.QueryRow(`SELECT count(*) FROM link_activity_consent`).Scan(&n)
	if n != 0 {
		t.Fatalf("consent recorded without an audit trail: %d rows", n)
	}
}
