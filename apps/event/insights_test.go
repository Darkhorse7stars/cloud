// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// See the License for the specific language governing permissions and
// limitations under the License.

package event

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestToCapture_PreservesUTMAttribution proves the PostHog-wire adapter carries the
// BARE utm_* campaign params (what PostHog SDKs emit) through to the native
// CaptureEvent — and thence, via normalize, into the attributes['utm_*'] entries
// event.event stores. Regression guard: these were previously dropped, so
// every campaign-attributed pageview lost its source/medium/campaign on the
// PostHog wire and the web/commerce lens could never attribute it.
func TestToCapture_PreservesUTMAttribution(t *testing.T) {
	e := insightsEvent{
		Event:      "$pageview",
		DistinctID: "visitor-1",
		Properties: map[string]any{
			"utm_source":   "newsletter",
			"utm_medium":   "email",
			"utm_campaign": "launch",
			"utm_term":     "analytics",
			"utm_content":  "hero-cta",
			"$current_url": "https://hanzo.ai/insights",
		},
	}
	cap := e.toCapture()
	if cap.UTM.Source != "newsletter" || cap.UTM.Medium != "email" ||
		cap.UTM.Campaign != "launch" || cap.UTM.Term != "analytics" || cap.UTM.Content != "hero-cta" {
		t.Fatalf("UTM not mapped from PostHog wire: %+v", cap.UTM)
	}
	// End-to-end through the normalizer into the attributes the sink binds.
	f, ok := normalize("acme", time.Now(), cap)
	if !ok {
		t.Fatal("want ok")
	}
	a := f.attributes
	if a["utm_source"] != "newsletter" || a["utm_medium"] != "email" ||
		a["utm_campaign"] != "launch" || a["utm_term"] != "analytics" || a["utm_content"] != "hero-cta" {
		t.Fatalf("UTM lost before the fact: %v", a)
	}
}

// TestToCapture_IdempotencyID proves the client event id (PostHog top-level `uuid`,
// or the `$insert_id` property fallback) is preserved as the stable fact id — the
// ReplacingMergeTree key that makes a retried batch collapse instead of duplicate —
// while an absent id still falls back to a server-minted one.
func TestToCapture_IdempotencyID(t *testing.T) {
	// top-level uuid wins
	f, _ := normalize("acme", time.Now(),
		insightsEvent{Event: "signup", DistinctID: "u1", UUID: "evt-abc"}.toCapture())
	if f.id != "evt-abc" {
		t.Fatalf("top-level uuid not preserved as fact id, got %q", f.id)
	}
	// $insert_id property fallback when no top-level uuid
	f2, _ := normalize("acme", time.Now(),
		insightsEvent{Event: "signup", DistinctID: "u1", Properties: map[string]any{"$insert_id": "ins-9"}}.toCapture())
	if f2.id != "ins-9" {
		t.Fatalf("$insert_id fallback not preserved, got %q", f2.id)
	}
	// absent → server still mints a non-empty id
	f3, _ := normalize("acme", time.Now(),
		insightsEvent{Event: "signup", DistinctID: "u1"}.toCapture())
	if f3.id == "" {
		t.Fatal("server must still mint an id when the client sends none")
	}
}

// TestToCapture_MapsCoreFields guards that the pre-existing $-property mappings
// still hold alongside the new UTM/idempotency mappings (no regression).
func TestToCapture_MapsCoreFields(t *testing.T) {
	cap := insightsEvent{
		Event:      "$pageview",
		DistinctID: "v1",
		Properties: map[string]any{
			"$session_id":  "s1",
			"$current_url": "https://hanzo.ai/x",
			"$pathname":    "/x",
			"$referrer":    "https://news.ycombinator.com/",
			"$lib":         "insights-go",
			"$lib_version": "1.2.3",
			"product":      "console",
		},
	}.toCapture()
	if cap.Type != "pageview" || cap.SessionID != "s1" || cap.URL != "https://hanzo.ai/x" ||
		cap.Path != "/x" || cap.Referrer != "https://news.ycombinator.com/" ||
		cap.Library != "insights-go" || cap.LibraryVer != "1.2.3" || cap.Product != "console" {
		t.Fatalf("core PostHog-wire mapping regressed: %+v", cap)
	}
}

// TestInsightsHealthSeparatesLivenessReadinessAndFreshness proves that
// /v1/event/insights separates pure process liveness (/livez, ?mode=live) from
// storage readiness and data freshness (/health, /readyz):
//   - liveness returns 200 even while Datastore is unreachable;
//   - healthy fresh Datastore returns 200 with ok=true, ready=true, fresh=true, lag_seconds;
//   - freshly empty table returns 200 with ok=true, ready=true, fresh=true (graceful empty);
//   - stale data (lag > threshold) returns ready=true, fresh=false, ok=false, status=degraded;
//   - Datastore query failure or disconnect returns 503 with ready=false, fresh=false, error.
func TestInsightsHealthSeparatesLivenessReadinessAndFreshness(t *testing.T) {
	origReady := warehouseReady
	origQuery := warehouseQuery
	origNow := insightsNow
	origThresh := insightsFreshnessThreshold
	t.Cleanup(func() {
		warehouseReady = origReady
		warehouseQuery = origQuery
		insightsNow = origNow
		insightsFreshnessThreshold = origThresh
	})

	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	insightsNow = func() time.Time { return fixedNow }
	insightsFreshnessThreshold = 10 * time.Minute

	app := mountApp(t)

	decode := func(t *testing.T, body []byte) insightsStatus {
		t.Helper()
		var st insightsStatus
		if err := json.Unmarshal(body, &st); err != nil {
			t.Fatalf("decode insightsStatus: %v (%s)", err, body)
		}
		return st
	}

	t.Run("liveness_200_while_datastore_down", func(t *testing.T) {
		warehouseReady = func() bool { return false }
		for _, p := range []string{"/v1/event/insights/livez", "/v1/event/insights/health?mode=live"} {
			code, body := do(t, app, http.MethodGet, p, "", "")
			if code != http.StatusOK {
				t.Fatalf("GET %s = %d (%s), want 200", p, code, body)
			}
			st := decode(t, body)
			if !st.OK || !st.Live || st.Engine != "hanzo-analytics" {
				t.Fatalf("GET %s unexpected body: %+v", p, st)
			}
		}
	})

	t.Run("healthy_fresh_store_returns_200", func(t *testing.T) {
		var sawDeadline bool
		warehouseReady = func() bool { return true }
		warehouseQuery = func(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
			_, sawDeadline = ctx.Deadline()
			return []map[string]any{{
				"total":          uint64(42),
				"latest_fact_at": fixedNow.Add(-30 * time.Second),
			}}, nil
		}
		for _, p := range []string{"/v1/event/insights/health", "/v1/event/insights/readyz"} {
			code, body := do(t, app, http.MethodGet, p, "", "")
			if code != http.StatusOK {
				t.Fatalf("GET %s = %d (%s), want 200", p, code, body)
			}
			st := decode(t, body)
			if !sawDeadline {
				t.Fatalf("GET %s did not apply a bounded context timeout to Datastore query", p)
			}
			if !st.OK || !st.Live || !st.Ready || !st.Fresh || st.Status != "ok" || st.Engine != "hanzo-analytics" {
				t.Fatalf("GET %s unexpected healthy status: %+v", p, st)
			}
			if st.LatestFactAt != "2026-06-15T11:59:30Z" || st.LagSeconds == nil || *st.LagSeconds != 30 {
				t.Fatalf("GET %s unexpected freshness metadata: %+v", p, st)
			}
			if st.Error != "" {
				t.Fatalf("GET %s unexpected error field: %q", p, st.Error)
			}
		}
	})

	t.Run("freshly_empty_table_returns_200_ready_and_fresh", func(t *testing.T) {
		warehouseReady = func() bool { return true }
		warehouseQuery = func(_ context.Context, _ string, _ ...any) ([]map[string]any, error) {
			return []map[string]any{{
				"total":          uint64(0),
				"latest_fact_at": time.Unix(0, 0).UTC(),
			}}, nil
		}
		code, body := do(t, app, http.MethodGet, "/v1/event/insights/health", "", "")
		if code != http.StatusOK {
			t.Fatalf("empty table = %d (%s), want 200", code, body)
		}
		st := decode(t, body)
		if !st.OK || !st.Live || !st.Ready || !st.Fresh || st.Status != "ok" || st.LatestFactAt != "" {
			t.Fatalf("empty table unexpected status: %+v", st)
		}
	})

	t.Run("stale_data_flags_degraded_and_not_fresh", func(t *testing.T) {
		warehouseReady = func() bool { return true }
		warehouseQuery = func(_ context.Context, _ string, _ ...any) ([]map[string]any, error) {
			return []map[string]any{{
				"total":          uint64(100),
				"latest_fact_at": fixedNow.Add(-45 * time.Minute),
			}}, nil
		}
		code, body := do(t, app, http.MethodGet, "/v1/event/insights/health", "", "")
		if code != http.StatusOK {
			t.Fatalf("stale store = %d (%s), want 200 (reachable store, degraded freshness)", code, body)
		}
		st := decode(t, body)
		if st.OK || !st.Live || !st.Ready || st.Fresh || st.Status != "degraded" {
			t.Fatalf("stale store must report ready=true, fresh=false, ok=false, status=degraded; got %+v", st)
		}
		if st.LagSeconds == nil || *st.LagSeconds != 2700 {
			t.Fatalf("stale lag_seconds = %v, want 2700", st.LagSeconds)
		}
		if !strings.Contains(st.Error, "stale") {
			t.Fatalf("stale error should explain staleness, got %q", st.Error)
		}
	})

	t.Run("datastore_query_failure_returns_503", func(t *testing.T) {
		warehouseReady = func() bool { return true }
		warehouseQuery = func(_ context.Context, _ string, _ ...any) ([]map[string]any, error) {
			return nil, errors.New("dial tcp datastore:9000: connection refused")
		}
		for _, p := range []string{"/v1/event/insights/health", "/v1/event/insights/readyz"} {
			code, body := do(t, app, http.MethodGet, p, "", "")
			if code != http.StatusServiceUnavailable {
				t.Fatalf("GET %s on query error = %d (%s), want 503", p, code, body)
			}
			st := decode(t, body)
			if st.OK || !st.Live || st.Ready || st.Fresh || st.Status != "degraded" {
				t.Fatalf("GET %s on query error unexpected status: %+v", p, st)
			}
			if !strings.Contains(st.Error, "connection refused") {
				t.Fatalf("GET %s error must surface underlying cause, got %q", p, st.Error)
			}
		}
	})
}
