package session

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"
)

// Peer is the child on the other end of a connection, as the kernel and the host's own
// table of what it spawned say, never as the child says.
type Peer struct {
	App string
	PID int
}

// Cred is what the kernel says about the process on the other end of the socket: its id,
// parent id, executable path, and when it started. The start time and parent id distinguish
// a live direct child of this host from an unrelated process or a reused pid.
type Cred struct {
	PID   int
	PPID  int
	Start time.Time
	Exe   string
}

// Handler serves one stream. It returns when the exchange is over; the stream is closed
// for it if it has not been.
type Handler func(ctx context.Context, p Peer, open []byte, st *Stream)

// Config is the host's side.
type Config struct {
	// Identify names the app the host started as the process c, or refuses it. It is
	// retried for IdentifyWait, because a child may connect before the host has recorded
	// its process. It must check c.Start against when the host started that process, so
	// that a process which reuses a dead child's id is not that child.
	Identify     func(c Cred) (string, error)
	IdentifyWait time.Duration
	// OnRefuse, if non-nil, is called once when a connection is rejected after IdentifyWait
	// expires (never on intermediate boot-wait retries).
	OnRefuse func(pid int, err error)
	// Refs resolves the request references children present. Without it every stream
	// that presents one is refused.
	Refs Refs
	// MaxStreams bounds the streams one child has open at once (0: unbounded).
	MaxStreams int
	Window     int
	MaxMessage int
}

// Server accepts children and dispatches their streams to services.
type Server struct {
	cfg Config
	mu  sync.RWMutex
	svc map[string]Handler

	cmu   sync.Mutex
	conns map[string][]*mux // by app: a reload briefly runs two processes of one app
}

// NewServer returns a server with no services.
func NewServer(cfg Config) *Server {
	if cfg.Window <= 0 {
		cfg.Window = DefaultWindow
	}
	if cfg.MaxMessage <= 0 {
		cfg.MaxMessage = DefaultMaxMessage
	}
	if cfg.IdentifyWait <= 0 {
		cfg.IdentifyWait = 3 * time.Second
	}
	return &Server{cfg: cfg, svc: map[string]Handler{}, conns: map[string][]*mux{}}
}

// Handle registers a service.
func (s *Server) Handle(service string, h Handler) {
	s.mu.Lock()
	s.svc[service] = h
	s.mu.Unlock()
}

// Serve accepts connections until ln closes.
func (s *Server) Serve(ln net.Listener) error {
	for {
		nc, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.serve(nc)
	}
}

// ErrNoChild is returned by Open for an app that has no connection to the host.
var ErrNoChild = errors.New("session: that app is not connected")

// Open starts a host-initiated stream to service on app's connection, for a handler the
// child registered with Conn.Handle. A child that has reconnected is reached on its new
// connection; one that has not connected is ErrNoChild.
func (s *Server) Open(ctx context.Context, app, service string, open []byte) (*Stream, error) {
	s.cmu.Lock()
	var m *mux
	if all := s.conns[app]; len(all) > 0 {
		m = all[len(all)-1]
	}
	s.cmu.Unlock()
	if m == nil {
		return nil, ErrNoChild
	}
	deadline, _ := ctx.Deadline()
	m.mu.Lock()
	id := m.next
	m.next += 2
	st := m.newStream(id)
	m.streams[id] = st
	m.mu.Unlock()
	if err := m.write(id, kindOpen, 0, openFrame(service, "", deadline, open)); err != nil {
		m.remove(st)
		return nil, err
	}
	return st, nil
}

// Drop ends app's connection and every stream on it: the host's way of cutting a child
// off. The child's calls in flight fail with ErrLost, and it may reconnect.
func (s *Server) Drop(app string) {
	s.cmu.Lock()
	all := append([]*mux(nil), s.conns[app]...)
	s.cmu.Unlock()
	for _, m := range all {
		m.fail(ErrClosed)
	}
}

func (s *Server) serve(nc net.Conn) {
	peer, err := s.identify(nc)
	if err != nil {
		if s.cfg.OnRefuse != nil {
			s.cfg.OnRefuse(peer.PID, err)
		}
		_ = nc.Close()
		return
	}
	m := newMux(nc, 2, s.cfg.Window, s.cfg.MaxMessage, s.cfg.MaxStreams)
	m.accept = func(m *mux, st *Stream, service string, ref Ref, open []byte) {
		s.mu.RLock()
		h := s.svc[service]
		s.mu.RUnlock()
		st.peer = peer
		if ref != "" {
			var who Caller
			var ok bool
			if s.cfg.Refs != nil {
				who, ok = s.cfg.Refs.Resolve(peer.App, ref)
			}
			if !ok {
				st.Reset("unknown request reference")
				m.remove(st)
				st.cancel()
				return
			}
			st.caller, st.hasWho = who, true
		}
		serveStream(m, st, h, service, peer, open)
	}
	s.cmu.Lock()
	s.conns[peer.App] = append(s.conns[peer.App], m)
	s.cmu.Unlock()
	m.readLoop()
	s.cmu.Lock()
	s.conns[peer.App] = slices.DeleteFunc(s.conns[peer.App], func(x *mux) bool { return x == m })
	if len(s.conns[peer.App]) == 0 {
		if f, ok := s.cfg.Refs.(interface{ Forget(string) }); ok {
			f.Forget(peer.App)
		}
		delete(s.conns, peer.App)
	}
	s.cmu.Unlock()
}

func serveStream(m *mux, st *Stream, h Handler, service string, peer Peer, open []byte) {
	defer m.remove(st)
	defer st.cancel()
	st.peer = peer
	if h == nil {
		st.Reset("unknown service " + service)
		return
	}
	h(st.ctx, peer, open, st)
	_ = st.Close()
}

func (s *Server) identify(nc net.Conn) (Peer, error) {
	uc, ok := nc.(*net.UnixConn)
	if !ok || s.cfg.Identify == nil {
		return Peer{}, errors.New("session: cannot identify the peer")
	}
	pid, err := peerPID(uc)
	if err != nil {
		return Peer{}, err
	}
	deadline := time.Now().Add(s.cfg.IdentifyWait)
	for {
		var app string
		start, ppid, exe, serr := procInfo(pid)
		if serr == nil {
			app, err = s.cfg.Identify(Cred{PID: pid, PPID: ppid, Start: start, Exe: exe})
		} else {
			err = fmt.Errorf("session: process %d: %w", pid, serr)
		}
		if err == nil {
			return Peer{App: app, PID: pid}, nil
		}
		if time.Now().After(deadline) {
			return Peer{PID: pid}, err
		}
		time.Sleep(25 * time.Millisecond)
	}
}
