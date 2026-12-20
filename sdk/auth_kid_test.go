package cloud

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
)

// A token is verified by the KEY IT NAMED, or not at all — asserted through cloud's
// own boundary, because this is the boundary that runs in front of production.
//
// cloud used to hold its own key selection, and it fell back: after the kid-matched
// key failed it looped over every RSA signing key in the JWKS and accepted the first
// that verified. So a token naming cert-hanzo was accepted on a signature from
// cert-lux, and a token naming NO key was accepted on any of them.
//
// It was not exploitable by a tenant: IAM publishes only certs owned by a reserved
// platform org (isSigningCert → store.IsSigningCertOwner), so a customer cannot get a
// key into the set to sign with. What the fallback cost is the INVARIANT, and with
// the invariant gone any future widening of what reaches the JWKS becomes an
// impersonation path silently.
func TestTokenIsVerifiedByTheKeyItNamed(t *testing.T) {
	_, named, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	// Two PLATFORM keys, both legitimately published — which is the real shape: key
	// rotation is additive and each brand has its own cert.
	jwk := func(kid string, pub *mldsa65.PublicKey) map[string]any {
		return map[string]any{
			"kty": "MLDSA", "kid": kid, "use": "sig", "alg": authz.AlgMLDSA65,
			"x": base64.RawURLEncoding.EncodeToString(pub.Bytes()),
		}
	}
	body, _ := json.Marshal(map[string]any{"keys": []map[string]any{
		jwk("cert-hanzo", named.Public().(*mldsa65.PublicKey)),
		jwk("cert-lux", other.Public().(*mldsa65.PublicKey)),
	}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	v := newIdentityValidator(testIssuer, srv.URL, 0)

	sign := func(key *mldsa65.PrivateKey, kid string) string {
		t.Helper()
		c := tokenClaims("hanzo-console", "acme", "", false, time.Now().Add(time.Hour))
		tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, c.Claims)
		if kid != "" {
			tok.Header["kid"] = kid
		}
		raw, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	if _, err := v.validate(sign(named, "cert-hanzo")); err != nil {
		t.Fatalf("a token signed by the key it named was refused: %v", err)
	}
	if _, err := v.validate(sign(other, "cert-hanzo")); err == nil {
		t.Error("SECURITY: a token naming cert-hanzo verified against a DIFFERENT published key")
	}
	if _, err := v.validate(sign(named, "")); err == nil {
		t.Error("SECURITY: a token naming NO key verified against the set")
	}
}
