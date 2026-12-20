package cloud

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
)

// TestPurePQDefaultAndLegacyOptIn proves the strict pure post-quantum default
// across both TokenValidator and BoundaryOf:
//  1. Default TokenValidator and BoundaryOf verify real MLDSA65 tokens against
//     an {"kty":"MLDSA","alg":"MLDSA65","x":...} JWKS endpoint and reject
//     classical RS256 and ES256 tokens fail-closed.
//  2. Explicit opt-in (authz.WithLegacyClassicalCrypto /
//     Config.AllowLegacyClassicalCrypto) consciously admits RS256 and ES256
//     alongside MLDSA65.
func TestPurePQDefaultAndLegacyOptIn(t *testing.T) {
	pqPub, pqPriv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("mldsa65 keygen: %v", err)
	}
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa keygen: %v", err)
	}
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa keygen: %v", err)
	}

	b64u := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{"keys": []map[string]any{
		{
			"kty": "MLDSA", "alg": authz.AlgMLDSA65, "kid": "cert-hanzo-mldsa65", "use": "sig",
			"x": b64u(pqPub.Bytes()),
		},
		{
			"kty": "RSA", "alg": "RS256", "kid": "cert-hanzo-rsa", "use": "sig",
			"n": b64u(rsaPriv.N.Bytes()), "e": b64u(big.NewInt(int64(rsaPriv.E)).Bytes()),
		},
		{
			"kty": "EC", "alg": "ES256", "kid": "cert-hanzo-ec", "use": "sig", "crv": "P-256",
			"x": b64u(ecPriv.X.Bytes()), "y": b64u(ecPriv.Y.Bytes()),
		},
	}})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(jwksSrv.Close)

	const iss = "https://pq.test.iam"
	sign := func(method jwt.SigningMethod, key any, kid string) string {
		t.Helper()
		c := tokenClaims("hanzo-console", "acme", "alice@acme.io", false, time.Now().Add(time.Hour))
		c.Issuer = iss
		c.PreferredUsername = "alice"
		c.TokenType = "access-token"
		tok := jwt.NewWithClaims(method, c.Claims)
		tok.Header["kid"] = kid
		raw, err := tok.SignedString(key)
		if err != nil {
			t.Fatalf("sign %s: %v", method.Alg(), err)
		}
		return raw
	}

	pqTok := sign(authz.SigningMethodMLDSA65, pqPriv, "cert-hanzo-mldsa65")
	rsaTok := sign(jwt.SigningMethodRS256, rsaPriv, "cert-hanzo-rsa")
	ecTok := sign(jwt.SigningMethodES256, ecPriv, "cert-hanzo-ec")

	client := fakeClient(iss, jwksSrv.URL)

	// 1. Default TokenValidator: Pure-PQ ONLY.
	pqTV := NewTokenValidator(iss+WellKnown, client)
	id, err := pqTV.Validate(pqTok)
	if err != nil {
		t.Fatalf("default TokenValidator rejected MLDSA65 token: %v", err)
	}
	if id.Home() != "acme" || id.Username != "alice" || id.Issuer != iss {
		t.Fatalf("unexpected verified identity: %+v", id)
	}
	if _, err := pqTV.Validate(rsaTok); err == nil {
		t.Fatal("default TokenValidator accepted legacy RS256 token")
	}
	if _, err := pqTV.Validate(ecTok); err == nil {
		t.Fatal("default TokenValidator accepted legacy ES256 token")
	}

	// 2. Default BoundaryOf: Pure-PQ ONLY.
	pqBoundary := BoundaryOf(&Config{Discovery: iss + WellKnown, DiscoveryClient: client})
	if _, err := pqBoundary.validate(pqTok); err != nil {
		t.Fatalf("default BoundaryOf rejected MLDSA65 token: %v", err)
	}
	if _, err := pqBoundary.validate(rsaTok); err == nil {
		t.Fatal("default BoundaryOf accepted legacy RS256 token")
	}
	if _, err := pqBoundary.validate(ecTok); err == nil {
		t.Fatal("default BoundaryOf accepted legacy ES256 token")
	}

	// 3. Explicit legacy opt-in on TokenValidator.
	legacyTV := NewTokenValidator(iss+WellKnown, client, authz.WithLegacyClassicalCrypto())
	for name, tok := range map[string]string{"MLDSA65": pqTok, "RS256": rsaTok, "ES256": ecTok} {
		if _, err := legacyTV.Validate(tok); err != nil {
			t.Errorf("legacy opt-in TokenValidator rejected %s token: %v", name, err)
		}
	}

	// 4. Explicit legacy opt-in on BoundaryOf via Config.AllowLegacyClassicalCrypto.
	legacyBoundary := BoundaryOf(&Config{
		Discovery:                  iss + WellKnown,
		DiscoveryClient:            client,
		AllowLegacyClassicalCrypto: true,
	})
	for name, tok := range map[string]string{"MLDSA65": pqTok, "RS256": rsaTok, "ES256": ecTok} {
		if _, err := legacyBoundary.validate(tok); err != nil {
			t.Errorf("legacy opt-in BoundaryOf rejected %s token: %v", name, err)
		}
	}
}
