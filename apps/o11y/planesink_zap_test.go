// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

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
	"sync/atomic"
	"testing"
	"time"

	"zap-proto.io/go/transport"
)

func TestNewDatastoreSinkPurePQZAP(t *testing.T) {
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "o11y-ds-ca"},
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

	serverCert, _, _ := issue(2, "datastore.hanzo.svc", x509.ExtKeyUsageServerAuth)
	_, cCertPEM, cKeyPEM := issue(3, "o11y.hanzo.svc", x509.ExtKeyUsageClientAuth)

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

	var insertCalls atomic.Int64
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
					which := binary.LittleEndian.Uint16(seg[8:10])
					switch which {
					case 8: // Bootstrap
						qid := binary.LittleEndian.Uint32(seg[24:28])
						_, _ = tc.Write(o11yCapReturn(qid, 1))
					case 2: // Call
						qid := binary.LittleEndian.Uint32(seg[24:28])
						methodID := binary.LittleEndian.Uint16(seg[28:30])
						if methodID == 0 { // insert
							insertCalls.Add(1)
							_, _ = tc.Write(o11yInsertReturn(qid, 2))
						} else {
							_, _ = tc.Write(o11yQueryReturn(qid, []byte("1\n")))
						}
					}
				}
			}(c)
		}
	}()

	t.Setenv("HANZO_PQ_TLS_DIR", dir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sink, err := newDatastoreSink(ctx, "zap+pq://"+pqLn.Addr().String()+"/event")
	if err != nil {
		t.Fatalf("newDatastoreSink(zap+pq): %v", err)
	}
	defer sink.Close()

	if err := sink.Insert(ctx, "event.span", []string{"org", "trace_id"}, [][]any{
		{"hanzo", "t1"},
		{"hanzo", "t2"},
	}); err != nil {
		t.Fatalf("sink.Insert: %v", err)
	}
	if insertCalls.Load() != 1 {
		t.Fatalf("insertCalls = %d, want 1", insertCalls.Load())
	}
}

func o11yFrameWords(words []uint64) []byte {
	out := make([]byte, 8+len(words)*8)
	binary.LittleEndian.PutUint32(out[0:4], 0)
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(words)))
	for i, w := range words {
		binary.LittleEndian.PutUint64(out[8+i*8:16+i*8], w)
	}
	return out
}

func o11yCapReturn(answerID, exportID uint32) []byte {
	w := make([]uint64, 11)
	w[0] = (1 << 32) | (1 << 48)
	w[1] = 3
	w[2] = (2 << 32) | (1 << 48)
	w[3] = uint64(answerID)
	w[5] = (0 << 32) | (2 << 48)
	w[6] = 3
	w[7] = 1 | (7 << 32) | (2 << 35)
	w[8] = (1 << 2) | (1 << 32) | (1 << 48)
	w[9] = 1 | (uint64(exportID) << 32)
	return o11yFrameWords(w)
}

func o11yInsertReturn(answerID uint32, written uint64) []byte {
	w := make([]uint64, 9)
	w[0] = (1 << 32) | (1 << 48)
	w[1] = 3
	w[2] = (2 << 32) | (1 << 48)
	w[3] = uint64(answerID)
	w[5] = (0 << 32) | (2 << 48)
	w[6] = (1 << 2) | (1 << 32) | (0 << 48) // InsertResults(1,0) at word 8
	w[8] = written
	return o11yFrameWords(w)
}

func o11yQueryReturn(answerID uint32, data []byte) []byte {
	dw := (len(data) + 7) / 8
	w := make([]uint64, 9+dw)
	w[0] = (1 << 32) | (1 << 48)
	w[1] = 3
	w[2] = (2 << 32) | (1 << 48)
	w[3] = uint64(answerID)
	w[5] = (0 << 32) | (2 << 48)
	w[6] = (1 << 2) | (0 << 32) | (1 << 48)
	w[8] = 1 | (2 << 32) | (uint64(len(data)) << 35)
	for i := 0; i < len(data); i += 8 {
		var v uint64
		for j := i; j < min(i+8, len(data)); j++ {
			v |= uint64(data[j]) << uint((j-i)*8)
		}
		w[9+i/8] = v
	}
	return o11yFrameWords(w)
}
