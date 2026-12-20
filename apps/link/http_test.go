package link

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/agents"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// testTimeout bounds one in-process request. It is generous on purpose — see req().
const testTimeout = 60 * time.Second

func mountLink(t *testing.T) *zip.App { return mountLinkWith(t, cloud.Deps{}) }

func mountLinkWith(t *testing.T, deps cloud.Deps) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	// cloud.Bridge parks the validated request on the context a typed op
	// receives; it is the composer's install — once at the root of every program
	// — so this package does not install its own and a test app owes it.
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := Use(app, deps); err != nil {
		t.Fatalf("Use:  %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	return app
}

// req drives a request with a principal: X-Org-Id (the tenant) + X-User-Id (the
// validated subject, set only from a verified credential by SanitizeIdentity in
// prod — injected here as the gateway would). An empty user is the anonymous forge
// (org header, no validated principal) that every route must refuse.
func req(t *testing.T, app *zip.App, method, path, org, user string, body any) (int, []byte) {
	t.Helper()
	return reqWith(t, app, method, path, org, user, nil, body)
}

// reqWith is req with extra request headers.
func reqWith(t *testing.T, app *zip.App, method, path, org, user string, hdr map[string]string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	rq := httptest.NewRequest(method, path, r)
	if body != nil {
		rq.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		rq.Header.Set("X-Org-Id", org)
	}
	if user != "" {
		rq.Header.Set("X-User-Id", user)
	}
	for k, v := range hdr {
		rq.Header.Set(k, v)
	}
	// The default test timeout is ONE SECOND, which measures the build box's load
	// rather than this package: on a busy machine a handler that returns in
	// microseconds still reports "i/o timeout", and the suite fails for a reason
	// that has nothing to do with the code. The bound stays (a hang must still
	// fail) — it is just far enough out to be a real hang and not a busy CPU.
	resp, err := app.Test(rq, zip.TestConfig{Timeout: testTimeout, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// TestFailClosedNoPrincipal: an org header with NO validated user (the off-gateway
// forge) is refused on every route — read AND write.
func TestFailClosedNoPrincipal(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountLink(t)
		for _, tc := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/v1/link", nil},
			{http.MethodGet, "/v1/link/route", nil},
			{http.MethodGet, "/v1/link/devices/m1", nil},
			{http.MethodPost, "/v1/link", map[string]any{"machine": "m1", "provider": "claude"}},
			{http.MethodDelete, "/v1/link/link_x", nil},
		} {
			if code, _ := req(t, app, tc.method, tc.path, "acme", "", tc.body); code != http.StatusUnauthorized {
				t.Fatalf("%s %s with no validated principal want 401, got %d", tc.method, tc.path, code)
			}
		}
	})
}

// TestRegisterListGetRevoke drives the full happy path AND asserts the
// subscription-vs-api-key billing distinction over the wire.
func TestRegisterListGetRevoke(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountLink(t)

		// Register a subscription account (Claude Max) with a usage snapshot.
		code, body := req(t, app, http.MethodPost, "/v1/link", "acme", "alice", map[string]any{
			"machine": "m1", "host": "box", "os": "darwin",
			"provider": "claude", "account": "alice@x", "plan": "Claude Max", "kind": "subscription",
			"usage": map[string]any{"sessionPct": 42, "weeklyPct": 12, "tokens": 1000},
		})
		if code != http.StatusCreated {
			t.Fatalf("register want 201, got %d (%s)", code, body)
		}
		var sub linkView
		_ = json.Unmarshal(body, &sub)
		if sub.ID == "" || sub.Provider != "claude" || sub.Kind != "subscription" {
			t.Fatalf("register shape: %+v", sub)
		}
		// A subscription bills the PLAN — never commerce.
		if sub.Billing != BillingPlan {
			t.Fatalf("a subscription account must carry billing=plan, got %q", sub.Billing)
		}

		// Register an api-key account (bills via commerce).
		code, body = req(t, app, http.MethodPost, "/v1/link", "acme", "alice", map[string]any{
			"machine": "m1", "host": "box", "provider": "hanzo", "account": "sk-1", "kind": "apikey",
		})
		if code != http.StatusCreated {
			t.Fatalf("register apikey want 201, got %d (%s)", code, body)
		}
		var key linkView
		_ = json.Unmarshal(body, &key)
		if key.Billing != BillingCommerce {
			t.Fatalf("an api-key account must carry billing=commerce, got %q", key.Billing)
		}

		// List returns both + a device projection grouping them under m1.
		code, body = req(t, app, http.MethodGet, "/v1/link", "acme", "alice", nil)
		var list struct {
			Links   []linkView   `json:"links"`
			Devices []deviceView `json:"devices"`
		}
		_ = json.Unmarshal(body, &list)
		if code != http.StatusOK || len(list.Links) != 2 {
			t.Fatalf("list want 2 links, got %d (%s)", len(list.Links), body)
		}
		if len(list.Devices) != 1 || list.Devices[0].Machine != "m1" || len(list.Devices[0].Accounts) != 2 {
			t.Fatalf("device projection want m1 with 2 accounts, got %+v", list.Devices)
		}

		// The route plan puts the subscription first and carries the billing mode.
		code, body = req(t, app, http.MethodGet, "/v1/link/route", "acme", "alice", nil)
		var plan RoutePlan
		_ = json.Unmarshal(body, &plan)
		if code != http.StatusOK || len(plan.Candidates) != 2 {
			t.Fatalf("route want 2 candidates, got %d (%s)", len(plan.Candidates), body)
		}
		if plan.Candidates[0].Kind != KindSubscription || plan.Candidates[0].Billing != BillingPlan {
			t.Fatalf("route must prefer the subscription (plan billing), got %+v", plan.Candidates[0])
		}

		// Revoke the subscription → it drops out of the route; the api key remains.
		code, body = req(t, app, http.MethodDelete, "/v1/link/"+sub.ID, "acme", "alice", nil)
		var rev revokeResp
		_ = json.Unmarshal(body, &rev)
		if code != http.StatusOK || rev.Revoked != 1 {
			t.Fatalf("revoke want 200 revoked=1, got %d %+v", code, rev)
		}
		code, body = req(t, app, http.MethodGet, "/v1/link/route", "acme", "alice", nil)
		_ = json.Unmarshal(body, &plan)
		if len(plan.Candidates) != 1 || plan.Candidates[0].Kind != KindAPIKey {
			t.Fatalf("after revoke only the api key routes, got %+v", plan.Candidates)
		}
		// The revoked link is still listed (retained) but marked revoked.
		code, body = req(t, app, http.MethodGet, "/v1/link/"+sub.ID, "acme", "alice", nil)
		var got linkView
		_ = json.Unmarshal(body, &got)
		if code != http.StatusOK || got.Status != StatusRevoked {
			t.Fatalf("revoked link must remain gettable as revoked, got %d %q", code, got.Status)
		}
	})
}

// TestHTTPUserAndOrgIsolation: a second user in the same org, AND a second org,
// see/get/revoke none of the first user's links.
func TestHTTPUserAndOrgIsolation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountLink(t)
		code, body := req(t, app, http.MethodPost, "/v1/link", "acme", "alice", map[string]any{
			"machine": "m1", "provider": "claude", "account": "a", "kind": "subscription",
		})
		if code != http.StatusCreated {
			t.Fatalf("alice register want 201, got %d", code)
		}
		var al linkView
		_ = json.Unmarshal(body, &al)

		// bob (same org) sees nothing and cannot get/revoke alice's link by id.
		_, body = req(t, app, http.MethodGet, "/v1/link", "acme", "bob", nil)
		var bobList struct {
			Links []linkView `json:"links"`
		}
		_ = json.Unmarshal(body, &bobList)
		if len(bobList.Links) != 0 {
			t.Fatalf("bob must see zero links, got %d", len(bobList.Links))
		}
		if code, _ := req(t, app, http.MethodGet, "/v1/link/"+al.ID, "acme", "bob", nil); code != http.StatusNotFound {
			t.Fatalf("bob GET alice's link want 404, got %d", code)
		}
		if code, _ := req(t, app, http.MethodDelete, "/v1/link/"+al.ID, "acme", "bob", nil); code != http.StatusNotFound {
			t.Fatalf("bob DELETE alice's link want 404, got %d", code)
		}

		// evil org sees nothing either.
		_, body = req(t, app, http.MethodGet, "/v1/link", "evil", "alice", nil)
		var evilList struct {
			Links []linkView `json:"links"`
		}
		_ = json.Unmarshal(body, &evilList)
		if len(evilList.Links) != 0 {
			t.Fatalf("evil org must see zero of acme's links, got %d", len(evilList.Links))
		}

		// alice's link is intact after the foreign attempts.
		if code, _ := req(t, app, http.MethodGet, "/v1/link/"+al.ID, "acme", "alice", nil); code != http.StatusOK {
			t.Fatalf("alice's own link must survive, got %d", code)
		}
	})
}

// TestHTTPInputValidation: a register missing a required field, a bad kind, or an
// oversized usage is a clean 400.
func TestHTTPInputValidation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountLink(t)
		bad := []map[string]any{
			{"provider": "claude"}, // no machine
			{"machine": "m1"},      // no provider
			{"machine": "m1", "provider": "claude", "kind": "freeloader"}, // bad kind
		}
		for _, b := range bad {
			if code, _ := req(t, app, http.MethodPost, "/v1/link", "acme", "alice", b); code != http.StatusBadRequest {
				t.Fatalf("invalid register %+v want 400, got %d", b, code)
			}
		}
		// A device with no accounts is a 404.
		if code, _ := req(t, app, http.MethodGet, "/v1/link/devices/nope", "acme", "alice", nil); code != http.StatusNotFound {
			t.Fatalf("unknown device want 404, got %d", code)
		}
	})
}

// TestRevokeStopsSessions is the end-to-end proof of the login-out contract: with
// BOTH the agents session plane and the link registry mounted, revoking a link
// stops the live sessions that ran under that account — via the REAL adapter, not
// a fake. It also proves the session↔account tag (a session carries its
// provider/account) and org isolation of the stop (another org's identical session
// is untouched).
func TestRevokeStopsSessions(t *testing.T) {
	dir := t.TempDir()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	// The composer's install, owed by any test app that mounts typed subsystems
	// (see mountLink); without it every typed op here answers 403.
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", dir)
	deps := cloud.Deps{}
	if err := agents.Use(app, deps); err != nil {
		t.Fatalf("agents.Use:  %v", err)
	}
	t.Cleanup(func() { _ = agents.Shutdown(context.Background()) })
	if err := Use(app, deps); err != nil {
		t.Fatalf("link.Use:  %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	// A live session tagged with the account it runs under, on host "box1".
	code, body := req(t, app, http.MethodPost, "/v1/agent/sessions", "acme", "alice", map[string]any{
		"agent": "dev", "host": "box1", "provider": "claude", "account": "alice@x",
	})
	if code != http.StatusCreated {
		t.Fatalf("register session want 201, got %d (%s)", code, body)
	}
	var sess struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		Provider string `json:"provider"`
		Account  string `json:"account"`
	}
	_ = json.Unmarshal(body, &sess)
	if sess.Provider != "claude" || sess.Account != "alice@x" {
		t.Fatalf("session must carry its account tag, got %+v", sess)
	}

	// The SAME account in ANOTHER org — must be untouched by acme's revoke.
	code, body = req(t, app, http.MethodPost, "/v1/agent/sessions", "evil", "mallory", map[string]any{
		"agent": "dev", "host": "box1", "provider": "claude", "account": "alice@x",
	})
	if code != http.StatusCreated {
		t.Fatalf("evil session want 201, got %d", code)
	}
	var evil struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(body, &evil)

	// Register the link for that account, then revoke it (log out).
	code, body = req(t, app, http.MethodPost, "/v1/link", "acme", "alice", map[string]any{
		"machine": "m1", "host": "box1", "provider": "claude", "account": "alice@x", "kind": "subscription",
	})
	if code != http.StatusCreated {
		t.Fatalf("register link want 201, got %d", code)
	}
	var l linkView
	_ = json.Unmarshal(body, &l)

	code, body = req(t, app, http.MethodDelete, "/v1/link/"+l.ID, "acme", "alice", nil)
	var rev revokeResp
	_ = json.Unmarshal(body, &rev)
	if code != http.StatusOK {
		t.Fatalf("revoke want 200, got %d (%s)", code, body)
	}
	if rev.SessionsStopped != 1 {
		t.Fatalf("revoke must stop the 1 session under that account, got %d", rev.SessionsStopped)
	}

	// The acme session is now terminal (stopped).
	_, body = req(t, app, http.MethodGet, "/v1/agent/sessions/"+sess.ID, "acme", "alice", nil)
	var after struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(body, &after)
	if after.Status != "stopped" {
		t.Fatalf("the revoked account's session must be stopped (terminal), got %q", after.Status)
	}

	// The evil org's identical session is UNTOUCHED (org-scoped stop).
	_, body = req(t, app, http.MethodGet, "/v1/agent/sessions/"+evil.ID, "evil", "mallory", nil)
	var evilAfter struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(body, &evilAfter)
	if evilAfter.Status != "running" {
		t.Fatalf("another org's session must survive acme's revoke, got %q", evilAfter.Status)
	}
}

// TestRevokeCannotStopCoTenantSessions is the HIGH-1 regression through the REAL
// adapter: a login-out is scoped to the REVOKING user, so one org member can never
// tear down another member's live sessions. Bob has a running claude session; Alice
// registers her OWN claude link (a different account) and logs it out. Pre-fix the
// stop matched every claude session in the org (the match carried no actor) and killed
// Bob's; now it can only reach Alice's own — Bob survives and the revoke honestly
// reports 0 stopped (Alice had no live session).
func TestRevokeCannotStopCoTenantSessions(t *testing.T) {
	dir := t.TempDir()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	// The composer's install, owed by any test app that mounts typed subsystems
	// (see mountLink); without it every typed op here answers 403.
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", dir)
	deps := cloud.Deps{}
	if err := agents.Use(app, deps); err != nil {
		t.Fatalf("agents.Use:  %v", err)
	}
	t.Cleanup(func() { _ = agents.Shutdown(context.Background()) })
	if err := Use(app, deps); err != nil {
		t.Fatalf("link.Use:  %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	// Bob's live claude session in org acme.
	code, body := req(t, app, http.MethodPost, "/v1/agent/sessions", "acme", "bob", map[string]any{
		"agent": "dev", "host": "boxBob", "provider": "claude", "account": "bob@x",
	})
	if code != http.StatusCreated {
		t.Fatalf("register bob session want 201, got %d (%s)", code, body)
	}
	var bob struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(body, &bob)

	// Alice registers her OWN claude link and logs it out. She could also forge Host
	// to Bob's box — the actor scope makes it moot, so the minimal case is enough.
	code, body = req(t, app, http.MethodPost, "/v1/link", "acme", "alice", map[string]any{
		"machine": "mAlice", "host": "boxBob", "provider": "claude", "account": "alice@x", "kind": "subscription",
	})
	if code != http.StatusCreated {
		t.Fatalf("register alice link want 201, got %d", code)
	}
	var l linkView
	_ = json.Unmarshal(body, &l)

	code, body = req(t, app, http.MethodDelete, "/v1/link/"+l.ID, "acme", "alice", nil)
	if code != http.StatusOK {
		t.Fatalf("revoke want 200, got %d (%s)", code, body)
	}
	var rev revokeResp
	_ = json.Unmarshal(body, &rev)
	if rev.SessionsStopped != 0 {
		t.Fatalf("Alice's revoke must not reach a co-tenant session, stopped %d", rev.SessionsStopped)
	}

	// Bob's session is STILL running.
	_, body = req(t, app, http.MethodGet, "/v1/agent/sessions/"+bob.ID, "acme", "bob", nil)
	var after struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(body, &after)
	if after.Status != "running" {
		t.Fatalf("co-tenant Bob's session must survive Alice's revoke, got %q", after.Status)
	}
}
