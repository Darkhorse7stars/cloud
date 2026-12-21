package iam

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lux.network/crypto/pq/mldsa/mldsa65"
)

func writeTempMLDSA65Key(t *testing.T, dir, kid string) *mldsa65.PublicKey {
	t.Helper()
	pub, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("mldsa65.GenerateKey: %v", err)
	}
	raw, err := priv.MarshalBinary()
	if err != nil {
		t.Fatalf("priv.MarshalBinary: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "MLDSA65 PRIVATE KEY",
		Bytes: raw,
	})
	if err := os.WriteFile(filepath.Join(dir, kid), pemBytes, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return pub
}

func closedLocalURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "http://" + addr
}

// TestMachineSelfMintsMLDSA65WhenIAMUnreachable proves that during cold boot
// when IAM_URL (http://cloud:8000) returns connection refused (0 remote servers
// listening), Machine() mints a valid Pure-PQ MLDSA65 JWT in-process using the
// mounted cert-hanzo-mldsa65 signing key whose signature verifies against the
// matching public JWK.
func TestMachineSelfMintsMLDSA65WhenIAMUnreachable(t *testing.T) {
	keysDir := t.TempDir()
	pub := writeTempMLDSA65Key(t, keysDir, "cert-hanzo-mldsa65")

	t.Setenv("IAM_URL", closedLocalURL(t))
	t.Setenv("CLOUD_IAM_ISSUER", "https://hanzo.ai")
	t.Setenv("IAM_CLIENT_ID", "hanzo-cloud")
	t.Setenv("IAM_CLIENT_SECRET", "cold-start-secret")
	t.Setenv("IAM_ORG", "hanzo")
	t.Setenv("IAM_SIGNING_KEYS", keysDir)

	src := Machine()
	if src == nil {
		t.Fatal("Machine() returned nil")
	}
	tok, err := src.Token()
	if err != nil {
		t.Fatalf("Machine().Token() failed when IAM unreachable: %v", err)
	}
	if tok == nil || tok.AccessToken == "" {
		t.Fatal("Machine().Token() returned empty token")
	}
	if ttl := time.Until(tok.Expiry); ttl <= 4*time.Minute || ttl > 5*time.Minute+5*time.Second {
		t.Fatalf("self-minted token TTL = %v; want ~5m", ttl)
	}

	parts := strings.Split(tok.AccessToken, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d parts; want 3", len(parts))
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	var hdr selfMintHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal header: %v", err)
	}
	if hdr.Alg != "MLDSA65" || hdr.Kid != "cert-hanzo-mldsa65" || hdr.Typ != "JWT" {
		t.Fatalf("header = %+v; want alg=MLDSA65 kid=cert-hanzo-mldsa65 typ=JWT", hdr)
	}

	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode claims: %v", err)
	}
	var claims selfMintClaims
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	if claims.Issuer != "https://hanzo.ai" {
		t.Fatalf("iss = %q; want https://hanzo.ai", claims.Issuer)
	}
	if claims.Subject != "admin/hanzo-cloud" {
		t.Fatalf("sub = %q; want admin/hanzo-cloud", claims.Subject)
	}
	if claims.Owner != "hanzo" || claims.Organization != "hanzo" {
		t.Fatalf("owner/org = %q/%q; want hanzo/hanzo", claims.Owner, claims.Organization)
	}
	if claims.Scope != MachineScope || claims.Azp != "hanzo-cloud" || claims.Type != "program" {
		t.Fatalf("scope/azp/type = %q/%q/%q", claims.Scope, claims.Azp, claims.Type)
	}
	if len(claims.Audience) != 1 || claims.Audience[0] != "hanzo-cloud" {
		t.Fatalf("aud = %v; want [hanzo-cloud]", claims.Audience)
	}

	// Reconstruct the public key from its published JWK representation
	// {"kty":"MLDSA","alg":"MLDSA65","kid":"cert-hanzo-mldsa65","x":...}
	// and verify the MLDSA65 signature.
	jwkJSON, err := json.Marshal(map[string]any{
		"kty": "MLDSA",
		"alg": "MLDSA65",
		"use": "sig",
		"kid": "cert-hanzo-mldsa65",
		"x":   base64.RawURLEncoding.EncodeToString(pub.Bytes()),
	})
	if err != nil {
		t.Fatalf("marshal JWK: %v", err)
	}
	var jwk struct {
		Kty string `json:"kty"`
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		X   string `json:"x"`
	}
	if err := json.Unmarshal(jwkJSON, &jwk); err != nil {
		t.Fatalf("unmarshal JWK: %v", err)
	}
	pubRaw, err := base64.RawURLEncoding.DecodeString(jwk.X)
	if err != nil {
		t.Fatalf("decode JWK x: %v", err)
	}
	jwkPub := new(mldsa65.PublicKey)
	if err := jwkPub.UnmarshalBinary(pubRaw); err != nil {
		t.Fatalf("unmarshal JWK MLDSA65 public key: %v", err)
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	signingInput := parts[0] + "." + parts[1]
	if !mldsa65.Verify(jwkPub, []byte(signingInput), nil, sig) {
		t.Fatal("MLDSA65 JWT signature failed verification against public JWK")
	}
}

// TestMachineFailsClosedWithoutSigningKeys proves workloads that do not mount
// IAM_SIGNING_KEYS still fail closed when IAM_URL is unreachable.
func TestMachineFailsClosedWithoutSigningKeys(t *testing.T) {
	t.Setenv("IAM_URL", closedLocalURL(t))
	t.Setenv("IAM_CLIENT_ID", "hanzo-cloud")
	t.Setenv("IAM_CLIENT_SECRET", "s")
	t.Setenv("IAM_SIGNING_KEYS", "")

	src := Machine()
	if src == nil {
		t.Fatal("Machine() returned nil")
	}
	if _, err := src.Token(); err == nil {
		t.Fatal("expected error when IAM is unreachable and IAM_SIGNING_KEYS is unset")
	}
}

// TestMachinePrefersLiveIAMOverSelfMint proves that once IAM is reachable on
// /v1/iam/oauth/token, Machine() uses the live IAM endpoint rather than
// self-minting.
func TestMachinePrefersLiveIAMOverSelfMint(t *testing.T) {
	keysDir := t.TempDir()
	_ = writeTempMLDSA65Key(t, keysDir, "cert-hanzo-mldsa65")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "live-iam-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"scope":        MachineScope,
		})
	}))
	defer srv.Close()

	t.Setenv("IAM_URL", srv.URL)
	t.Setenv("IAM_CLIENT_ID", "hanzo-cloud")
	t.Setenv("IAM_CLIENT_SECRET", "s")
	t.Setenv("IAM_ORG", "hanzo")
	t.Setenv("IAM_SIGNING_KEYS", keysDir)

	tok, err := Machine().Token()
	if err != nil {
		t.Fatalf("Machine().Token(): %v", err)
	}
	if tok.AccessToken != "live-iam-token" {
		t.Fatalf("got %q; want live-iam-token from reachable IAM", tok.AccessToken)
	}
}
