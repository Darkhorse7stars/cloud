package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/secret"
)

// Scope is what this deployment's forge client asks IAM for, in the forge's own
// scope vocabulary (RFC 9068 `scope` claim), and nothing it does not use:
// runners and jobs across the forge, account provisioning and Sudo (admin);
// repositories, keys, branch protection, runs and git transport (repository);
// organizations, teams and members (organization); issue comments and labels
// (issue); and account lookups (user).
//
// IAM grants a scope only when the application declares it (the application's
// `scopes` in IAM provisioning) and strips the rest. The forge makes an
// application token a site administrator only when its scope holds write:admin
// (read:admin is read-only and never Sudo), and only for a token whose `aud` is
// the forge. Every other token, a build's included, is held to its scope and its
// bot account's team grants.
const Scope = "write:admin write:repository write:organization write:issue read:user"

// ErrNoIdentity means this process holds no workload identity to present to IAM:
// no projected assertion, as on a local or dev Cloud. It is a permanent condition
// of the host, not a failure of the forge, and callers say so once.
var ErrNoIdentity = errors.New("forge: this process has no workload identity")

// iamToken mints the deployment's forge credential at IAM and checks that the
// forge it is about to be presented to names the same IAM as its authority.
//
// The pod's projected assertion is exchanged (RFC 7523) for a short-lived JWT
// carrying [Scope] whose audience is the forge's origin (RFC 8707 resource);
// [secret.WorkloadToken] refuses one IAM did not grant every scope of. Discovery is then asked WITH that bearer, so a forge that requires
// sign-in for every API (REQUIRE_SIGNIN_VIEW) answers it too. A forge that does
// not answer as hanzo-iam, names another issuer, or refuses the identity (401,
// 403) is an error; there is no other credential to fall back to.
func (s *Source) iamToken(ctx context.Context, domain string) (string, time.Duration, error) {
	issuer := strings.TrimRight(strings.TrimSpace(os.Getenv("HANZO_IAM_ISSUER")), "/")
	if issuer == "" {
		issuer = brand.IssuerFor(brand.Default)
	}
	if _, err := New(issuer, "validation"); err != nil {
		return "", 0, fmt.Errorf("forge: invalid IAM issuer")
	}
	base, err := New(s.host(domain), "discovery")
	if err != nil {
		return "", 0, err
	}
	mint := s.WorkloadToken
	if mint == nil {
		mint = secret.WorkloadToken
	}
	token, err := mint(ctx, Scope, base.Origin())
	if err != nil {
		// The cause says which half failed: no workload assertion on this host
		// (a process outside a pod has no projected token) or IAM refusing it.
		if errors.Is(err, fs.ErrNotExist) {
			return "", 0, fmt.Errorf("%w: %w", ErrNoIdentity, err)
		}
		return "", 0, fmt.Errorf("forge: IAM did not issue a machine access token: %w", err)
	}
	if token == nil || !jwt(token.AccessToken) || token.Expiry.Before(time.Now().Add(30*time.Second)) {
		return "", 0, fmt.Errorf("forge: IAM returned no usable short-lived JWT")
	}
	h := s.HTTPClient
	if h == nil {
		h = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.base+"/identity-authority", nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	res, err := h.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("forge: native authority is unreachable")
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", 0, fmt.Errorf("%w: the forge refused this deployment's IAM identity (HTTP %d)", ErrCredentialRejected, res.StatusCode)
	default:
		return "", 0, fmt.Errorf("forge: native authority answered HTTP %d", res.StatusCode)
	}
	var authority struct {
		Authority string `json:"authority"`
		Issuer    string `json:"issuer"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&authority) != nil || authority.Authority != "hanzo-iam" || !brand.Trusts(issuer, strings.TrimRight(authority.Issuer, "/")) {
		return "", 0, fmt.Errorf("forge: native authority is not ready or does not match IAM")
	}
	ttl := min(fresh, time.Until(token.Expiry)-30*time.Second)
	return token.AccessToken, ttl, nil
}

// jwt reports whether token has the shape of a compact JWS, the only credential
// this client presents.
func jwt(token string) bool {
	return strings.HasPrefix(token, "ey") && strings.Count(token, ".") == 2
}
