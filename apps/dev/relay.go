package dev

// relay.go — a person's own Mac, reached from their phone.
//
//	https://zap.hanzo.ai/v1/dev/zap/<source id>
//
// Both ends dial out to the same path and the cloud joins them; neither accepts a
// connection. The desktop's first envelope is methodHost: it registers as the server end
// of that source. A phone's first envelope is any other call: it is joined to the
// desktop that holds the id. Each carries the person's IAM bearer, and the source's
// owner is the only person either may be. What crosses is the ZAP framing that already
// runs a cell's stream: the phone's request envelopes reach the desktop unchanged, and
// the desktop's response envelopes reach the phone unchanged.
//
// A WebTransport session's server end writes only response envelopes, so the desktop
// receives the phone's requests as pushes under its attach promise, each body
// [u32 LE channel][request envelope], one channel per phone session. It answers with a
// methodReply request whose payload is [u32 LE channel][response envelope]. A push
// of only the four-byte channel says that phone session ended. The attach is answered
// with an empty 200 once the desktop is registered; any other status is a refusal.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/rendezvous"
	"zap-proto.io/zip"
)

// devicePrefix and sourcePrefix mark a linked device's id (apps/device), so the stream knows who answers it.
const (
	devicePrefix = "dev_"
	sourcePrefix = "src_"
)

func isLinkedDeviceID(id string) bool {
	return strings.HasPrefix(id, devicePrefix) || strings.HasPrefix(id, sourcePrefix)
}

// Methods of the desktop's session, above every Dev frame method.
const (
	// methodHost registers the desktop as the server end of its source.
	methodHost uint32 = 0xFFFF0001
	// methodReply carries one of the desktop's response envelopes to a phone.
	methodReply uint32 = 0xFFFF0002
)

// push writes one response envelope to a session; quic.Session.Push is one.
type push = rendezvous.Push

// desktops are the Macs attached now, by source id, on this pod and the others.
// Routes replaces it with one on the deployment's coord.
var desktops = rendezvous.New(nil, "dev", "Mac offline")

// relay is a source session's state: which end it is.
type relay struct {
	host *rendezvous.Host // set on a desktop's session
	peer rendezvous.Peer  // the desktop a phone's session is joined to
	chnl uint32
}

func refusal(call rpc.Call, status uint32, msg string) []byte {
	return rpc.BuildResponse(status, call.PromiseID, []byte(msg))
}

// owned is the registry's ownership rule; a test replaces it.
var owned = func(ctx context.Context, org, subject, id string) error {
	// The registry is the devices app's, served by its own binary: ask it on the plane.
	out, err := cloud.Ask[client.SourceOwnsIn, client.SourceOwned](
		zip.WithCaller(ctx, zip.Caller{Org: org, User: subject}), "devices", client.DevicesOwns,
		&client.SourceOwnsIn{ID: id, Subject: subject})
	if err != nil {
		return err
	}
	if !out.Owned {
		return errors.New("source: not owned")
	}
	return nil
}

// source serves one envelope of a linked source's session. b.mu is held.
func (b *bridge) source(call rpc.Call, env []byte) ([]byte, error) {
	if b.rel == nil {
		if len(call.Cap) == 0 {
			return refusal(call, rpc.StatusUnauthorized, "the first envelope carries the IAM bearer"), nil
		}
		// The org is the person's home tenant (Home), the org a link over HTTP acts
		// in unselected; the `owner` claim names the app the token was minted
		// through and selects no store.
		who, err := b.valid.Validate(string(call.Cap))
		org := who.Home()
		if err != nil || who.Subject == "" || org == "" {
			return refusal(call, rpc.StatusUnauthorized, "the bearer is not valid"), nil
		}
		if who.Kind == principal.App {
			return refusal(call, http.StatusForbidden, "an application holds no session"), nil
		}
		// A device is keyed on the caller's user id, the subject the registry stores.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if owned(ctx, org, who.User, b.id) != nil {
			return refusal(call, http.StatusForbidden, "this source is not yours"), nil
		}
		if call.Method == methodHost {
			h := desktops.Attach(b.id, rendezvous.Who{Owner: org, Subject: who.User}, b.pusher(), call.PromiseID)
			b.rel = &relay{host: h}
			go func() { <-b.doneCh(); desktops.Detach(b.id, h) }()
			return rpc.BuildResponse(http.StatusOK, call.PromiseID, nil), nil
		}
		h := desktops.Find(ctx, b.id)
		if h == nil {
			return refusal(call, http.StatusConflict, "Mac offline"), nil
		}
		if h.Who() != (rendezvous.Who{Owner: org, Subject: who.User}) {
			return refusal(call, http.StatusForbidden, "this source is not yours"), nil
		}
		ch, ok := h.Join(b.pusher())
		if !ok {
			return refusal(call, http.StatusConflict, "Mac offline"), nil
		}
		b.rel = &relay{peer: h, chnl: ch}
		go func() { <-b.doneCh(); h.Leave(ch) }()
	}
	if h := b.rel.host; h != nil {
		if call.Method == methodReply {
			h.Reply(call.Payload)
		}
		return nil, nil
	}
	if err := b.rel.peer.Forward(b.rel.chnl, env); err != nil {
		return refusal(call, http.StatusConflict, "Mac offline"), nil
	}
	return nil, nil
}

// pusher is how this session is written to: the test's hook, or the stream itself.
func (b *bridge) pusher() push {
	if b.push != nil {
		return b.push
	}
	return b.sess.Push
}
