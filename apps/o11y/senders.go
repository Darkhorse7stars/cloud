package o11y

import (
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/o11y/pkg/types/llmobstypes"
	"hanzo.ai/ttl"
	zaplogreceiver "hanzo.ai/o11y/pkg/zaplogreceiver"
	zapreceiver "hanzo.ai/o11y/pkg/zapreceiver"
)

// senders.go decides who may write telemetry and as whom.
//
// The org of a row comes from who the sender is, never from what it says. A sender is
// one of two kinds:
//
//   - host: a process on this pod's unix socket whose kernel-reported peer is visible in
//     this process's PID namespace and runs as this user (or root). These are the
//     plugin processes the host runs; they hold the verified request identity and stamp
//     it as hanzo.org, so their org is kept.
//   - network: anything that arrived on a TCP address (the node agent, the gateway,
//     another cluster's door). It proves itself with an IAM access token for its own
//     IAM application, carried in the batch's resource as tokenAttr and checked by the
//     identity boundary's validator; the org of its rows is that token's verified
//     owner. Any org the sender names is removed first, so it can never name a tenant
//     it is not proven for. A batch without a valid token is refused.
//
// The receivers are the o11y library's and report no peer, so each kind has its own
// receiver on a private socket, and a relay in front of it decides which connections
// reach which: the public socket's relay admits only a verified peer to the host kind;
// the TCP relay sends every connection to the network kind.

type sender uint8

const (
	senderHost sender = iota
	senderNetwork
	// senderMesh is a TCP peer authenticated by Pure-PQ TLS 1.3 mTLS
	// (zappqtls.ServerConfigFromEnv with tls.RequireAndVerifyClientCert).
	// Its fleet ML-DSA client certificate proves platform standing (org
	// "hanzo", with any claimed org keys stripped) while still honoring
	// a valid IAM application token for tenant-attributed batches and
	// refusing any invalid token.
	senderMesh
)

func (s sender) String() string {
	switch s {
	case senderHost:
		return "host"
	case senderMesh:
		return "mesh"
	default:
		return "network"
	}
}

// senderAttr records which kind wrote a row. It is set last, over whatever the sender
// put there.
const senderAttr = "hanzo.sender"

// tokenAttr is where an off-pod sender carries its IAM access token: a resource
// attribute is the one field both the SDK exporter and the node agent's resource
// processor can set on the ZAP wire. It is removed before any row is built, from every
// kind of sender, so a token is never stored.
const tokenAttr = "hanzo.iam.token"

// orgKeys are the attributes that name a tenant on a record.
var orgKeys = []string{"hanzo.org", llmobstypes.GenAIHanzoOrgID}

// Identify is what the IAM validator says about a token: the org of the application it
// was issued to. Only an application's own token counts (a person's token is not a
// telemetry sender), and the org is the verified owner, never a claim of the sender.
type Identify func(token string) (org string, err error)

// iamIdentify validates a token with the one validator the identity boundary uses, and
// remembers a verdict until the token expires (or a minute, whichever is first) so a
// busy sender costs one verification, not one per batch.
func iamIdentify(v *cloud.TokenValidator) Identify {
	known := ttl.New[string, string](512, time.Minute)
	return func(token string) (string, error) {
		if org, ok := known.Get(token); ok {
			return org, nil
		}
		now := time.Now()
		id, err := v.Validate(token)
		if err != nil {
			return "", err
		}
		if id.Kind != principal.App {
			return "", errors.New("a telemetry sender is an application")
		}
		if id.Owner == "" {
			return "", errors.New("the token names no org")
		}
		ttlDur := time.Minute
		if !id.Expiry.IsZero() {
			if rem := id.Expiry.Sub(now); rem < ttlDur {
				ttlDur = rem
			}
		}
		if ttlDur > 0 {
			known.SetWithTTL(token, id.Owner, ttlDur)
		}
		return id.Owner, nil
	}
}

// standing says whose rows a batch is. A host sender keeps the org it stamped; a
// network sender's org is the verified owner of its IAM token, and without a valid
// token it has none: its rows are the platform's, with every org it named removed.
// It reports whether the sender was proven.
func (s sender) standing(res map[string]string, attrs []map[string]any, id Identify) (map[string]string, bool) {
	if res == nil {
		res = map[string]string{}
	}
	token := res[tokenAttr]
	delete(res, tokenAttr)
	for _, a := range attrs {
		delete(a, tokenAttr)
		delete(a, senderAttr)
	}
	proven := s == senderHost
	if s == senderNetwork || s == senderMesh {
		for _, k := range orgKeys {
			delete(res, k)
			for _, a := range attrs {
				delete(a, k)
			}
		}
		if token != "" {
			if id != nil {
				if org, err := id(token); err == nil {
					res["hanzo.org"], proven = org, true
				}
			}
		} else if s == senderMesh {
			// Fleet Pure-PQ mTLS peer with no tenant token writes platform
			// telemetry under platformOrg; forged tenant org keys were
			// stripped above.
			res["hanzo.org"], proven = platformOrg, true
		}
	}
	res[senderAttr] = s.String()
	return res, proven
}

// unproven counts network batches that carried no valid IAM token. It is the number to
// watch while the senders are given their tokens: refusal waits for it to stop moving.
var unproven atomic.Uint64

// admit refuses a batch whose sender IAM has not identified.
func (s sender) admit(proven bool) error {
	if !proven {
		unproven.Add(1)
		return errUnproven
	}
	return nil
}

// errUnproven is the refusal of a network batch with no valid IAM token.
var errUnproven = errors.New("telemetry sender is not identified by IAM")

// spans applies the sender's standing to a span batch before any row is built.
func (s sender) spans(b *zapreceiver.SpanBatch, id Identify) error {
	attrs := make([]map[string]any, len(b.Spans))
	for i := range b.Spans {
		attrs[i] = b.Spans[i].Attributes
	}
	var proven bool
	b.Resource, proven = s.standing(b.Resource, attrs, id)
	return s.admit(proven)
}

// logs applies the sender's standing to a log batch.
func (s sender) logs(b *zaplogreceiver.LogBatch, id Identify) error {
	attrs := make([]map[string]any, len(b.Records))
	for i := range b.Records {
		attrs[i] = b.Records[i].Attributes
	}
	var proven bool
	b.Resource, proven = s.standing(b.Resource, attrs, id)
	return s.admit(proven)
}

// vouched says whether a peer the kernel named may write as the host: it is visible in
// this PID namespace (a peer outside it reports pid 0) and runs as this user or root.
func vouched(pid, uid, self int) bool {
	return pid > 0 && (uid == self || uid == 0)
}

// relay accepts on a public address and relays each connection to a private receiver. A
// connection the admit function refuses is closed before a byte is read.
type relay struct {
	ln    net.Listener
	to    string
	admit func(net.Conn) bool
	log   luxlog.Logger
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

// newRelay listens on public: a path is a unix socket (mode 0600), anything else TCP.
func newRelay(public, private string, admit func(net.Conn) bool, log luxlog.Logger) (*relay, error) {
	network := "tcp"
	if strings.HasPrefix(public, "/") {
		network = "unix"
		_ = os.Remove(public)
	}
	ln, err := net.Listen(network, public)
	if err != nil {
		return nil, err
	}
	if network == "unix" {
		_ = os.Chmod(public, 0o600)
	}
	g := &relay{ln: ln, to: private, admit: admit, log: log, conns: map[net.Conn]struct{}{}}
	go g.run()
	return g, nil
}

func (g *relay) run() {
	for {
		c, err := g.ln.Accept()
		if err != nil {
			return
		}
		go g.pipe(c)
	}
}

func (g *relay) pipe(c net.Conn) {
	if !g.admit(c) {
		_ = c.Close()
		return
	}
	p, err := net.Dial("unix", g.to)
	if err != nil {
		_ = c.Close()
		return
	}
	g.mu.Lock()
	g.conns[c], g.conns[p] = struct{}{}, struct{}{}
	g.mu.Unlock()
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		_ = dst.Close()
		_ = src.Close()
		done <- struct{}{}
	}
	go cp(p, c)
	go cp(c, p)
	<-done
	<-done
	g.mu.Lock()
	delete(g.conns, c)
	delete(g.conns, p)
	g.mu.Unlock()
}

// addr is where the relay listens.
func (g *relay) addr() net.Addr { return g.ln.Addr() }

// Close stops accepting and drops the open connections.
func (g *relay) Close() {
	_ = g.ln.Close()
	g.mu.Lock()
	for c := range g.conns {
		_ = c.Close()
	}
	g.mu.Unlock()
}

// admitHost admits a unix connection whose peer the kernel vouches for.
func admitHost(log luxlog.Logger) func(net.Conn) bool {
	self := os.Getuid()
	return func(c net.Conn) bool {
		u, ok := c.(*net.UnixConn)
		if !ok {
			return false
		}
		pid, uid, err := peerCred(u)
		if err != nil || !vouched(pid, uid, self) {
			log.Warn("telemetry sender refused", "pid", pid, "uid", uid, "err", err)
			return false
		}
		return true
	}
}

// admitNetwork admits every TCP connection; its rows are the platform's.
func admitNetwork(net.Conn) bool { return true }
