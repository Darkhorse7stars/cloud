package provider

// key_actions_test.go proves the declarative keySpec connectors are real in
// both invocation surfaces: an ActionFor/run action and script.Run (the plane's
// POST /v1/auto/provider/:id/run).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hanzoai/cloud/script"
)

func TestAPIKeyConnectorsAreRunnableAndShopifyExecutes(t *testing.T) {
	withPieces()
	var hasShopify, hasGitHub bool
	for _, p := range WithActions() {
		if p.ID == "shopify" {
			hasShopify = true
		}
		if p.ID == "github" {
			hasGitHub = true
		}
	}
	if !hasShopify {
		t.Fatal("shopify api_key connector must be runnable via WithActions()")
	}
	if hasGitHub {
		t.Fatal("github must remain excluded from WithActions()")
	}
	if !script.Has("shopify") {
		t.Fatal("script.Has(shopify) = false, want true so POST /v1/auto/provider/shopify/run works")
	}
	// Every keySpec connector is runnable through the native runner and offers
	// the generic request in the action registry.
	attached := 0
	for id := range keySpecs {
		if !script.Has(id) {
			t.Errorf("script.Has(%q) = false for a keySpec connector", id)
		}
		if _, ok := registry[id]; !ok {
			continue
		}
		if _, _, err := ActionFor(id, "api_request"); err != nil {
			t.Errorf("ActionFor(%q, api_request): %v", id, err)
		}
		attached++
	}
	if attached < 20 {
		t.Fatalf("only %d keySpec connectors received native actions", attached)
	}

	var gotHeader, gotHeaderShopify, gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("Authorization")
		gotHeaderShopify = r.Header.Get("X-Shopify-Access-Token")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"orders": []map[string]any{{"id": 1001, "name": "#1001"}},
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("NOTION_API_BASE", srv.URL)
	t.Setenv("SHOPIFY_API_BASE", srv.URL)

	// 1. Execute via ActionFor (flows / MCP tool path). Notion has no native
	// actions of its own in this repo, so the generic api_request is its action.
	_, act, err := ActionFor("notion", "api_request")
	if err != nil {
		t.Fatalf("ActionFor(notion, api_request): %v", err)
	}
	res, err := act.Run(context.Background(), RunContext{
		Org:   "carbondistrict",
		Input: map[string]any{"method": "GET", "path": "/v1/users/me", "query": map[string]any{"limit": 10}},
		Token: func(slot string) ([]byte, error) {
			if slot != apiKeySecret {
				t.Fatalf("unexpected secret slot %q", slot)
			}
			return []byte("secret_notion_token_123456"), nil
		},
	})
	if err != nil {
		t.Fatalf("notion api_request action failed: %v", err)
	}
	if gotHeader != "Bearer secret_notion_token_123456" {
		t.Fatalf("Authorization = %q", gotHeader)
	}
	if gotPath != "/v1/users/me" || !strings.Contains(gotQuery, "limit=10") {
		t.Fatalf("unexpected request: path=%q query=%q", gotPath, gotQuery)
	}
	m, ok := res.(map[string]any)
	if !ok || m["status"] != 200 {
		t.Fatalf("unexpected result: %#v", res)
	}

	// 2. Execute via script.Run (POST /v1/auto/provider/shopify/run path).
	gotHeaderShopify, gotPath = "", ""
	out, err := script.Run(context.Background(), "carbondistrict", "shopify", "api_request", map[string]any{
		"adminToken": "shpat_runner_token_999999",
		"shopName":   "9gcfuk-u1.myshopify.com",
	}, map[string]any{
		"method": "GET",
		"path":   "/admin/api/2024-10/orders.json",
		"query":  map[string]any{"status": "any"},
	})
	if err != nil {
		t.Fatalf("script.Run(shopify, api_request): %v", err)
	}
	if gotHeaderShopify != "shpat_runner_token_999999" || gotPath != "/admin/api/2024-10/orders.json" {
		t.Fatalf("script.Run header=%q path=%q", gotHeaderShopify, gotPath)
	}
	if out == nil {
		t.Fatal("script.Run returned nil output")
	}

	// 3. Reject SSRF / absolute URL / path traversal.
	for _, bad := range []string{"https://evil.example/steal", "//evil.example/steal", "/admin/../secret"} {
		if _, err := script.Run(context.Background(), "carbondistrict", "shopify", "api_request", "shpat_tok_1234567890", map[string]any{"path": bad}); err == nil {
			t.Fatalf("expected error for unsafe path %q", bad)
		}
	}
}
