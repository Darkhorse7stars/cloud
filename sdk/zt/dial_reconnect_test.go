package zt

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"hanzo.ai/fabric"
)

type fakeRolloutZtx struct {
	sdkzt.Context
	dialErr error
	onDial  func()
}

func (f *fakeRolloutZtx) Authenticate() error { return nil }
func (f *fakeRolloutZtx) Close()              {}

func (f *fakeRolloutZtx) Dial(serviceName string) (edge.Conn, error) {
	if f.onDial != nil {
		f.onDial()
	}
	if f.dialErr != nil {
		return nil, f.dialErr
	}
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return &rolloutEdgeConn{netConn: c1}, nil
}

func (f *fakeRolloutZtx) DialWithOptions(serviceName string, _ *sdkzt.DialOptions) (edge.Conn, error) {
	return f.Dial(serviceName)
}

type rolloutEdgeConn struct {
	edge.Conn
	netConn net.Conn
}

func (c *rolloutEdgeConn) Close() error { return c.netConn.Close() }

func TestDialContextTransparentlyRecoversOnZTRouterReset(t *testing.T) {
	lastResetNs.Store(0)
	var opens atomic.Int32
	restore := fabric.SetOpenerForTest(func() (sdkzt.Context, error) {
		n := opens.Add(1)
		if n == 1 {
			return &fakeRolloutZtx{dialErr: errors.New("unable to dial service 'sql': no edge routers available")}, nil
		}
		return &fakeRolloutZtx{}, nil
	})
	defer restore()

	conn, err := DialContext(context.Background(), "sql")
	if err != nil {
		t.Fatalf("DialContext did not recover after router reset: %v", err)
	}
	_ = conn.Close()
	if got := opens.Load(); got != 2 {
		t.Fatalf("fabric opener called %d times; want 2 (initial broken + fresh reconnect)", got)
	}
}

func TestIsBrokenFabricErrClassifiesRolloutDisconnects(t *testing.T) {
	for _, msg := range []string{
		"no edge routers available",
		"failed to create network session: channel closed",
		"unable to dial service 'kv': EOF",
		"read tcp: connection reset by peer",
	} {
		if !isBrokenFabricErr(errors.New(msg)) {
			t.Errorf("isBrokenFabricErr(%q) = false; want true", msg)
		}
	}
	// Invalid session errors are already retried once inside fabric.DialContext.
	if isBrokenFabricErr(errors.New("invalid session")) {
		t.Error("isBrokenFabricErr must not double-retry invalid session errors")
	}
	if isBrokenFabricErr(errors.New("permission denied for service")) {
		t.Error("isBrokenFabricErr misclassified permission denied")
	}
}
