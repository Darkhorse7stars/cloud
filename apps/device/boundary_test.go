// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/rendezvous"
	"zap-proto.io/zip"
)

// rawBeat signs doc verbatim, so a test can send bytes json.Marshal never writes.
func rawBeat(d device, id, doc string) *SourceBeat {
	return &SourceBeat{ID: id, Beat: doc, Sig: base64.RawURLEncoding.EncodeToString(ed25519.Sign(d.priv, beatMessage(id, doc)))}
}

// withHdr runs f with h as the boundary's headers.
func withHdr(r *rig, h map[string]string, f func()) {
	old := r.hdr
	r.hdr = h
	defer func() { r.hdr = old }()
	f()
}

// revokes are the device.revoke audit records, oldest first.
func (r *rig) revokes() []audit.Record {
	r.t.Helper()
	recs, _, err := r.audit.Query(context.Background(), audit.Filter{Limit: 5000})
	if err != nil {
		r.t.Fatalf("audit query: %v", err)
	}
	var out []audit.Record
	for _, rec := range recs {
		if rec.Action == "device.revoke" {
			out = append(out, rec)
		}
	}
	slices.SortFunc(out, func(a, b audit.Record) int { return cmp.Compare(a.Seq, b.Seq) })
	return out
}

func TestAnApplicationCannotRevokeASibling(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		a := r.linkNode(grid, newDevice(t), "dgx")
		if code, _ := r.as(http.MethodDelete, "/v1/devices/"+a, grid, "acme", nil); code != http.StatusForbidden {
			t.Fatalf("an application revoking a sibling: want 403, got %d", code)
		}
	})
}

func TestARevokedKeyIsGoneForItsOwner(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		dgx := newDevice(t)
		a := r.linkNode(grid, dgx, "dgx")
		withHdr(r, admin, func() {
			if code, b := r.as(http.MethodDelete, "/v1/devices/"+a, "acme-admin", "acme", nil); code != http.StatusOK {
				t.Fatalf("admin revoke: %d %s", code, b)
			}
		})
		if code, _ := r.as(http.MethodPost, "/v1/devices", grid, "acme", dgx.node("dgx")); code != http.StatusGone {
			t.Fatalf("relink by the same owner: want 410, got %d", code)
		}
		r.now = r.now.Add(time.Minute)
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+a+"/heartbeat", grid, "acme", dgx.nodeBeat(a, r.now, nil)); code != http.StatusGone {
			t.Fatalf("beat of a revoked device: want 410, got %d", code)
		}
	})
}

func TestKindAndSubjectMustAgree(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		withHdr(r, map[string]string{"X-User-IsApp": ""}, func() {
			if code, _ := r.as(http.MethodPost, "/v1/devices", grid, "acme", newDevice(t).node("n")); code != http.StatusForbidden {
				t.Fatalf("an app: subject the boundary did not mark an application: want 403, got %d", code)
			}
		})
		withHdr(r, map[string]string{"X-User-IsApp": "true"}, func() {
			if code, _ := r.as(http.MethodGet, "/v1/devices", "alice", "acme", nil); code != http.StatusForbidden {
				t.Fatalf("an application with a person's subject: want 403, got %d", code)
			}
		})
	})
}

func TestATamperedOrReplayedBeatIsRefused(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		d := newDevice(t)
		id := r.link("alice", "acme", d)
		b := d.beat(id, t0, nil)
		b.Beat = strings.Replace(b.Beat, `"version":"1.8.4"`, `"version":"1.8.4","accelerator":"NVIDIA B200 x8"`, 1)
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", b); code != http.StatusUnauthorized {
			t.Fatalf("tampered beat: want 401, got %d", code)
		}
		ok := d.beat(id, t0, nil)
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", ok); code != http.StatusOK {
			t.Fatalf("beat: %d", code)
		}
		r.now = r.now.Add(11 * time.Second)
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", ok); code != http.StatusConflict {
			t.Fatalf("replayed beat: want 409, got %d", code)
		}
	})
}

func TestBulkRevokeStaysInTheActingOrg(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		code, body := r.as(http.MethodPost, "/v1/devices", "app:beta/hanzo-grid", "beta", newDevice(t).node("b1"))
		if code != http.StatusCreated {
			t.Fatalf("beta link: %d %s", code, body)
		}
		var out DeviceLinked
		_ = json.Unmarshal([]byte(body), &out)
		// An admin of acme acting in beta.
		withHdr(r, map[string]string{"X-User-IsOrgAdmin": "true", "X-User-Owner": "acme"}, func() {
			if code, b := r.as(http.MethodPost, "/v1/devices/revoke", "acme-admin", "beta", FleetRevoke{IDs: []string{out.ID}}); code != http.StatusForbidden {
				t.Fatalf("an admin of another org: want 403, got %d %s", code, b)
			}
		})
		// A SuperAdmin acting in beta revokes only in their own org.
		withHdr(r, map[string]string{"X-User-IsOrgAdmin": "true", "X-User-Owner": "admin", "X-User-IsAdmin": "true"}, func() {
			if code, _ := r.as(http.MethodPost, "/v1/devices/revoke", "root", "beta", FleetRevoke{IDs: []string{out.ID}}); code != http.StatusForbidden {
				t.Fatalf("a SuperAdmin acting in another org: want 403, got %d", code)
			}
		})
		// beta's id named in acme is missing: the store is acme's.
		withHdr(r, admin, func() {
			code, b := r.as(http.MethodPost, "/v1/devices/revoke", "acme-admin", "acme", FleetRevoke{IDs: []string{out.ID}})
			if code != http.StatusOK || !strings.Contains(b, `"missing":["`+out.ID+`"]`) {
				t.Fatalf("another org's id: %d %s", code, b)
			}
		})
	})
}

func TestBulkRevokeSkipsPersonDevices(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		p := r.link("alice", "acme", newDevice(t))
		withHdr(r, admin, func() {
			code, b := r.as(http.MethodPost, "/v1/devices/revoke", "acme-admin", "acme", FleetRevoke{IDs: []string{p}})
			if code != http.StatusOK || !strings.Contains(b, `"missing":["`+p+`"]`) {
				t.Fatalf("a person's device in a fleet revoke: %d %s", code, b)
			}
		})
	})
}

// A key a signed beat proved, once revoked, links under no subject of the org: not a
// person's, not another application's.
func TestABeatProvenRevokedKeyLinksNowhereInTheOrg(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		dgx := newDevice(t)
		a := r.linkNode(grid, dgx, "dgx")
		if code, b := r.as(http.MethodPost, "/v1/devices/"+a+"/heartbeat", grid, "acme", dgx.nodeBeat(a, r.now, nil)); code != http.StatusOK {
			t.Fatalf("beat: %d %s", code, b)
		}
		withHdr(r, admin, func() {
			if code, _ := r.as(http.MethodDelete, "/v1/devices/"+a, "acme-admin", "acme", nil); code != http.StatusOK {
				t.Fatalf("admin revoke: %d", code)
			}
		})
		l := dgx.link("dgx")
		if code, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", l); code != http.StatusGone {
			t.Fatalf("the revoked key as a person's desktop: want 410, got %d %s", code, b)
		}
		if code, b := r.as(http.MethodPost, "/v1/devices", "app:acme/acme-ci", "acme", dgx.node("dgx")); code != http.StatusGone {
			t.Fatalf("the revoked key under another application: want 410, got %d %s", code, b)
		}
		if got := r.list("bob", "?scope=team"); got.Total != 0 {
			t.Fatalf("a revoked key is back in the org's view: %+v", got)
		}
		// Another org is another store: the key is not banned there.
		if code, b := r.as(http.MethodPost, "/v1/devices", "app:beta/hanzo-grid", "beta", dgx.node("dgx")); code != http.StatusCreated {
			t.Fatalf("the key in another org: want 201, got %d %s", code, b)
		}
	})
}

// Linking proves nothing about a key, so a revoked row its key never beat on bans
// only its own subject: a member cannot ban someone else's key by linking it.
func TestAnUnprovenRevokedKeyBindsOnlyItsSubject(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		mac := newDevice(t)
		code, body := r.as(http.MethodPost, "/v1/devices", "mallory", "acme", mac.link("not mine"))
		if code != http.StatusCreated {
			t.Fatalf("mallory links alice's public key: %d %s", code, body)
		}
		var m DeviceLinked
		_ = json.Unmarshal([]byte(body), &m)
		if code, _ := r.as(http.MethodDelete, "/v1/devices/"+m.ID, "mallory", "acme", nil); code != http.StatusOK {
			t.Fatalf("mallory revokes: %d", code)
		}
		if code, _ := r.as(http.MethodPost, "/v1/devices", "mallory", "acme", mac.link("not mine")); code != http.StatusGone {
			t.Fatalf("mallory relinks the key she revoked: want 410, got %d", code)
		}
		id := r.link("alice", "acme", mac)
		if code, b := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", mac.beat(id, r.now, nil)); code != http.StatusOK {
			t.Fatalf("alice beats her own key: %d %s", code, b)
		}
	})
}

// An admin of an org they merely belong to does not administer its fleet: the
// device predicate also demands the home org be the acted one.
func TestAMemberOrgAdminCannotRevokeTheFleet(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		a := r.linkNode(grid, newDevice(t), "dgx")
		withHdr(r, map[string]string{"X-User-IsOrgAdmin": "true", "X-User-Owner": "zach-home"}, func() {
			if code, _ := r.as(http.MethodDelete, "/v1/devices/"+a, "zach", "acme", nil); code != http.StatusNotFound {
				t.Fatalf("an admin of a member org: want 404, got %d", code)
			}
		})
	})
}

// A revoke is audited once, on the call that revoked: a repeated id, a repeated
// call and a single revoke of an already revoked device add nothing. The row names
// the authority it was taken under, and isAdmin is the SuperAdmin bit alone.
func TestRevokeAuditsEachTransitionOnce(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		a := r.linkNode(grid, newDevice(t), "dgx")
		ids := make([]string, maxFleet)
		for i := range ids {
			ids[i] = a
		}
		withHdr(r, admin, func() {
			code, b := r.as(http.MethodPost, "/v1/devices/revoke", "acme-admin", "acme", FleetRevoke{IDs: ids})
			if code != http.StatusOK || b != `{"revoked":["`+a+`"],"missing":[]}` {
				t.Fatalf("bulk revoke of one id 1024 times: %d %.200s", code, b)
			}
			if code, _ := r.as(http.MethodPost, "/v1/devices/revoke", "acme-admin", "acme", FleetRevoke{IDs: ids[:2]}); code != http.StatusOK {
				t.Fatalf("second bulk revoke: %d", code)
			}
			if code, _ := r.as(http.MethodDelete, "/v1/devices/"+a, "acme-admin", "acme", nil); code != http.StatusOK {
				t.Fatalf("single revoke of a revoked device: %d", code)
			}
		})
		recs := r.revokes()
		if len(recs) != 1 {
			t.Fatalf("one device revoked once: want 1 device.revoke row, got %d", len(recs))
		}
		var after map[string]string
		_ = json.Unmarshal(recs[0].After, &after)
		if recs[0].Auth.IsAdmin || after["authority"] != "org-admin" || after["owner"] != grid || recs[0].Actor.Sub != "acme-admin" {
			t.Fatalf("an org admin's revoke: isAdmin=%v after=%v actor=%+v", recs[0].Auth.IsAdmin, after, recs[0].Actor)
		}

		// A SuperAdmin revoking in their own org carries the SuperAdmin bit.
		code, body := r.as(http.MethodPost, "/v1/devices", "app:admin/hanzo-grid", "admin", newDevice(t).node("ops"))
		if code != http.StatusCreated {
			t.Fatalf("admin-org link: %d %s", code, body)
		}
		var ops DeviceLinked
		_ = json.Unmarshal([]byte(body), &ops)
		withHdr(r, map[string]string{"X-User-IsOrgAdmin": "true", "X-User-Owner": "admin", "X-User-IsAdmin": "true"}, func() {
			if code, b := r.as(http.MethodDelete, "/v1/devices/"+ops.ID, "root", "admin", nil); code != http.StatusOK {
				t.Fatalf("SuperAdmin revoke: %d %s", code, b)
			}
		})
		recs = r.revokes()
		if len(recs) != 2 || recs[1].Resource.ID != ops.ID || !recs[1].Auth.IsAdmin {
			t.Fatalf("a SuperAdmin's revoke: %+v", recs)
		}

		// A person revoking their own device twice is one row, not flagged.
		mac := r.link("alice", "acme", newDevice(t))
		for range 2 {
			if code, _ := r.as(http.MethodDelete, "/v1/devices/"+mac, "alice", "acme", nil); code != http.StatusOK {
				t.Fatalf("person revoke: %d", code)
			}
		}
		recs = r.revokes()
		if len(recs) != 3 || recs[2].Resource.ID != mac || recs[2].Auth.IsAdmin {
			t.Fatalf("a person's revoke: %+v", recs)
		}
	})
}

// Text the store cannot hold is the caller's error: 400, never 500.
func TestANulIsABadRequest(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		d := newDevice(t)
		id := r.link("alice", "acme", d)
		for i := range 20 {
			doc := fmt.Sprintf(`{"at":%q,"version":"1.8.4\u0000%d","zap":"","providers":[],"busy":0}`, r.now.Add(time.Duration(i)*time.Second).Format(time.RFC3339), i)
			if code, _ := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", rawBeat(d, id, doc)); code != http.StatusBadRequest {
				t.Fatalf("NUL in a signed version #%d: want 400, got %d", i, code)
			}
		}
		ps := []SourceProvider{{Provider: "claude", Instance: "claude\u00001", Kind: "login", State: "ready"}}
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", d.beat(id, r.now, ps)); code != http.StatusBadRequest {
			t.Fatalf("NUL in a signed provider instance: want 400, got %d", code)
		}
		// Nothing was recorded: the next good beat is the first.
		if code, b := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", d.beat(id, r.now, nil)); code != http.StatusOK {
			t.Fatalf("a good beat after refused ones: %d %s", code, b)
		}
		if code, _ := r.as(http.MethodPost, "/v1/devices", "alice", "acme", newDevice(t).link("a\u0000b")); code != http.StatusBadRequest {
			t.Fatalf("NUL in a link name: want 400, got %d", code)
		}
	})
}

// A body without a beat document (a heartbeat/1 client) is malformed, not an
// authentication failure a client answers by refreshing its token.
func TestABeatlessBodyIsABadRequest(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		d := newDevice(t)
		id := r.link("alice", "acme", d)
		v1 := map[string]any{"at": t0.Format(time.RFC3339), "version": "1.8.4", "zap": "", "providers": []any{}, "busy": 0, "sig": "AAAA"}
		if code, b := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", v1); code != http.StatusBadRequest {
			t.Fatalf("a v1 body: want 400, got %d %s", code, b)
		}
		if code, b := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", rawBeat(d, id, "")); code != http.StatusBadRequest {
			t.Fatalf("an empty beat, signed: want 400, got %d %s", code, b)
		}
	})
}

// The ZAP session finds a device in the person's home org, whichever app minted
// the token; a token naming no home org is refused.
func TestTheZapSessionFindsTheDeviceInTheHomeOrg(t *testing.T) {
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	s := newService(cloud.Deps{})
	t.Cleanup(func() { _ = s.State.stores.CloseAll() })
	sto, err := s.State.stores.For(namespaceOf("acme"))
	if err != nil {
		t.Fatal(err)
	}
	dev, _, err := sto.Link(context.Background(), "acme", row{Subject: "alice", Kind: "desktop", Name: "ra", OS: "darwin", Arch: "arm64", Version: "1", Key: "dGhpcyBpcyBhIDMyIGJ5dGUgZGV2aWNlIGtleSEhISE"}, mint.ID("dev"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	valid := stubWSVerifier{tokens: map[string]cloud.VerifiedIdentity{
		"home":      {Subject: "alice", User: "alice", Owner: "acme", Kind: principal.Person, Orgs: home("acme")},
		"viaApp":    {Subject: "alice", User: "alice", Owner: "hanzo", Kind: principal.Person, Orgs: home("acme")},
		"elsewhere": {Subject: "alice", User: "alice", Owner: "acme", Kind: principal.Person, Orgs: home("beta")},
		"homeless":  {Subject: "alice", User: "alice", Owner: "acme", Kind: principal.Person},
		"mixed":     {Subject: "x", User: "app:acme/x", Owner: "acme", Kind: principal.Person, Orgs: home("acme")},
	}}
	hub := rendezvous.New(nil, "device", "device offline")
	o := ops{s: s}
	app := zip.New(zip.Config{})
	app.Raw(http.MethodGet, "/v1/devices/:id/zap", func(c *zip.Ctx) error { return o.serveZapWS(c, valid, hub) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Fiber().Listener(ln) }()
	t.Cleanup(func() { _ = app.Fiber().ShutdownWithTimeout(time.Second) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/v1/devices/"+dev.ID+"/zap", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		return c
	}
	send := func(c *websocket.Conn, call rpc.Call) {
		if err := c.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(call)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c *websocket.Conn) rpc.Response {
		_, raw, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rpc.ParseResponse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for tok, want := range map[string]uint32{"mixed": http.StatusForbidden, "elsewhere": http.StatusForbidden, "homeless": rpc.StatusUnauthorized} {
		c := dial()
		send(c, rpc.Call{PromiseID: 1, Method: methodHost, Cap: []byte(tok)})
		if got := read(c).Status; got != want {
			t.Errorf("%s: want %d, got %d", tok, want, got)
		}
	}
	// The host attaches through another org's app; the phone, through the home org's,
	// joins it: both are alice in acme.
	host := dial()
	send(host, rpc.Call{PromiseID: 1, Method: methodHost, Cap: []byte("viaApp")})
	if got := read(host).Status; got != http.StatusOK {
		t.Fatalf("host through another org's app: want 200, got %d", got)
	}
	phone := dial()
	send(phone, rpc.Call{PromiseID: 7, Method: 99, Payload: []byte("hi"), Cap: []byte("home")})
	if pushed := read(host); pushed.PromiseID != 1 || len(pushed.Body) <= 4 {
		t.Fatalf("the phone did not reach the host: %+v", pushed)
	}
}

// respell is a second spelling of key's 32 bytes: the decoder ignores the two
// unused low bits of the last character, so flipping one changes the text and not
// the key.
func respell(t *testing.T, key string) string {
	t.Helper()
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	i := strings.IndexByte(alpha, key[len(key)-1])
	other := key[:len(key)-1] + string(alpha[i^1])
	a, _ := base64.RawURLEncoding.DecodeString(key)
	b, err := base64.RawURLEncoding.DecodeString(other)
	if err != nil || !bytes.Equal(a, b) || other == key {
		t.Fatalf("not a second spelling of the key: %v", err)
	}
	return other
}

// broken is key with a line break inside, which the decoder skips.
func broken(key string) string { return key[:20] + "\n" + key[20:] }

// A key has one spelling. A second one of a revoked key is refused 400, not linked
// past the ban, and a second one of an active key does not make it two rows.
func TestARevokedKeyCannotBeSpelledAgain(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		d := newDevice(t)
		id := r.link("alice", "acme", d)
		if code, _ := r.as(http.MethodDelete, "/v1/devices/"+id, "alice", "acme", nil); code != http.StatusOK {
			t.Fatalf("revoke: %d", code)
		}
		for key, want := range map[string]int{d.pub: http.StatusGone, respell(t, d.pub): http.StatusBadRequest, broken(d.pub): http.StatusBadRequest} {
			l := d.link("mac")
			l["key"] = key
			if code, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", l); code != want {
				t.Errorf("relink as %q: want %d, got %d %s", key, want, code, b)
			}
		}
		e := newDevice(t)
		r.link("alice", "acme", e)
		l := e.link("mac2")
		l["key"] = respell(t, e.pub)
		if code, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", l); code != http.StatusBadRequest {
			t.Fatalf("an active key spelled again: want 400, got %d %s", code, b)
		}
		if got := r.list("alice", ""); got.Total != 1 {
			t.Fatalf("one key, %d rows", got.Total)
		}
	})
}

// A fleet seat an admin revoked after it beat does not come back under another
// spelling, as a fleet node or as a person's desktop.
func TestARevokedFleetSeatCannotBeSpelledBack(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		dgx := newDevice(t)
		a := r.linkNode(grid, dgx, "dgx")
		if code, b := r.as(http.MethodPost, "/v1/devices/"+a+"/heartbeat", grid, "acme", dgx.nodeBeat(a, r.now, nil)); code != http.StatusOK {
			t.Fatalf("beat: %d %s", code, b)
		}
		withHdr(r, admin, func() {
			if code, _ := r.as(http.MethodDelete, "/v1/devices/"+a, "acme-admin", "acme", nil); code != http.StatusOK {
				t.Fatalf("admin revoke: %d", code)
			}
		})
		for key, want := range map[string]int{dgx.pub: http.StatusGone, respell(t, dgx.pub): http.StatusBadRequest, broken(dgx.pub): http.StatusBadRequest} {
			n := dgx.node("dgx")
			n["key"] = key
			if code, b := r.as(http.MethodPost, "/v1/devices", grid, "acme", n); code != want {
				t.Errorf("fleet relink as %q: want %d, got %d %s", key, want, code, b)
			}
			l := dgx.link("dgx")
			l["key"] = key
			if code, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", l); code != want {
				t.Errorf("a desktop as %q: want %d, got %d %s", key, want, code, b)
			}
		}
		if got := r.list("bob", "?scope=team"); got.Total != 0 {
			t.Fatalf("a revoked seat is back in the org's view: %+v", got)
		}
	})
}

// A line break is no part of a key or a signature: a link carrying one is 400, and
// a beat whose signature carries one is 401 like any other bad signature.
func TestALineBreakIsNoPartOfAKey(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		d := newDevice(t)
		l := d.link("mac")
		l["key"] = broken(d.pub)
		if code, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", l); code != http.StatusBadRequest {
			t.Fatalf("a key with a line break: want 400, got %d %s", code, b)
		}
		id := r.link("alice", "acme", d)
		b := d.beat(id, r.now, nil)
		b.Sig = broken(b.Sig)
		if code, body := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", "alice", "acme", b); code != http.StatusUnauthorized {
			t.Fatalf("a signature with a line break: want 401, got %d %s", code, body)
		}
	})
}

// A ban reaches every row holding the key: a row another subject linked before the
// key was banned neither beats, reports usage nor relinks. hanzod and the CLI share
// one key file, so honest software makes such a row.
func TestABannedKeyActsThroughNoRow(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		dgx := newDevice(t)
		a := r.linkNode(grid, dgx, "dgx")
		p := r.link("alice", "acme", dgx)
		if code, b := r.as(http.MethodPost, "/v1/devices/"+a+"/heartbeat", grid, "acme", dgx.nodeBeat(a, r.now, nil)); code != http.StatusOK {
			t.Fatalf("fleet beat: %d %s", code, b)
		}
		withHdr(r, admin, func() {
			if code, _ := r.as(http.MethodDelete, "/v1/devices/"+a, "acme-admin", "acme", nil); code != http.StatusOK {
				t.Fatalf("admin revoke: %d", code)
			}
		})
		r.now = r.now.Add(time.Minute)
		if code, b := r.as(http.MethodPost, "/v1/devices/"+p+"/heartbeat", "alice", "acme", dgx.beat(p, r.now, nil)); code != http.StatusGone {
			t.Errorf("a beat through a row linked before the ban: want 410, got %d %s", code, b)
		}
		if code, b := r.report("alice", "acme", dgx, p, report(p, nil)); code != http.StatusGone {
			t.Errorf("a usage report through it: want 410, got %d %s", code, b)
		}
		if code, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", dgx.link("dgx")); code != http.StatusGone {
			t.Errorf("a relink of it: want 410, got %d %s", code, b)
		}
	})
}

// A fleet seat revoked before it ever beat bans its key for every application, and
// for no person: linking takes only a public key, so a row the key never signed on
// says nothing about the person who holds it.
func TestAnUnbeatenRevokedFleetSeatBindsOnlyApplications(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		dgx := newDevice(t)
		a := r.linkNode(grid, dgx, "dgx")
		withHdr(r, admin, func() {
			if code, _ := r.as(http.MethodDelete, "/v1/devices/"+a, "acme-admin", "acme", nil); code != http.StatusOK {
				t.Fatalf("admin revoke: %d", code)
			}
		})
		if code, b := r.as(http.MethodPost, "/v1/devices", "app:acme/acme-ci", "acme", dgx.node("dgx")); code != http.StatusGone {
			t.Errorf("under another application: want 410, got %d %s", code, b)
		}
		if code, b := r.as(http.MethodPost, "/v1/devices", "alice", "acme", dgx.link("dgx")); code != http.StatusCreated {
			t.Errorf("as a person's desktop: want 201, got %d %s", code, b)
		}
		if got := r.list("bob", "?scope=team"); got.Total != 0 {
			t.Fatalf("a revoked seat is back in the org's view: %+v", got)
		}
	})
}

// An id the registry never minted names nothing: every route that takes one answers
// 404 (a bulk revoke, missing) without asking the store, and no answer carries the
// store's text.
func TestAnUnmintedIDNamesNothing(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		d := newDevice(t)
		id := r.link("alice", "acme", d)
		hex := id[len("dev_"):]
		for _, bad := range []string{"dev_\x00x", "dev_" + hex[:31] + "\x00", "dev_" + strings.ToUpper(hex), "dev_" + hex[:31], "dev_" + hex + "0", "acct_" + hex} {
			p := "/v1/devices/" + url.PathEscape(bad)
			type call struct {
				name, method, path, user string
				hdr                      map[string]string
				body                     any
				want                     int
			}
			for _, c := range []call{
				{"get", http.MethodGet, p, "alice", nil, nil, http.StatusNotFound},
				{"revoke", http.MethodDelete, p, "alice", nil, nil, http.StatusNotFound},
				{"admin revoke", http.MethodDelete, p, "acme-admin", admin, nil, http.StatusNotFound},
				{"heartbeat", http.MethodPost, p + "/heartbeat", "alice", nil, &SourceBeat{Beat: "{}", Sig: "AA"}, http.StatusNotFound},
				{"share", http.MethodPatch, p + "/share", "alice", nil, map[string]string{"share_scope": "team"}, http.StatusNotFound},
				{"dispatch", http.MethodPost, p + "/dispatch", "alice", nil, map[string]string{"provider": "claude", "instance": "c"}, http.StatusNotFound},
				{"release", http.MethodDelete, "/v1/devices/" + id + "/dispatch/" + url.PathEscape(strings.Replace(bad, "dev_", "lse_", 1)), "alice", nil, nil, http.StatusNotFound},
				{"account delete", http.MethodDelete, "/v1/devices/accounts/" + url.PathEscape(strings.Replace(bad, "dev_", "acct_", 1)), "alice", nil, nil, http.StatusNotFound},
				{"account share", http.MethodPatch, "/v1/devices/accounts/" + url.PathEscape(strings.Replace(bad, "dev_", "acct_", 1)) + "/share", "alice", nil, map[string]string{"share_scope": "team"}, http.StatusNotFound},
				{"bulk revoke", http.MethodPost, "/v1/devices/revoke", "acme-admin", admin, FleetRevoke{IDs: []string{bad}}, http.StatusOK},
			} {
				var code int
				var b string
				withHdr(r, c.hdr, func() { code, b = r.as(c.method, c.path, c.user, "acme", c.body) })
				if code != c.want || strings.Contains(b, "SQLSTATE") || strings.Contains(b, "byte sequence") || strings.Contains(b, "sql:") {
					t.Errorf("%s %q: want %d, got %d %s", c.name, bad, c.want, code, b)
				}
				if c.name == "bulk revoke" && !strings.Contains(b, `"revoked":[]`) {
					t.Errorf("bulk revoke %q: want it missing, got %s", bad, b)
				}
			}
			if code, b := r.send(p+"/usage", "alice", "acme", []byte(`{}`), "AA"); code != http.StatusNotFound {
				t.Errorf("usage %q: want 404, got %d %s", bad, code, b)
			}
		}
	})
}

// A store fault is ours to read: the caller gets 500 and a fixed sentence, none of
// the driver's text.
func TestAStoreFaultSaysNothingOfTheStore(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		id := r.link("alice", "acme", newDevice(t))
		sto, err := r.sto.For(namespaceOf("acme"))
		if err != nil {
			t.Fatal(err)
		}
		_ = sto.db.Close()
		for _, p := range []string{"/v1/devices", "/v1/devices/" + id} {
			code, b := r.as(http.MethodGet, p, "alice", "acme", nil)
			if code != http.StatusInternalServerError || !strings.Contains(b, "the device registry failed") || strings.Contains(b, "closed") {
				t.Errorf("GET %s on a closed store: %d %s", p, code, b)
			}
		}
	})
}

// The ban reads the key on every link, beat and usage report under the org's write
// lock, so the key is indexed, and a store opened before the index gains it.
func TestTheKeyIsIndexed(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		s := testStore(t)
		q := `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='ix_sources_key'`
		if s.d.Postgres() {
			q = `SELECT COUNT(*) FROM pg_indexes WHERE indexname='ix_sources_key'`
		}
		indexed := func() bool {
			var n int
			if err := s.db.QueryRow(q).Scan(&n); err != nil {
				t.Fatalf("catalog: %v", err)
			}
			return n > 0
		}
		if !indexed() {
			t.Fatal("a new store has no index on key")
		}
		if _, err := s.db.Exec(`DROP INDEX ix_sources_key`); err != nil {
			t.Fatalf("drop: %v", err)
		}
		if _, err := openStore(s.db); err != nil {
			t.Fatalf("reopen: %v", err)
		}
		if !indexed() {
			t.Fatal("a store opened before the index did not gain it")
		}
	})
}
