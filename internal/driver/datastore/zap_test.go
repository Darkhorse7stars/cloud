// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/audit"
	"zap-proto.io/go/transport"
)

func generateDSMLDSAPKI(t *testing.T) (caPool *x509.CertPool, serverCert, clientCert tls.Certificate, dir string) {
	t.Helper()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-ds-pq-ca"},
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
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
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
			DNSNames:     []string{"localhost", "datastore.hanzo.svc"},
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
	serverCert, _, _ = issue(2, "datastore.hanzo.svc", x509.ExtKeyUsageServerAuth)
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
	return caPool, serverCert, clientCert, dir
}

func generateDSECDSACert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(11),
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
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: parsed}, pool
}

// mockDatastoreZAPServer implements the EXACT Cap'n Proto v2 Two-Party RPC wire
// protocol of hanzoai/datastore/src/Server/ZapServer.cpp (datastore.zap) over
// Pure-PQ mTLS 1.3 (transport.WrapPurePQListener).
type mockDatastoreZAPServer struct {
	ln           net.Listener
	expectedUser string
	expectedPass string

	mu            sync.Mutex
	insertedRows  map[string][]map[string]any
	columnarCount uint64
	ddls          []string
	releasedCaps  []uint32
	totalInserts  atomic.Uint64
	totalQueries  atomic.Uint64
}

type mockInsertStreamState struct {
	database string
	table    string
	format   string
	written  uint64
}

type mockQueryStreamState struct {
	chunks   [][]byte
	idx      int
	rowsRead uint64
	canceled bool
}

func startMockDatastoreZAPServer(t *testing.T, serverCert tls.Certificate, clientCAs *x509.CertPool, user, pass string) *mockDatastoreZAPServer {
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
	s := &mockDatastoreZAPServer{
		ln:           pqLn,
		expectedUser: user,
		expectedPass: pass,
		insertedRows: map[string][]map[string]any{},
	}
	go s.serve()
	t.Cleanup(func() { _ = pqLn.Close() })
	return s
}

func (s *mockDatastoreZAPServer) addr() string { return s.ln.Addr().String() }

func (s *mockDatastoreZAPServer) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(c)
	}
}

func (s *mockDatastoreZAPServer) handleConn(conn net.Conn) {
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

	br := bufio.NewReaderSize(tc, 64<<10)
	var writeMu sync.Mutex
	writeFrame := func(frame []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err := tc.Write(frame)
		return err
	}

	const bootstrapExportID uint32 = 1
	var nextExportID atomic.Uint32
	nextExportID.Store(bootstrapExportID)

	var capMu sync.Mutex
	insertStreams := map[uint32]*mockInsertStreamState{}
	queryStreams := map[uint32]*mockQueryStreamState{}
	var sessionUser string

	for {
		msg, err := readCapnpMessage(br)
		if err != nil {
			return
		}
		root, ok := msg.rootStruct()
		if !ok {
			return
		}
		switch root.uint16(0) {
		case rpcMsgBootstrap:
			bs, _ := root.getStruct(0)
			qid := bs.uint32(0)
			_ = writeFrame(encodeReturnCap(qid, bootstrapExportID))

		case rpcMsgFinish:
			// Client finished consuming answer.

		case rpcMsgRelease:
			rel, _ := root.getStruct(0)
			id := rel.uint32(0)
			capMu.Lock()
			delete(insertStreams, id)
			delete(queryStreams, id)
			capMu.Unlock()
			s.mu.Lock()
			s.releasedCaps = append(s.releasedCaps, id)
			s.mu.Unlock()

		case rpcMsgCall:
			call, ok := root.getStruct(0)
			if !ok {
				return
			}
			qid := call.uint32(0)
			methodID := call.uint16(4)
			ifaceID := call.uint64(8)
			target, _ := call.getStruct(0)
			targetCap := target.uint32(0)
			payload, _ := call.getStruct(1)
			params, _ := payload.getStruct(0)

			checkAuth := func(authStruct capnpStructReader, hasAuth bool) error {
				if s.expectedUser == "" {
					return nil
				}
				u := sessionUser
				p := ""
				if hasAuth {
					if au := authStruct.getText(0); au != "" {
						u = au
					}
					p = authStruct.getText(1)
				}
				if u == s.expectedUser && (p == s.expectedPass || sessionUser == s.expectedUser) {
					return nil
				}
				return errors.New("AUTHENTICATION_FAILED: invalid credentials")
			}

			switch ifaceID {
			case ifaceIDDatastore:
				if targetCap != bootstrapExportID {
					_ = writeFrame(encodeReturnException(qid, "unknown bootstrap capability"))
					continue
				}
				switch methodID {
				case methodDSAuthenticate:
					auth, hasAuth := params.getStruct(0)
					if err := checkAuth(auth, hasAuth); err != nil {
						_ = writeFrame(encodeReturnException(qid, err.Error()))
						continue
					}
					u := auth.getText(0)
					if u == "" {
						u = "mtls-client"
					}
					sessionUser = u
					_ = writeFrame(encodeReturnResults(qid, func(p capnpStructBuilder) {
						res := p.initStruct(0, 1, 1)
						res.setBit(0, true)
						res.setText(0, u)
					}))

				case methodDSInsert:
					db := params.getText(0)
					tbl := params.getText(1)
					rowsData := params.getData(3)
					auth, hasAuth := params.getStruct(4)
					if err := checkAuth(auth, hasAuth); err != nil {
						_ = writeFrame(encodeReturnException(qid, err.Error()))
						continue
					}
					key := db + "." + tbl
					var written uint64
					for _, line := range bytes.Split(bytes.TrimSpace(rowsData), []byte("\n")) {
						line = bytes.TrimSpace(line)
						if len(line) == 0 {
							continue
						}
						var row map[string]any
						if err := json.Unmarshal(line, &row); err == nil {
							s.mu.Lock()
							s.insertedRows[key] = append(s.insertedRows[key], row)
							s.mu.Unlock()
							written++
						}
					}
					s.totalInserts.Add(written)
					_ = writeFrame(encodeReturnResults(qid, func(p capnpStructBuilder) {
						res := p.initStruct(0, 1, 0)
						res.setUint64(0, written)
					}))

				case methodDSInsertColumnarBatch:
					batch, _ := params.getStruct(0)
					auth, hasAuth := batch.getStruct(5)
					if err := checkAuth(auth, hasAuth); err != nil {
						_ = writeFrame(encodeReturnException(qid, err.Error()))
						continue
					}
					rowCount := batch.uint64(0)
					cols := batch.getStructList(3)
					if rowCount == 0 && len(cols) > 0 {
						rowCount = uint64(len(cols))
					}
					s.mu.Lock()
					s.columnarCount += rowCount
					s.mu.Unlock()
					s.totalInserts.Add(rowCount)
					_ = writeFrame(encodeReturnResults(qid, func(p capnpStructBuilder) {
						res := p.initStruct(0, 1, 0)
						res.setUint64(0, rowCount)
					}))

				case methodDSExecQuery:
					sqlText := params.getText(0)
					format := params.getText(1)
					auth, hasAuth := params.getStruct(2)
					if err := checkAuth(auth, hasAuth); err != nil {
						_ = writeFrame(encodeReturnException(qid, err.Error()))
						continue
					}
					s.totalQueries.Add(1)
					out := s.execMockSQL(sqlText, format)
					_ = writeFrame(encodeReturnResults(qid, func(p capnpStructBuilder) {
						res := p.initStruct(0, 0, 1)
						res.setData(0, out)
					}))

				case methodDSOpenInsertStream:
					db := params.getText(0)
					tbl := params.getText(1)
					format := params.getText(2)
					auth, hasAuth := params.getStruct(3)
					if err := checkAuth(auth, hasAuth); err != nil {
						_ = writeFrame(encodeReturnException(qid, err.Error()))
						continue
					}
					expID := nextExportID.Add(1)
					capMu.Lock()
					insertStreams[expID] = &mockInsertStreamState{database: db, table: tbl, format: format}
					capMu.Unlock()
					_ = writeFrame(encodeReturnStreamStructCap(qid, expID))

				case methodDSStreamQuery:
					sqlText := params.getText(0)
					auth, hasAuth := params.getStruct(2)
					if err := checkAuth(auth, hasAuth); err != nil {
						_ = writeFrame(encodeReturnException(qid, err.Error()))
						continue
					}
					s.totalQueries.Add(1)
					expID := nextExportID.Add(1)
					capMu.Lock()
					queryStreams[expID] = &mockQueryStreamState{
						chunks: [][]byte{
							[]byte(fmt.Sprintf(`{"sql":%q,"part":1}`+"\n", sqlText)),
							[]byte(fmt.Sprintf(`{"sql":%q,"part":2}`+"\n", sqlText)),
						},
					}
					capMu.Unlock()
					_ = writeFrame(encodeReturnStreamStructCap(qid, expID))

				default:
					_ = writeFrame(encodeReturnException(qid, fmt.Sprintf("unknown Datastore method %d", methodID)))
				}

			case ifaceIDBatchInsertStream:
				capMu.Lock()
				st := insertStreams[targetCap]
				capMu.Unlock()
				if st == nil {
					_ = writeFrame(encodeReturnException(qid, "unknown BatchInsertStream"))
					continue
				}
				switch methodID {
				case methodInsertStreamPushBatch:
					batch, _ := params.getStruct(0)
					rows := batch.uint64(0)
					if rows == 0 {
						for _, line := range bytes.Split(bytes.TrimSpace(batch.getData(4)), []byte("\n")) {
							if len(bytes.TrimSpace(line)) > 0 {
								rows++
							}
						}
					}
					st.written += rows
					s.totalInserts.Add(rows)
					_ = writeFrame(encodeReturnResults(qid, func(p capnpStructBuilder) {
						res := p.initStruct(0, 1, 0)
						res.setUint64(0, rows)
					}))
				case methodInsertStreamFinish:
					total := st.written
					_ = writeFrame(encodeReturnResults(qid, func(p capnpStructBuilder) {
						res := p.initStruct(0, 1, 0)
						res.setUint64(0, total)
					}))
				}

			case ifaceIDQueryResultStream:
				capMu.Lock()
				qs := queryStreams[targetCap]
				capMu.Unlock()
				if qs == nil {
					_ = writeFrame(encodeReturnException(qid, "unknown QueryResultStream"))
					continue
				}
				switch methodID {
				case methodQueryStreamNextChunk:
					var chunk []byte
					var done bool
					if qs.canceled || qs.idx >= len(qs.chunks) {
						done = true
					} else {
						chunk = qs.chunks[qs.idx]
						qs.idx++
						qs.rowsRead++
						done = qs.idx >= len(qs.chunks)
					}
					rowsRead := qs.rowsRead
					_ = writeFrame(encodeReturnResults(qid, func(p capnpStructBuilder) {
						res := p.initStruct(0, 2, 1)
						res.setBit(0, done)
						res.setUint64(8, rowsRead)
						res.setData(0, chunk)
					}))
				case methodQueryStreamCancel:
					qs.canceled = true
					_ = writeFrame(encodeReturnResults(qid, func(p capnpStructBuilder) {
						p.initStruct(0, 0, 0)
					}))
				}

			default:
				_ = writeFrame(encodeReturnException(qid, fmt.Sprintf("unknown interface 0x%x", ifaceID)))
			}
		}
	}
}

func (s *mockDatastoreZAPServer) execMockSQL(sqlText, format string) []byte {
	trimmed := strings.TrimSpace(sqlText)
	upper := strings.ToUpper(trimmed)
	if upper == "SELECT 1" {
		if format == "JSON" {
			return []byte(`{"meta":[{"name":"1","type":"UInt8"}],"data":[{"1":1}]}`)
		}
		return []byte("1\n")
	}
	if strings.HasPrefix(upper, "CREATE ") || strings.HasPrefix(upper, "ALTER ") {
		s.mu.Lock()
		s.ddls = append(s.ddls, trimmed)
		s.mu.Unlock()
		return nil
	}
	if format == "JSON" {
		s.mu.Lock()
		count := uint64(0)
		for _, rows := range s.insertedRows {
			count += uint64(len(rows))
		}
		s.mu.Unlock()
		resp := map[string]any{
			"meta": []map[string]string{
				{"name": "org", "type": "LowCardinality(String)"},
				{"name": "total_rows", "type": "UInt64"},
				{"name": "score", "type": "Float64"},
				{"name": "ts", "type": "DateTime64(3, 'UTC')"},
				{"name": "sql_echo", "type": "String"},
			},
			"data": []map[string]any{
				{
					"org":        "hanzo",
					"total_rows": fmt.Sprintf("%d", count),
					"score":      99.5,
					"ts":         "2026-12-19 20:00:00.123",
					"sql_echo":   trimmed,
				},
			},
		}
		b, _ := json.Marshal(resp)
		return b
	}
	return []byte("ok\n")
}

func encodeReturnCap(answerID, exportID uint32) []byte {
	b := newCapnpBuilder(16)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	payload.setCapPtr(0, 0)
	caps := payload.initStructList(1, 1, 1, 1)
	caps[0].setUint16(0, rpcCapSenderHosted)
	caps[0].setUint32(4, exportID)
	return b.marshalFramed()
}

func encodeReturnStreamStructCap(answerID, exportID uint32) []byte {
	b := newCapnpBuilder(16)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	resStruct := payload.initStruct(0, 0, 1)
	resStruct.setCapPtr(0, 0)
	caps := payload.initStructList(1, 1, 1, 1)
	caps[0].setUint16(0, rpcCapSenderHosted)
	caps[0].setUint32(4, exportID)
	return b.marshalFramed()
}

func encodeReturnResults(answerID uint32, writePayload func(p capnpStructBuilder)) []byte {
	b := newCapnpBuilder(32)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	writePayload(payload)
	return b.marshalFramed()
}

func encodeReturnException(answerID uint32, reason string) []byte {
	b := newCapnpBuilder(16)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetException)
	ex := ret.initStruct(0, 1, 3)
	ex.setText(0, reason)
	return b.marshalFramed()
}

func TestDatastoreZAPPurePQRoundTrip(t *testing.T) {
	caPool, serverCert, _, tlsDir := generateDSMLDSAPKI(t)
	srv := startMockDatastoreZAPServer(t, serverCert, caPool, "cloud", "pq-secret")

	t.Setenv(envHanzoPQTLSDIR, tlsDir)
	cli, err := OpenZAP("zap+pq://cloud:pq-secret@" + srv.addr() + "/hanzo")
	if err != nil {
		t.Fatalf("OpenZAP: %v", err)
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Ping + Pure-PQ mTLS 1.3 verification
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

	// 2. Insert batch via InsertRows (JSONEachRow)
	n, err := cli.InsertRows(ctx, "event.span", []string{"org", "trace_id", "duration", "time"}, [][]any{
		{"hanzo", "trace-1", int64(42), time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)},
		{"hanzo", "trace-2", int64(84), time.Date(2026, 12, 19, 20, 0, 1, 0, time.UTC)},
	})
	if err != nil || n != 2 {
		t.Fatalf("InsertRows = %d, %v; want 2", n, err)
	}

	// 3. InsertColumnarBatch
	cn, err := cli.InsertColumnarBatch(ctx, ColumnarBatch{
		Database: "event",
		Table:    "metric",
		Format:   "Native",
		RowCount: 5,
		Columns: []ColumnChunk{
			{Name: "name", Type: "String", Data: []byte("cpu_usage")},
			{Name: "val", Type: "Float64", Data: []byte{1, 2, 3, 4, 5, 6, 7, 8}},
		},
	})
	if err != nil || cn != 5 {
		t.Fatalf("InsertColumnarBatch = %d, %v; want 5", cn, err)
	}

	// 4. SELECT Query with positional ? parameter binding & typed column decoding
	rows, err := cli.Query(ctx, "SELECT org, total_rows, score, ts FROM hanzo.metrics WHERE org = ? AND seq >= ?", "hanzo's", uint64(1))
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("Query rows = %d, want 1", len(rows))
	}
	if rows[0]["org"] != "hanzo" {
		t.Fatalf("org = %#v, want hanzo", rows[0]["org"])
	}
	if got, ok := rows[0]["total_rows"].(uint64); !ok || got != 2 {
		t.Fatalf("total_rows = %#v (%T), want uint64(2)", rows[0]["total_rows"], rows[0]["total_rows"])
	}
	if got, ok := rows[0]["score"].(float64); !ok || got != 99.5 {
		t.Fatalf("score = %#v (%T), want float64(99.5)", rows[0]["score"], rows[0]["score"])
	}
	if ts, ok := rows[0]["ts"].(time.Time); !ok || ts.Year() != 2026 {
		t.Fatalf("ts = %#v (%T), want 2026 time.Time", rows[0]["ts"], rows[0]["ts"])
	}
	sqlEcho, _ := rows[0]["sql_echo"].(string)
	if !strings.Contains(sqlEcho, `'hanzo\'s'`) || !strings.Contains(sqlEcho, "seq >= 1") {
		t.Fatalf("unexpected bound SQL: %s", sqlEcho)
	}

	// 5. Streaming BatchInsertStream (openInsertStream -> pushBatch x2 -> finish -> release)
	insStream, err := cli.OpenInsertStream(ctx, "event", "log", "JSONEachRow")
	if err != nil {
		t.Fatalf("OpenInsertStream: %v", err)
	}
	if w, err := insStream.PushBatch(ctx, ColumnarBatch{RowCount: 3}); err != nil || w != 3 {
		t.Fatalf("PushBatch #1 = %d, %v; want 3", w, err)
	}
	if w, err := insStream.PushBatch(ctx, ColumnarBatch{RowCount: 4}); err != nil || w != 4 {
		t.Fatalf("PushBatch #2 = %d, %v; want 4", w, err)
	}
	if total, err := insStream.Finish(ctx); err != nil || total != 7 {
		t.Fatalf("Finish = %d, %v; want 7", total, err)
	}
	_ = insStream.Close()

	// 6. Streaming QueryResultStream (streamQuery -> nextChunk x2 -> done -> release)
	qStream, err := cli.StreamQuery(ctx, "SELECT * FROM event.span", "JSONEachRow")
	if err != nil {
		t.Fatalf("StreamQuery: %v", err)
	}
	var chunks [][]byte
	for {
		chunk, done, _, err := qStream.NextChunk(ctx, 64*1024)
		if err != nil {
			t.Fatalf("NextChunk: %v", err)
		}
		if len(chunk) > 0 {
			chunks = append(chunks, chunk)
		}
		if done {
			break
		}
	}
	if len(chunks) != 2 {
		t.Fatalf("StreamQuery chunks = %d, want 2", len(chunks))
	}
	_ = qStream.Close()
}

func TestDatastoreZAPAuditMirrorEndToEnd(t *testing.T) {
	caPool, serverCert, _, tlsDir := generateDSMLDSAPKI(t)
	srv := startMockDatastoreZAPServer(t, serverCert, caPool, "audit", "audit-pw")

	t.Setenv(envHanzoPQTLSDIR, tlsDir)
	t.Setenv("CLOUD_AUDIT_DATASTORE_ADDR", "zap+pq://"+srv.addr())
	t.Setenv("CLOUD_AUDIT_DATASTORE_DB", "hanzo")
	t.Setenv("CLOUD_AUDIT_DATASTORE_TABLE", "audit_log")
	t.Setenv("CLOUD_AUDIT_DATASTORE_USER", "audit")
	t.Setenv("CLOUD_AUDIT_DATASTORE_PASSWORD", "audit-pw")

	m, err := New(nil)
	if err != nil {
		t.Fatalf("audit mirror New(zap+pq): %v", err)
	}
	for i := uint64(1); i <= 4; i++ {
		if err := m.Append(context.Background(), audit.Record{
			Seq:    i,
			Time:   time.Now().UTC(),
			Action: "kv.write",
		}); err != nil {
			t.Fatalf("Append(%d): %v", i, err)
		}
	}
	if cpSink, ok := m.(audit.CheckpointSink); ok {
		if err := cpSink.Checkpoint(context.Background(), audit.Checkpoint{
			Time:  time.Now().UTC(),
			Count: 4,
			Head:  "abc123",
		}); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
	}
	if closer, ok := m.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if got := len(srv.insertedRows["hanzo.audit_log"]); got != 4 {
		t.Fatalf("audit_log rows = %d, want 4", got)
	}
	if got := len(srv.insertedRows["hanzo.audit_log_checkpoints"]); got != 1 {
		t.Fatalf("audit_log_checkpoints rows = %d, want 1", got)
	}
}

func TestDatastoreZAPConcurrencyRace(t *testing.T) {
	caPool, serverCert, clientCert, _ := generateDSMLDSAPKI(t)
	srv := startMockDatastoreZAPServer(t, serverCert, caPool, "", "")

	cli, err := NewZAPClient(ZAPOptions{
		Addr: srv.addr(),
		TLSConfig: &tls.Config{
			RootCAs:      caPool,
			Certificates: []tls.Certificate{clientCert},
			ServerName:   "localhost",
		},
		Lanes: 4,
	})
	if err != nil {
		t.Fatalf("NewZAPClient: %v", err)
	}
	defer cli.Close()

	const workers = 24
	const iters = 15
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			for i := range iters {
				if _, err := cli.InsertRows(ctx, "event.span", []string{"worker", "iter"}, [][]any{{id, i}}); err != nil {
					errs <- err
					return
				}
				if _, err := cli.Query(ctx, "SELECT 1"); err != nil {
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
	if got, want := srv.totalInserts.Load(), uint64(workers*iters); got != want {
		t.Fatalf("totalInserts = %d, want %d", got, want)
	}
}

func TestDatastoreZAPRejectsClassicalAndPlaintextDowngrade(t *testing.T) {
	mldsaCAPool, mldsaServerCert, mldsaClientCert, _ := generateDSMLDSAPKI(t)
	ecdsaCert, ecdsaPool := generateDSECDSACert(t)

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
			DialTimeout: time.Second,
			Lanes:       1,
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
			DialTimeout: time.Second,
			Lanes:       1,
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
			DialTimeout: time.Second,
			Lanes:       1,
		})
		if err != nil {
			t.Fatalf("NewZAPClient: %v", err)
		}
		defer cli.Close()

		if err := cli.Ping(context.Background()); err == nil {
			t.Fatalf("expected Pure-PQ client to reject hybrid X25519MLKEM768 server")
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
					_, _ = nc.Write([]byte("PLAIN"))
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
			DialTimeout: time.Second,
			Lanes:       1,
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
			Addr: "127.0.0.1:9996",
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
