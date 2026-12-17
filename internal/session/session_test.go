package session

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func pair(t *testing.T, cfg Config) (*Server, *Conn) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ses")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if cfg.Identify == nil {
		cfg.Identify = func(c Cred) (string, error) {
			if c.PID != os.Getpid() || time.Since(c.Start) < 0 || time.Since(c.Start) > 24*time.Hour {
				return "", errors.New("unknown pid")
			}
			return "child", nil
		}
	}
	srv := NewServer(cfg)
	go func() { _ = srv.Serve(ln) }()
	c := Dial(path)
	t.Cleanup(func() { _ = c.Close() })
	return srv, c
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func echo(_ context.Context, _ Peer, open []byte, st *Stream) {
	_ = st.Send(st.Context(), open)
	for {
		m, err := st.Recv(st.Context())
		if err != nil {
			return
		}
		if st.Send(st.Context(), m) != nil {
			return
		}
	}
}

func TestEchoAndLargeMessage(t *testing.T) {
	srv, c := pair(t, Config{})
	srv.Handle("echo", echo)
	st, err := c.Open(ctx(t), "echo", []byte("hi"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.Recv(ctx(t))
	if err != nil || string(got) != "hi" {
		t.Fatalf("open echo = %q, %v", got, err)
	}
	big := bytes.Repeat([]byte("x"), 3<<20) // far past one frame and one window
	errc := make(chan error, 1)
	go func() { errc <- st.Send(ctx(t), big) }()
	got, err = st.Recv(ctx(t))
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("large echo: %d bytes, %v", len(got), err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

func TestPeerIsIdentifiedByTheKernelNotTheChild(t *testing.T) {
	srv, c := pair(t, Config{})
	seen := make(chan Peer, 1)
	srv.Handle("who", func(_ context.Context, p Peer, _ []byte, st *Stream) { seen <- p })
	if _, err := c.Open(ctx(t), "who", []byte("i am another app")); err != nil {
		t.Fatal(err)
	}
	p := <-seen
	if p.App != "child" || p.PID != os.Getpid() {
		t.Fatalf("peer = %+v", p)
	}
}

func TestUnknownProcessIsRefused(t *testing.T) {
	srv, c := pair(t, Config{
		Identify:     func(Cred) (string, error) { return "", errors.New("not a child of mine") },
		IdentifyWait: 50 * time.Millisecond,
	})
	srv.Handle("echo", echo)
	st, err := c.Open(ctx(t), "echo", nil)
	if err == nil {
		_, err = st.Recv(ctx(t))
	}
	if err == nil {
		t.Fatal("an unidentified process was served")
	}
}

func TestSlowReaderStallsOnlyItsOwnStream(t *testing.T) {
	srv, c := pair(t, Config{Window: 64 << 10})
	srv.Handle("flood", func(_ context.Context, _ Peer, _ []byte, st *Stream) {
		chunk := make([]byte, 16<<10)
		for i := 0; i < 1000; i++ { // 16 MiB at a reader that never reads
			if st.Send(st.Context(), chunk) != nil {
				return
			}
		}
	})
	srv.Handle("echo", echo)
	stuck, err := c.Open(ctx(t), "flood", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = stuck
	time.Sleep(100 * time.Millisecond)
	st, err := c.Open(ctx(t), "echo", []byte("alive"))
	if err != nil {
		t.Fatal(err)
	}
	if m, err := st.Recv(ctx(t)); err != nil || string(m) != "alive" {
		t.Fatalf("a second stream behind a stalled one: %q, %v", m, err)
	}
	srv.mu.RLock()
	srv.mu.RUnlock()
	stuck.mu.Lock()
	buffered := 0
	for _, m := range stuck.inbox {
		buffered += len(m.b)
	}
	stuck.mu.Unlock()
	if buffered > 2*(64<<10) {
		t.Fatalf("a reader that never read buffered %d bytes against a 64 KiB window", buffered)
	}
}

func TestHandlerContextEndsWhenTheChildDies(t *testing.T) {
	srv, c := pair(t, Config{})
	ended := make(chan struct{})
	srv.Handle("hold", func(ctx context.Context, _ Peer, _ []byte, st *Stream) {
		<-ctx.Done()
		close(ended)
	})
	if _, err := c.Open(ctx(t), "hold", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	_ = c.Close() // the child's process ending closes its socket the same way
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler outlived its child")
	}
}

func TestResetAndClose(t *testing.T) {
	srv, c := pair(t, Config{})
	srv.Handle("reset", func(_ context.Context, _ Peer, _ []byte, st *Stream) { st.Reset("no") })
	srv.Handle("bye", func(_ context.Context, _ Peer, _ []byte, st *Stream) {
		_ = st.Send(st.Context(), []byte("last"))
	})
	st, _ := c.Open(ctx(t), "reset", nil)
	var re *ResetError
	if _, err := st.Recv(ctx(t)); !errors.As(err, &re) || re.Reason != "no" {
		t.Fatalf("reset: %v", err)
	}
	st, _ = c.Open(ctx(t), "bye", nil)
	if m, err := st.Recv(ctx(t)); err != nil || string(m) != "last" {
		t.Fatalf("bye: %q %v", m, err)
	}
	if _, err := st.Recv(ctx(t)); err != io.EOF {
		t.Fatalf("after close: %v", err)
	}
	st, _ = c.Open(ctx(t), "nothing", nil)
	if _, err := st.Recv(ctx(t)); !errors.As(err, &re) {
		t.Fatalf("unknown service: %v", err)
	}
}

func TestStreamLimitPerChild(t *testing.T) {
	srv, c := pair(t, Config{MaxStreams: 3})
	srv.Handle("hold", func(ctx context.Context, _ Peer, _ []byte, st *Stream) { <-ctx.Done() })
	var sts []*Stream
	for i := 0; i < 4; i++ {
		st, err := c.Open(ctx(t), "hold", nil)
		if err != nil {
			t.Fatal(err)
		}
		sts = append(sts, st)
	}
	var re *ResetError
	if _, err := sts[3].Recv(ctx(t)); !errors.As(err, &re) {
		t.Fatalf("the fourth stream: %v", err)
	}
}

func TestManyStreamsInParallel(t *testing.T) {
	srv, c := pair(t, Config{})
	srv.Handle("echo", echo)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := c.Open(ctx(t), "echo", []byte("o"))
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = st.Recv(ctx(t))
			for j := 0; j < 50; j++ {
				msg := bytes.Repeat([]byte{byte(j)}, 1+j*700)
				if err := st.Send(ctx(t), msg); err != nil {
					t.Error(err)
					return
				}
				got, err := st.Recv(ctx(t))
				if err != nil || !bytes.Equal(got, msg) {
					t.Errorf("round trip %d: %v", j, err)
					return
				}
			}
			_ = st.Close()
		}()
	}
	wg.Wait()
}

func TestRedialAfterTheHostRestarts(t *testing.T) {
	srv, c := pair(t, Config{})
	srv.Handle("echo", echo)
	st, _ := c.Open(ctx(t), "echo", []byte("1"))
	_, _ = st.Recv(ctx(t))
	c.mu.Lock()
	m := c.m
	c.mu.Unlock()
	m.fail(ErrClosed)
	st, err := c.Open(ctx(t), "echo", []byte("2"))
	if err != nil {
		t.Fatal(err)
	}
	if m, err := st.Recv(ctx(t)); err != nil || string(m) != "2" {
		t.Fatalf("after redial: %q %v", m, err)
	}
}

func TestARequestReferenceResolvesToTheCallerTheHostIssued(t *testing.T) {
	refs := NewRefTable()
	srv, c := pair(t, Config{Refs: refs})
	who := make(chan Caller, 1)
	srv.Handle("who", func(_ context.Context, _ Peer, _ []byte, st *Stream) {
		w, ok := st.Caller()
		if ok {
			who <- w
		} else {
			who <- Caller{}
		}
	})
	ref := refs.Issue("child", Caller{Org: "acme", User: "u1"}, time.Minute)
	if _, err := c.Open(WithRef(ctx(t), ref), "who", nil); err != nil {
		t.Fatal(err)
	}
	if w := <-who; w != (Caller{Org: "acme", User: "u1"}) {
		t.Fatalf("caller = %+v", w)
	}
	// no reference: no caller, and the service is told so
	if _, err := c.Open(ctx(t), "who", nil); err != nil {
		t.Fatal(err)
	}
	if w := <-who; w != (Caller{}) {
		t.Fatalf("a stream with no reference had caller %+v", w)
	}
	// a reference nobody issued, one issued to another app, a revoked one and an expired one
	other := refs.Issue("someone else", Caller{Org: "globex"}, time.Minute)
	gone := refs.Issue("child", Caller{Org: "acme"}, time.Minute)
	refs.Revoke(gone)
	old := refs.Issue("child", Caller{Org: "acme"}, time.Nanosecond)
	time.Sleep(time.Millisecond)
	for name, r := range map[string]Ref{"invented": "00", "other app's": other, "revoked": gone, "expired": old} {
		st, err := c.Open(WithRef(ctx(t), r), "who", nil)
		if err != nil {
			t.Fatal(err)
		}
		var re *ResetError
		if _, err := st.Recv(ctx(t)); !errors.As(err, &re) {
			t.Fatalf("%s reference: %v", name, err)
		}
	}
	select {
	case w := <-who:
		t.Fatalf("a refused reference reached the service as %+v", w)
	default:
	}
}

func TestADeadlineEndsTheStreamAtBothEnds(t *testing.T) {
	srv, c := pair(t, Config{})
	ended := make(chan error, 1)
	srv.Handle("hold", func(ctx context.Context, _ Peer, _ []byte, st *Stream) {
		<-ctx.Done()
		ended <- ctx.Err()
	})
	dctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	st, err := c.Open(dctx, "hold", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-ended; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("handler ended with %v", err)
	}
	var re *ResetError
	if _, err := st.Recv(ctx(t)); !errors.As(err, &re) {
		t.Fatalf("the caller's end: %v", err)
	}
}

func TestACancelledCallResetsTheStream(t *testing.T) {
	srv, c := pair(t, Config{})
	ended := make(chan struct{})
	srv.Handle("hold", func(ctx context.Context, _ Peer, _ []byte, st *Stream) {
		<-ctx.Done()
		close(ended)
	})
	st, _ := c.Open(ctx(t), "hold", nil)
	cctx, cancel := context.WithCancel(context.Background())
	st.Bind(cctx)
	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the host kept working for a call that was cancelled")
	}
}

func TestTheHostOpensAStreamToAChild(t *testing.T) {
	srv, c := pair(t, Config{})
	c.Handle("ping", func(_ context.Context, p Peer, open []byte, st *Stream) {
		_ = st.Send(st.Context(), append([]byte("pong:"), open...))
	})
	if err := c.Connect(ctx(t)); err != nil {
		t.Fatal(err)
	}
	var st *Stream
	var err error
	for i := 0; i < 100; i++ { // the server records the connection once it has named the child
		if st, err = srv.Open(ctx(t), "child", "ping", []byte("x")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if m, err := st.Recv(ctx(t)); err != nil || string(m) != "pong:x" {
		t.Fatalf("host-initiated: %q %v", m, err)
	}
	if _, err := srv.Open(ctx(t), "nobody", "ping", nil); !errors.Is(err, ErrNoChild) {
		t.Fatalf("an app that is not connected: %v", err)
	}
}

func TestALostConnectionIsAnErrorNotARetry(t *testing.T) {
	srv, c := pair(t, Config{})
	srv.Handle("hold", func(ctx context.Context, _ Peer, _ []byte, st *Stream) { <-ctx.Done() })
	st, _ := c.Open(ctx(t), "hold", nil)
	c.mu.Lock()
	m := c.m
	c.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	m.fail(errors.New("cut"))
	if _, err := st.Recv(ctx(t)); !errors.Is(err, ErrLost) {
		t.Fatalf("a stream on a lost connection: %v", err)
	}
	if err := st.Send(ctx(t), []byte("x")); !errors.Is(err, ErrLost) {
		t.Fatalf("a send on a lost connection: %v", err)
	}
}
