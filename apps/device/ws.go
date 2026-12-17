// Copyright © 2026 Hanzo AI. MIT License.

package device

// ws.go — ZAP over WebSocket relay for linked personal devices:
//
//	wss://api.hanzo.ai/v1/devices/<id>/zap
//	wss://zap.hanzo.ai/v1/devices/<id>/zap
//
// Both the linked device (host) and any web/mobile client (peer) dial out over
// standard HTTPS WebSockets (works natively through Cloudflare Tunnel with zero
// UDP 443 exposure). Each binary WebSocket frame carries one raw ZAP RPC
// envelope, wire-compatible with apps/dev/relay.go:
//   - First envelope carries the person's IAM bearer in call.Cap.
//   - Device ownership is verified in-process against the device store.
//   - Host attaches with methodHost (0xFFFF0001) and receives peer requests as
//     pushes `[u32 LE channel][request envelope]`, replying via methodReply
//     (0xFFFF0002) with `[u32 LE channel][response envelope]`.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/rendezvous"
	"zap-proto.io/zip"
	"zap-proto.io/zip/wsx"
)

const (
	wsDeviceMaxFrameBytes = 16 << 20
	wsDevicePingInterval  = 30 * time.Second
	wsDeviceIdleTimeout   = 90 * time.Second
	wsDeviceWriteTimeout  = 10 * time.Second

	// Wire-compatible with apps/dev/relay.go.
	methodHost  uint32 = 0xFFFF0001
	methodReply uint32 = 0xFFFF0002
)

type wsVerifier interface {
	Validate(raw string) (cloud.VerifiedIdentity, error)
}

var (
	deviceWSValidatorOnce sync.Once
	deviceWSValidator     wsVerifier
)

func defaultDeviceWSValidator() wsVerifier {
	deviceWSValidatorOnce.Do(func() {
		deviceWSValidator = cloud.NewTokenValidator(cloud.DiscoveryURL(), nil)
	})
	return deviceWSValidator
}

type relayPush = rendezvous.Push

// liveDevices are the hosts attached now, by device id, on this pod and the others.
// newService replaces it with one on the deployment's coord.
var liveDevices = rendezvous.New(nil, "device", "device offline")

// zapWS upgrades GET /v1/devices/:id/zap to a binary WebSocket carrying ZAP RPC
// envelopes.
func (o ops) zapWS(c *zip.Ctx) error {
	return o.serveZapWS(c, defaultDeviceWSValidator(), liveDevices)
}

func (o ops) serveZapWS(c *zip.Ctx, valid wsVerifier, hub *rendezvous.Hub) error {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" || strings.Contains(id, "/") {
		return zip.ErrBadRequest("device id is required")
	}

	return wsx.Upgrade(func(conn *wsx.Conn) error {
		o.runDeviceRelay(conn, id, valid, hub)
		return nil
	}, wsx.Config{
		CheckOrigin: func(*fasthttp.RequestCtx) bool { return true },
	})(c)
}

// checkOwnership is Owns on this service's stores: the relay's rule for a host or a
// peer of the device's session.
func (o ops) checkOwnership(ctx context.Context, org, subject, id string) error {
	sto, err := o.s.State.stores.For(namespaceOf(org))
	if err != nil {
		return err
	}
	return sto.owned(ctx, subject, id)
}

func (o ops) runDeviceRelay(conn *wsx.Conn, id string, valid wsVerifier, hub *rendezvous.Hub) {
	done := make(chan struct{})
	var (
		wmu    sync.Mutex
		closed bool
		host   *rendezvous.Host
		peer   rendezvous.Peer
		ch     uint32
	)
	defer func() {
		wmu.Lock()
		closed = true
		wmu.Unlock()
		close(done)
		if peer != nil {
			peer.Leave(ch)
		}
		if host != nil {
			hub.Detach(id, host)
		}
	}()

	writeBin := func(payload []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		if closed {
			return errors.New("ws closed")
		}
		_ = conn.SetWriteDeadline(time.Now().Add(wsDeviceWriteTimeout))
		return conn.WriteMessage(wsx.BinaryMessage, payload)
	}
	pushFn := func(promiseID, status uint32, body []byte) error {
		return writeBin(rpc.BuildResponse(status, promiseID, body))
	}

	conn.SetReadLimit(wsDeviceMaxFrameBytes)
	_ = conn.SetReadDeadline(time.Now().Add(wsDeviceIdleTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsDeviceIdleTimeout))
	})

	ticker := time.NewTicker(wsDevicePingInterval)
	defer ticker.Stop()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				wmu.Lock()
				if closed {
					wmu.Unlock()
					return
				}
				err := conn.WriteControl(wsx.PingMessage, nil, time.Now().Add(wsDeviceWriteTimeout))
				wmu.Unlock()
				if err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	for {
		typ, env, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsDeviceIdleTimeout))
		if typ != wsx.BinaryMessage || len(env) == 0 {
			continue
		}
		call, err := rpc.ParseRequest(env)
		if err != nil {
			return
		}

		if host == nil && peer == nil {
			if len(call.Cap) == 0 {
				_ = writeBin(rpc.BuildResponse(rpc.StatusUnauthorized, call.PromiseID, []byte("the first envelope carries the IAM bearer")))
				continue
			}
			// The org is the person's home tenant (Home), the org a link over HTTP acts
			// in unselected; the `owner` claim names the app the token was minted
			// through and selects no store.
			who, err := valid.Validate(string(call.Cap))
			org := who.Home()
			if err != nil || who.Subject == "" || org == "" {
				_ = writeBin(rpc.BuildResponse(rpc.StatusUnauthorized, call.PromiseID, []byte("the bearer is not valid")))
				continue
			}
			// A device is keyed on the caller's user id, the subject the registry
			// stores; an application holds no session.
			if consistent(who.User, who.Kind == principal.App) != nil || fleet(who.User) {
				_ = writeBin(rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("an application holds no session")))
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			ownErr := o.checkOwnership(ctx, org, who.User, id)
			cancel()
			if ownErr != nil {
				_ = writeBin(rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("this device is not yours")))
				continue
			}
			if call.Method == methodHost {
				host = hub.Attach(id, rendezvous.Who{Owner: org, Subject: who.User}, pushFn, call.PromiseID)
				if err := writeBin(rpc.BuildResponse(http.StatusOK, call.PromiseID, nil)); err != nil {
					return
				}
				continue
			}
			h := hub.Find(context.Background(), id)
			if h == nil {
				_ = writeBin(rpc.BuildResponse(http.StatusConflict, call.PromiseID, []byte("device offline")))
				continue
			}
			if h.Who() != (rendezvous.Who{Owner: org, Subject: who.User}) {
				_ = writeBin(rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("this device is not yours")))
				continue
			}
			cID, ok := h.Join(pushFn)
			if !ok {
				_ = writeBin(rpc.BuildResponse(http.StatusConflict, call.PromiseID, []byte("device offline")))
				continue
			}
			peer = h
			ch = cID
		}

		if host != nil {
			if call.Method == methodReply {
				host.Reply(call.Payload)
			}
			continue
		}
		if peer != nil {
			if err := peer.Forward(ch, env); err != nil {
				_ = writeBin(rpc.BuildResponse(http.StatusConflict, call.PromiseID, []byte("device offline")))
			}
		}
	}
}
