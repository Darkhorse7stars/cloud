package postgres

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanzoai/pgx/v5"

	"hanzo.ai/cloud/internal/driver/pq"
)

// requireTLS decides from the configuration pgx will dial with, not from the text of
// the URL: a DSN that says sslmode twice is read by pgx by its last word.
func TestRequireTLSReadsWhatPgxWillDo(t *testing.T) {
	for dsn, refused := range map[string]bool{
		"postgres://u@db.example.com/x":                                          true, // prefer, the default
		"postgres://u@db.example.com/x?sslmode=prefer":                           true,
		"postgres://u@db.example.com/x?sslmode=allow":                            true,
		"postgres://u@db.example.com/x?sslmode=disable":                          true,
		"postgres://u@db.example.com/x?sslmode=require&sslmode=disable":          true, // pgx takes the last
		"postgres://u@db.example.com/x?sslmode=verify-full&sslmode=disable":      true,
		"postgres://u@db.example.com/x?sslmode=disable&sslmode=require":          false, // and so does this
		"postgres://u@db.example.com/x?sslmode=require":                          false,
		"postgres://u@db.example.com/x?sslmode=verify-ca":                        false,
		"postgres://u@db.example.com/x?sslmode=verify-full":                      false,
		"postgres://u@db.example.com,other.example.com/x?sslmode=require":        false,
		"postgres://u@db.example.com,other.example.com/x?sslmode=prefer":         true,
		"postgres://u@db.example.com,localhost/x?sslmode=disable":                true, // one of the hosts is not here
		"postgres://u@127.0.0.1:5432/x?sslmode=disable":                          false,
		"postgres://u@localhost/x?sslmode=disable":                               false,
		"postgres://u@[::1]/x?sslmode=disable":                                   false,
		"postgres://u@/x?host=/var/run/postgresql&sslmode=disable":               false,
		"postgres://u@db.example.com/x?host=/var/run/postgresql&sslmode=disable": false, // host= wins: a socket
	} {
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatalf("%s: %v", dsn, err)
		}
		err = requireTLS(cfg)
		if refused && (err == nil || !strings.Contains(err.Error(), "sslmode=require")) {
			t.Errorf("%s: %v; want a refusal naming sslmode=require", dsn, err)
		}
		if !refused && err != nil {
			t.Errorf("%s: refused: %v", dsn, err)
		}
	}
}

func TestRequireTLSPinsPQAndFailsClosedWhenRequirePQSet(t *testing.T) {
	cfg, err := pgx.ParseConfig("postgres://u@db.example.com/x?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	if err := requireTLS(cfg); err != nil {
		t.Fatalf("requireTLS(sslmode=require): %v", err)
	}
	wantCurves := []tls.CurveID{tls.MLKEM1024}
	if cfg.TLSConfig == nil || cfg.TLSConfig.MinVersion != tls.VersionTLS13 ||
		!slices.Equal(cfg.TLSConfig.CurvePreferences, wantCurves) {
		t.Fatalf("pgx TLSConfig not pinned to ML-KEM-1024 alone: %+v", cfg.TLSConfig)
	}

	many, err := pgx.ParseConfig("postgres://u@db.example.com,other.example.com/x?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	if err := requireTLS(many); err != nil {
		t.Fatal(err)
	}
	if len(many.Fallbacks) == 0 {
		t.Fatal("a two-host DSN parsed with no fallback")
	}
	for _, f := range many.Fallbacks {
		if f.TLSConfig == nil || !slices.Equal(f.TLSConfig.CurvePreferences, wantCurves) {
			t.Fatalf("fallback %s not pinned to ML-KEM-1024 alone: %+v", f.Host, f.TLSConfig)
		}
	}

	t.Setenv(pq.RequirePQEnv, "true")
	loopback, err := pgx.ParseConfig("postgres://u@127.0.0.1:5432/x?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if err := requireTLS(loopback); !errors.Is(err, pq.ErrPQRequired) {
		t.Fatalf("loopback sslmode=disable with RequirePQ=true: err=%v, want pq.ErrPQRequired", err)
	}
}

// mldsaServer is a TLS 1.3 server on loopback that offers ML-KEM-1024 alone and presents a
// server certificate issued by an ML-DSA-65 CA for host, and the CA's PEM.
func mldsaServer(t *testing.T, host string) (addr string, caPEM []byte) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "sql-ca"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.PublicKey(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, leafKey.PublicKey(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates:     []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = c.(*tls.Conn).Handshake(); _ = c.Close() }()
		}
	}()
	return ln.Addr().String(), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}

// sslmode=verify-full with the server's CA proves the server is the one named, and Go
// verifies an ML-DSA-65 chain doing it: the server whose certificate the CA issued is
// reached over ML-KEM-1024, a server another CA issued is refused, and sslmode=require,
// which only encrypts, takes the impostor.
func TestVerifyFullVerifiesAnMLDSAChainAndRequireDoesNot(t *testing.T) {
	const host = "sql.test"
	addr, caPEM := mldsaServer(t, host)
	_, otherPEM := mldsaServer(t, host)
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ca, other := write("ca.pem", caPEM), write("other.pem", otherPEM)
	dial := func(dsn string) (*tls.ConnectionState, error) {
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatalf("%s: %v", dsn, err)
		}
		if err := requireTLS(cfg); err != nil {
			t.Fatalf("%s: %v", dsn, err)
		}
		c, err := tls.Dial("tcp", addr, cfg.TLSConfig)
		if err != nil {
			return nil, err
		}
		defer func() { _ = c.Close() }()
		st := c.ConnectionState()
		return &st, nil
	}
	st, err := dial("postgres://u@" + host + "/x?sslmode=verify-full&sslrootcert=" + ca)
	if err != nil {
		t.Fatalf("verify-full with the issuing CA: %v", err)
	}
	if st.CurveID != tls.MLKEM1024 || st.PeerCertificates[0].SignatureAlgorithm != x509.MLDSA65 {
		t.Fatalf("negotiated %v with a %v certificate; want ML-KEM-1024 and ML-DSA-65", st.CurveID, st.PeerCertificates[0].SignatureAlgorithm)
	}
	if _, err := dial("postgres://u@" + host + "/x?sslmode=verify-full&sslrootcert=" + other); err == nil {
		t.Fatal("verify-full took a server another CA issued")
	}
	if _, err := dial("postgres://u@" + host + "/x?sslmode=require"); err != nil {
		t.Fatalf("sslmode=require is no check of the server, and refused one: %v", err)
	}
}
