// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package driver

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"
)

func selfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        cert,
	}, pool
}

func startTLSServer(t *testing.T, srvCfg *tls.Config) (string, func()) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvCfg)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				tc := conn.(*tls.Conn)
				_ = tc.Handshake()
			}(c)
		}
	}()
	return ln.Addr().String(), func() {
		_ = ln.Close()
		<-done
	}
}

func TestPQTLSHandshakeSucceedsWithX25519MLKEM768(t *testing.T) {
	cert, pool := selfSignedCert(t)
	srvCfg := PQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cert},
	})
	addr, stop := startTLSServer(t, srvCfg)
	defer stop()

	cliCfg := PQTLSConfig(&tls.Config{
		RootCAs:    pool,
		ServerName: "localhost",
	})
	conn, err := tls.Dial("tcp", addr, cliCfg)
	if err != nil {
		t.Fatalf("PQ TLS 1.3 + X25519MLKEM768 dial failed: %v", err)
	}
	defer conn.Close()

	st := conn.ConnectionState()
	if err := VerifyPQTLSState(&st); err != nil {
		t.Fatalf("VerifyPQTLSState failed on valid PQ handshake: %v", err)
	}
	if st.Version != tls.VersionTLS13 || st.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("unexpected state: version=0x%04x curve=%v", st.Version, st.CurveID)
	}
}

func TestPQTLSRejectsClassicalOnlyServers(t *testing.T) {
	cert, pool := selfSignedCert(t)
	cases := []struct {
		name  string
		curve tls.CurveID
	}{
		{"X25519", tls.X25519},
		{"P256", tls.CurveP256},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srvCfg := &tls.Config{
				Certificates:     []tls.Certificate{cert},
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tc.curve},
			}
			addr, stop := startTLSServer(t, srvCfg)
			defer stop()

			cliCfg := PQTLSConfig(&tls.Config{
				RootCAs:    pool,
				ServerName: "localhost",
			})
			conn, err := tls.Dial("tcp", addr, cliCfg)
			if err == nil {
				st := conn.ConnectionState()
				_ = conn.Close()
				t.Fatalf("classical-only %s server was NOT rejected (negotiated version=0x%04x curve=%v)", tc.name, st.Version, st.CurveID)
			}
		})
	}
}

func TestVerifyPQTLSStateFailsClosed(t *testing.T) {
	if err := VerifyPQTLSState(nil); !errors.Is(err, ErrPQRequired) {
		t.Fatalf("nil state: err=%v, want ErrPQRequired", err)
	}
	if err := VerifyPQTLSState(&tls.ConnectionState{Version: tls.VersionTLS12, CurveID: tls.X25519MLKEM768}); !errors.Is(err, ErrPQRequired) {
		t.Fatalf("TLS 1.2 state: err=%v, want ErrPQRequired", err)
	}
	if err := VerifyPQTLSState(&tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.X25519}); !errors.Is(err, ErrPQRequired) {
		t.Fatalf("classical X25519 state: err=%v, want ErrPQRequired", err)
	}
	if err := VerifyPQTLSState(&tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.CurveP256}); !errors.Is(err, ErrPQRequired) {
		t.Fatalf("classical P256 state: err=%v, want ErrPQRequired", err)
	}
}

func TestRequirePQFailsClosedWithoutTLSConfig(t *testing.T) {
	t.Run("unset allows nil TLS for dev/loopback", func(t *testing.T) {
		t.Setenv(RequirePQEnv, "")
		if RequirePQ() {
			t.Fatal("RequirePQ() = true when unset, want false")
		}
		got, err := EnforceTLS(nil)
		if err != nil || got != nil {
			t.Fatalf("EnforceTLS(nil) when unset = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("true fails closed on nil TLS", func(t *testing.T) {
		t.Setenv(RequirePQEnv, "true")
		if !RequirePQ() {
			t.Fatal("RequirePQ() = false when HANZO_ZAP_REQUIRE_PQ=true, want true")
		}
		got, err := EnforceTLS(nil)
		if !errors.Is(err, ErrPQRequired) || got != nil {
			t.Fatalf("EnforceTLS(nil) with RequirePQ=true = (%v, %v), want (nil, ErrPQRequired)", got, err)
		}
	})

	t.Run("non-nil TLS is cloned and pinned without mutating base", func(t *testing.T) {
		t.Setenv(RequirePQEnv, "true")
		base := &tls.Config{
			ServerName:       "kv.hanzo.svc",
			MinVersion:       tls.VersionTLS12,
			CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256},
		}
		got, err := EnforceTLS(base)
		if err != nil {
			t.Fatalf("EnforceTLS(base): %v", err)
		}
		wantCurves := []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768}
		if got.MinVersion != tls.VersionTLS13 || !slices.Equal(got.CurvePreferences, wantCurves) {
			t.Fatalf("got config not PQ-pinned: min=0x%04x curves=%v", got.MinVersion, got.CurvePreferences)
		}
		if got.ServerName != "kv.hanzo.svc" {
			t.Fatalf("ServerName = %q, want kv.hanzo.svc", got.ServerName)
		}
		if base.MinVersion != tls.VersionTLS12 || len(base.CurvePreferences) != 2 {
			t.Fatalf("EnforceTLS mutated caller base config: min=0x%04x curves=%v", base.MinVersion, base.CurvePreferences)
		}
	})
}
