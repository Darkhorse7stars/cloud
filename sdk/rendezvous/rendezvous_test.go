package rendezvous

import (
	"context"
	"encoding/binary"
	"net/http"
	"sync"
	"testing"
	"time"

	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/sdk/coord/coordtest"
)

type sink struct {
	mu  sync.Mutex
	got chan out
}

type out struct {
	promise, status uint32
	body            []byte
}

func newSink() *sink { return &sink{got: make(chan out, 16)} }

func (s *sink) push(promise, status uint32, body []byte) error {
	s.got <- out{promise, status, append([]byte(nil), body...)}
	return nil
}

func (s *sink) next(t *testing.T) out {
	t.Helper()
	select {
	case o := <-s.got:
		return o
	case <-time.After(2 * time.Second):
		t.Fatal("nothing arrived")
		return out{}
	}
}

func (s *sink) none(t *testing.T) {
	t.Helper()
	select {
	case o := <-s.got:
		t.Fatalf("unexpected %+v", o)
	case <-time.After(100 * time.Millisecond):
	}
}

var me = Who{Owner: "acme", Subject: "zed"}

// A host held by pod B and a session held by pod A meet: the session's envelopes reach
// the host in order, the host's responses reach the session, and the host going away
// is told to the session.
func TestSessionOnOnePodReachesHostOnAnother(t *testing.T) {
	pod := coordtest.Memory(t)
	a, b := New(pod("a"), "dev", "Mac offline"), New(pod("b"), "dev", "Mac offline")
	defer a.Close()
	defer b.Close()

	desktop, phone := newSink(), newSink()
	host := b.Attach("src_1", me, desktop.push, 7)

	peer := a.Find(context.Background(), "src_1")
	if peer == nil {
		t.Fatal("pod a did not find the host pod b holds")
	}
	if peer.Who() != me {
		t.Fatalf("who = %+v", peer.Who())
	}
	ch, ok := peer.Join(phone.push)
	if !ok {
		t.Fatal("join refused")
	}
	for _, e := range []string{"one", "two", "three"} {
		if err := peer.Forward(ch, []byte(e)); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []string{"one", "two", "three"} {
		o := desktop.next(t)
		if o.promise != 7 || o.status != http.StatusOK || binary.LittleEndian.Uint32(o.body) != ch || string(o.body[4:]) != e {
			t.Fatalf("host got %+v, want channel %d %q", o, ch, e)
		}
	}

	resp := rpc.BuildResponse(http.StatusOK, 42, []byte("pong"))
	reply := append(Channel(ch, nil), resp...)
	host.Reply(reply)
	o := phone.next(t)
	if o.promise != 42 || o.status != http.StatusOK || string(o.body) != "pong" {
		t.Fatalf("session got %+v", o)
	}

	peer.Leave(ch)
	o = desktop.next(t)
	if o.promise != 7 || len(o.body) != 4 {
		t.Fatalf("host was not told the session ended: %+v", o)
	}

	ch2, ok := peer.Join(phone.push)
	if !ok {
		t.Fatal("second join refused")
	}
	_ = ch2
	b.Detach("src_1", host)
	o = phone.next(t)
	if o.status != http.StatusConflict || string(o.body) != "Mac offline" {
		t.Fatalf("session was not told the host left: %+v", o)
	}
	if got := a.Find(context.Background(), "src_1"); got != nil {
		t.Fatal("pod a still finds a host that left")
	}
}

// A host that attaches on another pod ends the stale one.
func TestHostTakenByAnotherPodEndsTheStaleOne(t *testing.T) {
	pod := coordtest.Memory(t)
	a, b := New(pod("a"), "dev", "Mac offline"), New(pod("b"), "dev", "Mac offline")
	defer a.Close()
	defer b.Close()

	old, phone := newSink(), newSink()
	stale := a.Attach("src_2", me, old.push, 1)
	ch, _ := stale.Join(phone.push)
	_ = ch
	b.Attach("src_2", me, newSink().push, 2)

	o := phone.next(t)
	if o.status != http.StatusConflict {
		t.Fatalf("stale host's session got %+v", o)
	}
	if a.local("src_2") != nil {
		t.Fatal("pod a still holds the stale host")
	}
}

// With no other pod, a hub is what it was: a table.
func TestAloneHubServesItsOwnHosts(t *testing.T) {
	h := New(nil, "dev", "Mac offline")
	if h.Find(context.Background(), "x") != nil {
		t.Fatal("found a host nobody attached")
	}
	d, p := newSink(), newSink()
	host := h.Attach("x", me, d.push, 3)
	peer := h.Find(context.Background(), "x")
	ch, ok := peer.Join(p.push)
	if !ok {
		t.Fatal("join refused")
	}
	if err := peer.Forward(ch, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if o := d.next(t); string(o.body[4:]) != "hi" {
		t.Fatalf("%+v", o)
	}
	h.Detach("x", host)
	if o := p.next(t); o.status != http.StatusConflict {
		t.Fatalf("%+v", o)
	}
}
