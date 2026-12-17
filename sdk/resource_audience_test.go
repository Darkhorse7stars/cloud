package cloud

import (
	"crypto/rand"
	"crypto/rsa"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// A TOKEN MINTED FOR ANOTHER RESOURCE SERVER IS NOT A CREDENTIAL HERE. IAM makes
// an RFC 8707 resource the token's only audience: the forge's build and client
// tokens are addressed to https://git.hanzo.ai and are the forge's alone. A token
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
