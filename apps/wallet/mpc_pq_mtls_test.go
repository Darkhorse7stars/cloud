package wallet

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"lux.network/zap"
)

func generateTestMLDSA65PKI(t *testing.T) (dir, certPath, keyPath, caPath string, srvTLS *tls.Config) {
	t.Helper()
	dir = t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Hanzo Internal Pure-PQ ML-DSA-65 CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: meshInternalSNI},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost", meshInternalSNI, "*.hanzo.svc", "*.hanzo.svc.cluster.local"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	caPath = filepath.Join(dir, "ca.crt")
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, leafPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	tlsCert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	srvTLS = &tls.Config{
		Certificates:           []tls.Certificate{tlsCert},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
	}
	return dir, certPath, keyPath, caPath, srvTLS
}

func pickFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func zapReplyMsg(status uint8, payload []byte) (*zap.Message, error) {
	b := zap.NewBuilder(zap.HeaderSize + zapObjectSize + len(payload))
	ob := b.StartObject(zapObjectSize)
	ob.SetUint8(zapFieldStatus, status)
	if len(payload) > 0 {
		ob.SetBytes(zapFieldPayload, payload)
	}
	ob.FinishAsRoot()
	return zap.Parse(b.Finish())
}

// TestMPCPQMTLSMatchingMPCNode starts a real lux.network/zap.Node configured
// identically to live mpc-node v1.17.48 (:9801 Pure-PQ TLS 1.3 mTLS with
// MLKEM1024/X25519MLKEM768 + ML-DSA-65 RequireAndVerifyClientCert) and proves
// mpcClient completes status, keygen, sign, and concurrent RPCs end-to-end.
func TestMPCPQMTLSMatchingMPCNode(t *testing.T) {
	_, certPath, keyPath, caPath, srvTLS := generateTestMLDSA65PKI(t)
	port := pickFreePort(t)

	node := zap.NewNode(zap.NodeConfig{
		NodeID:      fmt.Sprintf("mpc-api-%d", port),
		ServiceType: "_mpc._tcp",
		Port:        port,
		NoDiscovery: true,
		TLS:         srvTLS,
	})
	node.Handle(opMPCStatus, func(_ context.Context, _ string, _ *zap.Message) (*zap.Message, error) {
		return zapReplyMsg(0, []byte(`{"node_id":"mpc-node-0","ready":true,"threshold":2,"connected_peers":3,"version":"v1.17.48"}`))
	})
	node.Handle(opMPCKeygen, func(_ context.Context, _ string, msg *zap.Message) (*zap.Message, error) {
		var req map[string]any
		_ = json.Unmarshal(msg.Root().Bytes(zapFieldPayload), &req)
		reply, _ := json.Marshal(map[string]any{
			"wallet_id":   "w-pq-mtls-1",
			"result_type": "success",
			"evm_address": "0x11223344556677889900aabbccddeeff11223344",
		})
		return zapReplyMsg(0, reply)
	})
	node.Handle(opMPCSign, func(_ context.Context, _ string, _ *zap.Message) (*zap.Message, error) {
		reply, _ := json.Marshal(map[string]any{
			"session_id": "sess-mtls-1",
			"signature":  "0x" + sigHexBody + "1b",
			"status":     "success",
		})
		return zapReplyMsg(0, reply)
	})
	if err := node.Start(); err != nil {
		t.Fatalf("start zap.Node: %v", err)
	}
	t.Cleanup(func() { node.Stop() })

	t.Setenv(envMPCZAPTLSCert, certPath)
	t.Setenv(envMPCZAPTLSKey, keyPath)
	t.Setenv(envMPCZAPTLSCA, caPath)
	t.Setenv(envMPCPQTLSDir, "")
	t.Setenv(envMPCZAPTLSServerName, "")

	client := newMPCClient([]string{fmt.Sprintf("zap+pq://127.0.0.1:%d", port)}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Live OpMPCStatus RPC over Pure-PQ mTLS.
	st, err := client.status(ctx)
	if err != nil {
		t.Fatalf("mpc status over PQ-mTLS failed: %v", err)
	}
	if ready, _ := st["ready"].(bool); !ready {
		t.Fatalf("expected ready=true, got %+v", st)
	}

	// 2. Keygen + Sign over Pure-PQ mTLS.
	wid, addr, err := client.keygen(ctx, "hanzo", "w-1")
	if err != nil {
		t.Fatalf("mpc keygen over PQ-mTLS failed: %v", err)
	}
	if wid != "w-pq-mtls-1" || addr == "" {
		t.Fatalf("unexpected keygen result: wid=%q addr=%q", wid, addr)
	}
	digest := make([]byte, 32)
	sig, err := client.sign(ctx, "hanzo", wid, 1, digest)
	if err != nil {
		t.Fatalf("mpc sign over PQ-mTLS failed: %v", err)
	}
	if len(sig) == 0 {
		t.Fatal("expected non-empty signature")
	}

	// 3. Concurrent RPCs must not collide on zap.Node peerID.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.status(ctx)
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent PQ-mTLS RPC failed: %v", err)
	}
}

func TestMPCPQMTLSRejectsClassicalAndPartialEnv(t *testing.T) {
	_, certPath, keyPath, caPath, srvTLS := generateTestMLDSA65PKI(t)

	// Cross-namespace mesh SNI mapping check.
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := resolveMPCZAPServerName("mpc-api-svc.hanzo-mpc.svc.cluster.local", cert); got != meshInternalSNI {
		t.Fatalf("cross-namespace SNI = %q, want %q", got, meshInternalSNI)
	}
	if got := resolveMPCZAPServerName("pubsub.hanzo.svc.cluster.local", cert); got != "pubsub.hanzo.svc.cluster.local" {
		t.Fatalf("same-namespace SNI = %q, want pubsub.hanzo.svc.cluster.local", got)
	}

	// Partial TLS env must fail closed.
	t.Setenv(envMPCZAPTLSCert, certPath)
	t.Setenv(envMPCZAPTLSKey, "")
	t.Setenv(envMPCZAPTLSCA, caPath)
	t.Setenv(envMPCPQTLSDir, "")
	if _, err := loadMPCZAPClientTLS("127.0.0.1"); err == nil {
		t.Fatal("expected partial PQ mTLS config to fail closed")
	}

	// Classical-only X25519 server must be rejected fail-closed.
	classicalTLS := srvTLS.Clone()
	classicalTLS.CurvePreferences = []tls.CurveID{tls.X25519}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", classicalTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		if c, err := ln.Accept(); err == nil {
			_ = c.(*tls.Conn).Handshake()
			_ = c.Close()
		}
	}()

	t.Setenv(envMPCZAPTLSCert, certPath)
	t.Setenv(envMPCZAPTLSKey, keyPath)
	t.Setenv(envMPCZAPTLSCA, caPath)
	client := newMPCClient([]string{"zap+pq://" + ln.Addr().String()}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.status(ctx); err == nil {
		t.Fatal("expected classical-only TLS server to be rejected fail-closed")
	}

	// Hybrid X25519MLKEM768-only server must also be rejected fail-closed (Pure-PQ MLKEM1024 only).
	hybridTLS := srvTLS.Clone()
	hybridTLS.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	ln2, err := tls.Listen("tcp", "127.0.0.1:0", hybridTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln2.Close() })
	go func() {
		if c, err := ln2.Accept(); err == nil {
			_ = c.(*tls.Conn).Handshake()
			_ = c.Close()
		}
	}()
	clientHybrid := newMPCClient([]string{"zap+pq://" + ln2.Addr().String()}, nil)
	if _, err := clientHybrid.status(ctx); err == nil {
		t.Fatal("expected hybrid X25519MLKEM768-only TLS server to be rejected fail-closed")
	}
}
