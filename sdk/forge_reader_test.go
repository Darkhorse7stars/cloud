package cloud

import (
	"crypto/rand"
	"crypto/rsa"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/sdk/oidctest"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

func forgeReaderClaims(org, client string, exp time.Time) idClaims {
	return idClaims{
		Claims: authz.Claims{
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer:    testIssuer,
				Subject:   "admin/" + client,
				Audience:  jwt.ClaimStrings{client},
				ExpiresAt: jwt.NewNumericDate(exp),
				IssuedAt:  jwt.NewNumericDate(time.Now()),
			},
			Owner:             org,
			Organization:      org,
			Name:              client,
			PreferredUsername: client,
			BillingAccount:    "org:" + org,
			Type:              authz.Program,
			Azp:               client,
			TokenType:         "access-token",
		},
	}
}

func TestForgeReaderBoundaryConfinement(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa: %v", err)
	}
	v := newIdentityValidator(testIssuer, jwksServer(t, &key.PublicKey).URL, 0)

	type probe struct {
		org            string
		billingAccount string
		holder         string
	}
	var last probe

	app := zip.New(zip.Config{})
	app.Use(SanitizeIdentity(v))
	ok := func(c *zip.Ctx) error {
		p, _ := principal.Minted(c)
		last = probe{
			org:            c.Org(),
			billingAccount: c.Header(authz.HeaderBillingAccount),
			holder:         p.Holder,
		}
		return c.JSON(http.StatusOK, map[string]string{"org": c.Org()})
	}

	routes := [][2]string{
		// Denied sensitive surfaces
		{http.MethodGet, "/v1/billing/balance"},
		{http.MethodGet, "/v1/billing/usage"},
		{http.MethodPost, "/v1/billing/usage"},
		{http.MethodPost, "/v1/billing/topup"},
		{http.MethodGet, "/v1/ci/runs"},
		{http.MethodGet, "/v1/ci/runners"},
		{http.MethodPost, "/v1/ci/events/run-completed"},
		{http.MethodGet, "/v1/kms/secrets"},
		{http.MethodPost, "/v1/kms/secrets"},
		{http.MethodGet, "/v1/iam/users"},
		{http.MethodGet, "/v1/platform/builds"},
		{http.MethodPost, "/v1/build"},
		{http.MethodGet, "/v1/s3/buckets"},
		{http.MethodPost, "/v1/responses"},
		{http.MethodPost, "/v1/chat/completions"},
		{http.MethodGet, "/v1/models"},
		// Doors (must be refused at the boundary)
		{http.MethodPost, "/mcp"},
		{http.MethodPost, "/.well-known/zip/op/get_billing_balance"},
		{http.MethodPost, "/v1/graphql"},
		// Git writes and non-source endpoints (must be refused)
		{http.MethodPost, "/v1/git/repos"},
		{http.MethodDelete, "/v1/git/repos/:name"},
		{http.MethodPatch, "/v1/git/repos/:name"},
		{http.MethodPost, "/v1/git/repos/:name/push"},
		{http.MethodGet, "/v1/git/keys"},
		{http.MethodGet, "/v1/git/runs"},
		{http.MethodGet, "/v1/git/runners"},
		{http.MethodGet, "/v1/git/repos/:name/targets"},
		{http.MethodPost, "/v1/git/:org/:repo/git-receive-pack"},
		{http.MethodPost, "/v1/git/:org/:project/:repo/git-receive-pack"},
		// Registry write (must be refused)
		{http.MethodPost, "/v1/registry/token"},
		// Legitimate read-only git/artifact endpoints (must be allowed)
		{http.MethodGet, "/v1/git"},
		{http.MethodGet, "/v1/git/repos"},
		{http.MethodGet, "/v1/git/repos/:name"},
		{http.MethodGet, "/v1/git/repos/:name/refs"},
		{http.MethodGet, "/v1/git/repos/:name/tree"},
		{http.MethodGet, "/v1/git/repos/:name/files"},
		{http.MethodGet, "/v1/git/repos/:name/blob"},
		{http.MethodGet, "/v1/git/repos/:name/commits"},
		{http.MethodGet, "/v1/git/repos/:name/readme"},
		{http.MethodGet, "/v1/git/:org/:repo/info/refs"},
		{http.MethodPost, "/v1/git/:org/:repo/git-upload-pack"},
		{http.MethodGet, "/v1/git/:org/:project/:repo/info/refs"},
		{http.MethodPost, "/v1/git/:org/:project/:repo/git-upload-pack"},
		{http.MethodGet, "/v1/registry/status"},
		{http.MethodGet, "/v1/registry/projects"},
		{http.MethodGet, "/v1/registry/images"},
		{http.MethodGet, "/v1/registry/tags"},
		{http.MethodGet, "/v1/registry/packages"},
		{http.MethodGet, "/v1/identity-authority"},
	}
	for _, r := range routes {
		app.Raw(r[0], r[1], ok)
	}

	exp := time.Now().Add(time.Hour)
	hanzoReaderTok := signWith(t, key, forgeReaderClaims("hanzo", "hanzo-forge-reader", exp))
	luxReaderTok := signWith(t, key, forgeReaderClaims("lux", "lux-forge-reader", exp))

	scopedReader := forgeReaderClaims("hanzo", "hanzo-custom-reader", exp)
	scopedReader.Scope = "read:repository read:package"
	scopedReaderTok := signWith(t, key, scopedReader)

	explicitScopeReader := tokenClaims("hanzo-console", "acme", "alice@acme.com", false, exp)
	explicitScopeReader.Scope = "openid forge:reader"
	explicitScopeReaderTok := signWith(t, key, explicitScopeReader)

	normalUser := tokenClaims("hanzo-console", "acme", "alice@acme.com", false, exp)
	normalUser.Scope = "openid profile email"
	normalUserTok := signWith(t, key, normalUser)

	normalUserWithGitRead := tokenClaims("hanzo-console", "acme", "alice@acme.com", false, exp)
	normalUserWithGitRead.Scope = "openid read:repository"
	normalUserWithGitReadTok := signWith(t, key, normalUserWithGitRead)

	normalMachine := machineClaims("hanzo-studio", "hanzo", exp)
	normalMachine.TokenType = "access-token"
	normalMachineTok := signWith(t, key, normalMachine)

	reqStatus := func(tok, method, target string) (int, string) {
		t.Helper()
		last = probe{}
		req := httptest.NewRequest(method, target, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	deniedPaths := [][2]string{
		{http.MethodGet, "/v1/billing/balance"},
		{http.MethodGet, "/v1/BILLING/balance/"},
		{http.MethodGet, "/v1/billing/usage"},
		{http.MethodPost, "/v1/billing/usage"},
		{http.MethodPost, "/v1/billing/topup"},
		{http.MethodGet, "/v1/ci/runs"},
		{http.MethodGet, "/v1/CI/runs/"},
		{http.MethodGet, "/v1/ci/runners"},
		{http.MethodPost, "/v1/ci/events/run-completed"},
		{http.MethodGet, "/v1/kms/secrets"},
		{http.MethodPost, "/v1/kms/secrets"},
		{http.MethodGet, "/v1/iam/users"},
		{http.MethodGet, "/v1/platform/builds"},
		{http.MethodPost, "/v1/build"},
		{http.MethodGet, "/v1/s3/buckets"},
		{http.MethodPost, "/v1/responses"},
		{http.MethodPost, "/v1/chat/completions"},
		{http.MethodGet, "/v1/models"},
		{http.MethodPost, "/mcp"},
		{http.MethodPost, "/.well-known/zip/op/get_billing_balance"},
		{http.MethodPost, "/v1/graphql"},
		{http.MethodPost, "/v1/git/repos"},
		{http.MethodDelete, "/v1/git/repos/cloud"},
		{http.MethodPatch, "/v1/git/repos/cloud"},
		{http.MethodPost, "/v1/git/repos/cloud/push"},
		{http.MethodGet, "/v1/git/keys"},
		{http.MethodGet, "/v1/git/runs"},
		{http.MethodGet, "/v1/git/runners"},
		{http.MethodGet, "/v1/git/repos/cloud/targets"},
		{http.MethodPost, "/v1/git/hanzo/cloud/git-receive-pack"},
		{http.MethodPost, "/v1/git/hanzo/proj/cloud/git-receive-pack"},
		{http.MethodGet, "/v1/git/hanzo/cloud/info/refs?service=git-receive-pack"},
		{http.MethodPost, "/v1/registry/token"},
	}

	for name, tok := range map[string]string{
		"hanzo-forge-reader":   hanzoReaderTok,
		"lux-forge-reader":     luxReaderTok,
		"forge-readonly-scope": scopedReaderTok,
		"explicit-forge-scope": explicitScopeReaderTok,
	} {
		t.Run("denied/"+name, func(t *testing.T) {
			for _, tc := range deniedPaths {
				code, body := reqStatus(tok, tc[0], tc[1])
				if code != http.StatusForbidden {
					t.Errorf("%s %s: got %d (%s), want 403", tc[0], tc[1], code, body)
				}
				if !strings.Contains(body, "forge-reader") {
					t.Errorf("%s %s: refusal body %q should name forge-reader restriction", tc[0], tc[1], body)
				}
			}
		})
	}

	allowedPaths := [][2]string{
		{http.MethodGet, "/v1/git"},
		{http.MethodGet, "/v1/git/repos"},
		{http.MethodGet, "/v1/git/repos/cloud"},
		{http.MethodGet, "/v1/git/repos/cloud/refs"},
		{http.MethodGet, "/v1/git/repos/cloud/tree"},
		{http.MethodGet, "/v1/git/repos/cloud/files"},
		{http.MethodGet, "/v1/git/repos/cloud/blob"},
		{http.MethodGet, "/v1/git/repos/cloud/commits"},
		{http.MethodGet, "/v1/git/repos/cloud/readme"},
		{http.MethodGet, "/v1/git/hanzo/cloud/info/refs"},
		{http.MethodGet, "/v1/git/hanzo/cloud/info/refs?service=git-upload-pack"},
		{http.MethodPost, "/v1/git/hanzo/cloud/git-upload-pack"},
		{http.MethodGet, "/v1/git/hanzo/proj/cloud/info/refs?service=git-upload-pack"},
		{http.MethodPost, "/v1/git/hanzo/proj/cloud/git-upload-pack"},
		{http.MethodGet, "/v1/registry/status"},
		{http.MethodGet, "/v1/registry/projects"},
		{http.MethodGet, "/v1/registry/images"},
		{http.MethodGet, "/v1/registry/tags"},
		{http.MethodGet, "/v1/registry/packages"},
		{http.MethodGet, "/v1/identity-authority"},
	}

	t.Run("allowed/hanzo-forge-reader", func(t *testing.T) {
		for _, tc := range allowedPaths {
			code, body := reqStatus(hanzoReaderTok, tc[0], tc[1])
			if code != http.StatusOK {
				t.Errorf("%s %s: got %d (%s), want 200", tc[0], tc[1], code, body)
			}
			if last.org != "hanzo" {
				t.Errorf("%s %s: minted org = %q, want hanzo", tc[0], tc[1], last.org)
			}
			if last.billingAccount != "" {
				t.Errorf("%s %s: minted X-Billing-Account-Id = %q, want empty for forge-reader", tc[0], tc[1], last.billingAccount)
			}
			if last.holder != "" {
				t.Errorf("%s %s: minted KMS holder = %q, want empty for forge-reader", tc[0], tc[1], last.holder)
			}
		}
	})

	t.Run("no-regression/normal-callers", func(t *testing.T) {
		for name, tok := range map[string]string{
			"normal-user":               normalUserTok,
			"normal-user-with-git-read": normalUserWithGitReadTok,
			"normal-machine":            normalMachineTok,
		} {
			for _, tc := range [][2]string{
				{http.MethodGet, "/v1/billing/balance"},
				{http.MethodGet, "/v1/ci/runs"},
				{http.MethodGet, "/v1/git/repos"},
				{http.MethodPost, "/v1/git/repos"},
			} {
				code, body := reqStatus(tok, tc[0], tc[1])
				if code != http.StatusOK {
					t.Errorf("%s %s %s: got %d (%s), want 200", name, tc[0], tc[1], code, body)
				}
			}
		}
	})
}

func TestForgeReaderTokenIsNeverASession(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa: %v", err)
	}
	jwks := jwksServer(t, &key.PublicKey)
	tv := NewTokenValidator(oidctest.Discovery(testIssuer), oidctest.Client(testIssuer, jwks.URL))

	tok := signWith(t, key, forgeReaderClaims("hanzo", "hanzo-forge-reader", time.Now().Add(time.Hour)))
	if _, err := tv.Validate(tok); err == nil || !strings.Contains(err.Error(), "forge-reader") {
		t.Fatalf("TokenValidator.Validate(forge-reader) = %v, want forge-reader session refusal", err)
	}
}
