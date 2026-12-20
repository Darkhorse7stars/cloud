package cloud

import (
	"crypto/rand"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// TestRepoReadScopeConfinement verifies that any native IAM token whose
// non-empty `scope` consists exclusively of `read:repository` and/or
// `read:package` is confined to read-only repository/package endpoints, denied
// interactive sessions, and given no KMS holder or billing account — solely by
// standard OAuth scopes, with zero client/subject name matching.
func TestRepoReadScopeConfinement(t *testing.T) {
	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	v := newIdentityValidator(testIssuer, jwksServer(t, key.Public().(*mldsa65.PublicKey)).URL, 0)
	sessions := &TokenValidator{v: v}
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, DisableStartupMessage: true})
	app.Use(SanitizeIdentity(v))
	ok := func(c *zip.Ctx) error {
		p, _ := principal.Minted(c)
		if p.Holder != "" || c.Header(authz.HeaderBillingAccount) != "" {
			t.Error("a repo-read-scoped token acquired a KMS holder or billing account")
		}
		return c.JSON(http.StatusOK, map[string]string{"org": c.Org()})
	}
	for _, path := range []string{
		"/v1/billing/balance", "/v1/ci/runs", "/v1/git/repos", "/v1/registry/images",
		"/v1/registry/future", "/v1/git/runs", "/v1/kms/secrets", "/v1/iam/users",
		"/v1/identity-authority", "/v1/git/acme/repo/info/refs",
	} {
		app.Raw(http.MethodGet, path, ok)
	}
	for _, path := range []string{
		"/mcp", "/v1/graphql", "/v1/git/repos",
		"/v1/git/acme/repo/git-upload-pack", "/v1/git/acme/repo/git-receive-pack",
	} {
		app.Raw(http.MethodPost, path, ok)
	}
	exp := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name, client, scope  string
		git, registry, fetch bool
	}{
		{"repo-and-package", "acme-builder", "read:repository read:package", true, true, true},
		{"repo-only", "acme-ci", "read:repository", true, false, true},
		{"package-only", "acme-ci", "read:package", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := machineClaims(tc.client, "acme", exp)
			claims.Scope = tc.scope
			claims.TokenType = "access-token"
			claims.BillingAccount = "org:acme"
			tok := signWith(t, key, claims)
			if _, err := sessions.Validate(tok); err == nil {
				t.Error("repo-read-scoped token admitted as an interactive session")
			}
			for _, r := range []struct {
				method, path string
				allowed      bool
			}{
				{"GET", "/v1/billing/balance", false}, {"GET", "/v1/ci/runs", false},
				{"GET", "/v1/kms/secrets", false}, {"GET", "/v1/iam/users", false},
				{"GET", "/v1/git/runs", false}, {"GET", "/v1/registry/future", false},
				{"POST", "/mcp", false}, {"POST", "/v1/graphql", false},
				{"POST", "/v1/git/repos", false}, {"POST", "/v1/git/acme/repo/git-receive-pack", false},
				{"GET", "/v1/identity-authority", true},
				{"GET", "/v1/git/repos", tc.git},
				{"GET", "/v1/git/acme/repo/info/refs", tc.git},
				{"GET", "/v1/registry/images", tc.registry},
				{"POST", "/v1/git/acme/repo/git-upload-pack", tc.fetch},
			} {
				want := http.StatusForbidden
				if r.allowed {
					want = http.StatusOK
				}
				if got, _ := send(t, app, r.method, r.path, tok); got != want {
					t.Errorf("%s %s got %d, want %d", r.method, r.path, got, want)
				}
			}
		})
	}
}
