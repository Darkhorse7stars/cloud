package zt

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPreparePubSubURL(t *testing.T) {
	t.Run("non_zt_passthrough", func(t *testing.T) {
		raw := "nats://user:pass@pubsub.hanzo.svc.cluster.local:4222"
		got, dialer := PreparePubSubURL(raw, nil)
		if got != raw || dialer != nil {
			t.Fatalf("PreparePubSubURL(%q) = (%q, %v), want passthrough with nil dialer", raw, got, dialer)
		}
	})

	t.Run("zt_scheme_normalized_to_tls_with_dialer", func(t *testing.T) {
		got, dialer := PreparePubSubURL("zt://user:pass@pubsub", nil)
		if dialer == nil {
			t.Fatal("expected custom ZT dialer")
		}
		if got != "tls://user:pass@pubsub.zt:4222" {
			t.Fatalf("got %q, want tls://user:pass@pubsub.zt:4222", got)
		}
	})

	t.Run("tls_dot_zt_preserves_port_and_attaches_dialer", func(t *testing.T) {
		got, dialer := PreparePubSubURL("tls://user:pass@pubsub.zt:4222", nil)
		if dialer == nil {
			t.Fatal("expected custom ZT dialer")
		}
		if !strings.HasPrefix(got, "tls://user:pass@pubsub.zt:4222") {
			t.Fatalf("got %q, want tls://user:pass@pubsub.zt:4222", got)
		}
	})

	t.Run("mesh_sni_applied_for_mldsa_mesh_cert", func(t *testing.T) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1),
			Subject:      pkix.Name{CommonName: MeshInternalSNI},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		tlsCfg := &tls.Config{
			Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		}
		_, dialer := PreparePubSubURL("tls://user:pass@pubsub.zt:4222", tlsCfg)
		if dialer == nil {
			t.Fatal("expected custom ZT dialer")
		}
		if tlsCfg.ServerName != MeshInternalSNI {
			t.Fatalf("ServerName = %q, want %q", tlsCfg.ServerName, MeshInternalSNI)
		}
	})

	t.Run("custom_dialer_routes_dot_zt_without_dns", func(t *testing.T) {
		var mu sync.Mutex
		var dialed []string
		sentinelErr := errors.New("zt-mock-ok")
		restore := SetPubSubDialerForTest(func(_ context.Context, svc string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, svc)
			mu.Unlock()
			return nil, sentinelErr
		})
		defer restore()

		_, dialer := PreparePubSubURL("tls://user:pass@pubsub.zt:4222", nil)
		if dialer == nil {
			t.Fatal("expected custom ZT dialer")
		}
		_, err := dialer.Dial("tcp", "pubsub.zt:4222")
		if !errors.Is(err, sentinelErr) {
			t.Fatalf("Dial error = %v, want %v", err, sentinelErr)
		}
		mu.Lock()
		got := append([]string(nil), dialed...)
		mu.Unlock()
		if len(got) != 1 || got[0] != "pubsub.zt" {
			t.Fatalf("dialed = %v, want [pubsub.zt]", got)
		}
	})

	t.Run("preserves_explicit_server_name", func(t *testing.T) {
		tlsCfg := &tls.Config{ServerName: "custom.internal"}
		_, _ = PreparePubSubURL("zt://user:pass@pubsub", tlsCfg)
		if tlsCfg.ServerName != "custom.internal" {
			t.Fatalf("ServerName = %q, want custom.internal", tlsCfg.ServerName)
		}
	})
}
