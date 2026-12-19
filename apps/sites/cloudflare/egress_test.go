package cloudflare

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	luxlog "lux.network/log"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

func TestEdgeRoutesViaEgressWithIAMJWTAndNoCFToken(t *testing.T) {
	var iamCalls atomic.Int32
	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		iamCalls.Add(1)
		if r.URL.Path != "/v1/iam/oauth/token" {
			t.Errorf("iam path = %q, want /v1/iam/oauth/token", r.URL.Path)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "hanzo-cloud" || pass != "egress-secret" {
			t.Errorf("iam basic auth = (%q, %q, %v)", user, pass, ok)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("resource") != "hanzo-egress" {
			t.Errorf("iam form = %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "cf-egress-jwt-1",
			"expires_in":   300,
		})
	}))
	defer iamSrv.Close()

	var seen []string
	egressSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer cf-egress-jwt-1" {
			t.Errorf("Authorization = %q, want Bearer cf-egress-jwt-1", got)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/route/cloudflare/client/v4/zones":
			name := r.URL.Query().Get("name")
			if name == "hanzo.app" {
				_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"zone-app"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"result":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/route/cloudflare/client/v4/zones/zone-app/purge_cache":
			_, _ = w.Write([]byte(`{"success":true,"result":{"id":"purge-1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/route/cloudflare/client/v4/zones/zone-app/settings/email_obfuscation":
			_, _ = w.Write([]byte(`{"success":true,"result":{"value":"on"}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/route/cloudflare/client/v4/zones/zone-app/settings/email_obfuscation":
			_, _ = w.Write([]byte(`{"success":true,"result":{"value":"off"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/route/cloudflare/client/v4/zones/zone-app/settings/rocket_loader":
			_, _ = w.Write([]byte(`{"success":true,"result":{"value":"off"}}`))
		default:
			t.Errorf("unexpected egress request: %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer egressSrv.Close()

	t.Setenv("CF_API_TOKEN", "")
	t.Setenv("CF_ZONE_ID", "")
	t.Setenv("HANZO_EGRESS_URL", egressSrv.URL)
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_IAM_URL", iamSrv.URL)
	t.Setenv("EGRESS_CLIENT_ID", "hanzo-cloud")
	t.Setenv("EGRESS_CLIENT_SECRET", "egress-secret")
	t.Setenv("EGRESS_AUDIENCE", "hanzo-egress")

	edge := New(luxlog.New("test"))
	defer edge.Stop()
	if !edge.Configured() {
		t.Fatal("edge.Configured() = false with HANZO_EGRESS_URL set, want true")
	}
	if err := edge.PurgeTags(context.Background(), "site-hanzo-demo"); err != nil {
		t.Fatalf("PurgeTags via egress failed: %v", err)
	}
	edge.EnsureVerbatim(context.Background())

	if iamCalls.Load() != 1 {
		t.Fatalf("iam token calls = %d, want 1 (cached)", iamCalls.Load())
	}
	if len(seen) < 5 {
		t.Fatalf("expected zone lookup + purge + settings calls via egress, got %v", seen)
	}
}

func TestEdgeEgressPurePQZAPTransport(t *testing.T) {
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "cf-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	mkLeaf := func(cn string, eku x509.ExtKeyUsage) (certPEM, keyPEM []byte, tlsCert tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(2),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyBytes, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatal(err)
		}
		return cPEM, kPEM, pair
	}

	_, _, srvPair := mkLeaf("egress-srv", x509.ExtKeyUsageServerAuth)
	cliCertPEM, cliKeyPEM, _ := mkLeaf("cloud-cli", x509.ExtKeyUsageClientAuth)

	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.crt")
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, cliCertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, cliKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	srvTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pqLn := tls.NewListener(rawLn, srvTLS)
	var gotPath, gotAuth string
	zapSrv := &zaphttp.Server{
		Handler: func(ctx *fasthttp.RequestCtx) {
			gotPath = string(ctx.Path())
			gotAuth = string(ctx.Request.Header.Peek("Authorization"))
			ctx.SetContentType("application/json")
			ctx.SetStatusCode(http.StatusOK)
			_, _ = ctx.WriteString(`{"success":true,"result":{"id":"pq-purge-1"}}`)
		},
	}
	go func() { _ = zapSrv.Serve(pqLn) }()
	defer func() {
		_ = zapSrv.Close()
		_ = pqLn.Close()
	}()

	t.Setenv("CF_API_TOKEN", "")
	t.Setenv("CF_ZONE_ID", "zone-pq")
	t.Setenv("HANZO_EGRESS_URL", "zap+pq://"+rawLn.Addr().String())
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "pq-jwt-cf")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", certPath)
	t.Setenv("HANZO_ZAP_TLS_KEY", keyPath)
	t.Setenv("HANZO_ZAP_TLS_CA", caPath)

	edge := New(luxlog.New("test"))
	defer edge.Stop()
	if err := edge.PurgeTags(context.Background(), "site-hanzo-pq"); err != nil {
		t.Fatalf("PurgeTags over Pure-PQ ZAP failed: %v", err)
	}
	if gotPath != "/v1/route/cloudflare/client/v4/zones/zone-pq/purge_cache" {
		t.Fatalf("ZAP path = %q, want /v1/route/cloudflare/client/v4/zones/zone-pq/purge_cache", gotPath)
	}
	if gotAuth != "Bearer pq-jwt-cf" {
		t.Fatalf("ZAP Authorization = %q, want Bearer pq-jwt-cf", gotAuth)
	}
}
