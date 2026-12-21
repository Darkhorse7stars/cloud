package host

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/cloud/apps/gateway/edge"
	"zap-proto.io/zip"
)

func TestEdgeRateLimit_HonorsGatewayChargedHeaderFromTrustedPeerOnly(t *testing.T) {
	pol := staticPol(t, edge.Policy{PerIPRPM: 1, WindowSec: 60})

	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Use(EdgeRateLimit(pol, nil))
	app.Raw(http.MethodGet, "/v1/ping", func(c *zip.Ctx) error {
		return c.JSON(http.StatusOK, map[string]bool{"ok": true})
	})

	// 1. Trusted gateway peer (in-memory test peer 0.0.0.0 is in defaultTrustedProxies)
	// with X-Edge-RateLimit-Charged: 1 MUST NOT be double-charged.
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodGet, "/v1/ping", nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.42")
		req.Header.Set(HeaderEdgeRateLimitCharged, "1")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("trusted gateway req %d: %v", i, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("trusted gateway req %d status = %d, want 200 (must not double-charge)", i, resp.StatusCode)
		}
	}

	// 2. Without the gateway marker, the second request from the same IP hits 429.
	req1 := httptest.NewRequest(http.MethodGet, "/v1/ping", nil)
	req1.Header.Set("X-Forwarded-For", "203.0.113.42")
	resp1, err := app.Test(req1)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("uncharged req1 status = %d, want 200", resp1.StatusCode)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/v1/ping", nil)
	req2.Header.Set("X-Forwarded-For", "203.0.113.42")
	resp2, err := app.Test(req2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("uncharged req2 status = %d, want 429", resp2.StatusCode)
	}
}
