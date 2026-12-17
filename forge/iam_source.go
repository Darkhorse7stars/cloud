package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/secret"
	"golang.org/x/oauth2"
)

// iamToken discovers readiness before exchanging a credential. auto is a staged
// migration: only the old server's explicit 404 permits its existing credential.
// Once IAM has answered, this process never downgrades. Production finishes the
// cutover with mode=iam, which has no legacy path, including after a restart.
func (s *Source) iamToken(ctx context.Context, kms Secrets, domain, mode string) (string, time.Duration, bool, error) {
	issuer := strings.TrimRight(strings.TrimSpace(os.Getenv("HANZO_IAM_ISSUER")), "/")
	if issuer == "" {
		issuer = brand.IssuerFor(brand.Default)
	}
	if _, err := New(issuer, "validation"); err != nil {
		return "", 0, false, fmt.Errorf("forge: invalid IAM issuer")
	}
	base, err := New(s.host(domain), "discovery")
	if err != nil {
		return "", 0, false, err
	}
	h := s.HTTPClient
	if h == nil {
		h = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.base+"/identity-authority", nil)
	if err != nil {
		return "", 0, false, err
	}
	res, err := h.Do(req)
	if err != nil {
		return "", 0, false, fmt.Errorf("forge: native authority is unreachable")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound && mode == "auto" && !s.iamSeen {
		b, err := kms.GetSecret(ctx, TokenRef)
		if err != nil {
			return "", 0, false, fmt.Errorf("read %s: %w", TokenRef, err)
		}
		token := strings.TrimSpace(string(b))
		if token == "" {
			return "", 0, false, fmt.Errorf("%s is empty", TokenRef)
		}
		return token, 5 * time.Second, false, nil
	}
	var authority struct {
		Authority string `json:"authority"`
		Issuer    string `json:"issuer"`
	}
	mint := s.WorkloadToken
	if mint == nil {
		mint = secret.WorkloadToken
	}
	var token *oauth2.Token
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		// Strict REQUIRE_SIGNIN_VIEW=true forges gate /v1/* — including
		// /v1/identity-authority — behind an authenticated principal. Mint the
		// short-lived workload JWT first and retry discovery with Bearer auth
		// rather than failing closed on the anonymous probe (never downgrading
		// to legacy).
		token, err = mint(ctx)
		if err != nil {
			return "", 0, false, fmt.Errorf("forge: native authority answered HTTP %d and IAM did not issue a machine access token: %w", res.StatusCode, err)
		}
		if token == nil || !strings.HasPrefix(token.AccessToken, "ey") || strings.Count(token.AccessToken, ".") != 2 || token.Expiry.Before(time.Now().Add(30*time.Second)) {
			return "", 0, false, fmt.Errorf("forge: IAM returned no usable short-lived JWT")
		}
		authReq, aerr := http.NewRequestWithContext(ctx, http.MethodGet, base.base+"/identity-authority", nil)
		if aerr != nil {
			return "", 0, false, aerr
		}
		authReq.Header.Set("Authorization", "Bearer "+token.AccessToken)
		authRes, aerr := h.Do(authReq)
		if aerr != nil {
			return "", 0, false, fmt.Errorf("forge: native authority is unreachable")
		}
		defer authRes.Body.Close()
		if authRes.StatusCode != http.StatusOK {
			return "", 0, false, fmt.Errorf("forge: native authority answered HTTP %d", authRes.StatusCode)
		}
		if json.NewDecoder(io.LimitReader(authRes.Body, 65536)).Decode(&authority) != nil || authority.Authority != "hanzo-iam" || !brand.Trusts(issuer, strings.TrimRight(authority.Issuer, "/")) {
			return "", 0, false, fmt.Errorf("forge: native authority is not ready or does not match IAM")
		}
		s.iamSeen = true // an observed native authority may never fall back
	} else {
		if res.StatusCode != http.StatusOK {
			return "", 0, false, fmt.Errorf("forge: native authority answered HTTP %d", res.StatusCode)
		}
		if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&authority) != nil || authority.Authority != "hanzo-iam" || !brand.Trusts(issuer, strings.TrimRight(authority.Issuer, "/")) {
			return "", 0, false, fmt.Errorf("forge: native authority is not ready or does not match IAM")
		}
		s.iamSeen = true // an observed native authority may never fall back
		token, err = mint(ctx)
		if err != nil {
			// The cause says which half failed: no workload assertion on this host
			// (a process outside a pod has no projected token) or IAM refusing it.
			// Without it the error read the same for both (hanzo-inc/cloud#1232).
			return "", 0, false, fmt.Errorf("forge: IAM did not issue a machine access token: %w", err)
		}
		if token == nil || !strings.HasPrefix(token.AccessToken, "ey") || strings.Count(token.AccessToken, ".") != 2 || token.Expiry.Before(time.Now().Add(30*time.Second)) {
			return "", 0, false, fmt.Errorf("forge: IAM returned no usable short-lived JWT")
		}
	}
	// A native token must actually hold the machine API grant before it is lent
	// to a caller. Merely minting a token does not prove the account is linked.
	check, err := http.NewRequestWithContext(ctx, http.MethodGet, base.base+"/user", nil)
	if err != nil {
		return "", 0, false, err
	}
	check.Header.Set("Authorization", "Bearer "+token.AccessToken)
	admitted, err := h.Do(check)
	if err != nil {
		return "", 0, false, fmt.Errorf("forge: IAM machine admission is unreachable")
	}
	defer admitted.Body.Close()
	var user struct {
		IsAdmin bool `json:"is_admin"`
	}
	if admitted.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(admitted.Body, 65536)).Decode(&user) != nil || !user.IsAdmin {
		return "", 0, false, fmt.Errorf("forge: IAM machine identity is not admitted as an administrator")
	}
	ttl := min(fresh, time.Until(token.Expiry)-30*time.Second)
	return token.AccessToken, ttl, true, nil
}

// Native IAM JWTs ride as Bearer. The token scheme is retained solely for the
// explicitly selected pre-cutover client; the IAM-only server accepts none of it.
func authorization(token string) string {
	if strings.HasPrefix(token, "ey") && strings.Count(token, ".") == 2 {
		return "Bearer " + token
	}
	return "token " + token
}
