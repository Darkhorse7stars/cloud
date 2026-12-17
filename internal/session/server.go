package session

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

// Peer is the child on the other end of a connection, as the kernel and the host's own
// table of what it spawned say, never as the child says.
type Peer struct {
	App string
	PID int
}

// Handler serves one stream. It returns when the exchange is over; the stream is closed
// for it if it has not been.
type Handler func(ctx context.Context, p Peer, open []byte, st *Stream)

// Config is the host's side.
type Config struct {
	// Identify names the app running as process pid. It is retried for IdentifyWait,
	// because a child may connect before the host has recorded its process.
	Identify     func(pid int) (string, error)
	IdentifyWait time.Duration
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
	return &Server{cfg: cfg, svc: map[string]Handler{}}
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

func (s *Server) serve(nc net.Conn) {
	peer, err := s.identify(nc)
	if err != nil {
		_ = nc.Close()
		return
	}
	m := newMux(nc, 2, s.cfg.Window, s.cfg.MaxMessage, s.cfg.MaxStreams)
	m.accept = func(m *mux, st *Stream, service string, open []byte) {
		s.mu.RLock()
		h := s.svc[service]
		s.mu.RUnlock()
		defer m.remove(st)
		defer st.cancel()
		if h == nil {
			st.Reset("unknown service " + service)
			return
		}
		h(st.ctx, peer, open, st)
		_ = st.Close()
	}
	m.readLoop()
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
		app, err := s.cfg.Identify(pid)
		if err == nil {
			return Peer{App: app, PID: pid}, nil
		}
		if time.Now().After(deadline) {
			return Peer{}, err
		}
		time.Sleep(25 * time.Millisecond)
	}
}
