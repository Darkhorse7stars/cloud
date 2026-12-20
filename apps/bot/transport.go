// transport.go is the transport to @hanzo/bot — the TS service that executes
// channels and skills — and it is the ONE place that resolves the base address,
// mints the server-originated identity, frames the stream, bounds a call, and
// decides whether a cleartext hop is allowed.
//
// It knows how to MOVE BYTES to that service and nothing about what they mean.
// There is no run here and no coding task: each caller owns its own wire contract
// (this package's stop in wire.go, apps/coding's task) and expresses it as a Call.
// Nothing in this file may learn what a run is — the moment it does, it has
// stopped being a transport and the swap below stops being local.
//
// The edge is transport-agnostic on purpose. A caller states WHAT it wants done
// (Call) and gets back a domain-shaped outcome — never an *http.Response, a
// status code, a header map, or a framing detail. Today those bytes move over
// HTTP; per HIP-0106/HIP-0120 they should move over ZAP, and that swap is meant
// to be a change to THIS FILE plus each caller's one stub, not a rewrite.
//
// The package doc lives once, in run.go.

package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/env"
)

const (
	// urlEnv is the runtime base — the in-cluster service the control plane calls
	// server-side AND the target the /v1/bot/runtime/* ops face relays to. ONE
	// knob: a second would let the two disagree about which runtime is "the"
	// runtime.
	urlEnv     = "BOT_GATEWAY_URL"
	defaultURL = "http://bot-gateway.hanzo.svc"

	// plaintextEnv is the operator's explicit opt-out from the cleartext refusal,
	// for a deployment whose runtime hop is secured by mesh mTLS.
	plaintextEnv = "BOT_GATEWAY_ALLOW_PLAINTEXT"

	// tokenEnv is the shared service bearer (KMS-injected) the runtime gates on.
	tokenEnv = "BOT_GATEWAY_TOKEN"

	// errBodyCap bounds the failure detail read back for an error message.
	errBodyCap = 64 << 10

	// readCap bounds a query's answer.
	readCap = 8 << 20

	// callTimeout bounds a unary Call so a hung runtime cannot stall a
	// control-plane request. A Stream is bounded by its ctx instead: it
	// legitimately runs for minutes.
	callTimeout = 15 * time.Second
)

// ErrNotFound reports that the runtime ANSWERED that it holds no such target —
// a structured reply from an operation that exists. It is the transport-agnostic
// form of "absent": a caller decides what absence MEANS for its domain, and that
// decision stays in the domain rather than being read off a status code.
//
// ErrNotServed reports that the runtime does not serve the operation AT ALL — it
// never answered about the target, so nothing was learned about it. The two are
// separated because conflating them is a correctness lie: a runtime build without
// the operation reports absent for EVERY target, and treating that as "already
// gone" turns permanent failure into permanent success. Absence is only ever
// meaningful from a callee that could have said otherwise.
//
// ErrRefused reports that the runtime's own gate turned away the credential the
// call carried (401 or 403): the call never reached the operation, so it too says
// nothing about the target. It is its own outcome because the remedy is not the
// caller's: a Call that carries a person's Bearer was validated by cloud before it
// left, so a refusal here is the runtime disagreeing with cloud about who may ask.
var (
	ErrNotFound  = errors.New("runtime: no such target")
	ErrNotServed = errors.New("runtime: operation not served")
	ErrRefused   = errors.New("runtime: refused the credential")

	// ErrNotDeployed reports that the runtime's address names no host at all: the
	// cluster's DNS answered that the Service does not exist. That is not a runtime
	// that failed, it is a deployment with no runtime — bot-gateway was retired on
	// 2026-11-27 (hanzo-inc/universe#232) and every call since dialed a name that
	// resolves to nothing (hanzo-inc/cloud#1142).
	ErrNotDeployed = errors.New("runtime: not deployed here")
)

// Call is one operation on the runtime.
//
// Op addresses the operation. It is the caller's own identity for what it is
// invoking and is opaque here — the transport carries it, it never interprets it.
// (Under HTTP it is a path; under ZAP it becomes a generated method id. Either
// way it belongs to the domain's stub, which is why runtime holds no table of
// operations and therefore no domain knowledge.)
//
// Org/User are the tenant context cloud has ALREADY resolved and authorized.
// Body is the payload, encoded by the transport; nil sends none. Secret declares
// that Body carries a credential, which forbids a cleartext hop.
type Call struct {
	Op     string
	Org    string
	User   string
	Body   any
	Secret bool

	// Bearer is the caller's own token, sent as the Authorization in place of the
	// shared service bearer, for an operation the runtime must answer AS that
	// person (the run plane: the runtime reads the org off this token and gives
	// the service bearer none). The domain stub states it, having taken it from
	// the validated request (cloud.CallerBearer); this file never reads a request.
	// Empty sends the service bearer.
	Bearer string

	// Base overrides the destination for THIS call. Empty means the bot runtime.
	//
	// This stays a transport concern and not a meaning one: a caller names WHERE
	// its bytes go, and this file still does not know a coding run from a channel
	// relay. It exists because a sandbox is not the bot — deep research, bare
	// exec and coding all want a SANDBOX, and whatever runs sandboxes may not be
	// the service that runs channels. Resolving that address inside here would
	// mean this file learning what a run is, which is exactly the line the header
	// draws.
	Base string
}

// Do invokes c and discards any response payload — the command form. It returns
// ErrNotFound when the runtime answers that the target is absent, ErrNotServed
// when it does not serve the operation, and a bounded descriptive error
// otherwise. Bounded by callTimeout.
func Do(ctx context.Context, c Call) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := send(ctx, c, http.MethodPost, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return status(resp)
}

// Read invokes c and decodes its answer into out — the query form. Same error
// vocabulary as Do. Bounded by callTimeout.
func Read(ctx context.Context, c Call, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := send(ctx, c, http.MethodGet, "application/json")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := status(resp); err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, readCap))
	if err != nil {
		return fmt.Errorf("runtime: read answer: %w", err)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("runtime: decode answer: %w", err)
	}
	return nil
}

// send builds and performs the call: address resolution, the cleartext refusal for
// a credential-bearing payload, payload encoding, and the server-originated
// identity. The identity is MINTED here, never copied from an inbound header, so a
// forged org cannot ride out on a call cloud originates. The one credential not
// minted here is a Call's Bearer, which its stub states on purpose. With neither
// that nor a service bearer, Authorization is left off: the runtime then fails the
// request closed at its own auth gate.
func send(ctx context.Context, c Call, method, accept string) (*http.Response, error) {
	if c.Secret {
		if err := requireSecure(c.Base); err != nil {
			return nil, err
		}
	}
	var body io.Reader
	if c.Body != nil {
		b, err := json.Marshal(c.Body)
		if err != nil {
			return nil, fmt.Errorf("runtime: encode payload: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, executorURL(c.Base)+c.Op, body)
	if err != nil {
		return nil, fmt.Errorf("runtime: build call: %w", err)
	}
	if c.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	req.Header.Set("X-Org-Id", c.Org)
	if c.User != "" {
		req.Header.Set("X-User-Id", c.User)
	}
	if tok := c.Bearer; tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	} else if tok := getenv(tokenEnv); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		if absent(err) {
			return nil, fmt.Errorf("%w: %v", ErrNotDeployed, err)
		}
		return nil, fmt.Errorf("runtime: unreachable: %w", err)
	}
	return resp, nil
}

// absent reports a dial whose host the resolver says does not exist.
func absent(err error) bool {
	var dns *net.DNSError
	return errors.As(err, &dns) && dns.IsNotFound
}

// client has NO timeout of its own: a unary Do bounds itself with callTimeout and
// a Stream is bounded by its caller's ctx, so a deadline here would cut a
// legitimate long stream.
var client = egress.Client(30 * time.Second)

// status maps the runtime's answer onto the transport-agnostic outcome: success,
// ErrNotFound, ErrNotServed, ErrRefused (carrying the status and the runtime's
// words, for the log), or a bounded descriptive failure.
//
// The absent case is the load-bearing one. A 404 alone proves nothing: an
// unrouted path, a proxy, or an older build with no such operation all answer 404
// for EVERY target, so reading it as "the target is gone" would make absence
// unfalsifiable. Only a STRUCTURED reply — the operation answering, in its own
// error vocabulary, that it holds no such target — is ErrNotFound. A bare 404 is
// ErrNotServed: we learned nothing about the target, and the caller must not
// pretend otherwise.
func status(resp *http.Response) error {
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound:
		if answered(resp) {
			return ErrNotFound
		}
		return ErrNotServed
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w (%d): %s", ErrRefused, resp.StatusCode, ErrBody(resp))
	default:
		return fmt.Errorf("runtime: call failed (%d): %s", resp.StatusCode, ErrBody(resp))
	}
}

// answered reports whether a 404 is the OPERATION replying (a JSON object naming
// the error) rather than the transport refusing a path it does not route. The
// runtime's own surfaces answer {"error":"…"}; an unrouted path answers HTML,
// nothing, or a body with no error field.
func answered(resp *http.Response) bool {
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		return false
	}
	var body struct {
		Error string `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyCap))
	if json.Unmarshal(b, &body) != nil {
		return false
	}
	return strings.TrimSpace(body.Error) != ""
}

// ErrBody reads a bounded prefix of a body for an error message.
func ErrBody(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyCap))
	return strings.TrimSpace(string(b))
}

// executorURL resolves the base for one call, no trailing slash. A Call's own
// Base wins; otherwise the bot runtime.
func executorURL(base string) string {
	if base != "" {
		return strings.TrimRight(base, "/")
	}
	if v := getenv(urlEnv); v != "" {
		return strings.TrimRight(v, "/")
	}
	return defaultURL
}

// requireSecure refuses a cleartext runtime target for a credential-bearing
// payload. The bearer alone rides every call and is accepted in-cluster, but a
// tenant's OWN secret must not travel in the clear. plaintextEnv=1 is the
// operator's assertion that the hop is mesh-mTLS secured — explicit, documented,
// never a silent default.
//
// This guard exists because the transport does not authenticate its peer. A ZAP
// entry point pins X25519MLKEM768 and refuses a classical-only peer structurally,
// which is what makes this check unnecessary rather than merely satisfied.
// It checks the base the call will ACTUALLY use: guarding the default while the
// bytes go somewhere else would be a guard on the wrong hop.
func requireSecure(base string) error {
	u := executorURL(base)
	if strings.HasPrefix(u, "https://") || getenv(plaintextEnv) == "1" {
		return nil
	}
	return fmt.Errorf("runtime: refusing to send a credential over cleartext %q (set the destination to https, or %s=1 if the hop is mesh-mTLS secured)",
		u, plaintextEnv)
}

func getenv(key string) string { return env.Or(key, "") }
