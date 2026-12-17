package cloud

import (
	"crypto/rand"
	"crypto/rsa"
	"slices"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
)

// A TOKEN MINTED FOR ANOTHER RESOURCE SERVER IS NOT A CREDENTIAL HERE. IAM makes
// an RFC 8707 resource the token's only audience: the forge's build and client
// tokens are addressed to https://factory.hanzo.ai and are the forge's alone. A token
// addressed to a client by id, which every first-party app presents, is accepted
// as it always was, and so is one minted for this API itself.
func TestATokenForAnotherResourceIsNotACredentialHere(t *testing.T) {
	t.Setenv("CLOUD_DOMAIN", "")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jwksServer(t, &key.PublicKey)
	v := newIdentityValidator(testIssuer, jwks.URL, 0)
	future := time.Now().Add(time.Hour)
	for aud, ok := range map[string]bool{
		"hanzo-console":                     true,
		"https://api.hanzo.ai":              true,
		"https://api.lux.network":           true,
		"https://git.hanzo.ai":              false,
		"https://factory.hanzo.ai":          false,
		"https://kms.hanzo.ai":              false,
		"http://api.hanzo.ai":               false,
		"https://api.hanzo.ai.evil.example": false,
	} {
		c := tokenClaims(aud, "acme", "joe@acme.io", false, future)
		_, err := v.validate(signWith(t, key, c), "")
		if (err == nil) != ok {
			t.Errorf("aud %q: err = %v, accepted = %v, want %v", aud, err, err == nil, ok)
		}
	}
	c := tokenClaims("hanzo-console", "acme", "joe@acme.io", false, future)
	c.Audience = jwt.ClaimStrings{"hanzo-console", "https://git.hanzo.ai"}
	if _, err := v.validate(signWith(t, key, c), ""); err == nil {
		t.Error("a token naming a client and another resource was accepted")
	}
}

// A token addressed to the resource this binary publishes on a host (RFC 9728:
// https://mcp.hanzo.ai/v1/mcp on mcp.hanzo.ai) is a credential on that host,
// whether it verifies there first or was remembered verified on another, and on
// no other host than that one and the API's own.
func TestATokenForTheDoorItReachedIsACredentialThereOnly(t *testing.T) {
	t.Setenv("CLOUD_DOMAIN", "")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jwksServer(t, &key.PublicKey)
	v := newIdentityValidator(testIssuer, jwks.URL, 0)
	mcp := signWith(t, key, tokenClaims("https://mcp.hanzo.ai/v1/mcp", "acme", "joe@acme.io", false, time.Now().Add(time.Hour)))
	for origin, ok := range map[string]bool{
		"https://mcp.hanzo.ai":         true,
		"https://MCP.hanzo.ai":         true,
		"https://api.hanzo.ai":         false,
		"https://factory.hanzo.ai":     false,
		"http://mcp.hanzo.ai":          false,
		"https://mcp.hanzo.ai.example": false,
		"":                             false,
	} {
		if _, err := v.admitted(mcp, origin); (err == nil) != ok {
			t.Errorf("reached %q: err = %v, want accepted = %v", origin, err, ok)
		}
	}
	if _, err := v.admitted(mcp, "https://mcp.hanzo.ai"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.admitted(mcp, "https://api.hanzo.ai"); err == nil {
		t.Error("a token remembered verified on mcp.hanzo.ai was a credential on api.hanzo.ai")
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
		if !slices.Equal(reachOf(bare.Scope).Reach(), reachOf(with.Scope).Reach()) {
			t.Errorf("%q: reach %v alone, %v beside openid", reach, reachOf(bare.Scope).Reach(), reachOf(with.Scope).Reach())
		}
	}
	for _, who := range []string{"", "openid", "openid profile email offline_access"} {
		if g := reachOf(who); len(g) != 0 {
			t.Errorf("%q reaches %v; a token naming only whom it is about is its principal", who, g)
		}
	}
}
