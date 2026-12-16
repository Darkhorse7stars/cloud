package ci

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
	upstream "hanzo.ai/ci"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/oidctest"
	"zap-proto.io/zip"
)

func TestCIRunsRefusesForgeReaderAndAdmitsAuthorizedUser(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa: %v", err)
	}
	const issuer = "https://test.iam"
	jwkBody, _ := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "RSA", "kid": "test-key", "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}})
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(jwkBody)
	}))
	t.Cleanup(jwks.Close)

	var upstreamCalls atomic.Int32
	fakeUpstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(upstream.Executions{
			Executions: []upstream.Execution{{ID: 42, Org: "acme", Repo: "app", Status: "completed"}},
			Repos:      1,
			Orgs:       []string{"acme"},
			FetchedAt:  time.Now().UTC(),
		})
	})

	v := cloud.BoundaryOf(&cloud.Config{
		IAMIssuer:       issuer,
		Discovery:       oidctest.Discovery(issuer),
		DiscoveryClient: oidctest.Client(issuer, jwks.URL),
	})
	app := zip.New(zip.Config{})
	app.Use(cloud.SanitizeIdentity(v))
	app.Use(cloud.Bridge())
	s := &cloud.Service[state]{State: state{h: fakeUpstream, now: time.Now}}
	routes(app, s)

	sign := func(c authz.Claims) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
		tok.Header["kid"] = "test-key"
		raw, err := tok.SignedString(key)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		return raw
	}

	exp := time.Now().Add(time.Hour)
	forgeReaderJWT := sign(authz.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   "admin/hanzo-forge-reader",
			Audience:  jwt.ClaimStrings{"hanzo-forge-reader"},
			ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
		Owner:             "hanzo",
		Organization:      "hanzo",
		Name:              "hanzo-forge-reader",
		PreferredUsername: "hanzo-forge-reader",
		BillingAccount:    "org:hanzo",
		Type:              authz.Program,
		Azp:               "hanzo-forge-reader",
		TokenType:         "access-token",
	})
	userJWT := sign(authz.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   "u-acme-alice",
			Audience:  jwt.ClaimStrings{"hanzo-console"},
			ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
		Owner:             "acme",
		Organization:      "acme",
		Name:              "alice",
		PreferredUsername: "alice",
		Orgs:              []authz.Membership{{Org: "acme", Role: authz.Member}},
		TokenType:         "access-token",
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/ci/runs", nil)
	req.Header.Set("Authorization", "Bearer "+forgeReaderJWT)
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("forge-reader ci runs: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /v1/ci/runs with forge-reader JWT: got %d, want 403", resp.StatusCode)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("CI upstream was called %d time(s) for a forge-reader token, want 0", upstreamCalls.Load())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/v1/ci/runs", nil)
	req2.Header.Set("Authorization", "Bearer "+userJWT)
	resp2, err := app.Test(req2, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("user ci runs: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs with authorized user JWT: got %d, want 200", resp2.StatusCode)
	}
	var got upstream.Executions
	if err := json.NewDecoder(resp2.Body).Decode(&got); err != nil {
		t.Fatalf("decode runs: %v", err)
	}
	if len(got.Executions) != 1 || got.Executions[0].ID != 42 {
		t.Fatalf("runs = %+v, want execution 42", got.Executions)
	}
}
