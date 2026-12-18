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
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// compose installs what a host installs. A subsystem never installs cloud.Bridge
// (routes says why): the program's composer owns it — serve.go in production — so
// a test app owes the same install, else every org-scoped op answers 403 for a
// reason no composed program has.
func compose(app *zip.App) { app.Use(cloud.Bridge()) }

func mountApp(t *testing.T) *zip.App {
	t.Helper()
	return mount(t, cloud.Deps{})
}

// mount is mountApp with the deps stated, for a test that needs a client behind one.
func mount(t *testing.T, deps cloud.Deps) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test"), BodyLimit: 16 << 20})
	compose(app)
	if err := Use(app, deps); err != nil {
		t.Fatalf("Use:  %v", err)
	}
	// A test process is not the fleet. Mount starts the event sink, and a sink that
	// reaches a bus consumes whatever is on it — including whatever an earlier run
	// left on a DURABLE stream — writing it through warehouseExec, the same
	// process-global var a test substitutes to read its own rows back. Stopping it
	// here rather than only in fakeWarehouse is what makes the two independent of the
	// order they are called in.
	stopSink()
	return app
}

// do issues a request. user simulates the SanitizeIdentity-minted X-User-Id
// (present ONLY for a validated bearer); org simulates the minted X-Org-Id. In the
// harness there is no middleware, so c.User()/c.Org() read these headers directly
// — exactly the values SanitizeIdentity would set downstream.
func do(t *testing.T, app *zip.App, method, path, user, org string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if user != "" {
		req.Header.Set("X-User-Id", user)
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

var dataEndpoints = []string{
	"/v1/event/overview",
	"/v1/event/timeseries",
	"/v1/event/top",
}

// TestNoPrincipalUnauthorized: no validated principal (no X-User-Id) → 401 on every
// data endpoint. This is the "no-Bearer → 401" contract.
func TestNoPrincipalUnauthorized(t *testing.T) {
	app := mountApp(t)
	for _, p := range dataEndpoints {
		if code, _ := do(t, app, http.MethodGet, p, "", ""); code != http.StatusUnauthorized {
			t.Fatalf("no-principal GET %s want 401, got %d", p, code)
		}
	}
}

// TestForgedOrgWithoutBearerUnauthorized: THE cross-tenant-forge proof. A caller that
// reaches the pod directly with a raw `X-Org-Id: maxpower` but NO validated
// principal (no X-User-Id) is refused 401 — it can never read maxpower's analytics
// off the Phase-1 header-passthrough path. (SanitizeIdentity leaves X-User-Id
// empty on that path; our tenant() gate rejects it.)
func TestForgedOrgWithoutBearerUnauthorized(t *testing.T) {
	app := mountApp(t)
	for _, p := range dataEndpoints {
		if code, _ := do(t, app, http.MethodGet, p, "", "maxpower"); code != http.StatusUnauthorized {
			t.Fatalf("forged-org-no-bearer GET %s want 401, got %d", p, code)
		}
	}
}

// TestDatastoreDisabledHonest503: a VALIDATED principal, but the datastore ledger
// is not connected (DatastoreEnabled()==false in this harness) → honest 503, never
// a fake 200 with zeros. Proves the "no fabricated metrics" invariant.
func TestDatastoreDisabledHonest503(t *testing.T) {
	app := mountApp(t)
	for _, p := range dataEndpoints {
		code, body := do(t, app, http.MethodGet, p, "user-dave", "maxpower")
		if code != http.StatusServiceUnavailable {
			t.Fatalf("datastore-down GET %s want 503, got %d (%s)", p, code, body)
		}
	}
}

// TestBadRangeIs400: a validated principal with an unknown ?range → 400 (before
// the datastore is even consulted).
func TestBadRangeIs400(t *testing.T) {
	app := mountApp(t)
	code, _ := do(t, app, http.MethodGet, "/v1/event/overview?range=bogus", "user-dave", "maxpower")
	if code != http.StatusBadRequest {
		t.Fatalf("bad range want 400, got %d", code)
	}
}

// TestHealthOwnedByAnalyticsHonest: /v1/event/health is the analytics
// subsystem's REAL probe (service=analytics, datastore bool), NOT serve.go's
// generic GET /v1/<name>/health fake-200 (which never mounts here, and in
// production is skipped because we register with cloud.HealthOwner). With the
// datastore down it 503s honestly. Health needs no principal — liveness must be
// probe-able.
func TestHealthOwnedByAnalyticsHonest(t *testing.T) {
	app := mountApp(t)
	code, body := do(t, app, http.MethodGet, "/v1/event/health", "", "")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("health (datastore down) want 503, got %d (%s)", code, body)
	}
	var h map[string]any
	if err := json.Unmarshal(body, &h); err != nil {
		t.Fatalf("health json: %v (%s)", err, body)
	}
	if h["service"] != "event" {
		t.Fatalf("health service want event (not generic liveness), got %v", h["service"])
	}
	if h["datastore"] != false {
		t.Fatalf("health datastore want false when disconnected, got %v", h["datastore"])
	}
	if h["status"] != "degraded" {
		t.Fatalf("health status want degraded when datastore down, got %v", h["status"])
	}
}
