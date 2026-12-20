package iamtest_test

import (
	"testing"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/internal/iamtest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/oidctest"
)

func TestDefaultIssuerUsesMLDSA65AndLegacyRSARequiresOptIn(t *testing.T) {
	// Default iamtest.New signs MLDSA65 and verifies through default pure-PQ TokenValidator.
	pqIss := iamtest.New(t)
	pqTok := pqIss.Sign(t, iamtest.Claims{
		Sub:               "u-pq",
		PreferredUsername: "alice",
		Owner:             "acme",
		Orgs:              []map[string]any{{"org": "acme", "role": "owner"}},
	})
	pqTV := cloud.NewTokenValidator(oidctest.Discovery(iamtest.Issuer), oidctest.Client(iamtest.Issuer, pqIss.URL))
	id, err := pqTV.Validate(pqTok)
	if err != nil {
		t.Fatalf("default TokenValidator rejected iamtest.New MLDSA65 token: %v", err)
	}
	if id.Subject != "u-pq" || id.Home() != "acme" {
		t.Fatalf("unexpected identity: %+v", id)
	}

	// Explicit legacy RSA test issuer is refused by default pure-PQ TokenValidator,
	// and accepted only when consciously opting into authz.WithLegacyClassicalCrypto.
	rsaIss := iamtest.NewLegacyRSAIssuer(t)
	rsaTok := rsaIss.Sign(t, iamtest.Claims{
		Sub:               "u-rsa",
		PreferredUsername: "bob",
		Owner:             "acme",
		Orgs:              []map[string]any{{"org": "acme", "role": "owner"}},
	})
	defaultTV := cloud.NewTokenValidator(oidctest.Discovery(iamtest.Issuer), oidctest.Client(iamtest.Issuer, rsaIss.URL))
	if _, err := defaultTV.Validate(rsaTok); err == nil {
		t.Fatal("default TokenValidator accepted legacy RS256 token")
	}
	legacyTV := cloud.NewTokenValidator(
		oidctest.Discovery(iamtest.Issuer),
		oidctest.Client(iamtest.Issuer, rsaIss.URL),
		authz.WithLegacyClassicalCrypto(),
	)
	if _, err := legacyTV.Validate(rsaTok); err != nil {
		t.Fatalf("legacy opt-in TokenValidator rejected RS256 token: %v", err)
	}
}
