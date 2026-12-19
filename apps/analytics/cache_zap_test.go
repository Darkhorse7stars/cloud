// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package analytics

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"zap-proto.io/go/transport"
)

func TestAnalyticsHanzoKVPurePQZAP(t *testing.T) {
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "analytics-kv-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool := x509.NewCertPool()
	caPool.AddCert(caParsed)

	issue := func(serial int64, cn string, eku x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caParsed, key.Public(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed},
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}

	serverCert, _, _ := issue(2, "kv.hanzo.svc", x509.ExtKeyUsageServerAuth)
	_, cCertPEM, cKeyPEM := issue(3, "analytics.hanzo.svc", x509.ExtKeyUsageClientAuth)

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tls.crt"), cCertPEM, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tls.key"), cKeyPEM, 0o600)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	defer pqLn.Close()

	var mu sync.Mutex
	store := map[string]string{}

	go func() {
		for {
			c, err := pqLn.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				tc, ok := nc.(*tls.Conn)
				if !ok || tc.Handshake() != nil {
					return
				}
				for {
					var hdr [16]byte
					if _, err := io.ReadFull(tc, hdr[:]); err != nil {
						return
					}
					size := binary.LittleEndian.Uint32(hdr[12:16])
					frame := make([]byte, size)
					copy(frame[:16], hdr[:])
					if _, err := io.ReadFull(tc, frame[16:]); err != nil {
						return
					}
					root := binary.LittleEndian.Uint32(frame[8:12])
					readSlice := func(off uint32) []byte {
						pos := root + off
						rel := int32(binary.LittleEndian.Uint32(frame[pos : pos+4]))
						n := binary.LittleEndian.Uint32(frame[pos+4 : pos+8])
						abs := int(pos) + int(rel)
						return frame[abs : abs+int(n)]
					}
					path := string(readSlice(4))
					body := readSlice(12)

					var status uint32 = 200
					var resp []byte
					mu.Lock()
					switch path {
					case "/get":
						var req struct{ Key string }
						_ = json.Unmarshal(body, &req)
						if v, ok := store[req.Key]; ok {
							resp, _ = json.Marshal(map[string]string{"value": v})
						} else {
							status = 404
							resp = []byte(`{"error":"not found"}`)
						}
					case "/cmd":
						var req struct {
							Cmd  string
							Args []string
						}
						_ = json.Unmarshal(body, &req)
						switch req.Cmd {
						case "PING":
							resp = []byte(`{"result":"PONG"}`)
						case "SET":
							store[req.Args[0]] = req.Args[1]
							resp = []byte(`{"result":"OK"}`)
						}
					}
					mu.Unlock()

					total := (16 + 20 + len(resp) + 7) &^ 7
					out := make([]byte, total)
					copy(out[0:4], "ZAP\x00")
					binary.LittleEndian.PutUint16(out[4:6], 1)
					binary.LittleEndian.PutUint32(out[8:12], 16)
					binary.LittleEndian.PutUint32(out[12:16], uint32(total))
					binary.LittleEndian.PutUint32(out[16:20], status)
					binary.LittleEndian.PutUint32(out[20:24], 16)
					binary.LittleEndian.PutUint32(out[24:28], uint32(len(resp)))
					copy(out[36:], resp)
					if _, err := tc.Write(out); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	t.Setenv("HANZO_PQ_TLS_DIR", dir)
	hkv := NewHanzoKV("zap+pq://" + pqLn.Addr().String())
	if hkv == nil {
		t.Fatalf("NewHanzoKV(zap+pq) returned nil")
	}
	defer hkv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := hkv.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if err := hkv.Set(ctx, "analytics:v1:test", []byte(`{"ok":true}`), time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := hkv.Get(ctx, "analytics:v1:test")
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("Get = %q, %v", got, err)
	}
}
