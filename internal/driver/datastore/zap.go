// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanzo-ds/go/lib/column"
	"github.com/hanzo-ds/go/lib/driver"
	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"zap-proto.io/go/transport"
)

const (
	zapDSDefaultPort = "9996"
	zapDSDefaultDB   = "hanzo"

	envDSZAPTLSCert       = "DATASTORE_ZAP_TLS_CERT"
	envDSZAPTLSKey        = "DATASTORE_ZAP_TLS_KEY"
	envDSZAPTLSCA         = "DATASTORE_ZAP_TLS_CA"
	envDSZAPTLSServerName = "DATASTORE_ZAP_TLS_SERVER_NAME"

	envHanzoZAPTLSCert       = "HANZO_ZAP_TLS_CERT"
	envHanzoZAPTLSKey        = "HANZO_ZAP_TLS_KEY"
	envHanzoZAPTLSCA         = "HANZO_ZAP_TLS_CA"
	envHanzoZAPTLSServerName = "HANZO_ZAP_TLS_SERVER_NAME"
	envHanzoPQTLSDIR         = "HANZO_PQ_TLS_DIR"
)

// IsZAPURL reports whether raw names a Hanzo Datastore Pure-PQ ZAP endpoint
// (zap://, zap+pq://, or zap+purepq://). Non-ZAP endpoints (host:9000,
// clickhouse://, http://, https://) return false and stay on the existing
// native/HTTP driver for zero-downtime rollout.
func IsZAPURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(s, "zap://") ||
		strings.HasPrefix(s, "zap+pq://") ||
		strings.HasPrefix(s, "zap+purepq://") ||
		strings.HasPrefix(s, "zap+zt://") ||
		strings.HasPrefix(s, "zap+pq+zt://") ||
		strings.HasPrefix(s, "zap+purepq+zt://")
}

// ZAPOptions configures a Pure-PQ mTLS 1.3 Hanzo Datastore ZAP client (:9996).
// TLS is unconditionally pinned to Pure-PQ TLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA).
type ZAPOptions struct {
	Addr        string
	Auth        ZAPAuthCredentials
	TLSConfig   *tls.Config
	CertFile    string
	KeyFile     string
	CAFile      string
	ServerName  string
	DialTimeout time.Duration
	Lanes       int
}

// ParseZAPURL parses a zap://, zap+pq://, or zap+purepq:// URL into ZAPOptions.
func ParseZAPURL(rawURL string) (ZAPOptions, error) {
	s := strings.TrimSpace(rawURL)
	if !IsZAPURL(s) {
		return ZAPOptions{}, fmt.Errorf("datastore zap: unsupported scheme in %q", rawURL)
	}
	u, err := url.Parse(s)
	if err != nil {
		return ZAPOptions{}, fmt.Errorf("datastore zap: parse url: %w", err)
	}
	host := u.Hostname()
	if host == "" {
		return ZAPOptions{}, fmt.Errorf("datastore zap: missing host in %q", rawURL)
	}
	if svc, ok := cloudzt.ServiceName(s); ok && !cloudzt.IsHost(host) {
		host = svc + ".zt"
	}
	port := u.Port()
	if port == "" {
		port = zapDSDefaultPort
	}
	opts := ZAPOptions{
		Addr:        net.JoinHostPort(host, port),
		DialTimeout: 5 * time.Second,
	}
	if u.User != nil {
		opts.Auth.User = u.User.Username()
		opts.Auth.Password, _ = u.User.Password()
	}
	if db := strings.TrimPrefix(u.Path, "/"); db != "" {
		opts.Auth.Database = db
	}
	q := u.Query()
	if opts.Auth.User == "" {
		opts.Auth.User = strings.TrimSpace(q.Get("username"))
	}
	if opts.Auth.Password == "" {
		opts.Auth.Password = q.Get("password")
	}
	if tok := strings.TrimSpace(q.Get("token")); tok != "" {
		opts.Auth.Token = tok
	}
	if db := strings.TrimSpace(q.Get("database")); db != "" {
		opts.Auth.Database = db
	}
	if sn := strings.TrimSpace(q.Get("server_name")); sn != "" {
		opts.ServerName = sn
	}
	return opts, nil
}

func resolveDSZAPTLSEnv(opts *ZAPOptions) error {
	cert := opts.CertFile
	if cert == "" {
		cert = env.First(envDSZAPTLSCert)
	}
	key := opts.KeyFile
	if key == "" {
		key = env.First(envDSZAPTLSKey)
	}
	ca := opts.CAFile
	if ca == "" {
		ca = env.First(envDSZAPTLSCA)
	}
	sn := opts.ServerName
	if sn == "" {
		sn = env.First(envDSZAPTLSServerName)
	}
	resolved, err := cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{
		CertFile:   cert,
		KeyFile:    key,
		CAFile:     ca,
		ServerName: sn,
	})
	if err != nil {
		return fmt.Errorf("datastore zap: %w", err)
	}
	opts.CertFile = resolved.CertFile
	opts.KeyFile = resolved.KeyFile
	opts.CAFile = resolved.CAFile
	opts.ServerName = resolved.ServerName
	return nil
}

func buildDSPurePQTLS(opts ZAPOptions) (*tls.Config, error) {
	if err := resolveDSZAPTLSEnv(&opts); err != nil {
		return nil, err
	}
	base := opts.TLSConfig.Clone()
	if base == nil {
		base = &tls.Config{}
	}
	if opts.CAFile != "" && base.RootCAs == nil {
		pemBytes, err := os.ReadFile(opts.CAFile)
		if err != nil {
			return nil, fmt.Errorf("datastore zap: read CA %s: %w", opts.CAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("datastore zap: no valid certificates in CA %s", opts.CAFile)
		}
		base.RootCAs = pool
	}
	if opts.CertFile != "" && len(base.Certificates) == 0 {
		pair, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("datastore zap: load client keypair (%s, %s): %w", opts.CertFile, opts.KeyFile, err)
		}
		base.Certificates = []tls.Certificate{pair}
	}
	for i := range base.Certificates {
		cert := &base.Certificates[i]
		if len(cert.Certificate) > 0 {
			for j, der := range cert.Certificate {
				parsed, err := x509.ParseCertificate(der)
				if err != nil {
					return nil, fmt.Errorf("%w: datastore zap parse client cert[%d][%d]: %v", transport.ErrPurePQRequired, i, j, err)
				}
				if !transport.IsPQCert(parsed) {
					return nil, fmt.Errorf("%w: datastore zap client cert[%d][%d] uses %v/%v, want FIPS 204 ML-DSA",
						transport.ErrPurePQRequired, i, j, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
				}
			}
		} else if cert.Leaf != nil && !transport.IsPQCert(cert.Leaf) {
			return nil, fmt.Errorf("%w: datastore zap client cert[%d] uses %v/%v, want FIPS 204 ML-DSA",
				transport.ErrPurePQRequired, i, cert.Leaf.PublicKeyAlgorithm, cert.Leaf.SignatureAlgorithm)
		}
	}
	if base.ServerName == "" {
		if opts.ServerName != "" {
			base.ServerName = opts.ServerName
		} else if host, _, err := net.SplitHostPort(opts.Addr); err == nil && host != "" {
			if cloudzt.IsHost(host) && len(base.Certificates) > 0 {
				base.ServerName = cloudzt.MeshServerName(host, base.Certificates[0])
			} else {
				base.ServerName = host
			}
		}
	}
	// Unconditional Pure-PQ TLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA).
	return transport.PurePQTLSConfig(base), nil
}

// ---------------------------------------------------------------------------
// Single Pure-PQ mTLS 1.3 Cap'n Proto Two-Party RPC lane
// ---------------------------------------------------------------------------

type pendingResult struct {
	ret rpcReturn
	err error
}

type zapLane struct {
	conn         *tls.Conn
	tlsState     tls.ConnectionState
	bootstrapCap uint32

	writeMu sync.Mutex
	nextQID atomic.Uint32

	pendMu  sync.Mutex
	pending map[uint32]chan pendingResult

	closed   atomic.Bool
	closeErr atomic.Value // error
	done     chan struct{}
}

func dialZAPLane(ctx context.Context, addr string, tlsCfg *tls.Config, timeout time.Duration, auth ZAPAuthCredentials) (*zapLane, error) {
	var (
		raw net.Conn
		err error
	)
	if svc, ok := cloudzt.ServiceName(addr); ok {
		dialCtx := ctx
		var cancel context.CancelFunc
		if timeout > 0 {
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				dialCtx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
		}
		raw, err = ztDialFunc(dialCtx, svc)
	} else {
		dialer := &net.Dialer{Timeout: timeout}
		raw, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("datastore zap dial %s: %w", addr, err)
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	tc := tls.Client(raw, tlsCfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("datastore zap pure-pq handshake %s: %w", addr, err)
	}
	st := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("datastore zap pure-pq verify %s: %w", addr, err)
	}

	l := &zapLane{
		conn:     tc,
		tlsState: st,
		pending:  make(map[uint32]chan pendingResult),
		done:     make(chan struct{}),
	}
	go l.readLoop()

	// Bootstrap DB::Zap::Datastore capability.
	bootCap, err := l.bootstrap(ctx)
	if err != nil {
		_ = l.Close()
		return nil, err
	}
	l.bootstrapCap = bootCap

	// Bind session identity once per lane when credentials are supplied.
	if auth.User != "" || auth.Password != "" || auth.Token != "" {
		if _, err := l.authenticate(ctx, auth); err != nil {
			_ = l.Close()
			return nil, fmt.Errorf("datastore zap authenticate: %w", err)
		}
	}
	return l, nil
}

func (l *zapLane) isClosed() bool { return l.closed.Load() }

func (l *zapLane) fail(err error) {
	if err == nil {
		err = transport.ErrClosed
	}
	if l.closed.CompareAndSwap(false, true) {
		l.closeErr.Store(err)
		_ = l.conn.Close()
		l.pendMu.Lock()
		for id, ch := range l.pending {
			ch <- pendingResult{err: err}
			delete(l.pending, id)
		}
		l.pendMu.Unlock()
	}
}

func (l *zapLane) Close() error {
	l.fail(transport.ErrClosed)
	<-l.done
	return nil
}

func (l *zapLane) writeFrame(frame []byte) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if l.closed.Load() {
		return transport.ErrClosed
	}
	_, err := l.conn.Write(frame)
	return err
}

func (l *zapLane) readLoop() {
	defer close(l.done)
	br := bufio.NewReaderSize(l.conn, 64<<10)
	for {
		msg, err := readCapnpMessage(br)
		if err != nil {
			l.fail(err)
			return
		}
		which, ret, abortReason, err := decodeRPCMessage(msg)
		if err != nil {
			l.fail(err)
			return
		}
		switch which {
		case rpcMsgReturn:
			l.pendMu.Lock()
			ch := l.pending[ret.answerID]
			delete(l.pending, ret.answerID)
			l.pendMu.Unlock()
			if ch != nil {
				ch <- pendingResult{ret: ret}
			}
		case rpcMsgAbort:
			l.fail(fmt.Errorf("datastore zap abort: %s", abortReason))
			return
		}
	}
}

func (l *zapLane) sendQuestion(ctx context.Context, qid uint32, frame []byte, keepResultCaps bool) (rpcReturn, error) {
	if err := ctx.Err(); err != nil {
		return rpcReturn{}, err
	}
	ch := make(chan pendingResult, 1)
	l.pendMu.Lock()
	if l.closed.Load() {
		l.pendMu.Unlock()
		if v := l.closeErr.Load(); v != nil {
			return rpcReturn{}, v.(error)
		}
		return rpcReturn{}, transport.ErrClosed
	}
	l.pending[qid] = ch
	l.pendMu.Unlock()

	if err := l.writeFrame(frame); err != nil {
		l.pendMu.Lock()
		delete(l.pending, qid)
		l.pendMu.Unlock()
		l.fail(err)
		return rpcReturn{}, err
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return rpcReturn{}, res.err
		}
		if !res.ret.noFinishNeeded {
			_ = l.writeFrame(encodeFinishMessage(qid, !keepResultCaps))
		}
		if res.ret.which != rpcRetResults {
			return rpcReturn{}, fmt.Errorf("datastore zap: %s", res.ret.errText)
		}
		return res.ret, nil
	case <-ctx.Done():
		l.pendMu.Lock()
		delete(l.pending, qid)
		l.pendMu.Unlock()
		_ = l.writeFrame(encodeFinishMessage(qid, true))
		return rpcReturn{}, ctx.Err()
	}
}

func (l *zapLane) bootstrap(ctx context.Context) (uint32, error) {
	qid := l.nextQID.Add(1)
	ret, err := l.sendQuestion(ctx, qid, encodeBootstrapMessage(qid), true)
	if err != nil {
		return 0, fmt.Errorf("datastore zap bootstrap: %w", err)
	}
	capIdx, ok := ret.results.getCapIdx(0)
	if !ok {
		return 0, errors.New("datastore zap bootstrap: missing capability pointer")
	}
	return resolveExportedCapFromPayload(ret.results, capIdx)
}

func (l *zapLane) call(
	ctx context.Context,
	capID uint32,
	interfaceID uint64,
	methodID uint16,
	keepResultCaps bool,
	writeParams func(payload capnpStructBuilder),
) (rpcReturn, error) {
	qid := l.nextQID.Add(1)
	frame := encodeCallMessage(qid, capID, interfaceID, methodID, !keepResultCaps, writeParams)
	return l.sendQuestion(ctx, qid, frame, keepResultCaps)
}

func (l *zapLane) release(capID uint32) {
	if l == nil || l.closed.Load() {
		return
	}
	_ = l.writeFrame(encodeReleaseMessage(capID, 1))
}

func (l *zapLane) authenticate(ctx context.Context, auth ZAPAuthCredentials) (string, error) {
	ret, err := l.call(ctx, l.bootstrapCap, ifaceIDDatastore, methodDSAuthenticate, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 1)
		writeAuthCredentials(params.initStruct(0, 0, 4), auth)
	})
	if err != nil {
		return "", err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return "", errors.New("datastore zap authenticate: missing result struct")
	}
	if !res.bit(0) {
		return "", errors.New("datastore zap authenticate: authentication rejected")
	}
	return res.getText(0), nil
}

// ---------------------------------------------------------------------------
// Striped multi-lane Pure-PQ mTLS 1.3 ZAPClient
// ---------------------------------------------------------------------------

// ZAPClient is a concurrency-safe, multi-lane striped Pure-PQ mTLS 1.3 client
// for hanzoai/datastore's native ZapServer (:9996, datastore.zap).
type ZAPClient struct {
	addr        string
	auth        ZAPAuthCredentials
	tlsCfg      *tls.Config
	dialTimeout time.Duration

	mu     sync.Mutex
	lanes  []*zapLane
	rr     atomic.Uint64
	closed atomic.Bool
}

// OpenZAP parses a zap:// / zap+pq:// / zap+purepq:// URL and returns a
// Pure-PQ mTLS 1.3 Hanzo Datastore client.
func OpenZAP(rawURL string) (*ZAPClient, error) {
	opts, err := ParseZAPURL(rawURL)
	if err != nil {
		return nil, err
	}
	return NewZAPClient(opts)
}

// NewZAPClient constructs a multi-lane Pure-PQ mTLS 1.3 Hanzo Datastore ZAP client.
func NewZAPClient(opts ZAPOptions) (*ZAPClient, error) {
	if strings.TrimSpace(opts.Addr) == "" {
		return nil, errors.New("datastore zap: empty addr")
	}
	tlsCfg, err := buildDSPurePQTLS(opts)
	if err != nil {
		return nil, err
	}
	timeout := opts.DialTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	nLanes := opts.Lanes
	if nLanes <= 0 {
		nLanes = transport.DefaultLanes()
	}
	if opts.Auth.Database == "" {
		opts.Auth.Database = zapDSDefaultDB
	}
	return &ZAPClient{
		addr:        opts.Addr,
		auth:        opts.Auth,
		tlsCfg:      tlsCfg,
		dialTimeout: timeout,
		lanes:       make([]*zapLane, nLanes),
	}, nil
}

func (c *ZAPClient) acquireLane(ctx context.Context) (*zapLane, error) {
	if c.closed.Load() {
		return nil, transport.ErrClosed
	}
	idx := int(c.rr.Add(1)-1) % len(c.lanes)

	c.mu.Lock()
	if l := c.lanes[idx]; l != nil && !l.isClosed() {
		c.mu.Unlock()
		return l, nil
	}
	c.mu.Unlock()

	lane, err := dialZAPLane(ctx, c.addr, c.tlsCfg, c.dialTimeout, c.auth)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		_ = lane.Close()
		return nil, transport.ErrClosed
	}
	if existing := c.lanes[idx]; existing != nil && !existing.isClosed() {
		c.mu.Unlock()
		_ = lane.Close()
		return existing, nil
	}
	c.lanes[idx] = lane
	c.mu.Unlock()
	return lane, nil
}

// Close shuts down every Pure-PQ mTLS 1.3 lane.
func (c *ZAPClient) Close() error {
	if c == nil || !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	c.mu.Lock()
	lanes := c.lanes
	c.lanes = make([]*zapLane, len(lanes))
	c.mu.Unlock()
	for _, l := range lanes {
		if l != nil {
			_ = l.Close()
		}
	}
	return nil
}

// TLSState returns the verified Pure-PQ TLS 1.3 state of an active lane.
func (c *ZAPClient) TLSState() *tls.ConnectionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.lanes {
		if l != nil && !l.isClosed() {
			st := l.tlsState
			return &st
		}
	}
	return nil
}

// Authenticate verifies credentials against DB::Zap::Datastore.authenticate.
func (c *ZAPClient) Authenticate(ctx context.Context, auth ZAPAuthCredentials) (string, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return "", err
	}
	return lane.authenticate(ctx, auth)
}

// Ping verifies Datastore reachability over Pure-PQ mTLS 1.3 ZAP.
func (c *ZAPClient) Ping(ctx context.Context) error {
	_, err := c.ExecQuery(ctx, "SELECT 1", "TabSeparated")
	return err
}

// ExecQuery invokes DB::Zap::Datastore.execQuery and returns raw bytes in format.
func (c *ZAPClient) ExecQuery(ctx context.Context, sql, format string) ([]byte, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return nil, err
	}
	if format == "" {
		format = "JSON"
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSExecQuery, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 3)
		params.setText(0, sql)
		params.setText(1, format)
		if c.auth != (ZAPAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(2, 0, 4), c.auth)
		}
	})
	if err != nil {
		return nil, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, nil
	}
	return res.getData(0), nil
}

// Exec binds positional ? arguments safely and executes a DDL or DML statement.
func (c *ZAPClient) Exec(ctx context.Context, stmt string, args ...any) error {
	bound, err := bindDatastoreSQL(stmt, args)
	if err != nil {
		return err
	}
	_, err = c.ExecQuery(ctx, bound, "TabSeparated")
	return err
}

// Query binds positional ? arguments safely, runs SELECT in ClickHouse JSON
// format over Pure-PQ ZAP, and decodes each column into its native Go type.
func (c *ZAPClient) Query(ctx context.Context, sql string, args ...any) ([]map[string]any, error) {
	bound, err := bindDatastoreSQL(sql, args)
	if err != nil {
		return nil, err
	}
	raw, err := c.ExecQuery(ctx, bound, "JSON")
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	return decodeDatastoreJSONRows(raw)
}

// Insert invokes DB::Zap::Datastore.insert and returns the number of written rows.
func (c *ZAPClient) Insert(ctx context.Context, database, table, format string, rows []byte) (uint64, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return 0, err
	}
	if database == "" {
		database = c.auth.Database
	}
	if format == "" {
		format = "JSONEachRow"
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSInsert, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 5)
		params.setText(0, database)
		params.setText(1, table)
		params.setText(2, format)
		params.setData(3, rows)
		if c.auth != (ZAPAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(4, 0, 4), c.auth)
		}
	})
	if err != nil {
		return 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return 0, nil
	}
	return res.uint64(0), nil
}

// InsertRows encodes tabular rows as JSONEachRow and appends them via
// DB::Zap::Datastore.insert. table may be "db.table" or bare "table".
func (c *ZAPClient) InsertRows(ctx context.Context, table string, columns []string, rows [][]any) (uint64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	db, tbl := splitQualifiedTable(table, c.auth.Database)
	payload, err := encodeJSONEachRow(columns, rows)
	if err != nil {
		return 0, err
	}
	return c.Insert(ctx, db, tbl, "JSONEachRow", payload)
}

// InsertColumnarBatch invokes DB::Zap::Datastore.insertColumnarBatch.
func (c *ZAPClient) InsertColumnarBatch(ctx context.Context, batch ColumnarBatch) (uint64, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return 0, err
	}
	if batch.Database == "" {
		batch.Database = c.auth.Database
	}
	if batch.Auth == (ZAPAuthCredentials{}) {
		batch.Auth = c.auth
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSInsertColumnarBatch, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 1)
		writeColumnarBatch(params.initStruct(0, 1, 6), batch)
	})
	if err != nil {
		return 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return 0, nil
	}
	return res.uint64(0), nil
}

// ZAPInsertStream is an active DB::Zap::BatchInsertStream capability.
type ZAPInsertStream struct {
	lane   *zapLane
	capID  uint32
	closed atomic.Bool
}

// OpenInsertStream invokes DB::Zap::Datastore.openInsertStream.
func (c *ZAPClient) OpenInsertStream(ctx context.Context, database, table, format string) (*ZAPInsertStream, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return nil, err
	}
	if database == "" {
		database = c.auth.Database
	}
	if format == "" {
		format = "JSONEachRow"
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSOpenInsertStream, true, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 4)
		params.setText(0, database)
		params.setText(1, table)
		params.setText(2, format)
		if c.auth != (ZAPAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(3, 0, 4), c.auth)
		}
	})
	if err != nil {
		return nil, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, errors.New("datastore zap openInsertStream: missing result struct")
	}
	capIdx, ok := res.getCapIdx(0)
	if !ok {
		return nil, errors.New("datastore zap openInsertStream: missing stream capability")
	}
	exportID, err := resolveExportedCapFromPayload(ret.results, capIdx)
	if err != nil {
		return nil, err
	}
	return &ZAPInsertStream{lane: lane, capID: exportID}, nil
}

// PushBatch sends one ColumnarBatch over the open BatchInsertStream.
func (s *ZAPInsertStream) PushBatch(ctx context.Context, batch ColumnarBatch) (uint64, error) {
	if s.closed.Load() {
		return 0, transport.ErrClosed
	}
	ret, err := s.lane.call(ctx, s.capID, ifaceIDBatchInsertStream, methodInsertStreamPushBatch, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 1)
		writeColumnarBatch(params.initStruct(0, 1, 6), batch)
	})
	if err != nil {
		return 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return 0, nil
	}
	return res.uint64(0), nil
}

// Finish completes the BatchInsertStream and returns total written rows.
func (s *ZAPInsertStream) Finish(ctx context.Context) (uint64, error) {
	if s.closed.Load() {
		return 0, transport.ErrClosed
	}
	ret, err := s.lane.call(ctx, s.capID, ifaceIDBatchInsertStream, methodInsertStreamFinish, false, func(payload capnpStructBuilder) {
		payload.initStruct(0, 0, 0)
	})
	if err != nil {
		return 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return 0, nil
	}
	return res.uint64(0), nil
}

// Close releases the remote BatchInsertStream capability.
func (s *ZAPInsertStream) Close() error {
	if s != nil && s.closed.CompareAndSwap(false, true) {
		s.lane.release(s.capID)
	}
	return nil
}

// ZAPQueryStream is an active DB::Zap::QueryResultStream capability.
type ZAPQueryStream struct {
	lane   *zapLane
	capID  uint32
	closed atomic.Bool
}

// StreamQuery invokes DB::Zap::Datastore.streamQuery.
func (c *ZAPClient) StreamQuery(ctx context.Context, sql, format string) (*ZAPQueryStream, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return nil, err
	}
	if format == "" {
		format = "JSONEachRow"
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSStreamQuery, true, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 3)
		params.setText(0, sql)
		params.setText(1, format)
		if c.auth != (ZAPAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(2, 0, 4), c.auth)
		}
	})
	if err != nil {
		return nil, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, errors.New("datastore zap streamQuery: missing result struct")
	}
	capIdx, ok := res.getCapIdx(0)
	if !ok {
		return nil, errors.New("datastore zap streamQuery: missing stream capability")
	}
	exportID, err := resolveExportedCapFromPayload(ret.results, capIdx)
	if err != nil {
		return nil, err
	}
	return &ZAPQueryStream{lane: lane, capID: exportID}, nil
}

// NextChunk reads the next bounded chunk from QueryResultStream.
func (s *ZAPQueryStream) NextChunk(ctx context.Context, maxBytes uint32) (chunk []byte, done bool, rowsRead uint64, err error) {
	if s.closed.Load() {
		return nil, true, 0, transport.ErrClosed
	}
	if maxBytes == 0 {
		maxBytes = defaultQueryChunkBytes
	}
	ret, err := s.lane.call(ctx, s.capID, ifaceIDQueryResultStream, methodQueryStreamNextChunk, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 1, 0)
		// NextChunkParams.maxBytes has Cap'n Proto default 1048576 (XOR on wire).
		params.setUint32(0, maxBytes^defaultQueryChunkBytes)
	})
	if err != nil {
		return nil, false, 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, true, 0, nil
	}
	return res.getData(0), res.bit(0), res.uint64(8), nil
}

// Cancel cancels the server-side streaming query.
func (s *ZAPQueryStream) Cancel(ctx context.Context) error {
	if s.closed.Load() {
		return nil
	}
	_, err := s.lane.call(ctx, s.capID, ifaceIDQueryResultStream, methodQueryStreamCancel, false, func(payload capnpStructBuilder) {
		payload.initStruct(0, 0, 0)
	})
	return err
}

// Close releases the remote QueryResultStream capability.
func (s *ZAPQueryStream) Close() error {
	if s != nil && s.closed.CompareAndSwap(false, true) {
		s.lane.release(s.capID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// SQL binding, JSONEachRow encoding, and JSON typed row decoding
// ---------------------------------------------------------------------------

func splitQualifiedTable(table, defaultDB string) (db, tbl string) {
	table = strings.TrimSpace(table)
	if dot := strings.IndexByte(table, '.'); dot > 0 {
		return strings.Trim(table[:dot], "`"), strings.Trim(table[dot+1:], "`")
	}
	if defaultDB == "" {
		defaultDB = zapDSDefaultDB
	}
	return defaultDB, strings.Trim(table, "`")
}

func formatSQLLiteral(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "NULL", nil
	case string:
		return quoteSQLString(x), nil
	case []byte:
		return quoteSQLString(string(x)), nil
	case bool:
		if x {
			return "1", nil
		}
		return "0", nil
	case int:
		return strconv.Itoa(x), nil
	case int8:
		return strconv.FormatInt(int64(x), 10), nil
	case int16:
		return strconv.FormatInt(int64(x), 10), nil
	case int32:
		return strconv.FormatInt(int64(x), 10), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint8:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint16:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint32:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return "0", nil
		}
		return strconv.FormatFloat(float64(x), 'g', -1, 32), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "0", nil
		}
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	case time.Time:
		return quoteSQLString(x.UTC().Format("2006-01-02 15:04:05.000")), nil
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return "", fmt.Errorf("datastore zap: unsupported sql arg %T: %w", v, err)
		}
		return quoteSQLString(string(b)), nil
	}
}

func quoteSQLString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func bindDatastoreSQL(query string, args []any) (string, error) {
	if len(args) == 0 {
		return query, nil
	}
	var b strings.Builder
	b.Grow(len(query) + len(args)*16)
	argIdx := 0
	inSingle := false
	inBacktick := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if inSingle {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(query) {
				i++
				b.WriteByte(query[i])
			} else if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inBacktick {
			b.WriteByte(ch)
			if ch == '`' {
				inBacktick = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
			b.WriteByte(ch)
		case '`':
			inBacktick = true
			b.WriteByte(ch)
		case '?':
			if argIdx >= len(args) {
				return "", fmt.Errorf("datastore zap: placeholder #%d has no argument", argIdx+1)
			}
			lit, err := formatSQLLiteral(args[argIdx])
			if err != nil {
				return "", err
			}
			b.WriteString(lit)
			argIdx++
		default:
			b.WriteByte(ch)
		}
	}
	return b.String(), nil
}

func normalizeRowValue(v any) any {
	switch x := v.(type) {
	case time.Time:
		return x.UTC().Format("2006-01-02 15:04:05.000")
	default:
		return x
	}
}

func encodeJSONEachRow(columns []string, rows [][]any) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(len(rows) * 128)
	obj := make(map[string]any, len(columns))
	for rIdx, row := range rows {
		if len(row) != len(columns) {
			return nil, fmt.Errorf("datastore zap: row %d has %d values, want %d columns", rIdx, len(row), len(columns))
		}
		clear(obj)
		for i, col := range columns {
			obj[col] = normalizeRowValue(row[i])
		}
		line, err := json.Marshal(obj)
		if err != nil {
			return nil, fmt.Errorf("datastore zap: marshal row %d: %w", rIdx, err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func decodeDatastoreJSONRows(raw []byte) ([]map[string]any, error) {
	var resp struct {
		Meta []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"meta"`
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("datastore zap: decode JSON result: %w", err)
	}
	colTypes := make(map[string]string, len(resp.Meta))
	for _, m := range resp.Meta {
		colTypes[m.Name] = m.Type
	}
	out := make([]map[string]any, 0, len(resp.Data))
	for _, r := range resp.Data {
		row := make(map[string]any, len(r))
		for k, v := range r {
			row[k] = coerceDatastoreJSONValue(colTypes[k], v)
		}
		out = append(out, row)
	}
	return out, nil
}

func unwrapChType(t string) string {
	t = strings.TrimSpace(t)
	for {
		switch {
		case strings.HasPrefix(t, "Nullable(") && strings.HasSuffix(t, ")"):
			t = t[len("Nullable(") : len(t)-1]
		case strings.HasPrefix(t, "LowCardinality(") && strings.HasSuffix(t, ")"):
			t = t[len("LowCardinality(") : len(t)-1]
		default:
			return t
		}
	}
}

func coerceDatastoreJSONValue(chType string, raw json.RawMessage) any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	base := unwrapChType(chType)
	parseInt64 := func() (int64, bool) {
		var n int64
		if err := json.Unmarshal(trimmed, &n); err == nil {
			return n, true
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n, true
			}
		}
		return 0, false
	}
	parseUint64 := func() (uint64, bool) {
		var n uint64
		if err := json.Unmarshal(trimmed, &n); err == nil {
			return n, true
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			if n, err := strconv.ParseUint(s, 10, 64); err == nil {
				return n, true
			}
		}
		return 0, false
	}
	switch {
	case base == "UInt64":
		if n, ok := parseUint64(); ok {
			return n
		}
	case base == "UInt32":
		if n, ok := parseUint64(); ok {
			return uint32(n)
		}
	case base == "UInt16":
		if n, ok := parseUint64(); ok {
			return uint16(n)
		}
	case base == "UInt8":
		if n, ok := parseUint64(); ok {
			return uint8(n)
		}
	case base == "Int64":
		if n, ok := parseInt64(); ok {
			return n
		}
	case base == "Int32":
		if n, ok := parseInt64(); ok {
			return int32(n)
		}
	case base == "Int16":
		if n, ok := parseInt64(); ok {
			return int16(n)
		}
	case base == "Int8":
		if n, ok := parseInt64(); ok {
			return int8(n)
		}
	case base == "Float64":
		var f float64
		if err := json.Unmarshal(trimmed, &f); err == nil {
			return f
		}
	case base == "Float32":
		var f float64
		if err := json.Unmarshal(trimmed, &f); err == nil {
			return float32(f)
		}
	case strings.HasPrefix(base, "DateTime") || base == "Date" || base == "Date32":
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			for _, layout := range []string{
				"2006-01-02 15:04:05.999999999",
				"2006-01-02 15:04:05",
				time.RFC3339Nano,
				time.RFC3339,
				"2006-01-02",
			} {
				if t, err := time.Parse(layout, s); err == nil {
					return t.UTC()
				}
			}
		}
	case base == "String" || base == "UUID" || strings.HasPrefix(base, "FixedString"):
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	var generic any
	_ = json.Unmarshal(trimmed, &generic)
	return generic
}

// ---------------------------------------------------------------------------
// driver.Conn adapter (lets hanzo-ds/go callers like poaireceipt run over ZAP)
// ---------------------------------------------------------------------------

// DriverConn adapts ZAPClient to github.com/hanzo-ds/go/lib/driver.Conn so
// existing writers (e.g., o11y poaireceipt.Writer) speak Pure-PQ ZAP natively.
func (c *ZAPClient) DriverConn() driver.Conn {
	return &zapDriverConn{c: c}
}

type zapDriverConn struct {
	c *ZAPClient
}

var _ driver.Conn = (*zapDriverConn)(nil)

func (d *zapDriverConn) Contributors() []string { return []string{"hanzo-zap"} }
func (d *zapDriverConn) ServerVersion() (*driver.ServerVersion, error) {
	return &driver.ServerVersion{DisplayName: "hanzo-datastore-zap"}, nil
}
func (d *zapDriverConn) Ping(ctx context.Context) error { return d.c.Ping(ctx) }
func (d *zapDriverConn) Close() error                   { return d.c.Close() }
func (d *zapDriverConn) Stats() driver.Stats            { return driver.Stats{} }
func (d *zapDriverConn) Exec(ctx context.Context, query string, args ...any) error {
	return d.c.Exec(ctx, query, args...)
}
func (d *zapDriverConn) AsyncInsert(ctx context.Context, query string, _ bool, args ...any) error {
	return d.c.Exec(ctx, query, args...)
}
func (d *zapDriverConn) Select(context.Context, any, string, ...any) error {
	return errors.New("datastore zap driver.Conn: use ZAPClient.Query for SELECT")
}
func (d *zapDriverConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return nil, errors.New("datastore zap driver.Conn: use ZAPClient.Query for SELECT")
}
func (d *zapDriverConn) QueryRow(context.Context, string, ...any) driver.Row {
	return nil
}

func (d *zapDriverConn) PrepareBatch(ctx context.Context, query string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	table, cols, err := parseInsertIntoHeader(query)
	if err != nil {
		return nil, err
	}
	return &zapDriverBatch{
		ctx:     ctx,
		c:       d.c,
		table:   table,
		columns: cols,
	}, nil
}

func parseInsertIntoHeader(query string) (table string, cols []string, err error) {
	q := strings.TrimSpace(query)
	upper := strings.ToUpper(q)
	idx := strings.Index(upper, "INSERT INTO ")
	if idx < 0 {
		return "", nil, fmt.Errorf("datastore zap PrepareBatch: expected INSERT INTO, got %q", query)
	}
	rest := strings.TrimSpace(q[idx+len("INSERT INTO "):])
	openParen := strings.IndexByte(rest, '(')
	closeParen := strings.IndexByte(rest, ')')
	if openParen <= 0 || closeParen <= openParen {
		return "", nil, fmt.Errorf("datastore zap PrepareBatch: missing column list in %q", query)
	}
	table = strings.TrimSpace(rest[:openParen])
	for _, col := range strings.Split(rest[openParen+1:closeParen], ",") {
		c := strings.Trim(strings.TrimSpace(col), "`")
		if c != "" {
			cols = append(cols, c)
		}
	}
	if len(cols) == 0 {
		return "", nil, fmt.Errorf("datastore zap PrepareBatch: empty column list in %q", query)
	}
	return table, cols, nil
}

type zapDriverBatch struct {
	ctx     context.Context
	c       *ZAPClient
	table   string
	columns []string
	rows    [][]any
	sent    bool
	aborted bool
}

var _ driver.Batch = (*zapDriverBatch)(nil)

func (b *zapDriverBatch) Abort() error {
	b.aborted = true
	b.rows = nil
	return nil
}

func (b *zapDriverBatch) Append(v ...any) error {
	if b.sent || b.aborted {
		return errors.New("datastore zap batch already closed")
	}
	cp := make([]any, len(v))
	copy(cp, v)
	b.rows = append(b.rows, cp)
	return nil
}

func (b *zapDriverBatch) AppendStruct(v any) error {
	return errors.New("datastore zap batch: AppendStruct not supported")
}

func (b *zapDriverBatch) Column(int) driver.BatchColumn { return nil }
func (b *zapDriverBatch) Columns() []column.Interface   { return nil }
func (b *zapDriverBatch) Flush() error                  { return nil }
func (b *zapDriverBatch) IsSent() bool                  { return b.sent }
func (b *zapDriverBatch) Rows() int                     { return len(b.rows) }
func (b *zapDriverBatch) Close() error                  { return nil }

func (b *zapDriverBatch) Send() error {
	if b.sent || b.aborted {
		return nil
	}
	b.sent = true
	if len(b.rows) == 0 {
		return nil
	}
	_, err := b.c.InsertRows(b.ctx, b.table, b.columns, b.rows)
	return err
}
