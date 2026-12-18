// Copyright © 2026 Hanzo AI. MIT License.

package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/once"
	"zap-proto.io/zip"
)

// Delivery, published on the internal plane.
//
// The HTTP send surface derives the sending tenant from the VALIDATED PRINCIPAL
// and never from a header, which is exactly right for a customer calling it: you
// may send as yourself and nobody else. It is the wrong shape for a SIBLING
// SUBSYSTEM. IAM answers for every white-label identity host, so a verification
// code it mints may belong to any tenant; authenticating as a principal would let
// it send as one org only, and the workaround — a long-lived service credential
// mounted for the life of a pod — is a secret to mint, hold and rotate for a call
// that never leaves the cluster.
//
// On the plane the org is an ARGUMENT. The caller is a peer in the same trust
// domain reached over ZAP on a unix socket, not a customer over the edge, so it
// is trusted to name the tenant it is acting for — the same thing every other
// internal-plane op does. That is what lets one process send for every tenant
// with no credential at all.
//
// The provider stays notify's decision, resolved from the ORG's own KMS
// credentials (Twilio for SMS today). A caller that could name a provider could
// route another tenant's message through an account it does not own.

// exposeSend publishes the delivery op. Mount calls it.
//
// The handler is a NAMED function, not a closure: zipdoc lifts an op's prose off
// its handler's doc comment and can lift nothing from an anonymous one.
func exposeSend(s *service) {
	cloud.Plane().Post("/notify/send",
		func(ctx context.Context, in *client.Send) (*client.Sent, error) { return send(ctx, s, in) },
		zip.WithOperationID(client.NotifySend),
		zip.WithSummary("Deliver one message on the org's configured provider"))
}

// peerOnceRecord is the sealed receipt stored in notify_keys for a keyed
// peer-plane send. Uncertain records a delivery that failed after contacting the
// external provider so retries meet 409 idempotency_key_stuck instead of a
// duplicate send.
type peerOnceRecord struct {
	Provider  string `json:"provider,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Uncertain bool   `json:"uncertain,omitempty"`
	Error     string `json:"error,omitempty"`
}

// send delivers one message and answers with the provider that carried it.
//
// It funnels into the SAME sendReal path the HTTP handler and every in-process
// caller use, so there is never a second sender and never a divergence in how a
// provider is chosen or built. No suppression check runs here: this op carries
// transactional mail — a verification code the person is waiting on — and the
// opt-out decision belongs to the sender that owns the audience.
//
// When IdempotencyKey is supplied, notify enforces sealed at-most-once delivery
// through notify_keys (sdk/once): repeats with the same request return the cached
// provider receipt without contacting the provider again, changed payloads are
// refused with 409, and ambiguous post-open failures or crashed in-flight claims
// return 409 idempotency_key_stuck rather than blindly resending.
//
// Every field is required except the subject, and a missing one is refused rather
// than defaulted. An empty org is the important one: notify resolves the provider
// credential by org, so defaulting it would send this tenant's message through
// somebody else's account.
func send(ctx context.Context, s *service, in *client.Send) (*client.Sent, error) {
	if in == nil {
		return nil, zip.Errorf(400, "notify: no request")
	}
	org := strings.TrimSpace(in.Org)
	if org == "" {
		return nil, zip.Errorf(400, "notify: org is required to resolve a provider credential")
	}
	channel := strings.TrimSpace(in.Channel)
	switch channel {
	case "sms", "email":
	default:
		return nil, zip.Errorf(400, "notify: channel must be sms or email, got %q", channel)
	}
	to := strings.TrimSpace(in.To)
	if to == "" {
		return nil, zip.Errorf(400, "notify: a destination is required")
	}
	if strings.TrimSpace(in.Body) == "" {
		return nil, zip.Errorf(400, "notify: a body is required")
	}

	key, err := once.Clean("Idempotency-Key", in.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	var headers map[string]string
	if key != "" && channel == "email" {
		headers = map[string]string{"X-Idempotency-Key": key}
	}

	if key == "" {
		// Unkeyed peer send: preserve existing behavior.
		used, msgID, err := s.sendReal(ctx, org, channel, "", []string{to}, in.Subject, in.Body, in.Text, nil)
		if err != nil {
			return nil, fmt.Errorf("notify: send on %s for %s: %w", channel, org, err)
		}
		return &client.Sent{Provider: used, MessageID: msgID}, nil
	}

	facts := once.Facts("peer", org, channel, to, in.Subject, in.Body, in.Text)
	return once.Do(ctx, s.getKeys(), sending, org, key, facts,
		func(made string) (*client.Sent, error) {
			var rec peerOnceRecord
			if err := json.Unmarshal([]byte(made), &rec); err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "this message was sent and its answer could not be read")
			}
			if rec.Uncertain {
				return nil, &zip.HTTPError{
					Status: http.StatusConflict,
					Code:   once.Stuck,
					Msg:    "this message may or may not have been sent: prior provider attempt had an ambiguous outcome; reconcile before retrying under a new key",
				}
			}
			return &client.Sent{Provider: rec.Provider, MessageID: rec.MessageID}, nil
		},
		func() (*client.Sent, string, error) {
			used, n, err := s.openProvider(ctx, org, channel, "", []string{to})
			if err != nil {
				// Pre-dispatch failure before any provider call: empty made releases the claim.
				return nil, "", fmt.Errorf("notify: send on %s for %s: %w", channel, org, err)
			}
			msgID, err := deliverWith(ctx, n, channel, in.Subject, in.Body, in.Text, headers)
			if err != nil {
				// Ambiguous post-open delivery failure: seal an uncertain sentinel so
				// retries under the same key never trigger a duplicate provider send.
				raw, _ := json.Marshal(peerOnceRecord{Provider: used, Uncertain: true, Error: err.Error()})
				return nil, string(raw), fmt.Errorf("notify: send on %s for %s: %w", channel, org, err)
			}
			if msgID == "" {
				msgID = newMessageID()
			}
			raw, _ := json.Marshal(peerOnceRecord{Provider: used, MessageID: msgID})
			return &client.Sent{Provider: used, MessageID: msgID}, string(raw), nil
		})
}
