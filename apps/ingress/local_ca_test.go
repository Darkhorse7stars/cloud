package ingress

import (
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	luxlog "lux.network/log"
)

func TestLocalCAPQTLSHandshakeAndSANs(t *testing.T) {
	t.Setenv("CLOUD_ENV", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA", "1")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_CERT", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_KEY", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_DIR", t.TempDir())

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok:" + r.Host))
	}))
	defer backend.Close()

	engine := newEngine(luxlog.NewNoOpLogger())
	engine.apply(
		[]Route{{ID: "r1", Host: "api.hanzo.zt", Service: "s1", TLS: true}},
		map[string]Upstream{"s1": {ID: "s1", Backends: []Backend{{URL: backend.URL}}, PassHostHeader: true}},
		nil,
		map[string]struct{}{
			"api.hanzo.zt":       {},
			"custom.dev.example": {},
		},
	)

	ca, err := localCAFromEnv(engine, "", luxlog.NewNoOpLogger())
	if err != nil {
		t.Fatalf("localCAFromEnv: %v", err)
	}
	if ca == nil {
		t.Fatal("expected localCA to activate in non-prod dev mode")
	}

	edge := newEdge(engine, edgeConfig{
		httpAddr:  "127.0.0.1:0",
		httpsAddr: "127.0.0.1:0",
		localCA:   ca,
	}, nil, luxlog.NewNoOpLogger())

	if edge.mgr != nil {
		t.Fatal("expected ACME manager to be nil when localCA is active")
	}
	if !slices.Equal(edge.httpsSrv.TLSConfig.CurvePreferences, edgeCurvePreferences) {
		t.Fatalf("CurvePreferences = %v, want %v", edge.httpsSrv.TLSConfig.CurvePreferences, edgeCurvePreferences)
	}

	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tlsLn := tls.NewListener(rawLn, edge.httpsSrv.TLSConfig)
	defer tlsLn.Close()

	go func() {
		_ = edge.httpsSrv.Serve(tlsLn)
	}()
	defer edge.httpsSrv.Close()

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca.certPEM) {
		t.Fatal("AppendCertsFromPEM failed")
	}

	hosts := []string{
		"api.hanzo.zt",
		"app.hanzo.zt",
		"api.hanzo.local",
		"foo.zt",
		"app.localhost",
		"localhost",
		"127.0.0.1",
		"custom.dev.example",
	}

	for _, host := range hosts {
		t.Run(host, func(t *testing.T) {
			dialCfg := &tls.Config{
				RootCAs:          roots,
				ServerName:       host,
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.MLKEM1024},
			}
			conn, err := tls.Dial("tcp4", rawLn.Addr().String(), dialCfg)
			if err != nil {
				t.Fatalf("tls.Dial(%s): %v", host, err)
			}
			cs := conn.ConnectionState()
			_ = conn.Close()

			if cs.Version != tls.VersionTLS13 {
				t.Fatalf("host=%s TLS version = 0x%x, want TLS 1.3 (0x%x)", host, cs.Version, tls.VersionTLS13)
			}
			if cs.CurveID != tls.MLKEM1024 {
				t.Fatalf("host=%s CurveID = %v (%d), want MLKEM1024 (%d)", host, cs.CurveID, cs.CurveID, tls.MLKEM1024)
			}
			if len(cs.PeerCertificates) == 0 {
				t.Fatalf("host=%s missing peer certificate", host)
			}
			leaf := cs.PeerCertificates[0]
			if err := leaf.VerifyHostname(host); err != nil {
				t.Fatalf("host=%s VerifyHostname failed: %v", host, err)
			}
			pub, ok := leaf.PublicKey.(*mldsa.PublicKey)
			if !ok || pub.Parameters() != mldsa.MLDSA65() {
				t.Fatalf("host=%s leaf key = %T, want ML-DSA-65", host, leaf.PublicKey)
			}
			ttl := leaf.NotAfter.Sub(leaf.NotBefore)
			if ttl < 6*24*time.Hour || ttl > 8*24*time.Hour {
				t.Fatalf("host=%s leaf TTL = %v, want ~7 days", host, ttl)
			}

			// Second handshake must reuse the cached leaf cert.
			conn2, err := tls.Dial("tcp4", rawLn.Addr().String(), dialCfg)
			if err != nil {
				t.Fatalf("second tls.Dial(%s): %v", host, err)
			}
			cs2 := conn2.ConnectionState()
			_ = conn2.Close()
			if cs2.PeerCertificates[0].SerialNumber.Cmp(leaf.SerialNumber) != 0 {
				t.Errorf("host=%s expected cached leaf cert serial %s, got %s", host, leaf.SerialNumber, cs2.PeerCertificates[0].SerialNumber)
			}

			t.Logf("verified host=%s version=TLS1.3 curve=%s(%d) serial=%s", host, cs.CurveID, cs.CurveID, leaf.SerialNumber)
		})
	}

	// Verify HTTPS request routing through the Edge with PQ TLS.
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    roots,
				ServerName: "api.hanzo.zt",
				MinVersion: tls.VersionTLS13,
			},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp4", rawLn.Addr().String())
			},
		},
	}
	resp, err := client.Get("https://api.hanzo.zt/ping")
	if err != nil {
		t.Fatalf("HTTPS GET api.hanzo.zt: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok:api.hanzo.zt" {
		t.Fatalf("GET api.hanzo.zt = %d %q, want 200 ok:api.hanzo.zt", resp.StatusCode, string(body))
	}
	if resp.TLS == nil || (resp.TLS.CurveID != tls.MLKEM1024 && resp.TLS.CurveID != tls.X25519MLKEM768) {
		t.Fatalf("HTTP response TLS CurveID = %v, want PQ (MLKEM1024 or X25519MLKEM768)", resp.TLS)
	}

	// Verify ::1 loopback IP SAN minting.
	certV6, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "::1"})
	if err != nil {
		t.Fatalf("GetCertificate(::1): %v", err)
	}
	if err := certV6.Leaf.VerifyHostname("::1"); err != nil {
		t.Fatalf("VerifyHostname(::1): %v", err)
	}

	// Exercise concurrent cache access under -race.
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "concurrent.hanzo.zt"}); err != nil {
				t.Errorf("concurrent GetCertificate: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestLocalCARefusesInvalidAndExternalHosts(t *testing.T) {
	t.Setenv("CLOUD_ENV", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA", "1")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_CERT", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_KEY", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_DIR", t.TempDir())

	engine := newEngine(luxlog.NewNoOpLogger())
	ca, err := localCAFromEnv(engine, "", luxlog.NewNoOpLogger())
	if err != nil || ca == nil {
		t.Fatalf("localCAFromEnv: ca=%v err=%v", ca, err)
	}

	refused := []string{
		"",
		"evil.com",
		"sub.evil.com",
		"evil.zt.com",
		"hanzo.local.evil.com",
		"*.hanzo.zt",
		"*.zt",
		"*.hanzo.local",
		"*.localhost",
		"zt",
		"hanzo.local",
		"evil.local",
		"evilhanzo.local",
		"192.168.1.1",
		"10.0.0.1",
		"api.hanzo.zt:443",
		"a..b.zt",
		"-bad.zt",
		"bad-.zt",
		"foo_bar.zt",
		"api.hanzo.zt\r\n",
		"api.hanzo.zt/path",
		" api.hanzo.zt",
	}

	for _, host := range refused {
		if cert, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: host}); err == nil || cert != nil {
			t.Errorf("GetCertificate(%q) = (%v, %v), want error", host, cert, err)
		}
	}

	// Verify real TLS handshake for evil.com is rejected by the server.
	edge := newEdge(engine, edgeConfig{localCA: ca}, nil, luxlog.NewNoOpLogger())
	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tlsLn := tls.NewListener(rawLn, edge.httpsSrv.TLSConfig)
	defer tlsLn.Close()
	go func() { _ = edge.httpsSrv.Serve(tlsLn) }()
	defer edge.httpsSrv.Close()

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca.certPEM)
	conn, err := tls.Dial("tcp4", rawLn.Addr().String(), &tls.Config{
		RootCAs:    roots,
		ServerName: "evil.com",
	})
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected TLS handshake for evil.com to fail, but it succeeded")
	}
}

func TestLocalCARefusesProductionCloudEnv(t *testing.T) {
	// Pre-create a valid dev CA so we can also test explicit CERT+KEY refusal in prod.
	caDir := t.TempDir()
	t.Setenv("CLOUD_ENV", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA", "1")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_DIR", caDir)
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_CERT", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_KEY", "")

	engine := newEngine(luxlog.NewNoOpLogger())
	devCA, err := localCAFromEnv(engine, "", luxlog.NewNoOpLogger())
	if err != nil || devCA == nil {
		t.Fatalf("setup dev CA: ca=%v err=%v", devCA, err)
	}

	certPath := filepath.Join(caDir, "ca.crt")
	keyPath := filepath.Join(caDir, "ca.key")

	for _, prodEnv := range []string{"mainnet", "prod", "production", "MAINNET", " Production "} {
		t.Run("CLOUD_ENV="+prodEnv, func(t *testing.T) {
			t.Setenv("CLOUD_ENV", prodEnv)

			// Trigger 1: CLOUD_INGRESS_LOCAL_CA=1
			t.Setenv("CLOUD_INGRESS_LOCAL_CA", "1")
			t.Setenv("CLOUD_INGRESS_LOCAL_CA_CERT", "")
			t.Setenv("CLOUD_INGRESS_LOCAL_CA_KEY", "")
			t.Setenv("CLOUD_INGRESS_LOCAL_CA_DIR", t.TempDir())
			if ca, err := localCAFromEnv(engine, t.TempDir(), luxlog.NewNoOpLogger()); err != nil || ca != nil {
				t.Fatalf("CLOUD_ENV=%q LOCAL_CA=1: got ca=%v err=%v, want (nil, nil)", prodEnv, ca, err)
			}

			// Trigger 2: CLOUD_INGRESS_LOCAL_CA_CERT + KEY
			t.Setenv("CLOUD_INGRESS_LOCAL_CA", "")
			t.Setenv("CLOUD_INGRESS_LOCAL_CA_CERT", certPath)
			t.Setenv("CLOUD_INGRESS_LOCAL_CA_KEY", keyPath)
			if ca, err := localCAFromEnv(engine, t.TempDir(), luxlog.NewNoOpLogger()); err != nil || ca != nil {
				t.Fatalf("CLOUD_ENV=%q CERT+KEY: got ca=%v err=%v, want (nil, nil)", prodEnv, ca, err)
			}

			// Direct constructors and GetCertificate also fail closed.
			if _, err := loadLocalCAFiles(certPath, keyPath, engine); !errors.Is(err, errLocalCAForbiddenInProd) {
				t.Fatalf("loadLocalCAFiles in %q: err=%v, want errLocalCAForbiddenInProd", prodEnv, err)
			}
			if _, err := loadOrCreateLocalCA(t.TempDir(), engine); !errors.Is(err, errLocalCAForbiddenInProd) {
				t.Fatalf("loadOrCreateLocalCA in %q: err=%v, want errLocalCAForbiddenInProd", prodEnv, err)
			}
			if _, err := devCA.GetCertificate(&tls.ClientHelloInfo{ServerName: "api.hanzo.zt"}); !errors.Is(err, errLocalCAForbiddenInProd) {
				t.Fatalf("GetCertificate in %q: err=%v, want errLocalCAForbiddenInProd", prodEnv, err)
			}
		})
	}
}

func TestLocalCAPersistenceAndExternalFilesAndACMECurves(t *testing.T) {
	caDir := t.TempDir()
	engine := newEngine(luxlog.NewNoOpLogger())

	t.Setenv("CLOUD_ENV", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA", "1")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_DIR", caDir)
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_CERT", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_KEY", "")

	ca1, err := localCAFromEnv(engine, "", luxlog.NewNoOpLogger())
	if err != nil || ca1 == nil {
		t.Fatalf("first localCAFromEnv: ca=%v err=%v", ca1, err)
	}

	certPath := filepath.Join(caDir, "ca.crt")
	keyPath := filepath.Join(caDir, "ca.key")
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat ca.key: %v", err)
	}
	if perm := keyInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("ca.key perm = %o, want 0600", perm)
	}

	// Reload from CLOUD_INGRESS_LOCAL_CA_DIR yields the same persisted CA.
	ca2, err := localCAFromEnv(engine, "", luxlog.NewNoOpLogger())
	if err != nil || ca2 == nil {
		t.Fatalf("second localCAFromEnv: ca=%v err=%v", ca2, err)
	}
	if ca1.cert.SerialNumber.Cmp(ca2.cert.SerialNumber) != 0 {
		t.Fatalf("reloaded CA serial %s != original %s", ca2.cert.SerialNumber, ca1.cert.SerialNumber)
	}

	// Load via explicit CERT+KEY without CLOUD_INGRESS_LOCAL_CA=1.
	t.Setenv("CLOUD_INGRESS_LOCAL_CA", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_DIR", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_CERT", certPath)
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_KEY", keyPath)

	ca3, err := localCAFromEnv(engine, "", luxlog.NewNoOpLogger())
	if err != nil || ca3 == nil {
		t.Fatalf("explicit CERT+KEY localCAFromEnv: ca=%v err=%v", ca3, err)
	}
	if ca1.cert.SerialNumber.Cmp(ca3.cert.SerialNumber) != 0 {
		t.Fatalf("explicit CA serial %s != original %s", ca3.cert.SerialNumber, ca1.cert.SerialNumber)
	}

	// Unset all local CA env vars: does not activate, ACME edge still prefers PQ TLS.
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_CERT", "")
	t.Setenv("CLOUD_INGRESS_LOCAL_CA_KEY", "")
	if ca4, err := localCAFromEnv(engine, t.TempDir(), luxlog.NewNoOpLogger()); err != nil || ca4 != nil {
		t.Fatalf("unset env: got ca=%v err=%v, want (nil, nil)", ca4, err)
	}

	acmeEdge := newEdge(engine, edgeConfig{httpAddr: ":0", httpsAddr: ":0"}, nil, luxlog.NewNoOpLogger())
	if acmeEdge.mgr == nil || acmeEdge.localCA != nil {
		t.Fatalf("expected ACME edge when localCA is nil")
	}
	if !slices.Equal(acmeEdge.httpsSrv.TLSConfig.CurvePreferences, edgeCurvePreferences) {
		t.Fatalf("ACME CurvePreferences = %v, want %v", acmeEdge.httpsSrv.TLSConfig.CurvePreferences, edgeCurvePreferences)
	}
}
