// Package rendezvous joins two ends that both dial out: a host (a person's Mac, a
// linked device) that registers under an id, and the sessions (a phone) that ask for
// the host holding that id. Neither accepts a connection; the cloud carries what one
// writes to the other, as ZAP envelopes unchanged.
//
// A host and its sessions are held by whichever pod each reached, and a deployment
// of several writers puts them on different pods. A Hub therefore answers for the
// whole deployment: Find returns the host here when it is here, and otherwise asks
// the other pods on the deployment's coord who holds it, and the Peer it returns
// carries every envelope over the bus: a session's envelopes to the pod that holds
// the host, the host's responses back to the pod that holds the session. A Hub on a
// coord that answers for this process alone never leaves it.
//
// Envelopes cross on the bus's one-way messages, which keep their order between two
// pods, so a session's envelopes reach its host in the order it wrote them. A host
// that goes away (its socket closed, or another pod took its id) tells every joined
// session, wherever it is held.
package rendezvous

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/sdk/coord"
)

// Push writes one response envelope to a session.
type Push func(promiseID, status uint32, body []byte) error

// Who is the person a host belongs to: the only person a session may be.
type Who struct {
	Owner   string `json:"owner"`
	Subject string `json:"subject"`
}

// Peer is a host as a session sees it, held here or on another pod.
type Peer interface {
	// Who is the host's person.
	Who() Who
	// Join gives the session its channel, or false when the host is gone.
	Join(p Push) (ch uint32, ok bool)
	// Leave ends the session's channel and tells the host.
	Leave(ch uint32)
	// Forward writes the session's envelope to the host on its channel.
	Forward(ch uint32, env []byte) error
}

// askWait bounds the question of who holds a host, and of a join: the answer is a
// network round trip, not anyone's work.
const askWait = 3 * time.Second

// Hub is the hosts one pod holds, and the way to the hosts the others hold.
type Hub struct {
	c       *coord.Coord // nil when this pod is the deployment
	name    string
	offline string
	taken   func(taken) // tells the other pods a host of an id attached here
	stop    func()

	mu    sync.Mutex
	hosts map[string]*Host
	backs map[string]Push // a remote session's push, by the key its pod gave the join
}

// New is the hub of one pod. name keeps this relay's subjects apart from another's;
// offline is what a session is told when its host is gone. c is the deployment's
// coord; nil, or one that answers for this process alone, gives a hub that serves
// its own pod only.
func New(c *coord.Coord, name, offline string) *Hub {
	h := &Hub{name: name, offline: offline, hosts: map[string]*Host{}, backs: map[string]Push{}, taken: func(taken) {}, stop: func() {}}
	if c == nil || !c.Shared() {
		return h
	}
	h.c = c
	self := c.Owner()
	stopHost := c.Serve(name+".host", h.holds)
	stopJoin := c.Serve(name+".join", h.joined)
	stopFwd := c.Subscribe(name+".fwd."+self, func(_ string, p []byte) { h.hearForward(p) }, nil)
	stopLeave := c.Subscribe(name+".leave."+self, func(_ string, p []byte) { h.hearLeave(p) }, nil)
	stopBack := c.Subscribe(name+".back."+self, func(_ string, p []byte) { h.hearBack(p) }, nil)
	var stopTaken func()
	h.taken, stopTaken = coord.Relay(c, name+".taken", h.hearTaken)
	h.stop = func() {
		stopHost()
		stopJoin()
		stopFwd()
		stopLeave()
		stopBack()
		stopTaken()
	}
	return h
}

// Close stops answering for the other pods.
func (h *Hub) Close() { h.stop() }

// Host is a host attached on this pod.
type Host struct {
	who     Who
	push    Push
	promise uint32
	offline string

	mu    sync.Mutex
	next  uint32
	peers map[uint32]Push
	gone  bool
}

// Attach registers push as the host of id, and ends a stale host of the same id held
// by this pod or another. promise is the host's attach promise, under which every
// session's envelope reaches it.
func (h *Hub) Attach(id string, who Who, push Push, promise uint32) *Host {
	host := &Host{who: who, push: push, promise: promise, offline: h.offline}
	h.mu.Lock()
	old := h.hosts[id]
	h.hosts[id] = host
	h.mu.Unlock()
	if old != nil {
		old.end()
	}
	h.taken(taken{ID: id})
	return host
}

// Detach removes host, if it is still the host of id, and tells its sessions.
func (h *Hub) Detach(id string, host *Host) {
	h.mu.Lock()
	if h.hosts[id] == host {
		delete(h.hosts, id)
	}
	h.mu.Unlock()
	host.end()
}

// Find is the host of id, on this pod or another, or nil when none is attached.
func (h *Hub) Find(ctx context.Context, id string) Peer {
	if host := h.local(id); host != nil {
		return host
	}
	if h.c == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	a, ok, err := h.c.Call(ctx, h.name+".host", []byte(id))
	if err != nil || !ok {
		return nil
	}
	var who Who
	if json.Unmarshal(a.Body, &who) != nil {
		return nil
	}
	return &remote{hub: h, pod: a.From, id: id, who: who}
}

func (h *Hub) local(id string) *Host {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hosts[id]
}

// Reply routes one of the host's response envelopes, [u32 LE channel][response], to
// its session.
func (host *Host) Reply(payload []byte) {
	if len(payload) <= 4 {
		return
	}
	ch := binary.LittleEndian.Uint32(payload)
	r, err := rpc.ParseResponse(payload[4:])
	if err != nil {
		return
	}
	host.mu.Lock()
	p := host.peers[ch]
	host.mu.Unlock()
	if p != nil {
		_ = p(r.PromiseID, r.Status, r.Body)
	}
}

func (host *Host) Who() Who { return host.who }

func (host *Host) end() {
	host.mu.Lock()
	host.gone = true
	peers := host.peers
	host.peers = nil
	host.mu.Unlock()
	for _, p := range peers {
		_ = p(0, http.StatusConflict, []byte(host.offline))
	}
}

func (host *Host) Join(p Push) (uint32, bool) {
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.gone {
		return 0, false
	}
	host.next++
	if host.peers == nil {
		host.peers = map[uint32]Push{}
	}
	host.peers[host.next] = p
	return host.next, true
}

func (host *Host) Leave(ch uint32) {
	host.mu.Lock()
	delete(host.peers, ch)
	gone := host.gone
	host.mu.Unlock()
	if !gone {
		_ = host.push(host.promise, http.StatusOK, Channel(ch, nil))
	}
}

func (host *Host) Forward(ch uint32, env []byte) error {
	return host.push(host.promise, http.StatusOK, Channel(ch, env))
}

// Channel is what the host receives: the session's channel, then its envelope. A
// channel alone says the session ended.
func Channel(ch uint32, env []byte) []byte {
	out := make([]byte, 4, 4+len(env))
	binary.LittleEndian.PutUint32(out, ch)
	return append(out, env...)
}

// ---- across pods ----

// taken says a pod attached a host of id: any other pod's host of it is stale.
type taken struct {
	ID string `json:"id"`
}

type join struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	From string `json:"from"`
}

type joined struct {
	Ch uint32 `json:"ch"`
}

type frame struct {
	ID  string `json:"id"`
	Ch  uint32 `json:"ch"`
	Env []byte `json:"env,omitempty"`
}

type back struct {
	Key     string `json:"key"`
	Promise uint32 `json:"promise"`
	Status  uint32 `json:"status"`
	Body    []byte `json:"body,omitempty"`
}

// remote is a host another pod holds.
type remote struct {
	hub *Hub
	pod string
	id  string
	who Who
	key string
}

func (r *remote) Who() Who { return r.who }

func (r *remote) Join(p Push) (uint32, bool) {
	var k [16]byte
	if _, err := rand.Read(k[:]); err != nil {
		return 0, false
	}
	key := hex.EncodeToString(k[:])
	r.hub.mu.Lock()
	r.hub.backs[key] = p
	r.hub.mu.Unlock()
	body, _ := json.Marshal(join{ID: r.id, Key: key, From: r.hub.c.Owner()})
	ctx, cancel := context.WithTimeout(context.Background(), askWait)
	defer cancel()
	a, ok, err := r.hub.c.CallPod(ctx, r.pod, r.hub.name+".join", body)
	var j joined
	if err != nil || !ok || json.Unmarshal(a.Body, &j) != nil {
		r.hub.forget(key)
		return 0, false
	}
	r.key = key
	return j.Ch, true
}

func (r *remote) Leave(ch uint32) {
	r.hub.forget(r.key)
	b, _ := json.Marshal(frame{ID: r.id, Ch: ch})
	_ = r.hub.c.Publish(r.hub.name+".leave."+r.pod, b)
}

func (r *remote) Forward(ch uint32, env []byte) error {
	b, _ := json.Marshal(frame{ID: r.id, Ch: ch, Env: env})
	return r.hub.c.Publish(r.hub.name+".fwd."+r.pod, b)
}

func (h *Hub) forget(key string) {
	h.mu.Lock()
	delete(h.backs, key)
	h.mu.Unlock()
}

// hearTaken ends this pod's host of an id another pod has since taken.
func (h *Hub) hearTaken(t taken) {
	h.mu.Lock()
	host := h.hosts[t.ID]
	delete(h.hosts, t.ID)
	h.mu.Unlock()
	if host != nil {
		host.end()
	}
}

// holds answers another pod's question: who is the host of id here.
func (h *Hub) holds(_ context.Context, _ string, id []byte) ([]byte, bool) {
	host := h.local(string(id))
	if host == nil {
		return nil, false
	}
	b, err := json.Marshal(host.who)
	return b, err == nil
}

// joined joins another pod's session to the host of an id held here. What the host
// writes to the session goes back to that pod on its own subject.
func (h *Hub) joined(_ context.Context, _ string, body []byte) ([]byte, bool) {
	var j join
	if json.Unmarshal(body, &j) != nil {
		return nil, false
	}
	host := h.local(j.ID)
	if host == nil {
		return nil, false
	}
	push := func(promise, status uint32, body []byte) error {
		b, _ := json.Marshal(back{Key: j.Key, Promise: promise, Status: status, Body: body})
		return h.c.Publish(h.name+".back."+j.From, b)
	}
	ch, ok := host.Join(push)
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(joined{Ch: ch})
	return b, err == nil
}

func (h *Hub) hearForward(p []byte) {
	var f frame
	if json.Unmarshal(p, &f) != nil {
		return
	}
	if host := h.local(f.ID); host != nil {
		_ = host.Forward(f.Ch, f.Env)
	}
}

func (h *Hub) hearLeave(p []byte) {
	var f frame
	if json.Unmarshal(p, &f) != nil {
		return
	}
	if host := h.local(f.ID); host != nil {
		host.Leave(f.Ch)
	}
}

func (h *Hub) hearBack(p []byte) {
	var b back
	if json.Unmarshal(p, &b) != nil {
		return
	}
	h.mu.Lock()
	push := h.backs[b.Key]
	h.mu.Unlock()
	if push != nil {
		_ = push(b.Promise, b.Status, b.Body)
	}
}
