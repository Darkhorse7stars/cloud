package pubsub

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/pubsub/server"
)

func startPQMeshPubSub(t *testing.T) (addr, certDir string) {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test PQ Mesh CA"},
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
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cloudzt.MeshInternalSNI},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{cloudzt.MeshInternalSNI},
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

	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), leafPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	srvCert, err := tls.X509KeyPair(leafPEM, keyPEM)
	if err != nil {
		t.Fatalf("load server keypair: %v", err)
	}
	srvTLS := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768},
		Certificates:     []tls.Certificate{srvCert},
	}

	ns, err := server.NewServer(&server.Options{
		Host:       "127.0.0.1",
		Port:       -1,
		NoSigs:     true,
		JetStream:  true,
		StoreDir:   t.TempDir(),
		Username:   "user",
		Password:   "pass",
		TLSConfig:  srvTLS,
		TLSTimeout: 5,
	})
	if err != nil {
		t.Fatalf("new pubsub server: %v", err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		ns.Shutdown()
		t.Fatal("pubsub server did not become ready")
	}
	t.Cleanup(func() { ns.Shutdown() })
	return ns.Addr().String(), dir
}

func TestConnectOverZTZeroCoreDNS(t *testing.T) {
	addr, certDir := startPQMeshPubSub(t)
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("HANZO_PQ_TLS_DIR", certDir)

	cases := []struct {
		name string
		url  string
	}{
		{name: "tls_dot_zt", url: "tls://user:pass@pubsub.zt:4222"},
		{name: "zt_scheme", url: "zt://user:pass@pubsub"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var dialed []string
			restore := cloudzt.SetPubSubDialerForTest(func(ctx context.Context, svc string) (net.Conn, error) {
				mu.Lock()
				dialed = append(dialed, svc)
				mu.Unlock()
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
			})
			defer restore()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			cl, err := Connect(ctx, &Config{
				URL:             tc.url,
				Name:            "zt-test-" + tc.name,
				EnableJetStream: true,
			})
			if err != nil {
				t.Fatalf("Connect(%q): %v", tc.url, err)
			}
			defer func() { _ = cl.Close() }()

			if err := cl.EnsureStream(ctx, &StreamConfig{
				Name:     "ZT_TEST_" + tc.name,
				Subjects: []string{"zt." + tc.name + ".>"},
				Storage:  StorageMemory,
			}); err != nil {
				t.Fatalf("EnsureStream: %v", err)
			}
			if _, err := cl.PublishToStream(ctx, "zt."+tc.name+".ping", []byte("ok")); err != nil {
				t.Fatalf("PublishToStream: %v", err)
			}

			mu.Lock()
			got := append([]string(nil), dialed...)
			mu.Unlock()
			if len(got) == 0 || got[0] != "pubsub.zt" {
				t.Fatalf("ZT dialer targets = %v, want pubsub.zt", got)
			}
		})
	}
}
