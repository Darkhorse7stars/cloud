package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/coord"
)

// memberReuse is how long one read of the live set answers every child that asks
// for it. Each child reads the set every few seconds; one read in a quarter second
// serves them all and is well inside the set's skew.
const memberReuse = 250 * time.Millisecond

var errTooMany = errors.New("relay: this stream listens on as many channels as it may")

// Server answers a deployment's children from the host's one KV connection set.
type Server struct {
	b      coord.Backend
	prefix string
	hub    *hub

	mu  sync.Mutex
	set map[string]*members
}

type members struct {
	mu   sync.Mutex
	at   time.Time
	recs []coord.Record
}

// New answers for b and bus. prefix is the start of every key and channel the
// deployment's Coords use (coord.Coord.Prefix); a key or channel outside it is
// refused. A nil bus answers publishes and subscriptions with Unavailable.
func New(b coord.Backend, bus coord.Bus, prefix string) *Server {
	s := &Server{b: b, prefix: prefix, set: map[string]*members{}}
	if bus != nil {
		s.hub = newHub(bus)
	}
	return s
}

// Register puts the server's two services on a session server's Handle.
func (s *Server) Register(handle func(service string, h func(context.Context, Peer, []byte, Stream))) {
	handle(ServiceKV, s.KV)
	handle(ServiceBus, s.Bus)
}

func (s *Server) inside(keys ...string) bool {
	for _, k := range keys {
		if !strings.HasPrefix(k, s.prefix) {
			return false
		}
	}
	return true
}

func refuse(code int, err error) *Answer {
	return &Answer{Code: code, Err: err.Error()}
}

func fault(err error) *Answer {
	if errors.Is(err, coord.ErrUnavailable) {
		return refuse(CodeUnavailable, coord.ErrUnavailable)
	}
	return refuse(CodeFailed, err)
}

func ms(d time.Duration) int64 { return d.Milliseconds() }

func dur(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

// KV answers one question.
func (s *Server) KV(ctx context.Context, _ Peer, open []byte, st Stream) {
	var in Ask
	var out *Answer
	if err := json.Unmarshal(open, &in); err != nil {
		out = refuse(CodeBad, errors.New("relay: unreadable question"))
	} else {
		out = s.ask(ctx, &in)
	}
	b, _ := json.Marshal(out)
	_ = st.Send(ctx, b)
}

func (s *Server) ask(ctx context.Context, in *Ask) *Answer {
	if !s.inside(in.Keys...) || (in.Key != "" && !s.inside(in.Key)) {
		return refuse(CodeForbidden, errors.New("relay: a key outside this deployment's"))
	}
	switch in.Method {
	case AskJoin, AskLeave:
		// The live set is the pod root's to write; a child reads it.
		return refuse(CodeForbidden, errors.New("relay: only the pod's root writes the live set"))
	case AskMembers:
		recs, err := s.members(ctx, in.Key, dur(in.TTL))
		if err != nil {
			return fault(err)
		}
		return &Answer{Records: recs}
	case AskSpend:
		left, at, err := s.b.Spend(ctx, in.Keys, in.Scales, in.N, dur(in.Period))
		if err != nil {
			return fault(err)
		}
		return &Answer{N: int64(left), At: at.UnixMilli()}
	case AskTake:
		ok, err := s.b.Take(ctx, in.Key, in.N)
		if err != nil {
			return fault(err)
		}
		return &Answer{OK: ok}
	case AskOnce:
		ok, err := s.b.Once(ctx, in.Key, dur(in.TTL))
		if err != nil {
			return fault(err)
		}
		return &Answer{OK: ok}
	case AskCommit:
		n, err := s.b.Commit(ctx, in.Key, in.ID, in.Cents, dur(in.TTL))
		if err != nil {
			return fault(err)
		}
		return &Answer{N: n}
	case AskUncommit:
		if err := s.b.Uncommit(ctx, in.Key, in.ID, in.Cents); err != nil {
			return fault(err)
		}
		return &Answer{}
	case AskCommitted:
		n, err := s.b.Committed(ctx, in.Key)
		if err != nil {
			return fault(err)
		}
		return &Answer{N: n}
	case AskQuota:
		ttls := make([]time.Duration, len(in.TTLs))
		for i, t := range in.TTLs {
			ttls[i] = dur(t)
		}
		counts, resets, ok, err := s.b.Quota(ctx, in.Keys, in.Limits, ttls)
		if err != nil {
			return fault(err)
		}
		out := &Answer{Ints: counts, OK: ok}
		for _, r := range resets {
			out.TTLs = append(out.TTLs, ms(r))
		}
		return out
	case AskCounted:
		counts, err := s.b.Counted(ctx, in.Keys)
		if err != nil {
			return fault(err)
		}
		return &Answer{Ints: counts}
	case AskUnquota:
		if err := s.b.Unquota(ctx, in.Keys); err != nil {
			return fault(err)
		}
		return &Answer{}
	case AskSpan:
		start, err := s.b.Span(ctx, in.Key, in.Now, in.Length, in.Open)
		if err != nil {
			return fault(err)
		}
		return &Answer{N: start}
	}
	return refuse(CodeBad, fmt.Errorf("relay: no such question %q", in.Method))
}

// members reads the live set once for every child that asks within memberReuse.
func (s *Server) members(ctx context.Context, set string, ttl time.Duration) ([]coord.Record, error) {
	id := set + "|" + ttl.String()
	s.mu.Lock()
	m := s.set[id]
	if m == nil {
		m = &members{}
		s.set[id] = m
	}
	s.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.at.IsZero() && time.Since(m.at) < memberReuse {
		return m.recs, nil
	}
	recs, err := s.b.Members(ctx, set, ttl)
	if err != nil {
		return nil, err
	}
	m.at, m.recs = time.Now(), recs
	return recs, nil
}

// Bus serves one child's use of the bus until it closes the stream or ends.
func (s *Server) Bus(ctx context.Context, _ Peer, _ []byte, st Stream) {
	if s.hub == nil {
		_ = send(ctx, st, &Event{Kind: EventDone, Code: CodeUnavailable, Err: coord.ErrUnavailable.Error()})
		return
	}
	sb := newSub()
	defer s.hub.drop(sb)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// One writer sends what the child is owed, so a child that reads slowly stalls
	// this goroutine and nothing else; what piles up behind it is bounded in sub.
	out := make(chan Event, 16)
	go func() {
		defer cancel()
		for {
			var evs []Event
			select {
			case <-ctx.Done():
				return
			case ev := <-out:
				evs = append(evs, ev)
			case <-sb.wake:
				evs = sb.take()
			}
			for _, ev := range evs {
				if send(ctx, st, &ev) != nil {
					return
				}
			}
		}
	}()
	reply := func(ev Event) {
		select {
		case out <- ev:
		case <-ctx.Done():
		}
	}
	for {
		raw, err := st.Recv(ctx)
		if err != nil {
			return
		}
		var c Command
		if json.Unmarshal(raw, &c) != nil {
			reply(Event{Kind: EventDone, Code: CodeBad, Err: "relay: unreadable command"})
			continue
		}
		if !s.inside(c.Channel) {
			reply(Event{Kind: EventDone, Seq: c.Seq, Code: CodeForbidden, Err: "relay: a channel outside this deployment's"})
			continue
		}
		switch c.Do {
		case DoPub:
			// Off the read loop: the answer takes as long as the bus does, and the
			// child's other commands do not wait for it.
			go func() {
				n, err := s.hub.bus.Publish(ctx, c.Channel, c.Msg)
				ev := Event{Kind: EventDone, Seq: c.Seq, N: n}
				if err != nil {
					a := fault(err)
					ev.Code, ev.Err = a.Code, a.Err
				}
				reply(ev)
			}()
		case DoSub:
			go func() {
				ev := Event{Kind: EventDone, Seq: c.Seq}
				if err := s.hub.listen(sb, c.Channel); err != nil {
					a := fault(err)
					ev.Code, ev.Err = a.Code, a.Err
				}
				reply(ev)
			}()
		case DoUnsub:
			s.hub.unlisten(sb, c.Channel)
			reply(Event{Kind: EventDone, Seq: c.Seq})
		default:
			reply(Event{Kind: EventDone, Seq: c.Seq, Code: CodeBad, Err: "relay: no such command"})
		}
	}
}

func send(ctx context.Context, st Stream, ev *Event) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return st.Send(ctx, b)
}
