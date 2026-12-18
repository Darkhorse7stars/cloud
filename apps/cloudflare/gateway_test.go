package cloudflare

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestAIGatewayListAndGet(t *testing.T) {
	rec := &capture{}
	app := harness(t, map[string]string{"acme": "tok-acme"}, rec, func(p string) (int, string) {
		switch {
		case strings.HasSuffix(p, "/ai-gateway/gateways"):
			return 200, `{"success":true,"errors":[],"result":[{"id":"prod-llm","collect_logs":true}]}`
		case strings.HasSuffix(p, "/ai-gateway/gateways/prod-llm"):
			return 200, `{"success":true,"errors":[],"result":{"id":"prod-llm","cache_ttl":300,"collect_logs":true}}`
		}
		return 0, ""
	})

	// List — any org member may read, pagination & search forwarded.
	code, body, hdr := doReq(t, app, http.MethodGet, "/v1/cloudflare/ai-gateway?page=2&per_page=10&search=prod", "u1", "acme", false, "")
	if code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", code, body)
	}
	if hdr.Get(actingOrgHeader) != "acme" {
		t.Fatalf("acting org header = %q, want acme", hdr.Get(actingOrgHeader))
	}
	r, ok := rec.find("/accounts/" + testAccountID + "/ai-gateway/gateways")
	if !ok {
		t.Fatalf("list did not reach Cloudflare: %+v", rec.reqs)
	}
	if r.auth != "Bearer tok-acme" {
		t.Fatalf("auth = %q, want Bearer tok-acme", r.auth)
	}
	if !strings.Contains(r.query, "page=2") || !strings.Contains(r.query, "per_page=10") || !strings.Contains(r.query, "search=prod") {
		t.Fatalf("forwarded query = %q", r.query)
	}
	if !strings.Contains(body, `"prod-llm"`) {
		t.Fatalf("list body = %s", body)
	}

	// Get one gateway.
	code, body = do(t, app, http.MethodGet, "/v1/cloudflare/ai-gateway/prod-llm", "u1", "acme", "")
	if code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", code, body)
	}
	if !strings.Contains(body, `"cache_ttl":300`) {
		t.Fatalf("get body = %s", body)
	}
}

func TestAIGatewayCreateAndDeleteRequireAdmin(t *testing.T) {
	rec := &capture{}
	app := harness(t, map[string]string{"acme": "tok-acme"}, rec, nil)

	// Non-admin member is refused 403 before touching Cloudflare.
	code, body, _ := doReq(t, app, http.MethodPost, "/v1/cloudflare/ai-gateway", "u1", "acme", false, `{"id":"prod-llm","collect_logs":true}`)
	if code != http.StatusForbidden {
		t.Fatalf("member create = %d, want 403; body=%s", code, body)
	}
	code, body, _ = doReq(t, app, http.MethodDelete, "/v1/cloudflare/ai-gateway/prod-llm", "u1", "acme", false, "")
	if code != http.StatusForbidden {
		t.Fatalf("member delete = %d, want 403; body=%s", code, body)
	}
	if len(rec.reqs) != 0 {
		t.Fatalf("non-admin mutations reached Cloudflare (%d requests)", len(rec.reqs))
	}

	// Org admin creates gateway with extra Cloudflare options preserved verbatim.
	payload := `{"id":"prod-llm","cache_invalidate_on_update":true,"cache_ttl":300,"collect_logs":true,"rate_limiting_interval":60,"rate_limiting_limit":100,"rate_limiting_technique":"sliding","authentication":true,"log_management":1000}`
	code, body, _ = doReq(t, app, http.MethodPost, "/v1/cloudflare/ai-gateway", "u1", "acme", true, payload)
	if code != http.StatusOK {
		t.Fatalf("admin create = %d, want 200; body=%s", code, body)
	}
	r, ok := rec.find("/accounts/" + testAccountID + "/ai-gateway/gateways")
	if !ok || r.method != http.MethodPost {
		t.Fatalf("create did not reach Cloudflare: %+v", rec.reqs)
	}
	var sent map[string]any
	if err := json.Unmarshal(r.body, &sent); err != nil {
		t.Fatalf("unmarshal forwarded body: %v (%s)", err, r.body)
	}
	if sent["id"] != "prod-llm" || sent["collect_logs"] != true || sent["log_management"] != float64(1000) {
		t.Fatalf("forwarded body lost fields: %v", sent)
	}

	// Org admin deletes gateway addressed strictly from URL.
	code, body, _ = doReq(t, app, http.MethodDelete, "/v1/cloudflare/ai-gateway/prod-llm", "u1", "acme", true, `{"id":"decoy"}`)
	if code != http.StatusOK {
		t.Fatalf("admin delete = %d, want 200; body=%s", code, body)
	}
	if _, ok := rec.find("/ai-gateway/gateways/decoy"); ok {
		t.Fatal("delete body redirected target away from URL")
	}
	del, ok := rec.find("/accounts/" + testAccountID + "/ai-gateway/gateways/prod-llm")
	if !ok || del.method != http.MethodDelete {
		t.Fatalf("delete did not reach Cloudflare: %+v", rec.reqs)
	}
}

func TestAIGatewayRejectsInvalidIDsBeforeCloudflare(t *testing.T) {
	rec := &capture{}
	app := harness(t, map[string]string{"acme": "tok-acme"}, rec, nil)

	for _, bad := range []string{"", "   ", "-leading", "bad.dot", "has space", strings.Repeat("a", 65)} {
		code, _, _ := doReq(t, app, http.MethodPost, "/v1/cloudflare/ai-gateway", "u1", "acme", true, `{"id":`+quote(bad)+`}`)
		if code != http.StatusBadRequest {
			t.Errorf("create id=%q status=%d, want 400", bad, code)
		}
	}
	for _, bad := range []string{"bad.dot", "-leading", strings.Repeat("a", 65)} {
		code, _ := do(t, app, http.MethodGet, "/v1/cloudflare/ai-gateway/"+bad, "u1", "acme", "")
		if code != http.StatusBadRequest {
			t.Errorf("get id=%q status=%d, want 400", bad, code)
		}
		code, _, _ = doReq(t, app, http.MethodDelete, "/v1/cloudflare/ai-gateway/"+bad, "u1", "acme", true, "")
		if code != http.StatusBadRequest {
			t.Errorf("delete id=%q status=%d, want 400", bad, code)
		}
	}
	if len(rec.reqs) != 0 {
		t.Fatalf("invalid gateway ids reached Cloudflare (%d requests)", len(rec.reqs))
	}
}

func TestAIGatewayTenantIsolationAndUpstreamErrors(t *testing.T) {
	rec := &capture{}
	app := harness(t, map[string]string{"orga": "tok-A", "orgb": "tok-B"}, rec, func(p string) (int, string) {
		if strings.HasSuffix(p, "/ai-gateway/gateways/missing") {
			return http.StatusNotFound, `{"success":false,"errors":[{"code":7003,"message":"gateway not found"}]}`
		}
		return 0, ""
	})

	// Unauthenticated -> 401.
	if code, _ := do(t, app, http.MethodGet, "/v1/cloudflare/ai-gateway", "", "orga", ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthed = %d, want 401", code)
	}
	// Unconnected org -> 503.
	if code, _ := do(t, app, http.MethodGet, "/v1/cloudflare/ai-gateway", "ux", "stranger", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("unconnected = %d, want 503", code)
	}
	// Upstream 404 propagated as 404.
	if code, body := do(t, app, http.MethodGet, "/v1/cloudflare/ai-gateway/missing", "ua", "orga", ""); code != http.StatusNotFound || strings.Contains(body, "tok-A") {
		t.Fatalf("upstream 404 = %d body=%s", code, body)
	}
	// Each org uses only its own token.
	rec.reqs = nil
	if code, _ := do(t, app, http.MethodGet, "/v1/cloudflare/ai-gateway", "ub", "orgb", ""); code != http.StatusOK {
		t.Fatalf("orgb list = %d, want 200", code)
	}
	r, ok := rec.find("/ai-gateway/gateways")
	if !ok || r.auth != "Bearer tok-B" {
		t.Fatalf("orgb used %q, want Bearer tok-B", r.auth)
	}
}
