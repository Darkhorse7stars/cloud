// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/rendezvous"
	model "hanzo.ai/iam/pkg/model"
	"zap-proto.io/zip"
)

// home is a signed membership set whose home org is org.
func home(org string) []model.OrgRef { return []model.OrgRef{{Org: org, Role: "member"}} }

type stubWSVerifier struct {
	tokens map[string]cloud.VerifiedIdentity
}

func (v stubWSVerifier) Validate(raw string) (cloud.VerifiedIdentity, error) {
	id, ok := v.tokens[raw]
	if !ok {
		return cloud.VerifiedIdentity{}, errors.New("bad token")
	}
	return id, nil
}

func TestDeviceWSZapRelay(t *testing.T) {
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	s := newService(cloud.Deps{})
	t.Cleanup(func() { _ = s.State.stores.CloseAll() })

	sto, err := s.State.stores.For(namespaceOf("acme"))
	if err != nil {
		t.Fatal(err)
	}
	devRow, _, err := sto.Link(context.Background(), "acme", row{
		Subject: "alice",
		Kind:    "desktop",
		Name:    "ra",
		OS:      "darwin",
		Arch:    "arm64",
		Version: "1.1.88",
		Key:     "dGhpcyBpcyBhIDMyIGJ5dGUgZGV2aWNlIGtleSEhISE",
	}, mint.ID("dev"), time.Now())
	if err != nil {
		t.Fatal(err)
	}

	valid := stubWSVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"tok-alice": {Subject: "alice", User: "alice", Owner: "acme", Orgs: home("acme")},
			"tok-bob":   {Subject: "bob", User: "bob", Owner: "acme", Orgs: home("acme")},
			// An application whose raw sub is a person's id still holds no session.
			"tok-app": {Subject: "alice", User: "app:acme/alice", Kind: principal.App, Owner: "acme", Orgs: home("acme")},
		},
	}
	hub := rendezvous.New(nil, "device", "device offline")
	o := ops{s: s}

	app := zip.New(zip.Config{})
	app.Raw(http.MethodGet, "/v1/devices/:id/zap", func(c *zip.Ctx) error {
		return o.serveZapWS(c, valid, hub)
	})

	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(time.Second) })

	wsURL := "ws://" + ln.Addr().String() + "/v1/devices/" + devRow.ID + "/zap"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Peer before host attaches -> 409 device offline.
	peerEarly, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial peerEarly: %v", err)
	}
	defer peerEarly.CloseNow()
	reqEnv := rpc.BuildRequest(rpc.Call{PromiseID: 1, Method: 42, Payload: []byte("ping"), Cap: []byte("tok-alice")})
	if err := peerEarly.Write(ctx, websocket.MessageBinary, reqEnv); err != nil {
		t.Fatal(err)
	}
	_, rawResp, err := peerEarly.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rpc.ParseResponse(rawResp)
	if err != nil || resp.Status != http.StatusConflict {
		t.Fatalf("expected 409 offline, got status=%d err=%v", resp.Status, err)
	}

	// 2. Host attaches with methodHost.
	hostConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial host: %v", err)
	}
	defer hostConn.CloseNow()
	attachEnv := rpc.BuildRequest(rpc.Call{PromiseID: 1, Method: methodHost, Cap: []byte("tok-alice")})
	if err := hostConn.Write(ctx, websocket.MessageBinary, attachEnv); err != nil {
		t.Fatal(err)
	}
	_, attachAckRaw, err := hostConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attachAck, err := rpc.ParseResponse(attachAckRaw)
	if err != nil || attachAck.Status != http.StatusOK {
		t.Fatalf("expected 200 host attach, got %d err=%v", attachAck.Status, err)
	}

	// 3. Different user (bob) is rejected with 403.
	bobConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bobConn.CloseNow()
	if err := bobConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{PromiseID: 1, Method: 42, Cap: []byte("tok-bob")})); err != nil {
		t.Fatal(err)
	}
	_, bobRaw, err := bobConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bobResp, _ := rpc.ParseResponse(bobRaw)
	if bobResp.Status != http.StatusForbidden {
		t.Fatalf("expected 403 for bob, got %d", bobResp.Status)
	}

	// 3b. An application is refused, whatever its raw sub.
	appConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer appConn.CloseNow()
	if err := appConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{PromiseID: 1, Method: 42, Cap: []byte("tok-app")})); err != nil {
		t.Fatal(err)
	}
	_, appRaw, err := appConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if appResp, _ := rpc.ParseResponse(appRaw); appResp.Status != http.StatusForbidden {
		t.Fatalf("expected 403 for an application, got %d", appResp.Status)
	}

	// 4. Alice's web peer sends request -> host receives channel-framed request -> replies -> peer gets response.
	peerConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer peerConn.CloseNow()
	if err := peerConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{PromiseID: 7, Method: 99, Payload: []byte("list-sessions"), Cap: []byte("tok-alice")})); err != nil {
		t.Fatal(err)
	}

	_, pushedRaw, err := hostConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pushed, err := rpc.ParseResponse(pushedRaw)
	if err != nil || len(pushed.Body) <= 4 {
		t.Fatalf("host did not get channel-framed request: err=%v len=%d", err, len(pushed.Body))
	}
	ch := binary.LittleEndian.Uint32(pushed.Body[:4])
	innerCall, err := rpc.ParseRequest(pushed.Body[4:])
	if err != nil || innerCall.Method != 99 || string(innerCall.Payload) != "list-sessions" {
		t.Fatalf("unexpected inner call: %+v err=%v", innerCall, err)
	}

	replyPayload := rendezvous.Channel(ch, rpc.BuildResponse(http.StatusOK, innerCall.PromiseID, []byte(`{"sessions":["s1"]}`)))
	if err := hostConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{PromiseID: 2, Method: methodReply, Payload: replyPayload})); err != nil {
		t.Fatal(err)
	}

	_, peerRaw, err := peerConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	peerResp, err := rpc.ParseResponse(peerRaw)
	if err != nil || peerResp.Status != http.StatusOK || peerResp.PromiseID != 7 || string(peerResp.Body) != `{"sessions":["s1"]}` {
		t.Fatalf("unexpected peer response: %+v err=%v", peerResp, err)
	}
}
