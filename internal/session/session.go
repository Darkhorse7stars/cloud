package session

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	kindOpen byte = iota + 1
	kindData
	kindCredit
	kindClose
	kindReset

	flagMore byte = 1

	headerLen = 10 // length u32, stream u32, kind u8, flags u8
	maxFrame  = 32 << 10

	// DefaultWindow is the bytes a sender may have in flight on one stream before it
	// waits for the reader.
	DefaultWindow = 256 << 10
	// DefaultMaxMessage bounds one reassembled message.
	DefaultMaxMessage = 32 << 20
)

// ErrClosed is returned by operations on a connection that has ended.
var ErrClosed = errors.New("session: connection closed")

// ErrLost is the cause of a stream that ended because its connection did. What the peer
// had done with the stream's last request is not known, so a caller must not repeat a
// write on seeing it.
var ErrLost = errors.New("session: connection lost")

// ResetError is what a stream's other end said when it aborted the stream.
type ResetError struct{ Reason string }

func (e *ResetError) Error() string { return "session: stream reset: " + e.Reason }

// mux is one connection carrying many streams.
type mux struct {
	conn    net.Conn
	window  int
	maxMsg  int
	wmu     sync.Mutex // guards the write queue below
	wcond   *sync.Cond
	wbuf    []byte // frames queued for the next write to conn
	wspare  []byte // the buffer the last write used, kept to queue into again
	flush   bool   // a goroutine is writing; it takes whatever is queued before it stops
	mu      sync.Mutex
	streams map[uint32]*Stream
	next    uint32
	max     int
	accept  func(m *mux, s *Stream, service string, ref Ref, open []byte)
	done    chan struct{}
	once    sync.Once
	cmu     sync.Mutex
	cq      []ctlFrame
	ckick   chan struct{}
	err     error
}

func newMux(conn net.Conn, first uint32, window, maxMsg, maxStreams int) *mux {
	m := &mux{
		conn: conn, window: window, maxMsg: maxMsg, max: maxStreams,
		streams: map[uint32]*Stream{}, next: first, done: make(chan struct{}), ckick: make(chan struct{}, 1),
	}
	m.wcond = sync.NewCond(&m.wmu)
	return m
}

// maxQueued bounds the bytes queued for the connection: a writer past it waits for the
// write in progress, so a slow peer holds back its senders instead of growing memory.
const maxQueued = 256 << 10

// maxSpare is the largest queue buffer kept between writes.
const maxSpare = 1 << 20

type ctlFrame struct {
	id      uint32
	kind    byte
	payload []byte
}

// control queues a credit or reset for the writer goroutine. The read loop sends
// through here and never writes itself: two ends that each block in a write while
// neither reads would wait on each other for ever.
func (m *mux) control(id uint32, kind byte, payload []byte) {
	m.cmu.Lock()
	m.cq = append(m.cq, ctlFrame{id, kind, payload})
	m.cmu.Unlock()
	select {
	case m.ckick <- struct{}{}:
	default:
	}
}

func (m *mux) controlLoop() {
	for {
		select {
		case <-m.ckick:
		case <-m.done:
			return
		}
		m.cmu.Lock()
		q := m.cq
		m.cq = nil
		m.cmu.Unlock()
		for _, f := range q {
			if m.write(f.id, f.kind, 0, f.payload) != nil {
				return
			}
		}
	}
}

func (m *mux) fail(err error) {
	m.once.Do(func() {
		m.mu.Lock()
		m.err = err
		all := make([]*Stream, 0, len(m.streams))
		for _, s := range m.streams {
			all = append(all, s)
		}
		m.streams = map[uint32]*Stream{}
		m.mu.Unlock()
		close(m.done)
		m.wmu.Lock()
		m.wcond.Broadcast()
		m.wmu.Unlock()
		_ = m.conn.Close()
		for _, s := range all {
			s.abort(ErrLost)
		}
	})
}

// write queues one frame. A goroutine that finds no write in progress becomes the writer
// and sends everything queued, frames from other streams that arrived meanwhile included,
// in one write to the connection; the others return once their frame is queued. An idle
// connection therefore pays one write per frame and a busy one far fewer. The queue holds
// copies, so the caller's payload is free on return, and the queue is only ever read by
// the writer: no reader of a stream sees it.
func (m *mux) write(id uint32, kind, flags byte, payload []byte) error {
	m.wmu.Lock()
	for len(m.wbuf) >= maxQueued {
		select {
		case <-m.done:
			m.wmu.Unlock()
			return ErrClosed
		default:
		}
		m.wcond.Wait()
	}
	select {
	case <-m.done:
		m.wmu.Unlock()
		return ErrClosed
	default:
	}
	var h [headerLen]byte
	binary.BigEndian.PutUint32(h[0:], uint32(6+len(payload)))
	binary.BigEndian.PutUint32(h[4:], id)
	h[8], h[9] = kind, flags
	m.wbuf = append(append(m.wbuf, h[:]...), payload...)
	if m.flush {
		m.wmu.Unlock()
		return nil
	}
	m.flush = true
	for len(m.wbuf) > 0 {
		buf := m.wbuf
		m.wbuf = m.wspare[:0]
		m.wmu.Unlock()
		_, err := m.conn.Write(buf)
		m.wmu.Lock()
		if cap(buf) <= maxSpare {
			m.wspare = buf[:0]
		}
		m.wcond.Broadcast()
		if err != nil {
			m.flush = false
			m.wmu.Unlock()
			go m.fail(err)
			return err
		}
	}
	m.flush = false
	m.wmu.Unlock()
	return nil
}

func (m *mux) newStream(id uint32) *Stream {
	s := &Stream{m: m, id: id, credit: m.window, notify: make(chan struct{}, 1), creditCh: make(chan struct{}, 1)}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s
}

func (m *mux) remove(s *Stream) {
	m.mu.Lock()
	if m.streams[s.id] == s {
		delete(m.streams, s.id)
	}
	m.mu.Unlock()
}

func (m *mux) readLoop() {
	go m.controlLoop()
	var h [headerLen]byte
	rd := bufio.NewReaderSize(m.conn, 64<<10)
	for {
		if _, err := io.ReadFull(rd, h[:]); err != nil {
			m.fail(err)
			return
		}
		n := binary.BigEndian.Uint32(h[0:])
		id := binary.BigEndian.Uint32(h[4:])
		kind, flags := h[8], h[9]
		if n < 6 || n-6 > maxFrame {
			m.fail(fmt.Errorf("session: frame of %d bytes", n))
			return
		}
		// The last frame of a message becomes the message the reader is handed, so it
		// gets its own memory. A frame that is only part of one is copied into the
		// message being assembled, so it is read into a buffer reused for the next.
		var p []byte
		pooled := false
		if n > 6 {
			if flags&flagMore != 0 && kind == kindData {
				p, pooled = getFrame(int(n-6)), true
			} else {
				p = make([]byte, n-6)
			}
			if _, err := io.ReadFull(rd, p); err != nil {
				m.fail(err)
				return
			}
		}
		if kind == kindOpen {
			m.onOpen(id, p)
			continue
		}
		m.mu.Lock()
		s := m.streams[id]
		m.mu.Unlock()
		if s == nil {
			if kind == kindData {
				m.control(id, kindReset, []byte("no such stream"))
			}
			continue
		}
		switch kind {
		case kindData:
			err := s.onData(p, flags&flagMore != 0)
			if pooled {
				putFrame(p)
			}
			if err != nil {
				s.abort(err)
				m.control(id, kindReset, []byte(err.Error()))
				m.remove(s)
			}
		case kindCredit:
			if len(p) == 4 {
				s.addCredit(int(binary.BigEndian.Uint32(p)))
			}
		case kindClose:
			s.onClose()
		case kindReset:
			s.abort(&ResetError{Reason: string(p)})
			m.remove(s)
		}
	}
}

func (m *mux) onOpen(id uint32, p []byte) {
	if m.accept == nil {
		m.control(id, kindReset, []byte("not accepting streams"))
		return
	}
	service, ref, deadline, open, err := parseOpen(p)
	if err != nil {
		m.control(id, kindReset, []byte(err.Error()))
		return
	}
	m.mu.Lock()
	if _, dup := m.streams[id]; dup {
		m.mu.Unlock()
		m.fail(fmt.Errorf("session: stream %d opened twice", id))
		return
	}
	if m.max > 0 && len(m.streams) >= m.max {
		m.mu.Unlock()
		m.control(id, kindReset, []byte("too many open streams"))
		return
	}
	s := m.newStream(id)
	if !deadline.IsZero() {
		ctx, cancel := context.WithDeadline(s.ctx, deadline)
		prev := s.cancel
		s.ctx, s.cancel = ctx, func() { cancel(); prev() }
		// A stream whose deadline passes is over for both ends, not only for the handler.
		context.AfterFunc(ctx, func() {
			if ctx.Err() == context.DeadlineExceeded {
				s.Reset("deadline exceeded")
			}
		})
	}
	m.streams[id] = s
	m.mu.Unlock()
	go m.accept(m, s, service, ref, open)
}

// openFrame is the payload of an open: service, request reference, deadline, and the
// service's first message.
func openFrame(service string, ref Ref, deadline time.Time, open []byte) []byte {
	var dl uint64
	if !deadline.IsZero() {
		dl = uint64(deadline.UnixNano())
	}
	b := make([]byte, 0, 10+len(service)+len(ref)+len(open))
	b = append(b, byte(len(service)))
	b = append(b, service...)
	b = append(b, byte(len(ref)))
	b = append(b, ref...)
	b = binary.BigEndian.AppendUint64(b, dl)
	return append(b, open...)
}

func parseOpen(p []byte) (service string, ref Ref, deadline time.Time, open []byte, err error) {
	bad := errors.New("malformed open")
	if len(p) < 1 || len(p) < 1+int(p[0])+1 {
		return "", "", time.Time{}, nil, bad
	}
	service, p = string(p[1:1+int(p[0])]), p[1+int(p[0]):]
	if len(p) < 1+int(p[0])+8 {
		return "", "", time.Time{}, nil, bad
	}
	ref, p = Ref(p[1:1+int(p[0])]), p[1+int(p[0]):]
	if dl := binary.BigEndian.Uint64(p); dl != 0 {
		deadline = time.Unix(0, int64(dl))
	}
	return service, ref, deadline, p[8:], nil
}

type inMsg struct {
	b    []byte
	owed int // window to give back when the reader takes it
}

// Stream is one bidirectional message stream.
type Stream struct {
	m   *mux
	id  uint32
	ctx context.Context

	cancel context.CancelFunc

	peer   Peer
	caller Caller
	hasWho bool

	mu         sync.Mutex
	inbox      []inMsg
	partial    []byte
	paid       int // bytes of partial already given back
	consumed   int
	credit     int
	peerClosed bool
	localShut  bool
	err        error
	notify     chan struct{}
	creditCh   chan struct{}
}

func (s *Stream) signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (s *Stream) onData(p []byte, more bool) error {
	s.mu.Lock()
	if len(s.partial)+len(p) > s.m.maxMsg {
		s.mu.Unlock()
		return errors.New("message exceeds the limit")
	}
	s.partial = append(s.partial, p...)
	if more {
		// A frame of a message still being assembled is paid back at once: the
		// reader cannot take it until the whole message is here.
		s.paid += len(p)
		s.mu.Unlock()
		s.giveBack(len(p))
		return nil
	}
	msg := inMsg{b: s.partial, owed: len(s.partial) - s.paid}
	s.partial, s.paid = nil, 0
	s.inbox = append(s.inbox, msg)
	s.mu.Unlock()
	s.signal(s.notify)
	return nil
}

// giveBack returns n bytes of window to the sender once enough have accumulated.
func (s *Stream) giveBack(n int) {
	s.mu.Lock()
	s.consumed += n
	send := s.consumed >= s.m.window/4
	c := s.consumed
	if send {
		s.consumed = 0
	}
	s.mu.Unlock()
	if send {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(c))
		s.m.control(s.id, kindCredit, b[:])
	}
}

func (s *Stream) addCredit(n int) {
	s.mu.Lock()
	s.credit += n
	s.mu.Unlock()
	s.signal(s.creditCh)
}

func (s *Stream) onClose() {
	s.mu.Lock()
	s.peerClosed = true
	done := s.localShut
	s.mu.Unlock()
	s.signal(s.notify)
	if done {
		s.m.remove(s)
	}
}

func (s *Stream) abort(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	s.cancel()
	s.signal(s.notify)
	s.signal(s.creditCh)
}

// Context ends when the stream is reset or its connection ends.
func (s *Stream) Context() context.Context { return s.ctx }

// Send writes one message, in frames, waiting for the peer's window as needed.
func (s *Stream) Send(ctx context.Context, msg []byte) error {
	if len(msg) > s.m.maxMsg {
		return fmt.Errorf("session: message of %d bytes exceeds %d", len(msg), s.m.maxMsg)
	}
	for first := true; first || len(msg) > 0; first = false {
		n := min(len(msg), maxFrame)
		if err := s.reserve(ctx, n); err != nil {
			return err
		}
		var flags byte
		if n < len(msg) {
			flags = flagMore
		}
		if err := s.m.write(s.id, kindData, flags, msg[:n]); err != nil {
			return err
		}
		msg = msg[n:]
	}
	return nil
}

func (s *Stream) reserve(ctx context.Context, n int) error {
	for {
		s.mu.Lock()
		switch {
		case s.err != nil:
			err := s.err
			s.mu.Unlock()
			return err
		case s.localShut:
			s.mu.Unlock()
			return io.ErrClosedPipe
		case s.credit >= n:
			s.credit -= n
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		select {
		case <-s.creditCh:
		case <-ctx.Done():
			return ctx.Err()
		case <-s.m.done:
			return ErrClosed
		}
	}
}

// Recv returns the next message: io.EOF once the peer has closed and everything it sent
// has been read, a *ResetError if it aborted.
func (s *Stream) Recv(ctx context.Context) ([]byte, error) {
	for {
		s.mu.Lock()
		if len(s.inbox) > 0 {
			msg := s.inbox[0]
			s.inbox[0] = inMsg{}
			s.inbox = s.inbox[1:]
			s.mu.Unlock()
			s.giveBack(msg.owed)
			return msg.b, nil
		}
		if s.err != nil {
			err := s.err
			s.mu.Unlock()
			return nil, err
		}
		if s.peerClosed {
			s.mu.Unlock()
			return nil, io.EOF
		}
		s.mu.Unlock()
		select {
		case <-s.notify:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.m.done:
			s.mu.Lock()
			err := s.err
			s.mu.Unlock()
			if err == nil {
				err = ErrClosed
			}
			return nil, err
		}
	}
}

// Close ends this side's sending; the peer reads what was sent and then io.EOF.
func (s *Stream) Close() error {
	s.mu.Lock()
	if s.localShut || s.err != nil {
		s.mu.Unlock()
		return nil
	}
	s.localShut = true
	done := s.peerClosed
	s.mu.Unlock()
	err := s.m.write(s.id, kindClose, 0, nil)
	if done {
		s.m.remove(s)
	}
	return err
}

// Reset aborts the stream: the peer's Recv and Send fail at once with reason.
func (s *Stream) Reset(reason string) {
	s.mu.Lock()
	already := s.err != nil || (s.localShut && s.peerClosed)
	s.mu.Unlock()
	if !already {
		_ = s.m.write(s.id, kindReset, 0, []byte(reason))
	}
	s.abort(&ResetError{Reason: reason})
	s.m.remove(s)
}

// Peer is the process on the other end of the stream.
func (s *Stream) Peer() Peer { return s.peer }

// Caller is the tenant and user the stream's request acts for, resolved by the host from
// the reference the child presented. It is absent for a stream opened with none (a
// background job), and a service that acts for a tenant must deny when it is.
func (s *Stream) Caller() (Caller, bool) { return s.caller, s.hasWho }

// Bind resets the stream when ctx ends, so a cancelled call stops work at the peer. The
// returned function stops the watch.
func (s *Stream) Bind(ctx context.Context) (stop func() bool) {
	return context.AfterFunc(ctx, func() { s.Reset(context.Cause(ctx).Error()) })
}

// frames holds the buffers a partial frame is read into. A buffer goes back as soon as
// its bytes are copied into the message being assembled; it is never handed to a reader.
var frames = sync.Pool{New: func() any { b := make([]byte, maxFrame); return &b }}

func getFrame(n int) []byte { return (*frames.Get().(*[]byte))[:n] }

func putFrame(p []byte) {
	p = p[:cap(p)]
	frames.Put(&p)
}
