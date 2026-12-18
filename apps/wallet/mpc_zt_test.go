package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lux.network/zap"
)

func TestMPCZTEndpointResolutionAndOrdering(t *testing.T) {
	cases := []struct {
		ep   string
		svc  string
		isZT bool
		isPQ bool
	}{
		{"mpc", "mpc", true, true},
		{"zt://mpc", "mpc", true, true},
		{"zt://mpc.zt", "mpc", true, true},
		{"zap+pq+zt://mpc", "mpc", true, true},
		{"zap+pq://mpc.zt", "mpc", true, true},
		{"zap+pq://mpc.zt:9801", "mpc", true, true},
		{"zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801", "", false, true},
		{"zap://127.0.0.1:9801", "", false, false},
		{"http://mpc:9800", "", false, false},
	}
	for _, tc := range cases {
		svc, ok := ztMPCServiceName(tc.ep)
		if ok != tc.isZT || svc != tc.svc {
			t.Errorf("ztMPCServiceName(%q) = (%q, %v), want (%q, %v)", tc.ep, svc, ok, tc.svc, tc.isZT)
		}
		if got := isPQZAPEndpoint(tc.ep); got != tc.isPQ {
			t.Errorf("isPQZAPEndpoint(%q) = %v, want %v", tc.ep, got, tc.isPQ)
		}
	}

	gotOrder := orderMPCNodes([]string{
		"http://mpc-node-0:9800",
		"zap://127.0.0.1:9801",
		"zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801",
		"zt://mpc",
		"mpc",
	})
	wantOrder := []string{
		"zt://mpc",
		"mpc",
		"zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801",
		"zap://127.0.0.1:9801",
		"http://mpc-node-0:9800",
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("orderMPCNodes = %v, want %v", gotOrder, wantOrder)
	}
}

func TestMPCZTDialPurePQMTLSAndZAPEndToEnd(t *testing.T) {
	_, certPath, keyPath, caPath, srvTLS := generateTestMLDSA65PKI(t)
	port := pickFreePort(t)

	node := zap.NewNode(zap.NodeConfig{
		NodeID:      fmt.Sprintf("mpc-zt-%d", port),
		ServiceType: "_mpc._tcp",
		Port:        port,
		NoDiscovery: true,
		TLS:         srvTLS,
	})
	node.Handle(opMPCStatus, func(_ context.Context, _ string, _ *zap.Message) (*zap.Message, error) {
		return zapReplyMsg(0, []byte(`{"node_id":"mpc-node-0","ready":true,"transport":"hanzozt"}`))
	})
	node.Handle(opMPCKeygen, func(_ context.Context, _ string, _ *zap.Message) (*zap.Message, error) {
		reply, _ := json.Marshal(map[string]any{
			"wallet_id":   "w-zt-1",
			"result_type": "success",
			"evm_address": "0x2222333344445555666677778888999900001111",
		})
		return zapReplyMsg(0, reply)
	})
	node.Handle(opMPCSign, func(_ context.Context, _ string, _ *zap.Message) (*zap.Message, error) {
		reply, _ := json.Marshal(map[string]any{
			"session_id": "sess-zt-1",
			"status":     "signed",
			"signature":  "0x" + fmt.Sprintf("%0130x", 7),
		})
		return zapReplyMsg(0, reply)
	})
	if err := node.Start(); err != nil {
		t.Fatalf("start zap node: %v", err)
	}
	defer node.Stop()

	t.Setenv(envMPCZAPTLSCert, certPath)
	t.Setenv(envMPCZAPTLSKey, keyPath)
	t.Setenv(envMPCZAPTLSCA, caPath)
	t.Setenv(envMPCZAPTLSServerName, "")

	for _, ep := range []string{"mpc", "zt://mpc", "zap+pq+zt://mpc", "zap+pq://mpc.zt"} {
		t.Run(ep, func(t *testing.T) {
			var dialedSvc atomic.Value
			var dialCount atomic.Int32
			client := newMPCClient([]string{ep}, nil)
			if !client.configured() {
				t.Fatalf("client with %q must be configured without bearer key", ep)
			}
			client.ztDial = func(ctx context.Context, service string) (net.Conn, error) {
				dialedSvc.Store(service)
				dialCount.Add(1)
				var d net.Dialer
				return d.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			st, err := client.status(ctx)
			if err != nil {
				t.Fatalf("status(%q): %v", ep, err)
			}
			if st["transport"] != "hanzozt" {
				t.Fatalf("unexpected status: %v", st)
			}
			if got, _ := dialedSvc.Load().(string); got != "mpc" {
				t.Fatalf("ztDial service = %q, want %q", got, "mpc")
			}

			wid, addr, err := client.keygen(ctx, "hanzo", "w-zt-1")
			if err != nil {
				t.Fatalf("keygen(%q): %v", ep, err)
			}
			if wid != "w-zt-1" || addr != "0x2222333344445555666677778888999900001111" {
				t.Fatalf("unexpected keygen: %s %s", wid, addr)
			}

			digest := sha256.Sum256([]byte("zt-mpc-test-" + ep))
			sig, err := client.sign(ctx, "hanzo", wid, 36963, digest[:])
			if err != nil {
				t.Fatalf("sign(%q): %v", ep, err)
			}
			if len(sig) != 65 {
				t.Fatalf("sig len = %d, want 65", len(sig))
			}
			if dialCount.Load() != 3 {
				t.Fatalf("dialCount = %d, want 3", dialCount.Load())
			}
		})
	}

	t.Run("concurrent ZT calls pass race detector", func(t *testing.T) {
		client := newMPCClient([]string{"zt://mpc"}, nil)
		client.ztDial = func(ctx context.Context, service string) (net.Conn, error) {
			if service != "mpc" {
				return nil, fmt.Errorf("unexpected service %q", service)
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
		}
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if _, err := client.status(ctx); err != nil {
					errCh <- err
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent status failed: %v", err)
		}
	})

	t.Run("failover from failed ZT service to next endpoint", func(t *testing.T) {
		var tried []string
		client := newMPCClient([]string{"zt://mpc-primary", "zt://mpc"}, nil)
		client.ztDial = func(ctx context.Context, service string) (net.Conn, error) {
			tried = append(tried, service)
			if service == "mpc-primary" {
				return nil, errors.New("service not hosted")
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := client.status(ctx); err != nil {
			t.Fatalf("failover status failed: %v", err)
		}
		if !reflect.DeepEqual(tried, []string{"mpc-primary", "mpc"}) {
			t.Fatalf("tried = %v, want [mpc-primary mpc]", tried)
		}
	})
}
