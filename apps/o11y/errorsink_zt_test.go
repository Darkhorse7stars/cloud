package o11y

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

	"hanzo.ai/cloud/apps/event"
	"hanzo.ai/cloud/sdk/bus/pubsub"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/pubsub/server"
	luxlog "lux.network/log"
)

func startZTPubSubForSentinel(t *testing.T) (addr, certDir string) {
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

	for name, data := range map[string][]byte{"ca.crt": caPEM, "tls.crt": leafPEM, "tls.key": keyPEM} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	srvCert, err := tls.X509KeyPair(leafPEM, keyPEM)
	if err != nil {
		t.Fatalf("load server keypair: %v", err)
	}
	ns, err := server.NewServer(&server.Options{
		Host:       "127.0.0.1",
		Port:       -1,
		NoSigs:     true,
		JetStream:  true,
		StoreDir:   t.TempDir(),
		Username:   "user",
		Password:   "pass",
		TLSTimeout: 5,
		TLSConfig: &tls.Config{
			MinVersion:       tls.VersionTLS13,
			MaxVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768},
			Certificates:     []tls.Certificate{srvCert},
		},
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

// TestSentinelDialsPubSubOverZT proves apps/o11y's runSentinel dials both
// tls://user:pass@pubsub.zt:4222 and zt://user:pass@pubsub through sdk/zt
// with zero CoreDNS lookup and binds the sentinel durable consumer on EVENT.
func TestSentinelDialsPubSubOverZT(t *testing.T) {
	addr, certDir := startZTPubSubForSentinel(t)
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("HANZO_PQ_TLS_DIR", certDir)

	for _, tc := range []struct {
		name string
		url  string
	}{
		{name: "tls_dot_zt", url: "tls://user:pass@pubsub.zt:4222"},
		{name: "zt_scheme", url: "zt://user:pass@pubsub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLOUD_PUBSUB_URL", tc.url)

			var mu sync.Mutex
			var dialed []string
			restore := cloudzt.SetPubSubDialerForTest(func(ctx context.Context, svc string) (net.Conn, error) {
				mu.Lock()
				dialed = append(dialed, svc)
				mu.Unlock()
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
			})
			defer restore()

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runSentinel(ctx, luxlog.New("test"), nil, tc.url)
			}()

			// Verify sentinel connected over ZT and bound the durable consumer.
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer probeCancel()
			probe, err := pubsub.Connect(probeCtx, &pubsub.Config{
				URL:             tc.url,
				Name:            "sentinel-probe",
				EnableJetStream: true,
			})
			if err != nil {
				cancel()
				<-done
				t.Fatalf("probe Connect(%q): %v", tc.url, err)
			}
			defer func() { _ = probe.Close() }()

			deadline := time.Now().Add(8 * time.Second)
			bound := false
			for time.Now().Before(deadline) {
				if _, err := probe.JetStream().Consumer(probeCtx, event.EventStream, sentinelDurable); err == nil {
					bound = true
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			cancel()
			<-done

			if !bound {
				t.Fatalf("sentinel durable %q was never bound on %q", sentinelDurable, tc.url)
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
