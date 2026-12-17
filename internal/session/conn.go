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

	mu sync.Mutex
	m  *mux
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
	go m.readLoop()
	c.m = m
	return m, nil
}

// Open starts a stream to service, whose first message is open.
func (c *Conn) Open(ctx context.Context, service string, open []byte) (*Stream, error) {
	m, err := c.mux(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	id := m.next
	m.next += 2
	s := m.newStream(id)
	m.streams[id] = s
	m.mu.Unlock()
	if err := m.write(id, kindOpen, 0, append(append([]byte(service), 0), open...)); err != nil {
		m.remove(s)
		return nil, err
	}
	return s, nil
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
