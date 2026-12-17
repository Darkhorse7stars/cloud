// Copyright © 2026 Hanzo AI. MIT License.

package git

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// A push relayed to the forge goes up under a token IAM minted FOR the forge,
// never under the token the pusher handed this deployment (whose `aud` names the
// client they signed in to). The pusher's own token is exchanged at IAM (RFC
// 8693) for one of the same subject that:
//
//   - is addressed to the audience the forge publishes at /v1/identity-authority
//     on its Factory host (forge.Host, the host the account client dials;
//     forge.Discover), never one the caller states. The clone host serves git
//     alone: its edge refuses /v1;
//   - carries write:repository and no other scope, so a SuperAdmin's token is
//     no wider than a git push needs;
//   - lives no longer than one relayed push (relayTimeout);
//   - is minted for the person who holds the token the request arrived on
//     (principal.Signed) and nobody else: IAM's exchange signs no `act`, so a
//     token acting for someone else is never exchanged.
//
// Nothing is cached: every relayed request asks once.
//
// IAM_GIT_CLIENT_ID and IAM_GIT_CLIENT_SECRET are this subsystem's own IAM client,
// on IAM's exchange allow-list. A deployment without them relays no push.

// forgeScope is the one scope an exchanged forge token carries.
const forgeScope = "write:repository"

// exchangeFn is IAM's token exchange, a variable so a test can answer it.
var exchangeFn = iam.Exchange

// signedKey holds the principal.Signed person on a raw handler's context.
type signedKey struct{}

// signedOf is the person holding the token the request arrived on
// (principal.Signed): the one a raw handler parked (caller), or the typed
// request's.
func signedOf(ctx context.Context) (principal.Principal, bool) {
	if p, ok := ctx.Value(signedKey{}).(principal.Principal); ok {
		return p, true
	}
	if c, ok := cloud.Request(ctx); ok {
		return principal.Signed(c)
	}
	return principal.Principal{}, false
}

// forgeToken is the token a push to k goes up under: the caller's own, exchanged
// at IAM for the forge's audience (see above).
func forgeToken(ctx context.Context, k *link) (string, error) {
	p, ok := signedOf(ctx)
	bearer := bearerOf(ctx)
	if !ok || bearer == "" {
		return "", zip.ErrForbidden(fmt.Sprintf(
			"a push to %s goes as you: this request carries no Hanzo sign-in of your own (an API key, or a token acting for someone else, is not one)", host(k.CloneURL)))
	}
	id, secret := env.Or("IAM_GIT_CLIENT_ID", ""), env.Or("IAM_GIT_CLIENT_SECRET", "")
	if id == "" || secret == "" {
		return "", zip.Errorf(http.StatusServiceUnavailable, "this deployment has no IAM client to push to %s with", host(k.CloneURL))
	}
	at := forge.Host(cloud.Domain())
	a, err := forge.Discover(ctx, upstream(relayTimeout), at, iam.Issuer())
	if err != nil {
		return "", zip.Errorf(http.StatusBadGateway, "%s did not say which audience it answers to: %v", at, err)
	}
	s, err := exchangeFn(ctx, iam.Base(), id, secret, bearer, relayTimeout, a.Audience, forgeScope)
	if err != nil {
		return "", zip.ErrForbidden(fmt.Sprintf("IAM did not issue a token for %s: %v", host(k.CloneURL), err))
	}
	if err := issued(s, p.Subject, a.Audience); err != nil {
		return "", zip.Errorf(http.StatusBadGateway, "%v", err)
	}
	return s.Token, nil
}

// issued checks that IAM answered for the subject, the audience and the scope
// asked.
func issued(s iam.Session, subject, audience string) error {
	switch {
	case s.Token == "":
		return errors.New("IAM answered no token")
	case strings.TrimSpace(s.Subject) != subject:
		return fmt.Errorf("IAM answered a token for another subject")
	case !slices.Contains(s.Audience, audience):
		return fmt.Errorf("IAM answered a token for another audience than %s", audience)
	case strings.Join(strings.Fields(s.Scope), " ") != forgeScope:
		// IAM drops a forge scope the exchanging application does not declare, and
		// the forge reads a token with none as its default reach.
		return fmt.Errorf("IAM answered a token with scope %q, not %q: the exchanging application declares no %s", s.Scope, forgeScope, forgeScope)
	}
	return nil
}
