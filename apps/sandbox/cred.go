package sandbox

// Only a short-lived owner IAM session may enter a sandbox. Admin tools
// run alongside untrusted code, so even an operator's development lease
// must never inherit the fleet's Kubernetes credentials.

import (
	"context"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/iam"
)

// home is the image's own home directory — uid 1000, created by `useradd -m` in
// the sandbox image — and it is STATED rather than inherited: an exec session
// carries no HOME unless something sets one, so `~` is a guess about the shell
// while this is a fact about the pod.
//
// Nothing here is under the workdir on purpose. A `dev` sandbox mounts its
// project PVC there and a PVC OUTLIVES the lease, so a credential written into it
// would still be sitting there for the next session — and for whoever leases that
// project next. The container rootfs dies with the pod.
const home = "/home/sandbox"

// admin selects the tooling image only. It grants no credentials.
func admin(class string, super bool) bool { return super && class == "dev" }

// cred is what one lease is handed. It is a VALUE passed alongside the sandbox
// and never a field on it: the row is STORED, so a credential on it would be a
// credential at rest in the org's own database, returned by every later read of
// that row and outliving the pod it was for.
type cred struct {
	// session is the owner's own short-lived token. It reaches the pod through the
	// exec channel and this file never writes the CLI's store format — the tool
	// that owns the store writes it.
	session iam.Session
	// zt carries the ephemeral enrolled ZT identity JSON and loopback endpoints
	// for a network="zt" lease in memory only, so the private key is written
	// straight into the per-sandbox Kubernetes Secret and never persisted to
	// the sandbox store.
	zt *ztBinding
}

// sessionFor exchanges the caller's own token for one bound to this lease.
//
// bearer is the credential the caller authenticated the create call with, relayed
// unchanged from the request — or, on a plane lease, the person's own token a sibling
// validated on their call and relayed (client.LeaseIn.Bearer). It is the SUBJECT of
// the exchange, which is what makes the result the caller's own identity and nobody
// else's: IAM mints for the subject the presented token names, so a caller can only
// ever land their own identity in their own sandbox.
//
// ttl is the lease. The token is asked to live no longer, so a credential that
// escapes a pod outlives that pod by nothing.
//
// An empty bearer is NOT an error — an API key is not a relayable bearer
// (cloud.CallerBearer returns "" for one) and a plane lease carries a user token only
// when a sibling relays one. Those leases simply start without a session, exactly as
// every lease did before this existed.
//
// IAM_SANDBOX_* is this subsystem's OWN client, and the separation is the point.
// The console credential a few files over may act for a reserved-org subject
// because minting an operator their own bearer is what a console is for; this one
// may not, because what it fetches is handed to a pod. Two capabilities cannot
// share one registration, so they do not share one name — and there is no fallback
// to the wider client, since a fallback is just the wide capability arriving late.
func sessionFor(ctx context.Context, bearer string, ttl time.Duration) (iam.Session, error) {
	if strings.TrimSpace(bearer) == "" || holderOf(ctx).super {
		return iam.Session{}, nil
	}
	id, secret := env.Or("IAM_SANDBOX_CLIENT_ID", ""), env.Or("IAM_SANDBOX_CLIENT_SECRET", "")
	if id == "" || secret == "" {
		return iam.Session{}, nil // the deployment wires no sandbox client
	}
	return iam.Exchange(ctx, iam.Base(), id, secret, bearer, ttl, "", "")
}

// refreshSession signs a sandbox that is ALREADY RUNNING in again, for a resume that
// carries its lessee's bearer.
//
// A pod is otherwise signed in only when it starts, so a sandbox first leased with no
// bearer — a sibling's plane lease, the cell a chat session's tool call took — kept no
// identity for the rest of its life, even once its lessee came back with one: a
// /v1/dev session that found the cell it already held started Dev beside no login
// (#907). The session lives as long as what is left of the lease.
//
// ONLY THE LESSEE'S OWN BEARER, the rule a relocated pod already follows: an admin
// taking back somebody else's sandbox does not replace its owner's identity with
// theirs. No bearer is nothing to do, so a resume that carries none answers as fast
// as it always did. A session that cannot be had or delivered is LOUD and costs the
// resume nothing, for the reason a lease gives: the pod keeps what it held.
func refreshSession(s *Service, ctx context.Context, h holder, m Sandbox, bearer string) {
	if strings.TrimSpace(bearer) == "" || !h.leased(m) {
		return
	}
	sess, err := sessionFor(ctx, bearer, time.Until(time.Unix(m.ExpiresAt, 0)))
	if err != nil {
		s.Log.Warn("no owner session to hand the running sandbox", "sandbox", m.ID, "err", err)
		return
	}
	if err := s.State.rt.signIn(ctx, m, sess); err != nil {
		s.Log.Warn("the running sandbox could not take the owner session", "sandbox", m.ID, "err", err)
	}
}

// script is what makes the tools inside a sandbox work as its owner. It reads the
// token from STDIN and never from argv or the environment, where `ps` and /proc
// would publish it to every process in the pod.
//
// `git config` writes the file rather than this composing one, so git owns the
// quoting of its own format. The helper asks `hanzo` for the current token
// instead of holding a copy, so there is ONE credential in the pod and no second
// one on disk to be left behind when the first is replaced.
//
// A TOOL THAT IS NOT THERE IS NOT ASKED. A caller may name its own image, and an
// image without `git` has nothing to configure and one without `hanzo` has
// nothing to sign in — so each half asks before it acts, and an image that
// carries neither is a clean exit rather than a line in the log about a
// credential it could not have spent.
//
// HOME is the IMAGE's, and /home/sandbox only when the image states none. An exec
// session inherits whatever the image set, and writing to our own guess would put
// the credential where that image's tools do not look.
func script(s iam.Session, brandID string) string {
	q := func(v string) string { return shellQuote(v) }
	set := func(k, v string) string {
		if strings.TrimSpace(v) == "" {
			return ""
		}
		return "  git config --global " + k + " " + q(v) + "\n"
	}
	helper := `!f() { test "$1" = get && printf "username=hanzo\npassword=%s\n" "$(hanzo auth token)"; }; f`
	return "set -e\numask 077\nexport HOME=\"${HOME:-" + home + "}\"\n" +
		"if command -v git >/dev/null; then\n" +
		set("user.name", s.Display) +
		set("user.email", s.Email) +
		"  git config --global " + q("credential.https://"+brand.GitHost(brandID)+".helper") + " " + q(helper) + "\n" +
		"fi\n" +
		"if command -v hanzo >/dev/null; then\n" +
		"  hanzo auth login --brand " + q(brandID) + " --token - >/dev/null\n" +
		"fi\n"
}
