package relay

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/kv/kvtest"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
)

// pipeStream is one end of an in-memory stream with the session's shape: whole
// messages in order, io.EOF after the peer closed.
type pipeStream struct {
	ctx    context.Context
	cancel context.CancelFunc
	in     chan []byte
	out    chan []byte
	once   sync.Once
}

func (p *pipeStream) Context() context.Context { return p.ctx }

func (p *pipeStream) Send(ctx context.Context, m []byte) error {
	select {
	case p.out <- m:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-p.ctx.Done():
		return io.ErrClosedPipe
	}
}

func (p *pipeStream) Recv(ctx context.Context) ([]byte, error) {
	select {
	case m, ok := <-p.in:
		if !ok {
			return nil, io.EOF
		}
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.ctx.Done():
		return nil, io.EOF
	}
}

func (p *pipeStream) Close() error { p.once.Do(p.cancel); return nil }

// host is a Server on the other end of in-memory streams. Each child it makes
// opens its streams as a process of its own.
type host struct {
	srv *Server
}

type child struct {
	h    *host
	peer Peer
	// slow stops this child reading what the host sends on bus streams.
	slow atomic.Bool
}

func (c *child) Open(ctx context.Context, service string, open []byte) (Stream, error) {
	sctx, cancel := context.WithCancel(context.Background())
	up, down := make(chan []byte, 64), make(chan []byte, 64)
	ours := &pipeStream{ctx: sctx, cancel: cancel, in: down, out: up}
	theirs := &pipeStream{ctx: sctx, cancel: cancel, in: up, out: down}
	var h func(context.Context, Peer, []byte, Stream)
	switch service {
	case ServiceKV:
		h = c.h.srv.KV
	case ServiceBus:
		h = c.h.srv.Bus
	default:
		cancel()
		return nil, errors.New("unknown service")
	}
	go func() {
		h(sctx, c.peer, open, theirs)
		_ = theirs.Close()
	}()
	return &gated{pipeStream: ours, c: c}, nil
}

// gated reads nothing while its child is slow: a child that has stopped reading.
type gated struct {
	*pipeStream
	c *child
}

func (g *gated) Recv(ctx context.Context) ([]byte, error) {
	for g.c.slow.Load() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return g.pipeStream.Recv(ctx)
}

// counted is a bus that says how many subscriptions the pod holds on it.
type counted struct {
	coord.Bus
	subs, live atomic.Int64
}

func (c *counted) Subscribe(ch string, d func([]byte), g func()) (func(), error) {
	c.subs.Add(1)
	c.live.Add(1)
	cancel, err := c.Bus.Subscribe(ch, d, g)
	return func() { c.live.Add(-1); cancel() }, err
}

type world struct {
	t    *testing.T
	pod  func(string) *coord.Coord
	root *coord.Coord
	bus  *counted
	srv  *Server
	h    *host
}

func newWorld(t *testing.T) *world {
	t.Helper()
	url := kvtest.KV(t) // a Valkey: the live set's read is a script miniredis cannot run
	pod := func(id string) *coord.Coord { return kvtest.Pod(t, url, id) }
	root := pod("host")
	b, bus := root.Backing()
	if b == nil {
		t.Fatal("the host pod has no shared backend")
	}
	cb := &counted{Bus: bus}
	srv := New(b, cb, root.Prefix())
	return &world{t: t, pod: pod, root: root, bus: cb, srv: srv, h: &host{srv: srv}}
}

// child is a Coord in a plugin process: it holds a relay client and no KV.
func (w *world) child(app string, pid int) (*coord.Coord, *child) {
	w.t.Helper()
	ch := &child{h: w.h, peer: Peer{App: app, PID: pid}}
	cl := NewClient(ch)
	c := coord.OnBackend(cl, coord.Config{Deployment: "test", Self: coord.Member{ID: "host", Addr: "host:8443"}, Instance: app, Secret: coordtest.Secret})
	w.t.Cleanup(func() { c.Close(context.Background()) })
	return c, ch
}

func eventually(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("after %v: %s", d, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A single-use token is redeemed once across every child and the host itself.
func TestOnceAcrossChildren(t *testing.T) {
	w := newWorld(t)
	a, _ := w.child("a", 1)
	b, _ := w.child("b", 2)
	ctx := context.Background()
	got := 0
	for _, c := range []*coord.Coord{a, b, w.root, a, b} {
		ok, err := c.Once(ctx, "link", "tok", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("a single-use token was redeemed %d times", got)
	}
}

// One window of requests is shared by every child.
func TestSpendIsShared(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	admitted := 0
	cs := []*coord.Coord{}
	for i := range 4 {
		c, _ := w.child("app", 10+i)
		cs = append(cs, c)
	}
	for i := range 20 {
		left, _ := cs[i%4].Spend(ctx, "w", []string{"k"}, []int{1}, 8, time.Minute)
		if left >= 0 {
			admitted++
		}
	}
	if admitted != 8 {
		t.Fatalf("a window of 8 admitted %d", admitted)
	}
}

// A hold taken by one child counts against every other's.
func TestHoldsAndSpans(t *testing.T) {
	w := newWorld(t)
	a, _ := w.child("a", 1)
	b, _ := w.child("b", 2)
	ctx := context.Background()
	if total := a.Commit(ctx, "hold", "acct", "h1", 500, time.Minute); total != 500 {
		t.Fatalf("committed %d", total)
	}
	if total := b.Commit(ctx, "hold", "acct", "h2", 300, time.Minute); total != 800 {
		t.Fatalf("a hold did not count against the other child's: %d", total)
	}
	if total := a.Committed(ctx, "hold", "acct"); total != 800 {
		t.Fatalf("held %d", total)
	}
	b.Uncommit(ctx, "hold", "acct", "h2", 300)
	if total := b.Committed(ctx, "hold", "acct"); total != 500 {
		t.Fatalf("held %d after a release", total)
	}
	now := time.Now()
	s1 := a.Span(ctx, "session", "u", now, time.Hour)
	s2 := b.Span(ctx, "session", "u", now.Add(time.Minute), time.Hour)
	if !s1.Equal(s2) {
		t.Fatalf("two children saw two spans: %v %v", s1, s2)
	}
}

// A child cannot reach outside the deployment's keys, write the live set, or listen
// on a channel that is not the deployment's.
func TestRefusals(t *testing.T) {
	w := newWorld(t)
	_, ch := w.child("a", 1)
	cl := NewClient(ch)
	ctx := context.Background()
	if _, err := cl.Once(ctx, "someone:else", time.Minute); err == nil {
		t.Fatal("a key outside the deployment was answered")
	}
	if _, err := cl.Members(ctx, "other:set", time.Second); err == nil {
		t.Fatal("a set outside the deployment was read")
	}
	if _, err := cl.Publish(ctx, "other:chan", []byte("x")); err == nil {
		t.Fatal("a channel outside the deployment was published on")
	}
	got := make(chan struct{}, 1)
	_, _ = cl.Subscribe("other:chan", func([]byte) { got <- struct{}{} }, nil)
	w.root.Publish("x", nil) // a message on the deployment's own channel
	select {
	case <-got:
		t.Fatal("heard a channel outside the deployment")
	case <-time.After(100 * time.Millisecond):
	}
	// The live set is the root's to write.
	for _, ask := range []*Ask{{Method: AskJoin, Key: w.root.Prefix() + "set:members"}, {Method: AskLeave, Key: w.root.Prefix() + "set:members"}} {
		if a := w.srv.ask(ctx, ask); a.Code != CodeForbidden {
			t.Fatalf("%s from a child answered %d", ask.Method, a.Code)
		}
	}
}

// Many children listening on one channel cost the pod one subscription, each hears
// every message, and the last one leaving ends it.
func TestOneUpstreamSubscription(t *testing.T) {
	w := newWorld(t)
	const n = 20
	var heard [n]atomic.Int64
	var cancels []func()
	for i := range n {
		cl := NewClient(&child{h: w.h, peer: Peer{App: "app", PID: 100 + i}})
		cancel, err := cl.Subscribe(w.root.Prefix()+"bus:topic", func([]byte) { heard[i].Add(1) }, nil)
		if err != nil {
			t.Fatal(err)
		}
		cancels = append(cancels, cancel)
		t.Cleanup(cl.Close)
	}
	if got := w.bus.subs.Load(); got != 1 {
		t.Fatalf("%d children made %d upstream subscriptions", n, got)
	}
	pub := NewClient(&child{h: w.h, peer: Peer{App: "p", PID: 1}})
	t.Cleanup(pub.Close)
	for range 5 {
		if _, err := pub.Publish(context.Background(), w.root.Prefix()+"bus:topic", []byte("m")); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		eventually(t, 3*time.Second, "every child hears every message", func() bool { return heard[i].Load() == 5 })
	}
	for _, c := range cancels {
		c()
	}
	eventually(t, 3*time.Second, "the last listener ends the pod's subscription", func() bool { return w.bus.live.Load() == 0 })
}

// A child that stops reading loses its own messages and is told; the others hear
// everything.
func TestSlowReaderDelaysNobody(t *testing.T) {
	w := newWorld(t)
	topic := w.root.Prefix() + "bus:slow"
	slow := &child{h: w.h, peer: Peer{App: "slow", PID: 1}}
	fast := &child{h: w.h, peer: Peer{App: "fast", PID: 2}}
	sc, fc := NewClient(slow), NewClient(fast)
	t.Cleanup(sc.Close)
	t.Cleanup(fc.Close)
	var fastHeard, slowGaps atomic.Int64
	if _, err := sc.Subscribe(topic, func([]byte) {}, func() { slowGaps.Add(1) }); err != nil {
		t.Fatal(err)
	}
	if _, err := fc.Subscribe(topic, func([]byte) { fastHeard.Add(1) }, nil); err != nil {
		t.Fatal(err)
	}
	// The slow child's end of the stream goes quiet: it reads nothing more.
	slow.slow.Store(true)
	pub := NewClient(&child{h: w.h, peer: Peer{App: "p", PID: 3}})
	t.Cleanup(pub.Close)
	const total = 3000
	for range total {
		if _, err := pub.Publish(context.Background(), topic, make([]byte, 8)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, 10*time.Second, "the fast child hears all of it", func() bool { return fastHeard.Load() == total })
	// When it reads again it is told it missed some.
	slow.slow.Store(false)
	eventually(t, 5*time.Second, "the slow child is told it has a gap", func() bool { return slowGaps.Load() > 0 })
}

// A question over the bus counts the children that answer, though the host cannot.
func TestGatherAcrossChildren(t *testing.T) {
	w := newWorld(t)
	other := w.pod("other")
	asker, _ := w.child("a", 1)
	server, _ := w.child("b", 2)
	server.Serve("who", func(ctx context.Context, from string, body []byte) ([]byte, bool) { return []byte("b"), true })
	other.Serve("who", func(ctx context.Context, from string, body []byte) ([]byte, bool) { return []byte("other"), true })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ans, err := asker.Gather(ctx, "who", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans) != 2 {
		t.Fatalf("heard %d answers: %v", len(ans), ans)
	}
}
