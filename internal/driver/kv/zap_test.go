// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kv

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zap-proto.io/go/transport"
)

// generateMLDSAPKI mints a FIPS 204 ML-DSA-65 CA, server cert, and client cert
// for Pure-PQ mTLS 1.3 tests.
func generateMLDSAPKI(t *testing.T) (caPEM []byte, caPool *x509.CertPool, serverCert, clientCert tls.Certificate, dir string) {
	t.Helper()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-kv-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create mldsa ca cert: %v", err)
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse mldsa ca cert: %v", err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool = x509.NewCertPool()
	caPool.AddCert(caParsed)

	issue := func(serial int64, cn string, eku x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			DNSNames:     []string{"localhost", "kv.hanzo.svc"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caParsed, key.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert %s: %v", cn, err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("parse leaf cert %s: %v", cn, err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal mldsa key: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		return tls.Certificate{
			Certificate: [][]byte{der},
			PrivateKey:  key,
			Leaf:        parsed,
		}, certPEM, keyPEM
	}

	var clientCertPEM, clientKeyPEM []byte
	serverCert, _, _ = issue(2, "kv.hanzo.svc", x509.ExtKeyUsageServerAuth)
	clientCert, clientCertPEM, clientKeyPEM = issue(3, "cloud.hanzo.svc", x509.ExtKeyUsageClientAuth)

	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), clientCertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), clientKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return caPEM, caPool, serverCert, clientCert, dir
}

func generateECDSACert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(10),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("ecdsa cert: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse ecdsa cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: parsed}, pool
}

// mockKVZAPServer implements the EXACT wire protocol of hanzoai/kv's
// modules/zap/zap_protocol.h & zap_module.c behind cmd/kvha/pq_zap.go
// (transport.WrapPurePQListener with Pure-PQ mTLS 1.3).
type mockKVZAPServer struct {
	ln              net.Listener
	closePerRequest bool
	arrayMGet       bool

	mu      sync.Mutex
	strings map[string]kvEntry
	hashes  map[string]map[string]string

	handshakes atomic.Int64
	requests   atomic.Int64
}

type kvEntry struct {
	val    string
	expire time.Time
}

func startMockKVZAPServer(t *testing.T, serverCert tls.Certificate, clientCAs *x509.CertPool, closePerRequest, arrayMGet bool) *mockKVZAPServer {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    clientCAs,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	s := &mockKVZAPServer{
		ln:              pqLn,
		closePerRequest: closePerRequest,
		arrayMGet:       arrayMGet,
		strings:         map[string]kvEntry{},
		hashes:          map[string]map[string]string{},
	}
	go s.serve()
	t.Cleanup(func() { _ = pqLn.Close() })
	return s
}

func (s *mockKVZAPServer) addr() string { return s.ln.Addr().String() }

func (s *mockKVZAPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *mockKVZAPServer) handleConn(conn net.Conn) {
	defer conn.Close()
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return
	}
	if err := tc.Handshake(); err != nil {
		return
	}
	st := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		return
	}
	s.handshakes.Add(1)

	for {
		frame, err := readZAPKVFrame(tc)
		if err != nil {
			return
		}
		s.requests.Add(1)
		status, body := s.dispatch(frame)
		resp := buildMockKVZAPResponse(status, body)
		if _, err := tc.Write(resp); err != nil {
			return
		}
		if s.closePerRequest {
			return
		}
	}
}

// buildMockKVZAPResponse matches zap_build_response in hanzoai/kv/modules/zap/zap_protocol.h byte-for-byte.
func buildMockKVZAPResponse(status uint32, body []byte) []byte {
	total := (zapKVHeaderSize + 20 + len(body) + 7) &^ 7
	buf := make([]byte, total)
	copy(buf[0:4], zapKVMagic)
	binary.LittleEndian.PutUint16(buf[4:6], zapKVVersion)
	binary.LittleEndian.PutUint32(buf[8:12], zapKVHeaderSize)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))
	root := zapKVHeaderSize
	binary.LittleEndian.PutUint32(buf[root+zapKVRespStatus:], status)
	binary.LittleEndian.PutUint32(buf[root+zapKVRespBody:], uint32(int32(20-zapKVRespBody)))
	binary.LittleEndian.PutUint32(buf[root+zapKVRespBody+4:], uint32(len(body)))
	copy(buf[root+20:], body)
	return buf
}

func parseMockKVZAPRequest(frame []byte) (path string, body []byte, ok bool) {
	if len(frame) < zapKVHeaderSize || string(frame[0:4]) != zapKVMagic {
		return "", nil, false
	}
	if binary.LittleEndian.Uint16(frame[4:6]) != zapKVVersion {
		return "", nil, false
	}
	root := binary.LittleEndian.Uint32(frame[8:12])
	total := binary.LittleEndian.Uint32(frame[12:16])
	if int(total) > len(frame) {
		return "", nil, false
	}
	readField := func(off uint32) []byte {
		pos := root + off
		if pos+8 > total {
			return nil
		}
		rel := int32(binary.LittleEndian.Uint32(frame[pos : pos+4]))
		if rel == 0 {
			return nil
		}
		n := binary.LittleEndian.Uint32(frame[pos+4 : pos+8])
		abs := int64(pos) + int64(rel)
		if abs < 0 || abs+int64(n) > int64(total) {
			return nil
		}
		return frame[abs : abs+int64(n)]
	}
	return string(readField(zapKVFieldPath)), readField(zapKVFieldBody), true
}

func (s *mockKVZAPServer) getLocked(k string) (string, bool) {
	e, ok := s.strings[k]
	if !ok {
		return "", false
	}
	if !e.expire.IsZero() && time.Now().After(e.expire) {
		delete(s.strings, k)
		return "", false
	}
	return e.val, true
}

func (s *mockKVZAPServer) dispatch(frame []byte) (uint32, []byte) {
	path, body, ok := parseMockKVZAPRequest(frame)
	if !ok {
		return 400, []byte(`{"error":"invalid ZAP message"}`)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	switch path {
	case "/get":
		var req struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.Key == "" {
			return 400, []byte(`{"error":"key required"}`)
		}
		v, found := s.getLocked(req.Key)
		if !found {
			return 404, []byte(`{"error":"not found"}`)
		}
		out, _ := json.Marshal(map[string]string{"value": v})
		return 200, out

	case "/set":
		var req struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.Key == "" {
			return 400, []byte(`{"error":"key and value required in JSON body"}`)
		}
		s.strings[req.Key] = kvEntry{val: req.Value}
		return 200, []byte(`{"status":"ok"}`)

	case "/del":
		var req struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.Key == "" {
			return 400, []byte(`{"error":"key required"}`)
		}
		var deleted int64
		if _, ok := s.getLocked(req.Key); ok {
			delete(s.strings, req.Key)
			deleted = 1
		}
		return 200, []byte(fmt.Sprintf(`{"status":"ok","deleted":%d}`, deleted))

	case "/cmd":
		var req struct {
			Cmd  string   `json:"cmd"`
			Args []string `json:"args"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.Cmd == "" {
			return 400, []byte(`{"error":"cmd required in JSON body"}`)
		}
		switch strings.ToUpper(req.Cmd) {
		case "PING":
			return 200, []byte(`{"result":"PONG"}`)
		case "SET":
			if len(req.Args) < 2 {
				return 400, []byte(`{"error":"wrong number of arguments"}`)
			}
			entry := kvEntry{val: req.Args[1]}
			for i := 2; i+1 < len(req.Args); i += 2 {
				switch strings.ToUpper(req.Args[i]) {
				case "PX":
					ms, _ := strconv.ParseInt(req.Args[i+1], 10, 64)
					entry.expire = time.Now().Add(time.Duration(ms) * time.Millisecond)
				case "EX":
					sec, _ := strconv.ParseInt(req.Args[i+1], 10, 64)
					entry.expire = time.Now().Add(time.Duration(sec) * time.Second)
				}
			}
			s.strings[req.Args[0]] = entry
			return 200, []byte(`{"result":"OK"}`)
		case "SETNX":
			if len(req.Args) != 2 {
				return 400, []byte(`{"error":"wrong number of arguments"}`)
			}
			if _, exists := s.getLocked(req.Args[0]); exists {
				return 200, []byte(`{"result":0}`)
			}
			s.strings[req.Args[0]] = kvEntry{val: req.Args[1]}
			return 200, []byte(`{"result":1}`)
		case "DEL":
			var deleted int64
			for _, k := range req.Args {
				if _, ok := s.getLocked(k); ok {
					delete(s.strings, k)
					deleted++
				}
			}
			return 200, []byte(fmt.Sprintf(`{"result":%d}`, deleted))
		case "EXPIRE", "PEXPIRE":
			if len(req.Args) != 2 {
				return 400, []byte(`{"error":"wrong number of arguments"}`)
			}
			e, ok := s.strings[req.Args[0]]
			if !ok {
				return 200, []byte(`{"result":0}`)
			}
			n, _ := strconv.ParseInt(req.Args[1], 10, 64)
			if strings.ToUpper(req.Cmd) == "EXPIRE" {
				e.expire = time.Now().Add(time.Duration(n) * time.Second)
			} else {
				e.expire = time.Now().Add(time.Duration(n) * time.Millisecond)
			}
			s.strings[req.Args[0]] = e
			return 200, []byte(`{"result":1}`)
		case "INCR":
			if len(req.Args) != 1 {
				return 400, []byte(`{"error":"wrong number of arguments"}`)
			}
			var cur int64
			if v, ok := s.getLocked(req.Args[0]); ok {
				var err error
				cur, err = strconv.ParseInt(v, 10, 64)
				if err != nil {
					return 400, []byte(`{"error":"ERR value is not an integer or out of range"}`)
				}
			}
			cur++
			s.strings[req.Args[0]] = kvEntry{val: strconv.FormatInt(cur, 10)}
			return 200, []byte(fmt.Sprintf(`{"result":%d}`, cur))
		case "MGET":
			if !s.arrayMGet {
				// Mirrors zap_module.c VALKEYMODULE_REPLY_ARRAY fallback.
				return 200, []byte(`{"result":"ok"}`)
			}
			vals := make([]*string, len(req.Args))
			for i, k := range req.Args {
				if v, ok := s.getLocked(k); ok {
					vCopy := v
					vals[i] = &vCopy
				}
			}
			out, _ := json.Marshal(map[string]any{"result": vals})
			return 200, out
		case "HSET":
			if len(req.Args) < 3 {
				return 400, []byte(`{"error":"wrong number of arguments"}`)
			}
			h := s.hashes[req.Args[0]]
			if h == nil {
				h = map[string]string{}
				s.hashes[req.Args[0]] = h
			}
			_, existed := h[req.Args[1]]
			h[req.Args[1]] = req.Args[2]
			added := 1
			if existed {
				added = 0
			}
			return 200, []byte(fmt.Sprintf(`{"result":%d}`, added))
		case "HGET":
			if len(req.Args) != 2 {
				return 400, []byte(`{"error":"wrong number of arguments"}`)
			}
			h := s.hashes[req.Args[0]]
			v, ok := h[req.Args[1]]
			if !ok {
				return 200, []byte(`{"result":null}`)
			}
			out, _ := json.Marshal(map[string]string{"result": v})
			return 200, out
		case "HDEL":
			if len(req.Args) < 2 {
				return 400, []byte(`{"error":"wrong number of arguments"}`)
			}
			h := s.hashes[req.Args[0]]
			var removed int64
			for _, f := range req.Args[1:] {
				if _, ok := h[f]; ok {
					delete(h, f)
					removed++
				}
			}
			return 200, []byte(fmt.Sprintf(`{"result":%d}`, removed))
		default:
			return 400, []byte(`{"error":"unknown command"}`)
		}
	default:
		return 400, []byte(`{"error":"unknown path"}`)
	}
}

func TestKVZAPWireGoldenLayout(t *testing.T) {
	req := encodeZAPKVRequest("/get", []byte(`{"key":"alpha"}`))
	if len(req)%8 != 0 {
		t.Fatalf("request length %d not 8-byte aligned", len(req))
	}
	path, body, ok := parseMockKVZAPRequest(req)
	if !ok {
		t.Fatalf("parseMockKVZAPRequest failed")
	}
	if path != "/get" || string(body) != `{"key":"alpha"}` {
		t.Fatalf("decoded path=%q body=%q", path, body)
	}
	resp := buildMockKVZAPResponse(200, []byte(`{"value":"beta"}`))
	status, rbody, err := decodeZAPKVResponse(resp)
	if err != nil {
		t.Fatalf("decodeZAPKVResponse: %v", err)
	}
	if status != 200 || string(rbody) != `{"value":"beta"}` {
		t.Fatalf("decoded status=%d body=%q", status, rbody)
	}
}

func TestKVZAPPurePQRoundTrip(t *testing.T) {
	_, caPool, serverCert, clientCert, tlsDir := generateMLDSAPKI(t)

	for _, tc := range []struct {
		name            string
		closePerRequest bool
		arrayMGet       bool
	}{
		{name: "zap_module_one_shot", closePerRequest: true, arrayMGet: false},
		{name: "keepalive_pooled_array_mget", closePerRequest: false, arrayMGet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := startMockKVZAPServer(t, serverCert, caPool, tc.closePerRequest, tc.arrayMGet)

			t.Setenv(envHanzoPQTLSDIR, tlsDir)
			cli, err := OpenZAP("zap+pq://" + srv.addr())
			if err != nil {
				t.Fatalf("OpenZAP: %v", err)
			}
			defer cli.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// PING
			if err := cli.Ping(ctx); err != nil {
				t.Fatalf("Ping: %v", err)
			}
			st := cli.TLSState()
			if st == nil || st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 {
				t.Fatalf("expected Pure-PQ TLS 1.3 + MLKEM1024, got %+v", st)
			}
			if len(st.PeerCertificates) == 0 || !transport.IsPQCert(st.PeerCertificates[0]) {
				t.Fatalf("expected ML-DSA peer cert")
			}

			// SET + GET
			if err := cli.Set(ctx, "k1", []byte("hello-pq"), 0); err != nil {
				t.Fatalf("Set: %v", err)
			}
			got, err := cli.Get(ctx, "k1")
			if err != nil || string(got) != "hello-pq" {
				t.Fatalf("Get(k1) = %q, %v; want hello-pq", got, err)
			}

			// GET miss
			if _, err := cli.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get(missing) err = %v; want ErrNotFound", err)
			}

			// DEL
			n, err := cli.Del(ctx, "k1")
			if err != nil || n != 1 {
				t.Fatalf("Del(k1) = %d, %v; want 1", n, err)
			}
			if _, err := cli.Get(ctx, "k1"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get(k1) after Del err = %v; want ErrNotFound", err)
			}

			// EXPIRE + TTL expiry
			if err := cli.Set(ctx, "ephemeral", []byte("bye"), 0); err != nil {
				t.Fatalf("Set(ephemeral): %v", err)
			}
			ok, err := cli.Expire(ctx, "ephemeral", 30*time.Millisecond)
			if err != nil || !ok {
				t.Fatalf("Expire = %v, %v; want true", ok, err)
			}
			time.Sleep(50 * time.Millisecond)
			if _, err := cli.Get(ctx, "ephemeral"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get(ephemeral) after TTL err = %v; want ErrNotFound", err)
			}

			// INCR
			v1, err := cli.Incr(ctx, "counter")
			if err != nil || v1 != 1 {
				t.Fatalf("Incr #1 = %d, %v; want 1", v1, err)
			}
			v2, err := cli.Incr(ctx, "counter")
			if err != nil || v2 != 2 {
				t.Fatalf("Incr #2 = %d, %v; want 2", v2, err)
			}

			// SetNX
			first, err := cli.SetNX(ctx, "once:1", []byte("1"), time.Minute)
			if err != nil || !first {
				t.Fatalf("SetNX #1 = %v, %v; want true", first, err)
			}
			second, err := cli.SetNX(ctx, "once:1", []byte("1"), time.Minute)
			if err != nil || second {
				t.Fatalf("SetNX #2 = %v, %v; want false", second, err)
			}

			// MGET
			if err := cli.Set(ctx, "m1", []byte("one"), 0); err != nil {
				t.Fatal(err)
			}
			if err := cli.Set(ctx, "m3", []byte("three"), 0); err != nil {
				t.Fatal(err)
			}
			vals, err := cli.MGet(ctx, "m1", "m2", "m3")
			if err != nil {
				t.Fatalf("MGet: %v", err)
			}
			if len(vals) != 3 || string(vals[0]) != "one" || vals[1] != nil || string(vals[2]) != "three" {
				t.Fatalf("MGet = %q; want [one nil three]", vals)
			}

			// HSET / HGET / HDEL
			added, err := cli.HSet(ctx, "h1", "f1", []byte("hv1"))
			if err != nil || added != 1 {
				t.Fatalf("HSet = %d, %v; want 1", added, err)
			}
			hv, err := cli.HGet(ctx, "h1", "f1")
			if err != nil || string(hv) != "hv1" {
				t.Fatalf("HGet = %q, %v; want hv1", hv, err)
			}
			removed, err := cli.HDel(ctx, "h1", "f1")
			if err != nil || removed != 1 {
				t.Fatalf("HDel = %d, %v; want 1", removed, err)
			}

			if !tc.closePerRequest && srv.handshakes.Load() > 2 {
				t.Fatalf("expected pooled reuse on keep-alive server, got %d handshakes for %d requests",
					srv.handshakes.Load(), srv.requests.Load())
			}

			// Verify explicit TLSConfig option works identically without env vars.
			cli2, err := NewZAPClient(ZAPOptions{
				Addr: srv.addr(),
				TLSConfig: &tls.Config{
					RootCAs:      caPool,
					Certificates: []tls.Certificate{clientCert},
					ServerName:   "localhost",
				},
			})
			if err != nil {
				t.Fatalf("NewZAPClient: %v", err)
			}
			defer cli2.Close()
			if err := cli2.Ping(ctx); err != nil {
				t.Fatalf("cli2 Ping: %v", err)
			}
		})
	}
}

func TestKVZAPConcurrencyRace(t *testing.T) {
	_, caPool, serverCert, clientCert, _ := generateMLDSAPKI(t)
	srv := startMockKVZAPServer(t, serverCert, caPool, false, true)

	cli, err := NewZAPClient(ZAPOptions{
		Addr: srv.addr(),
		TLSConfig: &tls.Config{
			RootCAs:      caPool,
			Certificates: []tls.Certificate{clientCert},
			ServerName:   "localhost",
		},
		Timeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewZAPClient: %v", err)
	}
	defer cli.Close()

	const workers = 24
	const iters = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			for i := range iters {
				key := fmt.Sprintf("w:%d:%d", id, i)
				val := []byte(fmt.Sprintf("v:%d:%d", id, i))
				if err := cli.Set(ctx, key, val, 0); err != nil {
					errs <- err
					return
				}
				got, err := cli.Get(ctx, key)
				if err != nil || !bytes.Equal(got, val) {
					errs <- fmt.Errorf("get %s: got=%q err=%v", key, got, err)
					return
				}
				if _, err := cli.Incr(ctx, "shared:counter"); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent op failed: %v", err)
	}
	got, err := cli.Get(context.Background(), "shared:counter")
	if err != nil {
		t.Fatalf("Get(shared:counter): %v", err)
	}
	if want := strconv.Itoa(workers * iters); string(got) != want {
		t.Fatalf("shared:counter = %q, want %q", got, want)
	}
}

func TestKVZAPRejectsClassicalAndPlaintextDowngrade(t *testing.T) {
	_, mldsaCAPool, mldsaServerCert, mldsaClientCert, _ := generateMLDSAPKI(t)
	ecdsaCert, ecdsaPool := generateECDSACert(t)

	t.Run("rejects classical ECDSA server cert", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer rawLn.Close()
		ln := tls.NewListener(rawLn, &tls.Config{
			Certificates:     []tls.Certificate{ecdsaCert},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(io.Discard, nc)
				}(c)
			}
		}()

		cli, err := NewZAPClient(ZAPOptions{
			Addr: ln.Addr().String(),
			TLSConfig: &tls.Config{
				RootCAs:      ecdsaPool,
				Certificates: []tls.Certificate{mldsaClientCert},
				ServerName:   "localhost",
			},
			Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewZAPClient: %v", err)
		}
		defer cli.Close()

		err = cli.Ping(context.Background())
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("expected ErrPurePQRequired against ECDSA server cert, got: %v", err)
		}
	})

	t.Run("rejects classical X25519 curve", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer rawLn.Close()
		ln := tls.NewListener(rawLn, &tls.Config{
			Certificates:     []tls.Certificate{mldsaServerCert},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519},
		})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(io.Discard, nc)
				}(c)
			}
		}()

		cli, err := NewZAPClient(ZAPOptions{
			Addr: ln.Addr().String(),
			TLSConfig: &tls.Config{
				RootCAs:      mldsaCAPool,
				Certificates: []tls.Certificate{mldsaClientCert},
				ServerName:   "localhost",
			},
			Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewZAPClient: %v", err)
		}
		defer cli.Close()

		if err := cli.Ping(context.Background()); err == nil {
			t.Fatalf("expected handshake failure against X25519-only server")
		}
	})

	t.Run("rejects hybrid X25519MLKEM768 downgrade", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer rawLn.Close()
		ln := tls.NewListener(rawLn, &tls.Config{
			Certificates:     []tls.Certificate{mldsaServerCert},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(io.Discard, nc)
				}(c)
			}
		}()

		cli, err := NewZAPClient(ZAPOptions{
			Addr: ln.Addr().String(),
			TLSConfig: &tls.Config{
				RootCAs:      mldsaCAPool,
				Certificates: []tls.Certificate{mldsaClientCert},
				ServerName:   "localhost",
			},
			Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewZAPClient: %v", err)
		}
		defer cli.Close()

		if err := cli.Ping(context.Background()); err == nil {
			t.Fatalf("expected Pure-PQ client to reject hybrid X25519MLKEM768-only server")
		}
	})

	t.Run("rejects plaintext server", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer rawLn.Close()
		go func() {
			for {
				c, err := rawLn.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = nc.Write([]byte("ZAP\x00PLAIN"))
				}(c)
			}
		}()

		cli, err := NewZAPClient(ZAPOptions{
			Addr: rawLn.Addr().String(),
			TLSConfig: &tls.Config{
				RootCAs:      mldsaCAPool,
				Certificates: []tls.Certificate{mldsaClientCert},
				ServerName:   "localhost",
			},
			Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewZAPClient: %v", err)
		}
		defer cli.Close()

		if err := cli.Ping(context.Background()); err == nil {
			t.Fatalf("expected Pure-PQ client to reject plaintext server")
		}
	})

	t.Run("rejects classical ECDSA client cert at construction", func(t *testing.T) {
		_, err := NewZAPClient(ZAPOptions{
			Addr: "127.0.0.1:9653",
			TLSConfig: &tls.Config{
				RootCAs:      mldsaCAPool,
				Certificates: []tls.Certificate{ecdsaCert},
				ServerName:   "localhost",
			},
		})
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("expected ErrPurePQRequired for ECDSA client cert, got: %v", err)
		}
	})
}

func TestKVCoordBackendDispatchesZAPURL(t *testing.T) {
	_, caPool, serverCert, _, tlsDir := generateMLDSAPKI(t)
	srv := startMockKVZAPServer(t, serverCert, caPool, false, true)
	t.Setenv(envHanzoPQTLSDIR, tlsDir)

	for _, scheme := range []string{"zap://", "zap+pq://", "zap+purepq://"} {
		b, err := newZAPCoordBackend(scheme+srv.addr(), time.Second)
		if err != nil {
			t.Fatalf("newZAPCoordBackend(%s): %v", scheme, err)
		}
		defer b.Close()

		ok, err := b.Once(context.Background(), "dedup:"+scheme, time.Minute)
		if err != nil || !ok {
			t.Fatalf("Once(%s) = %v, %v; want true", scheme, ok, err)
		}
		ok2, err := b.Once(context.Background(), "dedup:"+scheme, time.Minute)
		if err != nil || ok2 {
			t.Fatalf("Once(%s) repeat = %v, %v; want false", scheme, ok2, err)
		}
	}
}
