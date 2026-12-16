package cloud

import (
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// The same signed workload can arrive from an older issuer, a newly scoped
// application, or a registration whose scopes were accidentally broadened.
// Neither its identity nor an OAuth grant may expand the other.
func TestReaderScopeTransition(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	v := newIdentityValidator(testIssuer, jwksServer(t, &key.PublicKey).URL, 0)
	sessions := &TokenValidator{v: v}
	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Use(SanitizeIdentity(v))
	ok := func(c *zip.Ctx) error {
		p, _ := principal.Minted(c)
		if p.Holder != "" || c.Header(authz.HeaderBillingAccount) != "" {
			t.Error("a reader acquired a KMS holder or billing account")
		}
		return c.JSON(http.StatusOK, map[string]string{"org": c.Org()})
	}
	for _, path := range []string{"/v1/billing/balance", "/v1/ci/runs", "/v1/git/repos", "/v1/registry/images", "/v1/registry/future", "/v1/git/runs", "/v1/kms/secrets", "/v1/iam/users"} {
		app.Raw(http.MethodGet, path, ok)
	}
	for _, path := range []string{"/mcp", "/v1/graphql", "/v1/git/repos", "/v1/git/acme/repo/git-upload-pack", "/v1/git/acme/repo/git-receive-pack"} {
		app.Raw(http.MethodPost, path, ok)
	}
	exp := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name, scope          string
		git, registry, fetch bool
	}{
		{"legacy", "", true, true, true},
		{"native", "read:repository read:package", false, false, false},
		{"repo-only", "read:repository", false, false, false},
		{"registry-only", "read:registry", false, true, false},
		{"git-only", "read:git", true, false, false},
		{"unrelated", "read:billing", false, false, false},
		{"broad-read", "read:*", true, true, false},
		{"broadened", "product:*", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := machineClaims("acme-forge-reader", "acme", exp)
			claims.Scope = tc.scope
			claims.TokenType = "access-token"
			claims.BillingAccount = "org:acme"
			tok := signWith(t, key, claims)
			if _, err := sessions.Validate(tok); err == nil {
				t.Error("workload admitted as an interactive session")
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
				{"GET", "/v1/git/repos", tc.git}, {"GET", "/v1/registry/images", tc.registry},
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
