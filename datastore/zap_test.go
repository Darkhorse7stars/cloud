// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"bufio"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	ormds "hanzo.ai/orm/datastore"
	"zap-proto.io/go/transport"
)

func mintTestMLDSAPKI(t *testing.T) (serverCert tls.Certificate, caPool *x509.CertPool, dir string) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ds-test-ca"},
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
	caPool = x509.NewCertPool()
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

	serverCert, _, _ = issue(2, "datastore.hanzo.svc", x509.ExtKeyUsageServerAuth)
	_, cCertPEM, cKeyPEM := issue(3, "cloud.hanzo.svc", x509.ExtKeyUsageClientAuth)

	dir = t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tls.crt"), cCertPEM, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tls.key"), cKeyPEM, 0o600)
	return serverCert, caPool, dir
}

// startMinimalZAPDatastoreServer speaks Cap'n Proto TwoParty RPC Bootstrap +
// ExecQuery over Pure-PQ mTLS 1.3 for testing hanzo.ai/cloud/datastore.
func startMinimalZAPDatastoreServer(t *testing.T, serverCert tls.Certificate, caPool *x509.CertPool) string {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := transport.WrapPurePQListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				tc, ok := nc.(*tls.Conn)
				if !ok || tc.Handshake() != nil {
					return
				}
				st := tc.ConnectionState()
				if transport.VerifyPurePQTLSState(&st) != nil {
					return
				}
				br := bufio.NewReader(tc)
				for {
					var hdr [8]byte
					if _, err := io.ReadFull(br, hdr[:]); err != nil {
						return
					}
					words := binary.LittleEndian.Uint32(hdr[4:8])
					seg := make([]byte, uint64(words)*8)
					if _, err := io.ReadFull(br, seg); err != nil {
						return
					}
					if len(seg) < 24 {
						return
					}
					which := binary.LittleEndian.Uint16(seg[8:10])
					switch which {
					case 8: // Bootstrap
						qid := binary.LittleEndian.Uint32(seg[24:28])
						_, _ = tc.Write(minimalCapReturn(qid, 1))
					case 2: // Call
						qid := binary.LittleEndian.Uint32(seg[24:28])
						body := []byte(`{"meta":[{"name":"ok","type":"UInt64"}],"data":[{"ok":"42"}]}`)
						_, _ = tc.Write(minimalExecQueryReturn(qid, body))
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

func minimalCapReturn(answerID, exportID uint32) []byte {
	w := make([]uint64, 11)
	w[0] = (1 << 32) | (1 << 48)            // root Message(1,1) at word 1
	w[1] = 3                                // which = Return
	w[2] = (2 << 32) | (1 << 48)            // ptr[0] -> Return(2,1) at word 3
	w[3] = uint64(answerID)                 // answerId, which=0 (Results)
	w[5] = (0 << 32) | (2 << 48)            // ptr[0] -> Payload(0,2) at word 6
	w[6] = 3                                // capPtr(0)
	w[7] = 1 | (7 << 32) | (2 << 35)        // list(composite, 2 words) at word 8
	w[8] = (1 << 2) | (1 << 32) | (1 << 48) // tag: 1 elem, CapDescriptor(1,1)
	w[9] = 1 | (uint64(exportID) << 32)     // SenderHosted = exportID
	return frameWords(w)
}

func minimalExecQueryReturn(answerID uint32, data []byte) []byte {
	dataWords := (len(data) + 7) / 8
	w := make([]uint64, 9+dataWords)
	w[0] = (1 << 32) | (1 << 48)                     // root Message(1,1) at word 1
	w[1] = 3                                         // which = Return
	w[2] = (2 << 32) | (1 << 48)                     // Return(2,1) at word 3
	w[3] = uint64(answerID)                          // answerId, which=0
	w[5] = (0 << 32) | (2 << 48)                     // Payload(0,2) at word 6
	w[6] = (1 << 2) | (0 << 32) | (1 << 48)          // ExecQueryResults(0,1) at word 8
	w[8] = 1 | (2 << 32) | (uint64(len(data)) << 35) // Data list at word 9
	for i := 0; i < len(data); i += 8 {
		var v uint64
		for j := i; j < min(i+8, len(data)); j++ {
			v |= uint64(data[j]) << uint((j-i)*8)
		}
		w[9+i/8] = v
	}
	return frameWords(w)
}

func frameWords(words []uint64) []byte {
	out := make([]byte, 8+len(words)*8)
	binary.LittleEndian.PutUint32(out[0:4], 0)
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(words)))
	for i, w := range words {
		binary.LittleEndian.PutUint64(out[8+i*8:16+i*8], w)
	}
	return out
}

func TestOpenZAPWarehouseConnectsAndQueries(t *testing.T) {
	serverCert, caPool, tlsDir := mintTestMLDSAPKI(t)
	addr := startMinimalZAPDatastoreServer(t, serverCert, caPool)

	t.Setenv("HANZO_PQ_TLS_DIR", tlsDir)
	w := openZAPWarehouse(ormds.Config{
		Addr:        "zap+pq://" + addr + "/hanzo",
		Database:    "hanzo",
		DialTimeout: 2 * time.Second,
	})
	defer w.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !w.Ready() {
		t.Fatalf("expected Ready() == true")
	}
	if err := w.Exec(ctx, "CREATE TABLE IF NOT EXISTS hanzo.t (x UInt64) ENGINE = MergeTree ORDER BY x"); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	rows, err := w.Query(ctx, "SELECT 42 AS ok")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(rows) != 1 || rows[0]["ok"] != uint64(42) {
		t.Fatalf("Query rows = %#v, want [{ok: uint64(42)}]", rows)
	}
}
