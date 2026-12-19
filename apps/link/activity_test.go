package link

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
)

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
		t.Setenv(activityPilotEnv, "acme")
		app := mountLink(t)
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
		noConsent := batch(first, "inference-4", "session-1")
		noConsent.Consent = false
		sync(noConsent, "acme", "alice", http.StatusBadRequest)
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
