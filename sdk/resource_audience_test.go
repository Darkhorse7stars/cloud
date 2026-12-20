package cloud

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// A TOKEN MINTED FOR ANOTHER RESOURCE SERVER IS NOT A CREDENTIAL HERE. IAM makes
// an RFC 8707 resource the token's only audience: the forge's build and client
// tokens are addressed to https://factory.hanzo.ai and are the forge's alone. A token
// addressed to a client by id, which every first-party app presents, is accepted
// as it always was, and so is one minted for this API itself.
func TestATokenForAnotherResourceIsNotACredentialHere(t *testing.T) {
	t.Setenv("CLOUD_DOMAIN", "")
	t.Setenv("CLOUD_BRAND", "")
	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jwksServer(t, key.Public().(*mldsa65.PublicKey))
	v := newIdentityValidator(testIssuer, jwks.URL, 0)
	future := time.Now().Add(time.Hour)
	for aud, ok := range map[string]bool{
		"hanzo-console":                     true,
		"https://api.hanzo.ai":              true,
		"https://api.lux.network":           false, // Lux's own gateway, another server
		"https://git.hanzo.ai":              false,
		"https://factory.hanzo.ai":          false,
		"https://kms.hanzo.ai":              false,
		"http://api.hanzo.ai":               false,
		"https://api.hanzo.ai.evil.example": false,
	} {
		c := tokenClaims(aud, "acme", "joe@acme.io", false, future)
		_, err := v.validate(signWith(t, key, c))
		if (err == nil) != ok {
			t.Errorf("aud %q: err = %v, accepted = %v, want %v", aud, err, err == nil, ok)
		}
	}
	c := tokenClaims("hanzo-console", "acme", "joe@acme.io", false, future)
	c.Audience = jwt.ClaimStrings{"hanzo-console", "https://git.hanzo.ai"}
	if _, err := v.validate(signWith(t, key, c)); err == nil {
		t.Error("a token naming a client and another resource was accepted")
	}
}

// A TOKEN IS ADDRESSED HERE BY WHAT THIS BINARY PUBLISHES, NEVER BY THE REQUEST.
// The resources are the hosts this deployment serves, as the RFC 9728 metadata
// names them: its own API host and, when that is its brand's, the MCP host its
// brand names. Every other resource is another server's: the forge's, another
// brand's API (Lux's and Zoo's are their own gateways), and a developer's local
// MCP server among them.
func TestOnlyAResourceThisBinaryPublishesIsACredentialHere(t *testing.T) {
	t.Setenv("CLOUD_DOMAIN", "")
	t.Setenv("CLOUD_BRAND", "")
	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jwksServer(t, key.Public().(*mldsa65.PublicKey))
	v := newIdentityValidator(testIssuer, jwks.URL, 0)
	for aud, ok := range map[string]bool{
		"https://mcp.hanzo.ai/v1/mcp":        true,
		"https://MCP.hanzo.ai/v1/mcp/":       true,
		"https://api.hanzo.ai/v1/mcp":        true,
		"https://mcp.hanzo.ai":               true,
		"https://api.lux.network/v1/mcp":     false,
		"https://api.zoo.ngo":                false,
		"https://api.hanzo.ai:443/v1/mcp":    true,
		"https://api.hanzo.ai./v1/mcp":       true,
		"https://mcp.lux.network/v1/mcp":     false,
		"https://platform.hanzo.ai/v1/mcp":   false,
		"https://factory.hanzo.ai":           false,
		"https://factory.hanzo.ai/v1/mcp":    false,
		"http://mcp.hanzo.ai/v1/mcp":         false,
		"http://localhost:3000":              false,
		"http://localhost:3000/v1/mcp":       false,
		"https://mcp.hanzo.ai.example":       false,
		"https://mcp.hanzo.ai/v1/mcp?x=1":    false,
		"https://joe@mcp.hanzo.ai/v1/mcp":    false,
		"https://mcp.hanzo.ai/v1/mcp/../git": false,
	} {
		tok := signWith(t, key, tokenClaims(aud, "acme", "joe@acme.io", false, time.Now().Add(time.Hour)))
		if _, err := v.validate(tok); (err == nil) != ok {
			t.Errorf("aud %q: err = %v, want accepted = %v", aud, err, ok)
		}
		// Remembered or not, the answer is the same.
		if _, err := v.admitted(tok); (err == nil) != ok {
			t.Errorf("aud %q remembered: err = %v, want accepted = %v", aud, err, ok)
		}
	}
	// Another deployment answers as its own hosts alone: a local one as its
	// Domain (in the clear only for a name of this machine), a devnet as its own
	// API host and never the brand's production hosts, a Lux deployment as Lux's.
	for _, tc := range []struct {
		brand, domain string
		auds          map[string]bool
	}{
		{"", "localhost:8000", map[string]bool{
			"http://localhost:8000/v1/mcp":  true,
			"http://localhost:3000/v1/mcp":  false,
			"https://localhost:8000/v1/mcp": false,
			"https://api.hanzo.ai/v1/mcp":   false,
			"https://mcp.hanzo.ai/v1/mcp":   false,
		}},
		{"hanzo", "api.devnet.hanzo.ai", map[string]bool{
			"https://api.devnet.hanzo.ai/v1/mcp": true,
			"https://api.hanzo.ai":               false,
			"https://mcp.hanzo.ai/v1/mcp":        false,
		}},
		{"lux", "", map[string]bool{
			"https://api.lux.network/v1/mcp": true,
			"https://api.hanzo.ai":           false,
			"https://mcp.hanzo.ai/v1/mcp":    false,
			"https://mcp.lux.network/v1/mcp": false,
		}},
	} {
		t.Setenv("CLOUD_BRAND", tc.brand)
		t.Setenv("CLOUD_DOMAIN", tc.domain)
		for aud, ok := range tc.auds {
			tok := signWith(t, key, tokenClaims(aud, "acme", "joe@acme.io", false, time.Now().Add(time.Hour)))
			if _, err := v.validate(tok); (err == nil) != ok {
				t.Errorf("CLOUD_BRAND=%q CLOUD_DOMAIN=%q, aud %q: err = %v, want accepted = %v", tc.brand, tc.domain, aud, err, ok)
			}
		}
	}
}

// THE HOST HEADER CHOOSES NOTHING. A caller that reaches :8000 directly (a pod
// on the host network, the NodePort, the Service) sends any Host it likes; a
// forge token replayed with Host: factory.hanzo.ai, or a local MCP server's with
// Host: localhost:3000, is still the other server's and reaches nobody here,
// while a token for the published MCP resource is a credential on any host.
func TestASpoofedHostMakesNoTokenACredential(t *testing.T) {
	t.Setenv("CLOUD_DOMAIN", "")
	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10})
	app.Use(SanitizeIdentity(newIdentityValidator(testIssuer, jwksServer(t, key.Public().(*mldsa65.PublicKey)).URL, 0)))
	app.Use(zip.Handler(func(c *zip.Ctx) error { return c.JSON(http.StatusOK, c.User()) }))
	who := func(host, aud, scope string) string {
		c := tokenClaims(aud, "hanzo", "", false, time.Now().Add(time.Hour))
		c.Subject, c.Scope = "u-ci", scope
		req := httptest.NewRequest(http.MethodGet, "/v1/whoami", nil)
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+signWith(t, key, c))
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var user string
		if err := json.NewDecoder(res.Body).Decode(&user); err != nil {
			t.Fatal(err)
		}
		return user
	}
	for _, tc := range []struct{ host, aud, scope string }{
		{"factory.hanzo.ai", "https://factory.hanzo.ai", "openid"},
		{"factory.hanzo.ai", "https://factory.hanzo.ai", "write:package"},
		{"factory.hanzo.ai", "https://factory.hanzo.ai", "read:repository"},
		{"localhost:3000", "http://localhost:3000/v1/mcp", "openid"},
		{"git.hanzo.ai", "https://git.hanzo.ai", "openid"},
	} {
		if got := who(tc.host, tc.aud, tc.scope); got != "" {
			t.Errorf("Host %s, aud %s, scope %q: reached the handler as %q, want nobody", tc.host, tc.aud, tc.scope, got)
		}
	}
	for _, host := range []string{"mcp.hanzo.ai", "api.hanzo.ai", "factory.hanzo.ai", "10.0.0.5:8000"} {
		if got := who(host, "https://mcp.hanzo.ai/v1/mcp", "openid"); got != "u-ci" {
			t.Errorf("Host %s, the published MCP resource: reached the handler as %q, want u-ci", host, got)
		}
	}
}

// A SCOPE IS READ ONE WAY. openid and the other identity scopes say whom a token
// is about and change nothing it reaches: a token is confined by what else it
// names, with or without them, and one naming nothing else is its principal.
func TestIdentityScopesNeitherWidenNorNarrowAToken(t *testing.T) {
	for _, reach := range []string{"read:repository read:package", "read:repository", "read:project", "model:zen"} {
		bare := &idClaims{Claims: authz.Claims{Scope: reach}}
		with := &idClaims{Claims: authz.Claims{Scope: "openid profile email " + reach + " offline_access"}}
		if isRepoReadScoped(bare) != isRepoReadScoped(with) {
			t.Errorf("%q: read-only repository posture %v alone, %v beside openid", reach, isRepoReadScoped(bare), isRepoReadScoped(with))
		}
		b, berr := reachOf(bare.Scope)
		w, werr := reachOf(with.Scope)
		if berr != nil || werr != nil || !slices.Equal(b, w) {
			t.Errorf("%q: reach %v (%v) alone, %v (%v) beside openid", reach, b, berr, w, werr)
		}
	}
	for _, who := range []string{"", "openid", "openid profile email offline_access"} {
		if g, err := reachOf(who); err != nil || len(g) != 0 {
			t.Errorf("%q reaches %v (%v); a token naming only whom it is about is its principal", who, g, err)
		}
	}
}

// AN UNKNOWN SCOPE IS NO CREDENTIAL HERE. A scope that is neither an identity
// scope nor a reach this API grants (GrantKinds) cannot be honoured, and read as
// nothing it would leave the grant empty, which is the whole principal. So the
// token is refused, alone or beside a reach this API does grant, and the refusal
// is not held against the address: IAM issued the token as it was asked.
func TestAScopeThisAPIDoesNotGrantRefusesTheToken(t *testing.T) {
	t.Setenv("CLOUD_DOMAIN", "")
	for _, scope := range []string{"write:package", "write:admin", "all", "public-only", "write:repository",
		"read:repository write:package", "openid write:package", "api", "read:", "publish", "spend:month:5", "rate:minute:60"} {
		if g, err := reachOf(scope); !errors.Is(err, errScope) {
			t.Errorf("scope %q: reach %v, err %v; want errScope", scope, g, err)
		}
		if repoReadOnlyScopes(scope) {
			t.Errorf("scope %q reads as a read-only repository token", scope)
		}
	}
	for scope, want := range map[string]string{
		"read:repository read:package": "read:repository,read:package",
		"read:user":                    "read:user",
		"openid model:zen5":            "model:zen5",
		"deploy:sync product:deploy":   "deploy:sync,product:deploy",
	} {
		if g, err := reachOf(scope); err != nil || g.String() != want {
			t.Errorf("scope %q: reach %v, err %v; want %s", scope, g, err, want)
		}
	}

	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	v := newIdentityValidator(testIssuer, jwksServer(t, key.Public().(*mldsa65.PublicKey)).URL, 0)
	c := tokenClaims("hanzo-ci", "hanzo", "", false, time.Now().Add(time.Hour))
	c.Scope = "openid write:package"
	tok := signWith(t, key, c)
	if _, err := v.validate(tok); !errors.Is(err, errScope) {
		t.Fatalf("a client-addressed token with scope write:package: err = %v, want errScope", err)
	}
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10})
	app.Use(zip.Handler(func(z *zip.Ctx) error {
		claims, refusal, strike := validatedPrincipal(z, v, "")
		if claims != nil || refusal != nil || strike {
			t.Errorf("unknown scope at the boundary: claims %v, refusal %v, strike %v; want anonymous, unrefused, no strike", claims, refusal, strike)
		}
		return nil
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	if _, err := app.Test(req); err != nil {
		t.Fatal(err)
	}
}

// AN UNKNOWN SCOPE IS ANONYMOUS, NOT SILENT. Its holder is nobody on every call,
// so the boundary says why once per token: the client the token was minted for
// and the scope this API does not grant, and never the token.
func TestARefusedScopeIsLoggedOncePerTokenWithoutTheToken(t *testing.T) {
	t.Setenv("CLOUD_DOMAIN", "")
	var buf bytes.Buffer
	prev := luxlog.Default()
	luxlog.SetDefault(luxlog.NewWriter(&buf))
	t.Cleanup(func() { luxlog.SetDefault(prev) })

	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	v := newIdentityValidator(testIssuer, jwksServer(t, key.Public().(*mldsa65.PublicKey)).URL, 0)
	mint := func(client string) string {
		c := tokenClaims("https://api.hanzo.ai", "hanzo", "", false, time.Now().Add(time.Hour))
		c.Azp = client
		c.Scope = "openid write:package"
		return signWith(t, key, c)
	}
	first, second := mint("hanzo-ci"), mint("lux-ci")
	for range 3 {
		for _, tok := range []string{first, second} {
			if _, err := v.validate(tok); !errors.Is(err, errScope) {
				t.Fatalf("err = %v, want errScope", err)
			}
		}
	}
	out := buf.String()
	if n := strings.Count(out, "scope this API does not grant"); n != 2 {
		t.Errorf("%d lines for two tokens sent three times each, want one per token:\n%s", n, out)
	}
	for _, want := range []string{"hanzo-ci", "lux-ci", "write:package"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log does not name %q:\n%s", want, out)
		}
	}
	for _, tok := range []string{first, second} {
		for _, part := range strings.Split(tok, ".") {
			if strings.Contains(out, part) {
				t.Errorf("the log carries a segment of the token:\n%s", out)
			}
		}
	}
}
