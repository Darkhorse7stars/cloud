package relay

import (
	"sync"

	"hanzo.ai/cloud/sdk/coord"
)

const (
	// queueMsgs and queueBytes bound what the host holds for one stream whose child
	// has not collected it. Past either, messages are dropped and the channel is
	// reported as a gap: a slow reader loses its own messages and delays nobody.
	queueMsgs  = 1024
	queueBytes = 8 << 20
	// maxChans bounds how many channels one stream may listen on.
	maxChans = 256
)

// hub fans one upstream subscription per channel out to the streams listening on
// it.
type hub struct {
	bus coord.Bus

	mu    sync.Mutex
	chans map[string]*upstream
}

// upstream is the pod's one subscription to a channel on the bus.
type upstream struct {
	ready  chan struct{} // closed when the bus has confirmed, or refused
	cancel func()
	err    error
	subs   map[*sub]struct{}
}

// sub is one child's bus stream: the channels it listens on and what is waiting
// to be sent to it.
type sub struct {
	mu    sync.Mutex
	chans map[string]struct{}
	q     []Event
	bytes int
	gaps  map[string]struct{}
	wake  chan struct{} // buffered 1
}

func newHub(bus coord.Bus) *hub {
	return &hub{bus: bus, chans: map[string]*upstream{}}
}

func newSub() *sub {
	return &sub{chans: map[string]struct{}{}, gaps: map[string]struct{}{}, wake: make(chan struct{}, 1)}
}

func (s *sub) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// listen makes s a listener on channel and answers when the bus has confirmed the
// pod's subscription to it.
func (h *hub) listen(s *sub, channel string) error {
	h.mu.Lock()
	s.mu.Lock()
	if _, ok := s.chans[channel]; !ok && len(s.chans) >= maxChans {
		s.mu.Unlock()
		h.mu.Unlock()
		return errTooMany
	}
	s.chans[channel] = struct{}{}
	s.mu.Unlock()
	u := h.chans[channel]
	first := u == nil
	if first {
		u = &upstream{ready: make(chan struct{}), subs: map[*sub]struct{}{}}
		h.chans[channel] = u
	}
	u.subs[s] = struct{}{}
	h.mu.Unlock()
	if first {
		cancel, err := h.bus.Subscribe(channel, func(m []byte) { h.deliver(channel, m) }, func() { h.lose(channel) })
		h.mu.Lock()
		u.cancel, u.err = cancel, err
		if err != nil && h.chans[channel] == u {
			delete(h.chans, channel)
		}
		h.mu.Unlock()
		close(u.ready)
	}
	<-u.ready
	if u.err != nil {
		h.unlisten(s, channel)
		return u.err
	}
	return nil
}

// unlisten ends s's interest in channel; the last listener ends the pod's.
func (h *hub) unlisten(s *sub, channel string) {
	h.mu.Lock()
	s.mu.Lock()
	delete(s.chans, channel)
	s.mu.Unlock()
	var cancel func()
	if u := h.chans[channel]; u != nil {
		delete(u.subs, s)
		if len(u.subs) == 0 {
			delete(h.chans, channel)
			cancel = u.cancel
		}
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// drop ends everything s listens on.
func (h *hub) drop(s *sub) {
	s.mu.Lock()
	chans := make([]string, 0, len(s.chans))
	for c := range s.chans {
		chans = append(chans, c)
	}
	s.mu.Unlock()
	for _, c := range chans {
		h.unlisten(s, c)
	}
}

func (h *hub) listeners(channel string) []*sub {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*sub
	if u := h.chans[channel]; u != nil {
		for s := range u.subs {
			out = append(out, s)
		}
	}
	return out
}

// deliver hands msg to every listener on channel without waiting on any of them.
func (h *hub) deliver(channel string, msg []byte) {
	for _, s := range h.listeners(channel) {
		s.mu.Lock()
		if len(s.q) >= queueMsgs || s.bytes+len(msg) > queueBytes {
			s.gaps[channel] = struct{}{}
		} else {
			s.q = append(s.q, Event{Kind: EventMsg, Channel: channel, Msg: msg})
			s.bytes += len(msg)
		}
		s.mu.Unlock()
		s.signal()
	}
}

// lose tells every listener on channel that messages may have been lost.
func (h *hub) lose(channel string) {
	for _, s := range h.listeners(channel) {
		s.mu.Lock()
		s.gaps[channel] = struct{}{}
		s.mu.Unlock()
		s.signal()
	}
}

// take removes what is waiting for s: gaps first, so a listener hears it may have
// missed some before it hears what it did not.
func (s *sub) take() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Event, 0, len(s.gaps)+len(s.q))
	for c := range s.gaps {
		out = append(out, Event{Kind: EventGap, Channel: c})
		delete(s.gaps, c)
	}
	out = append(out, s.q...)
	s.q, s.bytes = nil, 0
	return out
}
