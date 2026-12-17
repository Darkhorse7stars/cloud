package dev

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/sdk"
	iam "hanzo.ai/iam/pkg/model"
	"zap-proto.io/zip"
)

type wsTestVerifier struct {
	id cloud.VerifiedIdentity
}

func (v wsTestVerifier) Validate(raw string) (cloud.VerifiedIdentity, error) {
	if raw == "good-token" {
		return v.id, nil
	}
	return cloud.VerifiedIdentity{}, errors.New("invalid")
}

func TestDevWSZapRelayAndAuth(t *testing.T) {
	origOwned := owned
	owned = func(_ context.Context, _, _, _ string) error { return nil }
	t.Cleanup(func() { owned = origOwned })

	valid := wsTestVerifier{id: cloud.VerifiedIdentity{Subject: "alice", Owner: "acme", Orgs: []iam.OrgRef{{Org: "acme", Role: "member"}}}}
	app := zip.New(zip.Config{})
	app.Raw(http.MethodGet, "/v1/dev/zap/:id", func(c *zip.Ctx) error {
		return serveWSZap(c, valid)
	})

	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(time.Second) })

	wsURL := "ws://" + ln.Addr().String() + "/v1/dev/zap/src_ws_test"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Unauthenticated first envelope -> 401.
	c1, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.CloseNow()
	if err := c1.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{PromiseID: 1, Method: methodHost})); err != nil {
		t.Fatal(err)
	}
	_, raw1, err := c1.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := rpc.ParseResponse(raw1)
	if err != nil || r1.Status != rpc.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer, got status=%d err=%v", r1.Status, err)
	}

	// Valid host attach -> 200 OK.
	if err := c1.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{PromiseID: 2, Method: methodHost, Cap: []byte("good-token")})); err != nil {
		t.Fatal(err)
	}
	_, raw2, err := c1.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := rpc.ParseResponse(raw2)
	if err != nil || r2.Status != http.StatusOK {
		t.Fatalf("expected 200 host attach, got status=%d err=%v", r2.Status, err)
	}
}
