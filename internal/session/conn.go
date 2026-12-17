package session

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DialTimeout bounds one connect to the host's socket.
const DialTimeout = 2 * time.Second

// Conn is a child's end: one lazily dialled connection to the host, redialled when it
// has ended.
type Conn struct {
	path string

	mu  sync.Mutex
	m   *mux
	svc map[string]Handler
}

// Dial names the host's socket. Nothing is connected until the first Open.
func Dial(path string) *Conn { return &Conn{path: path} }

func (c *Conn) mux(ctx context.Context) (*mux, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m != nil {
		select {
		case <-c.m.done:
			c.m = nil
		default:
			return c.m, nil
		}
	}
	d := net.Dialer{Timeout: DialTimeout}
	nc, err := d.DialContext(ctx, "unix", c.path)
	if err != nil {
		return nil, err
	}
	m := newMux(nc, 1, DefaultWindow, DefaultMaxMessage, 0)
	if len(c.svc) > 0 {
		svc := c.svc
		m.accept = func(m *mux, st *Stream, service string, _ Ref, open []byte) {
			serveStream(m, st, svc[service], service, Peer{App: "host"}, open)
		}
	}
	go m.readLoop()
	c.m = m
	return m, nil
}

// Open starts a stream to service, whose first message is open. The request reference
// on ctx (WithRef) and ctx's deadline travel with it: the host resolves the one and
// enforces the other.
func (c *Conn) Open(ctx context.Context, service string, open []byte) (*Stream, error) {
	m, err := c.mux(ctx)
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	m.mu.Lock()
	id := m.next
	m.next += 2
	s := m.newStream(id)
	m.streams[id] = s
	m.mu.Unlock()
	if err := m.write(id, kindOpen, 0, openFrame(service, RefOf(ctx), deadline, open)); err != nil {
		m.remove(s)
		return nil, err
	}
	return s, nil
}

// Handle registers a service the host may open streams to. It must be called before
// Connect.
func (c *Conn) Handle(service string, h Handler) {
	c.mu.Lock()
	if c.svc == nil {
		c.svc = map[string]Handler{}
	}
	c.svc[service] = h
	c.mu.Unlock()
}

// Connect dials now. A child that serves host-initiated streams connects at start so
// the host can reach it; one that only calls out may leave it to the first Open.
func (c *Conn) Connect(ctx context.Context) error {
	_, err := c.mux(ctx)
	return err
}

// Close ends the connection and every stream on it.
func (c *Conn) Close() error {
	c.mu.Lock()
	m := c.m
	c.m = nil
	c.mu.Unlock()
	if m != nil {
		m.fail(ErrClosed)
	}
	return nil
}

// SocketName is the host's session socket inside the runtime directory.
const SocketName = "session.sock"

// DialRuntime names the host's session socket in the runtime directory every child is
// started with (ZIP_RUNTIME_DIR), or reports that this process has no host.
func DialRuntime() (*Conn, error) {
	dir := strings.TrimSpace(os.Getenv("ZIP_RUNTIME_DIR"))
	if dir == "" {
		return nil, errors.New("session: no runtime directory, so no host to reach")
	}
	return Dial(filepath.Join(dir, SocketName)), nil
}
