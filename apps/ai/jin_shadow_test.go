// Copyright © 2026 Hanzo AI. MIT License.

package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/manifest"
)

func sampleShadowHeader(t *testing.T, org string, routeOverride bool) string {
	t.Helper()
	raw, err := json.Marshal(JinShadowDecision{
		Schema:            ShadowDecisionSchema,
		RequestID:         "req-shadow-42",
		OrgID:             org,
		ProjectID:         "proj-enso",
		LiveModel:         "zen5-coder",
		ShadowModel:       "zen5-mini",
		Diverged:          true,
		JinBundleSHA256:   strings.Repeat("a", 64),
		JinLatencyUS:      420,
		RouteOverride:     routeOverride,
		LiveRouteMutated:  false,
		CalibrationStatus: "uncalibrated",
	})
	if err != nil {
		t.Fatalf("marshal shadow decision: %v", err)
	}
	return string(raw)
}

func TestParseJinShadowHeaderEnforcesInvariants(t *testing.T) {
	valid := sampleShadowHeader(t, "acme", false)
	parsed, err := ParseJinShadowHeader(valid)
	if err != nil {
		t.Fatalf("valid shadow header rejected: %v", err)
	}
	if parsed.RouteOverride || parsed.LiveRouteMutated {
		t.Fatalf("expected non-mutating shadow decision, got %+v", parsed)
	}

	// Forged route_override: true MUST fail closed.
	forgedOverride := sampleShadowHeader(t, "acme", true)
	if _, err := ParseJinShadowHeader(forgedOverride); err == nil {
		t.Fatal("expected route_override=true to fail closed")
	}

	// Unknown JSON field MUST fail closed.
	unknownField := strings.TrimSuffix(valid, "}") + `,"extra":true}`
	if _, err := ParseJinShadowHeader(unknownField); err == nil {
		t.Fatal("expected unknown field in X-Hanzo-Jin-Shadow to fail closed")
	}
}

func TestCallsReceiptCapturesValidJinShadowAndDropsForgedOverride(t *testing.T) {
	validHdr := sampleShadowHeader(t, "acme", false)
	chatBody := `{"id":"c1","model":"zen5-coder","choices":[{"message":{"content":"hello"}}]}`
	app, _ := model(t, map[string]route{
		"POST /v1/chat/completions": {
			status: 200,
			headers: map[string]string{
				"X-Hanzo-Served":  "zen5-coder",
				HeaderJinShadow:   validHdr,
				"X-Hanzo-Paid-By": "plan",
			},
			body: chatBody,
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/ai/mcp/chat",
		strings.NewReader(`{"model":"zen5-coder","prompt":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok-caller")
	req.Header.Set("X-Org-Id", "acme")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var out aiChat
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode aiChat: %v", err)
	}
	if out.Receipt.Served != "zen5-coder" {
		t.Fatalf("served=%q want zen5-coder", out.Receipt.Served)
	}
	if out.Receipt.JinShadow == "" {
		t.Fatal("expected valid X-Hanzo-Jin-Shadow in receipt")
	}
	gotShadow, err := ParseJinShadowHeader(out.Receipt.JinShadow)
	if err != nil || gotShadow.ShadowModel != "zen5-mini" || gotShadow.RouteOverride {
		t.Fatalf("unexpected receipt jin_shadow: %v %+v", err, gotShadow)
	}

	// Forged route_override=true header is dropped without breaking the live 200 chat answer.
	forgedHdr := sampleShadowHeader(t, "acme", true)
	app2, _ := model(t, map[string]route{
		"POST /v1/chat/completions": {
			status: 200,
			headers: map[string]string{
				"X-Hanzo-Served": "zen5-coder",
				HeaderJinShadow:  forgedHdr,
			},
			body: chatBody,
		},
	})
	req2 := httptest.NewRequest(http.MethodPost, "/v1/ai/mcp/chat",
		strings.NewReader(`{"model":"zen5-coder","prompt":"hi"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer tok-caller")
	resp2, err := app2.Test(req2)
	if err != nil {
		t.Fatalf("app2.Test: %v", err)
	}
	var out2 aiChat
	if err := json.NewDecoder(resp2.Body).Decode(&out2); err != nil {
		t.Fatalf("decode aiChat2: %v", err)
	}
	if out2.Receipt.JinShadow != "" {
		t.Fatalf("forged route_override=true shadow header leaked: %q", out2.Receipt.JinShadow)
	}
}

func TestForwardShadowFeedbackDispatchesAndEnforcesTenantScope(t *testing.T) {
	app, got := model(t, map[string]route{
		"POST /v1/ai/feedback": {status: 200, body: `{"ok":true}`},
	})
	serve := func(r *fasthttp.Request) (*fasthttp.Response, error) {
		return client.ServeHere(app, r)
	}
	shadow, err := ParseJinShadowHeader(sampleShadowHeader(t, "acme", false))
	if err != nil {
		t.Fatalf("parse shadow: %v", err)
	}

	// Wire a tiny route to obtain a real cloud.Request(ctx) context.
	var forwardErr, mismatchErr error
	app.Raw(http.MethodPost, "/_test/shadow-feedback", func(c *zip.Ctx) error {
		ctx := c.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		forwardErr = ForwardShadowFeedback(ctx, serve, "acme", shadow, 0.91, "code", "2026-12-16T00:00:00Z")
		mismatchErr = ForwardShadowFeedback(ctx, serve, "other-org", shadow, 0.91, "code", "2026-12-16T00:00:00Z")
		return c.Bytes(200, []byte(`{"done":true}`))
	})

	req := httptest.NewRequest(http.MethodPost, "/_test/shadow-feedback", nil)
	req.Header.Set("Authorization", "Bearer tok-caller")
	req.Header.Set("X-Org-Id", "acme")
	resp, err := app.Test(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("test trigger failed: err=%v status=%d", err, resp.StatusCode)
	}
	if forwardErr != nil {
		t.Fatalf("ForwardShadowFeedback failed: %v", forwardErr)
	}
	if mismatchErr == nil || !strings.Contains(mismatchErr.Error(), "scope_mismatch") {
		t.Fatalf("expected cross-tenant scope_mismatch error, got: %v", mismatchErr)
	}
	if got.method != http.MethodPost || got.path != FeedbackRoute {
		t.Fatalf("feedback target = %s %s, want POST %s", got.method, got.path, FeedbackRoute)
	}
	var tuple ShadowFeedbackTuple
	if err := json.Unmarshal([]byte(got.body), &tuple); err != nil {
		t.Fatalf("decode forwarded tuple: %v", err)
	}
	if tuple.RouteOverride || tuple.LiveRouteMutated || tuple.LiveModel != "zen5-coder" || tuple.ShadowModel != "zen5-mini" {
		t.Fatalf("unexpected forwarded shadow feedback tuple: %+v", tuple)
	}
}

func TestWorldsPrefixRegisteredInManifest(t *testing.T) {
	found := false
	for _, app := range manifest.Apps {
		if app.Name == "worlds" {
			for _, p := range app.Prefixes {
				if p == "/v1/worlds" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatal("expected /v1/worlds prefix to be registered under manifest.Apps['worlds']")
	}
}
