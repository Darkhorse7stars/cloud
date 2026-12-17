// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"encoding/json"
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
	"zap-proto.io/zip"
)

// banViaFleet links d's key as alice's desktop (claude-1 ready, shared with the
// team) and as a fleet node, proves the key with one fleet beat, and has the org
// admin revoke the fleet seat: hanzod and the hanzo CLI share one key file on a
// host, so honest software makes both rows.
func banViaFleet(t *testing.T, r *rig, d device) (person string) {
	t.Helper()
	person = r.link("alice", "acme", d)
	ps := []SourceProvider{{Provider: "claude", Instance: "claude-1", Kind: "login", State: "ready", Plan: "max", Shared: true}}
	if code, b := r.as(http.MethodPost, "/v1/devices/"+person+"/heartbeat", "alice", "acme", d.beat(person, r.now, ps)); code != http.StatusOK {
		t.Fatalf("person beat: %d %s", code, b)
	}
	if code, b := r.as(http.MethodPatch, "/v1/devices/"+person+"/share", "alice", "acme", map[string]any{"share_scope": "team"}); code != http.StatusOK {
		t.Fatalf("share: %d %s", code, b)
	}
	seat := r.linkNode(grid, d, "lab-host")
	if code, b := r.as(http.MethodPost, "/v1/devices/"+seat+"/heartbeat", grid, "acme", d.nodeBeat(seat, r.now, nil)); code != http.StatusOK {
		t.Fatalf("fleet beat: %d %s", code, b)
	}
	withHdr(r, admin, func() {
		if code, _ := r.as(http.MethodDelete, "/v1/devices/"+seat, "acme-admin", "acme", nil); code != http.StatusOK {
			t.Fatalf("admin revoke: %d", code)
		}
	})
	return person
}

// A banned key's row takes no lease inside the online window its last signed beat
// left open, for its owner or for a teammate it is shared with: 410 revoked, and
// no lease is written.
func TestR4BannedRowDispatchesInWindow(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		d := newDevice(t)
		p := banViaFleet(t, r, d)
		r.now = r.now.Add(30 * time.Second)
		if code, b := r.as(http.MethodPost, "/v1/devices/"+p+"/heartbeat", "alice", "acme", d.beat(p, r.now, nil)); code != http.StatusGone {
			t.Fatalf("the ban does not bind the beat: %d %s", code, b)
		}
		for _, who := range []string{"alice", "bob"} {
			code, b := r.as(http.MethodPost, "/v1/devices/"+p+"/dispatch", who, "acme", map[string]string{"provider": "claude", "instance": "claude-1"})
			if code != http.StatusGone || codeOf(b) != "revoked" {
				t.Errorf("%s dispatches a banned key's row: want 410 revoked, got %d %s", who, code, b)
			}
		}
		sto, _ := r.sto.For(namespaceOf("acme"))
		var n int
		if err := sto.db.QueryRow(`SELECT COUNT(*) FROM source_lease WHERE source=$1`, p).Scan(&n); err != nil || n != 0 {
			t.Errorf("a banned key's row holds %d leases (%v)", n, err)
		}
	})
}

// A banned key's row hosts no session: the relay refuses its owner as host and as
// peer (403), and the plane's Owns answers no.
func TestR4BannedRowHostsTheRelay(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		s := newService(cloud.Deps{})
		t.Cleanup(func() { _ = s.State.stores.CloseAll() })
		mounted = s
		t.Cleanup(func() { mounted = nil })
		sto, err := s.State.stores.For(namespaceOf("acme"))
		if err != nil {
			t.Fatal(err)
		}
		ctx0 := context.Background()
		const k = "dGhpcyBpcyBhIDMyIGJ5dGUgZGV2aWNlIGtleSEhISE"
		now := time.Now()
		dev, _, err := sto.Link(ctx0, "acme", row{Subject: "alice", Kind: "desktop", Name: "mac", OS: "darwin", Arch: "arm64", Version: "1", Key: k}, mint.ID("dev"), now)
		if err != nil {
			t.Fatal(err)
		}
		seat, _, err := sto.Link(ctx0, "acme", row{Subject: grid, Kind: "node", Name: "lab", OS: "linux", Arch: "amd64", Version: "1", Key: k}, mint.ID("dev"), now)
		if err != nil {
			t.Fatal(err)
		}
		o := ops{s: s}
		if err := o.checkOwnership(ctx0, "acme", "alice", dev.ID); err != nil {
			t.Fatalf("before the ban: %v", err)
		}
		if err := sto.Beat(ctx0, grid, seat.ID, beat{At: now.Unix(), Version: "1"}, now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := sto.RevokeFleet(ctx0, seat.ID, now); err != nil {
			t.Fatal(err)
		}
		if err := o.checkOwnership(ctx0, "acme", "alice", dev.ID); !errors.Is(err, errKeyRevoked) {
			t.Errorf("the relay's rule admits a banned key's row: %v", err)
		}
		if err := Owns(ctx0, "acme", "alice", dev.ID); err == nil {
			t.Error("Owns admits a banned key's row")
		}

		valid := stubWSVerifier{tokens: map[string]cloud.VerifiedIdentity{
			"alice": {Subject: "alice", User: "alice", Owner: "acme", Kind: principal.Person, Orgs: home("acme")},
		}}
		hub := rendezvous.New(nil, "device", "device offline")
		app := zip.New(zip.Config{})
		app.Raw(http.MethodGet, "/v1/devices/:id/zap", func(c *zip.Ctx) error { return o.serveZapWS(c, valid, hub) })
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = app.Fiber().Listener(ln) }()
		t.Cleanup(func() { _ = app.Fiber().ShutdownWithTimeout(time.Second) })
		ctx, cancel := context.WithTimeout(ctx0, 5*time.Second)
		defer cancel()
		for _, call := range []rpc.Call{
			{PromiseID: 1, Method: methodHost, Cap: []byte("alice")},
			{PromiseID: 7, Method: 99, Payload: []byte("hi"), Cap: []byte("alice")},
		} {
			c, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/v1/devices/"+dev.ID+"/zap", nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.CloseNow() })
			if err := c.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(call)); err != nil {
				t.Fatal(err)
			}
			_, raw, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := rpc.ParseResponse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Status != http.StatusForbidden {
				t.Errorf("method %d on a banned key's row: want 403, got %d", call.Method, resp.Status)
			}
		}
	})
}

// A fleet seat an application linked under a member's public key, never beaten and
// then revoked in an admin's sweep, binds no person: the member's own device beats,
// reports usage and relinks. The key stays banned for every application.
func TestR4UnprovenFleetSeatBansAPerson(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		d := newDevice(t)
		p := r.link("alice", "acme", d)
		if code, b := r.as(http.MethodPost, "/v1/devices/"+p+"/heartbeat", "alice", "acme", d.beat(p, r.now, nil)); code != http.StatusOK {
			t.Fatalf("beat: %d %s", code, b)
		}
		planted := r.linkNode("app:acme/acme-ops", device{pub: d.pub}, "stale-17")
		withHdr(r, admin, func() {
			if code, b := r.as(http.MethodPost, "/v1/devices/revoke", "acme-admin", "acme", FleetRevoke{IDs: []string{planted}}); code != http.StatusOK {
				t.Fatalf("admin sweep: %d %s", code, b)
			}
		})
		r.now = r.now.Add(time.Minute)
		if code, b := r.as(http.MethodPost, "/v1/devices/"+p+"/heartbeat", "alice", "acme", d.beat(p, r.now, nil)); code != http.StatusOK {
			t.Errorf("the member's beat: want 200, got %d %s", code, b)
		}
		if code, b := r.report("alice", "acme", d, p, report(p, nil)); code != http.StatusOK {
			t.Errorf("the member's usage: want 200, got %d %s", code, b)
		}
		code, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", d.link("mac"))
		var out DeviceLinked
		_ = json.Unmarshal([]byte(b), &out)
		if code != http.StatusOK || out.ID != p {
			t.Errorf("the member's relink: want 200 refreshing %s, got %d %s", p, code, b)
		}
		for _, app := range []string{"app:acme/acme-ops", grid} {
			if code, b := r.as(http.MethodPost, "/v1/devices", app, "acme", d.node("stale-17")); code != http.StatusGone {
				t.Errorf("%s links the key: want 410, got %d %s", app, code, b)
			}
		}
	})
}

// A usage cost model PostgreSQL would refuse is the caller's 400 on both engines,
// never the registry's 500 and never driver text.
func TestR4UsageNulModel(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		d := newDevice(t)
		id := r.link("alice", "acme", d)
		body := report(id, func(m map[string]any) {
			m["cost"].([]any)[0].(map[string]any)["model"] = "son\x00net"
		})
		if code, b := r.report("alice", "acme", d, id, body); code != http.StatusBadRequest {
			t.Errorf("a NUL in a cost model: want 400, got %d %s", code, b)
		}
		if code, b := r.report("alice", "acme", d, id, report(id, nil)); code != http.StatusOK {
			t.Errorf("a refused report holds the throttle: want 200, got %d %s", code, b)
		}
	})
}
