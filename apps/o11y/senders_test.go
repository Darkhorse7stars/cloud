package o11y

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	luxlog "lux.network/log"
	luxtrace "lux.network/trace"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	zapreceiver "hanzo.ai/o11y/pkg/zapreceiver"
)

// rig is the sink's two kinds of receiver and the relays in front of them, writing rows
// to a slice instead of a store.
type rig struct {
	mu       sync.Mutex
	rows     [][]any
	tcp      string // the network sender's address
	hostPath string // the host sender's socket
}

func newRig(t *testing.T, admitHostConn func(net.Conn) bool, id Identify) *rig {
	t.Helper()
	r := &rig{}
	dir, err := os.MkdirTemp("", "ps")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	log := luxlog.NewNoOpLogger()
	write := func(_ context.Context, rows [][]any) error {
		r.mu.Lock()
		r.rows = append(r.rows, rows...)
		r.mu.Unlock()
		return nil
	}
	for _, c := range []struct {
		who    sender
		public string
		admit  func(net.Conn) bool
		set    func(string)
	}{
		{senderNetwork, "127.0.0.1:0", admitNetwork, func(a string) { r.tcp = a }},
		{senderHost, filepath.Join(dir, "pub.sock"), admitHostConn, func(a string) { r.hostPath = a }},
	} {
		private := filepath.Join(dir, c.who.String()+".sock")
		rcv, err := zapreceiver.New(zapreceiver.Config{Listen: private, NodeID: "t-" + c.who.String(), OnBatch: spanHandler(c.who, id, write)})
		if err != nil {
			t.Fatal(err)
		}
		g, err := newRelay(c.public, private, c.admit, log)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { g.Close(); rcv.Stop() })
		if c.who == senderNetwork {
			c.set(g.addr().String())
		} else {
			c.set(c.public)
		}
	}
	return r
}

// emit sends one span naming org (and a forged tenant attribute) the way a real sender
// does, with the same exporter the host's own processes use; token, when set, rides in
// the resource as an off-pod sender's does.
func emit(t *testing.T, endpoint, id, org, token string) {
	t.Helper()
	ex, err := luxtrace.NewZAPExporter(luxtrace.ExporterConfig{Type: luxtrace.ZAP, Endpoint: endpoint}, id, "")
	if err != nil {
		t.Fatal(err)
	}
	opts := []sdktrace.TracerProviderOption{sdktrace.WithSyncer(ex)}
	if token != "" {
		res, _ := resource.New(context.Background(), resource.WithAttributes(attribute.String(tokenAttr, token)))
		opts = append(opts, sdktrace.WithResource(res))
	}
	tp := sdktrace.NewTracerProvider(opts...)
	_, sp := tp.Tracer("t").Start(context.Background(), "op")
	if org != "" {
		sp.SetAttributes(attribute.String("hanzo.org", org), attribute.String("gen_ai.hanzo.org_id", org))
	}
	sp.End()
	_ = tp.Shutdown(context.Background())
}

// iam stands in for the validator: tokens it knows are IAM applications' tokens.
func iam(token string) (string, error) {
	switch token {
	case "agent-token":
		return "hanzo", nil
	case "lux-agent-token":
		return "lux", nil
	}
	return "", errors.New("not a token IAM issued")
}

func (r *rig) wait(t *testing.T, n int) [][]any {
	t.Helper()
	for range 200 {
		r.mu.Lock()
		got := len(r.rows)
		r.mu.Unlock()
		if got >= n {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]any(nil), r.rows...)
}

func attrsOf(row []any) map[string]string { return row[len(row)-1].(map[string]string) }

func TestSenders(t *testing.T) {
	r := newRig(t, admitHost(luxlog.NewNoOpLogger()), iam)
	before := unproven.Load()

	// A process on the pod's socket stamps the org it holds; it is kept, and marked.
	emit(t, r.hostPath, "child-1", "acme", "")
	rows := r.wait(t, 1)
	if len(rows) != 1 || rows[0][0] != "acme" || attrsOf(rows[0])[senderAttr] != "host" {
		t.Fatalf("a host sender's row: %v", rows)
	}
	// A network sender with no token that names an org is not believed: the row is the
	// platform's, nothing in it names the tenant it claimed, and it is counted.
	emit(t, r.tcp, "stranger", "victim", "")
	rows = r.wait(t, 2)
	a := attrsOf(rows[1])
	if rows[1][0] != platformOrg || a["hanzo.org"] != "" || a["gen_ai.hanzo.org_id"] != platformOrg || a[senderAttr] != "network" {
		t.Fatalf("a forged org over TCP became %v %v", rows[1][0], a)
	}
	if unproven.Load() != before+1 {
		t.Fatalf("the unproven batch was not counted")
	}
	// A token IAM does not know proves nothing either.
	emit(t, r.tcp, "forger", "victim", "made-up")
	rows = r.wait(t, 3)
	if rows[2][0] != platformOrg {
		t.Fatalf("a made-up token named %v", rows[2][0])
	}
	// The node agent's token makes its rows the platform's own, and another cluster's
	// its own org, whatever either states in the batch; the token itself is not stored.
	emit(t, r.tcp, "otel-agent", "victim", "agent-token")
	emit(t, r.tcp, "other-cluster", "", "lux-agent-token")
	rows = r.wait(t, 5)
	if rows[3][0] != "hanzo" || rows[4][0] != "lux" {
		t.Fatalf("proven network rows: %v %v", rows[3][0], rows[4][0])
	}
	for _, row := range rows {
		if attrsOf(row)[tokenAttr] != "" {
			t.Fatalf("a token reached a row: %v", attrsOf(row))
		}
	}
	if unproven.Load() != before+2 {
		t.Fatalf("proven batches were counted as unproven")
	}
}

// A connection the admit function refuses never reaches a receiver.
func TestAnUnknownSocketPeerIsRefused(t *testing.T) {
	r := newRig(t, func(net.Conn) bool { return false }, iam)
	emit(t, r.hostPath, "stranger", "acme", "")
	time.Sleep(300 * time.Millisecond)
	if rows := r.wait(t, 0); len(rows) != 0 {
		t.Fatalf("a refused peer wrote %v", rows)
	}
}

// What the kernel says about a peer decides whether the host vouches for it.
func TestVouched(t *testing.T) {
	for _, c := range []struct {
		pid, uid, self int
		want           bool
	}{
		{4242, 1000, 1000, true},
		{4242, 0, 1000, true},
		{0, 1000, 1000, false}, // outside this PID namespace
		{4242, 1001, 1000, false},
		{-1, 1000, 1000, false},
	} {
		if vouched(c.pid, c.uid, c.self) != c.want {
			t.Errorf("vouched(%d,%d,%d) != %v", c.pid, c.uid, c.self, c.want)
		}
	}
}
