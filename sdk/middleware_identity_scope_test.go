package cloud

import (
	"crypto/rand"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// TestScopedMachineJWTEnforcesIAMGrant proves that native Hanzo IAM OAuth2
// `scope` claims on verified JWTs (e.g. a build-reader workload application
// declaring `read:repository read:package`) are enforced by the single Grant
// boundary (claims.admits) without any bespoke client-name check or second auth
// layer:
//   - /v1/billing/balance, /v1/ci/runs, POST /v1/build, /v1/kms/secrets,
//     /v1/iam/users, /v1/admin/overview all return 403 Forbidden;
//   - normal org user/admin tokens (`scope: "openid profile email"` or `""`) and
//     unrestricted machine tokens (`scope: ""`) remain admitted (200 OK).
func TestScopedMachineJWTEnforcesIAMGrant(t *testing.T) {
	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("rsa: %v", err)
	}
	v := newIdentityValidator(testIssuer, jwksServer(t, key.Public().(*mldsa65.PublicKey)).URL, 0)

	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, DisableStartupMessage: true})
	app.Use(SanitizeIdentity(v))
	ok := func(c *zip.Ctx) error {
		org, _ := principal.Org(c)
		return c.JSON(http.StatusOK, map[string]string{"org": org, "user": c.User()})
	}
	routes := []struct{ method, path string }{
		{http.MethodGet, "/v1/billing/balance"},
		{http.MethodPost, "/v1/billing/balance"},
		{http.MethodGet, "/v1/ci/runs"},
		{http.MethodPost, "/v1/build"},
		{http.MethodGet, "/v1/kms/secrets"},
		{http.MethodGet, "/v1/iam/users"},
		{http.MethodGet, "/v1/admin/overview"},
	}
	for _, rt := range routes {
		app.Raw(rt.method, rt.path, ok)
	}

	exp := time.Now().Add(time.Hour)

	// 1. Scoped machine workload token (IAM Application.Scopes = read:repository read:package)
	scoped := machineClaims("hanzo-builder", "hanzo", exp)
	scoped.Scope = "read:repository read:package"
	scopedTok := signWith(t, key, scoped)

	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, rt.path, nil)
		req.Header.Set("Authorization", "Bearer "+scopedTok)
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s %s: %v", rt.method, rt.path, err)
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("scoped machine JWT on %s %s = %d, want 403 Forbidden", rt.method, rt.path, resp.StatusCode)
		}
	}

	// 2. Scoped machine token with read:billing may read billing, never write billing or read ci.
	billingReader := machineClaims("hanzo-billing-reader", "hanzo", exp)
	billingReader.Scope = "read:billing"
	billingTok := signWith(t, key, billingReader)

	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/v1/billing/balance", http.StatusOK},
		{http.MethodPost, "/v1/billing/balance", http.StatusForbidden},
		{http.MethodGet, "/v1/ci/runs", http.StatusForbidden},
		{http.MethodPost, "/v1/build", http.StatusForbidden},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+billingTok)
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		if resp.StatusCode != tc.want {
			t.Errorf("read:billing JWT on %s %s = %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}

	// 3. Normal human user carrying standard OIDC scopes is unaffected.
	human := tokenClaims("hanzo-console", "acme", "alice@acme.test", true, exp)
	human.Scope = "openid profile email"
	humanTok := signWith(t, key, human)
	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, "/v1/billing/balance"},
		{http.MethodGet, "/v1/ci/runs"},
		{http.MethodPost, "/v1/build"},
	} {
		req := httptest.NewRequest(rt.method, rt.path, nil)
		req.Header.Set("Authorization", "Bearer "+humanTok)
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("human %s %s: %v", rt.method, rt.path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("human JWT on %s %s = %d, want 200 OK", rt.method, rt.path, resp.StatusCode)
		}
	}

	// 4. Unrestricted machine JWT (no Application.Scopes) remains admitted.
	svc := machineClaims("hanzo-studio", "hanzo", exp)
	svcTok := signWith(t, key, svc)
	req := httptest.NewRequest(http.MethodGet, "/v1/billing/balance", nil)
	req.Header.Set("Authorization", "Bearer "+svcTok)
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("unrestricted service: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("unrestricted machine JWT on GET /v1/billing/balance = %d, want 200 OK", resp.StatusCode)
	}
}
