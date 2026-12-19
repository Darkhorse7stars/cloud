// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kv

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk/coord"
	"zap-proto.io/go/transport"
)

// Exact wire constants matching hanzoai/kv/modules/zap/zap_protocol.h.
const (
	zapKVMagic       = "ZAP\x00"
	zapKVVersion     = uint16(1)
	zapKVHeaderSize  = 16
	zapKVRootFixed   = 20 // root struct: [0..3] reserved, [4..11] path ptr, [12..19] body ptr
	zapKVMsgType     = uint16(301)
	zapKVFieldPath   = 4
	zapKVFieldBody   = 12
	zapKVRespStatus  = 0
	zapKVRespBody    = 4
	zapKVDefaultPort = "9653"
	zapKVMaxFrame    = 16 << 20 // 16 MiB bound on a single KV ZAP frame

	envKVZAPTLSCert       = "KV_ZAP_TLS_CERT"
	envKVZAPTLSKey        = "KV_ZAP_TLS_KEY"
	envKVZAPTLSCA         = "KV_ZAP_TLS_CA"
	envKVZAPTLSServerName = "KV_ZAP_TLS_SERVER_NAME"

	envHanzoZAPTLSCert       = "HANZO_ZAP_TLS_CERT"
	envHanzoZAPTLSKey        = "HANZO_ZAP_TLS_KEY"
	envHanzoZAPTLSCA         = "HANZO_ZAP_TLS_CA"
	envHanzoZAPTLSServerName = "HANZO_ZAP_TLS_SERVER_NAME"
	envHanzoPQTLSDIR         = "HANZO_PQ_TLS_DIR"
)

// ErrNotFound is returned by ZAPClient.Get / HGet when the key or field does
// not exist on the Hanzo KV server (ZAP status 404).
var ErrNotFound = errors.New("kv zap: not found")

// ZAPServerError is a structured application-level error returned by Hanzo KV's
// ZAP module (status != 200). Because the server answered, circuit breakers keep
// closed on this error.
type ZAPServerError struct {
	Status  uint32
	Message string
}

func (e *ZAPServerError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("kv zap: status %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("kv zap: status %d", e.Status)
}

// IsZAPURL reports whether raw names a Hanzo KV Pure-PQ ZAP endpoint
// (zap://, zap+pq://, or zap+purepq://). Non-ZAP URLs (redis://, rediss://,
// kv://, kvs://) return false and stay on the RESP driver for safe rollout.
func IsZAPURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(s, "zap://") ||
		strings.HasPrefix(s, "zap+pq://") ||
		strings.HasPrefix(s, "zap+purepq://")
}

// ZAPOptions configures a Pure-PQ mTLS 1.3 Hanzo KV ZAP client.
// TLS is unconditionally pinned to Pure-PQ TLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA).
type ZAPOptions struct {
	Addr       string
	Username   string
	Password   string
	DB         int
	TLSConfig  *tls.Config
	CertFile   string
	KeyFile    string
	CAFile     string
	ServerName string
	Timeout    time.Duration
	MaxIdle    int
}

// ParseZAPURL parses a zap://, zap+pq://, or zap+purepq:// URL into ZAPOptions.
func ParseZAPURL(rawURL string) (ZAPOptions, error) {
	s := strings.TrimSpace(rawURL)
	if !IsZAPURL(s) {
		return ZAPOptions{}, fmt.Errorf("kv zap: unsupported scheme in %q", rawURL)
	}
	u, err := url.Parse(s)
	if err != nil {
		return ZAPOptions{}, fmt.Errorf("kv zap: parse url: %w", err)
	}
	host := u.Hostname()
	if host == "" {
		return ZAPOptions{}, fmt.Errorf("kv zap: missing host in %q", rawURL)
	}
	port := u.Port()
	if port == "" {
		port = zapKVDefaultPort
	}
	opts := ZAPOptions{
		Addr:    net.JoinHostPort(host, port),
		Timeout: 1500 * time.Millisecond,
	}
	if u.User != nil {
		opts.Username = u.User.Username()
		opts.Password, _ = u.User.Password()
	}
	if p := strings.TrimPrefix(u.Path, "/"); p != "" {
		db, err := strconv.Atoi(p)
		if err != nil || db < 0 {
			return ZAPOptions{}, fmt.Errorf("kv zap: invalid db %q", p)
		}
		opts.DB = db
	}
	if sn := strings.TrimSpace(u.Query().Get("server_name")); sn != "" {
		opts.ServerName = sn
	}
	return opts, nil
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func resolveKVZAPTLSEnv(opts *ZAPOptions) error {
	if opts.CertFile == "" {
		opts.CertFile = firstEnv(envKVZAPTLSCert, envHanzoZAPTLSCert)
	}
	if opts.KeyFile == "" {
		opts.KeyFile = firstEnv(envKVZAPTLSKey, envHanzoZAPTLSKey)
	}
	if opts.CAFile == "" {
		opts.CAFile = firstEnv(envKVZAPTLSCA, envHanzoZAPTLSCA)
	}
	if opts.ServerName == "" {
		opts.ServerName = firstEnv(envKVZAPTLSServerName, envHanzoZAPTLSServerName)
	}
	if dir := strings.TrimSpace(os.Getenv(envHanzoPQTLSDIR)); dir != "" {
		if opts.CAFile == "" {
			p := filepath.Join(dir, "ca.crt")
			if _, err := os.Stat(p); err == nil {
				opts.CAFile = p
			}
		}
		if opts.CertFile == "" && opts.KeyFile == "" {
			c := filepath.Join(dir, "tls.crt")
			k := filepath.Join(dir, "tls.key")
			if _, cErr := os.Stat(c); cErr == nil {
				if _, kErr := os.Stat(k); kErr == nil {
					opts.CertFile, opts.KeyFile = c, k
				}
			}
		}
	}
	if (opts.CertFile == "") != (opts.KeyFile == "") {
		return fmt.Errorf("kv zap: partial client keypair config (cert=%t key=%t)", opts.CertFile != "", opts.KeyFile != "")
	}
	return nil
}

func buildPurePQClientTLS(opts ZAPOptions) (*tls.Config, error) {
	if err := resolveKVZAPTLSEnv(&opts); err != nil {
		return nil, err
	}
	base := opts.TLSConfig.Clone()
	if base == nil {
		base = &tls.Config{}
	}
	if opts.CAFile != "" && base.RootCAs == nil {
		pemBytes, err := os.ReadFile(opts.CAFile)
		if err != nil {
			return nil, fmt.Errorf("kv zap: read CA %s: %w", opts.CAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("kv zap: no valid certificates in CA %s", opts.CAFile)
		}
		base.RootCAs = pool
	}
	if opts.CertFile != "" && len(base.Certificates) == 0 {
		pair, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("kv zap: load client keypair (%s, %s): %w", opts.CertFile, opts.KeyFile, err)
		}
		base.Certificates = []tls.Certificate{pair}
	}
	// Fail-closed: validate every configured client certificate is FIPS 204 ML-DSA.
	for i := range base.Certificates {
		cert := &base.Certificates[i]
		if len(cert.Certificate) > 0 {
			for j, der := range cert.Certificate {
				parsed, err := x509.ParseCertificate(der)
				if err != nil {
					return nil, fmt.Errorf("%w: kv zap parse client cert[%d][%d]: %v", transport.ErrPurePQRequired, i, j, err)
				}
				if !transport.IsPQCert(parsed) {
					return nil, fmt.Errorf("%w: kv zap client cert[%d][%d] uses %v/%v, want FIPS 204 ML-DSA",
						transport.ErrPurePQRequired, i, j, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
				}
			}
		} else if cert.Leaf != nil && !transport.IsPQCert(cert.Leaf) {
			return nil, fmt.Errorf("%w: kv zap client cert[%d] uses %v/%v, want FIPS 204 ML-DSA",
				transport.ErrPurePQRequired, i, cert.Leaf.PublicKeyAlgorithm, cert.Leaf.SignatureAlgorithm)
		}
	}
	if base.ServerName == "" {
		if opts.ServerName != "" {
			base.ServerName = opts.ServerName
		} else if host, _, err := net.SplitHostPort(opts.Addr); err == nil && host != "" {
			base.ServerName = host
		}
	}
	// Unconditional Pure-PQ TLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA).
	return transport.PurePQTLSConfig(base), nil
}

// ZAPClient speaks Hanzo KV's native ZAP binary protocol (:9653, matching
// hanzoai/kv/modules/zap/zap_protocol.h & zap_module.c) unconditionally over
// Pure-PQ mTLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA via zap-proto.io/go/transport).
//
// Connections are pooled across concurrent callers. When connected to a server
// that closes after one response (zap_module.c), stale idle connections are
// transparently redialed over Pure-PQ mTLS 1.3; when connected to a keep-alive
// server, connections are reused with zero handshakes.
type ZAPClient struct {
	addr    string
	tlsCfg  *tls.Config
	timeout time.Duration
	maxIdle int

	mu        sync.Mutex
	idle      []*tls.Conn
	lastState *tls.ConnectionState
	closed    atomic.Bool
}

// OpenZAP parses a zap:// / zap+pq:// / zap+purepq:// URL and returns a
// Pure-PQ mTLS 1.3 Hanzo KV client.
func OpenZAP(rawURL string) (*ZAPClient, error) {
	opts, err := ParseZAPURL(rawURL)
	if err != nil {
		return nil, err
	}
	return NewZAPClient(opts)
}

// NewZAPClient constructs a Pure-PQ mTLS 1.3 Hanzo KV ZAP client.
func NewZAPClient(opts ZAPOptions) (*ZAPClient, error) {
	if strings.TrimSpace(opts.Addr) == "" {
		return nil, errors.New("kv zap: empty addr")
	}
	tlsCfg, err := buildPurePQClientTLS(opts)
	if err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	maxIdle := opts.MaxIdle
	if maxIdle <= 0 {
		maxIdle = max(4, transport.DefaultLanes()*2)
	}
	return &ZAPClient{
		addr:    opts.Addr,
		tlsCfg:  tlsCfg,
		timeout: timeout,
		maxIdle: maxIdle,
	}, nil
}

// Close closes all idle Pure-PQ TLS connections and prevents future dials.
func (c *ZAPClient) Close() error {
	if c == nil || !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	c.mu.Lock()
	conns := c.idle
	c.idle = nil
	c.mu.Unlock()
	var firstErr error
	for _, conn := range conns {
		if err := conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// TLSState returns the most recent verified Pure-PQ TLS 1.3 connection state.
func (c *ZAPClient) TLSState() *tls.ConnectionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastState == nil {
		return nil
	}
	cp := *c.lastState
	return &cp
}

func (c *ZAPClient) dialPurePQ(ctx context.Context) (*tls.Conn, error) {
	if c.closed.Load() {
		return nil, transport.ErrClosed
	}
	dialer := &net.Dialer{Timeout: c.timeout}
	raw, err := dialer.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, fmt.Errorf("kv zap dial %s: %w", c.addr, err)
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	tc := tls.Client(raw, c.tlsCfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("kv zap pure-pq handshake %s: %w", c.addr, err)
	}
	st := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("kv zap pure-pq verify %s: %w", c.addr, err)
	}
	c.mu.Lock()
	c.lastState = &st
	c.mu.Unlock()
	return tc, nil
}

func (c *ZAPClient) getConn(ctx context.Context) (conn *tls.Conn, reused bool, err error) {
	if c.closed.Load() {
		return nil, false, transport.ErrClosed
	}
	c.mu.Lock()
	if n := len(c.idle); n > 0 {
		conn = c.idle[n-1]
		c.idle = c.idle[:n-1]
		c.mu.Unlock()
		return conn, true, nil
	}
	c.mu.Unlock()
	conn, err = c.dialPurePQ(ctx)
	return conn, false, err
}

func (c *ZAPClient) putConn(conn *tls.Conn) {
	if conn == nil {
		return
	}
	if c.closed.Load() {
		_ = conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{})
	c.mu.Lock()
	if len(c.idle) < c.maxIdle {
		c.idle = append(c.idle, conn)
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	_ = conn.Close()
}

// encodeZAPKVRequest builds a ZAP v1 binary message matching zap_protocol.h.
func encodeZAPKVRequest(path string, body []byte) []byte {
	const rootOff = zapKVHeaderSize
	pathOff := rootOff + zapKVRootFixed
	bodyOff := pathOff + len(path)
	total := (bodyOff + len(body) + 7) &^ 7

	buf := make([]byte, total)
	copy(buf[0:4], zapKVMagic)
	binary.LittleEndian.PutUint16(buf[4:6], zapKVVersion)
	binary.LittleEndian.PutUint16(buf[6:8], zapKVMsgType)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(rootOff))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))

	if len(path) > 0 {
		pos := rootOff + zapKVFieldPath
		binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(pathOff-pos)))
		binary.LittleEndian.PutUint32(buf[pos+4:pos+8], uint32(len(path)))
		copy(buf[pathOff:], path)
	}
	if len(body) > 0 {
		pos := rootOff + zapKVFieldBody
		binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(bodyOff-pos)))
		binary.LittleEndian.PutUint32(buf[pos+4:pos+8], uint32(len(body)))
		copy(buf[bodyOff:], body)
	}
	return buf
}

// decodeZAPKVResponse parses a ZAP v1 binary response matching zap_build_response.
func decodeZAPKVResponse(frame []byte) (status uint32, body []byte, err error) {
	if len(frame) < zapKVHeaderSize {
		return 0, nil, errors.New("kv zap: truncated header")
	}
	if string(frame[0:4]) != zapKVMagic {
		return 0, nil, fmt.Errorf("kv zap: invalid magic %q", frame[0:4])
	}
	if ver := binary.LittleEndian.Uint16(frame[4:6]); ver != zapKVVersion {
		return 0, nil, fmt.Errorf("kv zap: unsupported version %d", ver)
	}
	rootOff := binary.LittleEndian.Uint32(frame[8:12])
	total := binary.LittleEndian.Uint32(frame[12:16])
	if int(total) > len(frame) || rootOff+12 > total {
		return 0, nil, fmt.Errorf("kv zap: malformed frame (root=%d size=%d len=%d)", rootOff, total, len(frame))
	}
	status = binary.LittleEndian.Uint32(frame[rootOff+zapKVRespStatus : rootOff+zapKVRespStatus+4])
	pos := rootOff + zapKVRespBody
	rel := int32(binary.LittleEndian.Uint32(frame[pos : pos+4]))
	blen := binary.LittleEndian.Uint32(frame[pos+4 : pos+8])
	if rel == 0 || blen == 0 {
		return status, nil, nil
	}
	abs := int64(pos) + int64(rel)
	if abs < 0 || abs+int64(blen) > int64(total) {
		return 0, nil, fmt.Errorf("kv zap: body slice out of bounds (abs=%d len=%d total=%d)", abs, blen, total)
	}
	return status, frame[abs : abs+int64(blen)], nil
}

func readZAPKVFrame(r io.Reader) ([]byte, error) {
	var hdr [zapKVHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	if string(hdr[0:4]) != zapKVMagic {
		return nil, fmt.Errorf("kv zap: invalid response magic %q", hdr[0:4])
	}
	if ver := binary.LittleEndian.Uint16(hdr[4:6]); ver != zapKVVersion {
		return nil, fmt.Errorf("kv zap: unsupported response version %d", ver)
	}
	total := binary.LittleEndian.Uint32(hdr[12:16])
	if total < zapKVHeaderSize || total > zapKVMaxFrame {
		return nil, fmt.Errorf("kv zap: invalid response size %d", total)
	}
	frame := make([]byte, total)
	copy(frame[:zapKVHeaderSize], hdr[:])
	if total > zapKVHeaderSize {
		if _, err := io.ReadFull(r, frame[zapKVHeaderSize:]); err != nil {
			return nil, err
		}
	}
	return frame, nil
}

func (c *ZAPClient) roundTrip(ctx context.Context, path string, reqBody []byte) (uint32, []byte, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	frame := encodeZAPKVRequest(path, reqBody)

	for attempt := 0; attempt < 2; attempt++ {
		conn, reused, err := c.getConn(ctx)
		if err != nil {
			return 0, nil, err
		}
		deadline, hasDeadline := ctx.Deadline()
		if !hasDeadline {
			deadline = time.Now().Add(c.timeout)
		}
		_ = conn.SetDeadline(deadline)

		if _, err := conn.Write(frame); err != nil {
			_ = conn.Close()
			if reused && attempt == 0 && ctx.Err() == nil {
				continue
			}
			return 0, nil, fmt.Errorf("kv zap write %s: %w", path, err)
		}
		respFrame, err := readZAPKVFrame(conn)
		if err != nil {
			_ = conn.Close()
			if reused && attempt == 0 && ctx.Err() == nil {
				continue
			}
			return 0, nil, fmt.Errorf("kv zap read %s: %w", path, err)
		}
		status, body, decErr := decodeZAPKVResponse(respFrame)
		if decErr != nil {
			_ = conn.Close()
			return 0, nil, decErr
		}
		c.putConn(conn)
		return status, body, nil
	}
	return 0, nil, errors.New("kv zap: exhausted retries")
}

// ZAPCmdReply holds the decoded JSON result returned by hanzoai/kv's /cmd path.
type ZAPCmdReply struct {
	Raw json.RawMessage
}

// String decodes a string reply from /cmd.
func (r ZAPCmdReply) String() (string, error) {
	var s string
	if err := json.Unmarshal(r.Raw, &s); err == nil {
		return s, nil
	}
	var n int64
	if err := json.Unmarshal(r.Raw, &n); err == nil {
		return strconv.FormatInt(n, 10), nil
	}
	return strings.Trim(string(r.Raw), `"`), nil
}

// Int64 decodes an integer reply from /cmd.
func (r ZAPCmdReply) Int64() (int64, error) {
	var n int64
	if err := json.Unmarshal(r.Raw, &n); err == nil {
		return n, nil
	}
	var s string
	if err := json.Unmarshal(r.Raw, &s); err == nil {
		return strconv.ParseInt(s, 10, 64)
	}
	return 0, fmt.Errorf("kv zap: expected integer reply, got %s", string(r.Raw))
}

// StringSlice decodes an array-of-strings reply from /cmd.
func (r ZAPCmdReply) StringSlice() ([]string, bool) {
	var out []string
	if err := json.Unmarshal(r.Raw, &out); err != nil {
		return nil, false
	}
	return out, true
}

// NullableByteSlices decodes an array of nullable strings (e.g. MGET) from /cmd.
func (r ZAPCmdReply) NullableByteSlices() ([][]byte, bool) {
	var raw []*string
	if err := json.Unmarshal(r.Raw, &raw); err != nil {
		return nil, false
	}
	out := make([][]byte, len(raw))
	for i, p := range raw {
		if p != nil {
			out[i] = []byte(*p)
		}
	}
	return out, true
}

func parseZAPErrorBody(status uint32, body []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err == nil && e.Error != "" {
		return &ZAPServerError{Status: status, Message: e.Error}
	}
	return &ZAPServerError{Status: status, Message: strings.TrimSpace(string(body))}
}

// Do executes a generic Hanzo KV command via /cmd {"cmd":..., "args":[...]}.
func (c *ZAPClient) Do(ctx context.Context, cmd string, args ...string) (ZAPCmdReply, error) {
	payload, err := json.Marshal(struct {
		Cmd  string   `json:"cmd"`
		Args []string `json:"args,omitempty"`
	}{Cmd: cmd, Args: args})
	if err != nil {
		return ZAPCmdReply{}, err
	}
	status, body, err := c.roundTrip(ctx, "/cmd", payload)
	if err != nil {
		return ZAPCmdReply{}, err
	}
	if status != 200 {
		return ZAPCmdReply{}, parseZAPErrorBody(status, body)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return ZAPCmdReply{}, fmt.Errorf("kv zap decode /cmd %s: %w", cmd, err)
	}
	if env.Error != "" {
		return ZAPCmdReply{}, &ZAPServerError{Status: status, Message: env.Error}
	}
	return ZAPCmdReply{Raw: env.Result}, nil
}

// Ping verifies Hanzo KV reachability over Pure-PQ mTLS 1.3 ZAP.
func (c *ZAPClient) Ping(ctx context.Context) error {
	_, err := c.Do(ctx, "PING")
	return err
}

// Get fetches the value for key via /get. Returns ErrNotFound on 404.
func (c *ZAPClient) Get(ctx context.Context, key string) ([]byte, error) {
	payload, err := json.Marshal(struct {
		Key string `json:"key"`
	}{Key: key})
	if err != nil {
		return nil, err
	}
	status, body, err := c.roundTrip(ctx, "/get", payload)
	if err != nil {
		return nil, err
	}
	if status == 404 {
		return nil, ErrNotFound
	}
	if status != 200 {
		return nil, parseZAPErrorBody(status, body)
	}
	var env struct {
		Value string `json:"value"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err == nil {
		if env.Error != "" {
			return nil, &ZAPServerError{Status: status, Message: env.Error}
		}
		return []byte(env.Value), nil
	}
	// zap_module.c formats {"value":"<raw>"} directly via snprintf; if the stored
	// bytes contain unescaped JSON characters, unwrap the exact prefix/suffix.
	const prefix = `{"value":"`
	const suffix = `"}`
	if len(body) >= len(prefix)+len(suffix) &&
		string(body[:len(prefix)]) == prefix &&
		string(body[len(body)-len(suffix):]) == suffix {
		out := make([]byte, len(body)-len(prefix)-len(suffix))
		copy(out, body[len(prefix):len(body)-len(suffix)])
		return out, nil
	}
	return nil, fmt.Errorf("kv zap decode /get: invalid body %q", string(body))
}

// Set stores val under key. When ttl > 0, sets an atomic millisecond TTL via
// /cmd SET key val PX ms; otherwise uses /set.
func (c *ZAPClient) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if ttl > 0 {
		ms := max(ttl.Milliseconds(), 1)
		_, err := c.Do(ctx, "SET", key, string(val), "PX", strconv.FormatInt(ms, 10))
		return err
	}
	payload, err := json.Marshal(struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}{Key: key, Value: string(val)})
	if err != nil {
		return err
	}
	status, body, err := c.roundTrip(ctx, "/set", payload)
	if err != nil {
		return err
	}
	if status != 200 {
		return parseZAPErrorBody(status, body)
	}
	return nil
}

// SetNX sets key to val only if key does not already exist, applying ttl when > 0.
func (c *ZAPClient) SetNX(ctx context.Context, key string, val []byte, ttl time.Duration) (bool, error) {
	rep, err := c.Do(ctx, "SETNX", key, string(val))
	if err != nil {
		return false, err
	}
	n, err := rep.Int64()
	if err != nil {
		return false, err
	}
	if n == 1 && ttl > 0 {
		ms := max(ttl.Milliseconds(), 1)
		if _, err := c.Do(ctx, "PEXPIRE", key, strconv.FormatInt(ms, 10)); err != nil {
			return false, err
		}
	}
	return n == 1, nil
}

// Del removes one or more keys and returns the number of deleted keys.
func (c *ZAPClient) Del(ctx context.Context, keys ...string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	if len(keys) == 1 {
		payload, err := json.Marshal(struct {
			Key string `json:"key"`
		}{Key: keys[0]})
		if err != nil {
			return 0, err
		}
		status, body, err := c.roundTrip(ctx, "/del", payload)
		if err != nil {
			return 0, err
		}
		if status != 200 {
			return 0, parseZAPErrorBody(status, body)
		}
		var env struct {
			Deleted int64 `json:"deleted"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			return 0, fmt.Errorf("kv zap decode /del: %w", err)
		}
		return env.Deleted, nil
	}
	// zap_module.c /cmd supports up to 8 arguments per call; chunk safely.
	var total int64
	for i := 0; i < len(keys); i += 8 {
		end := min(i+8, len(keys))
		rep, err := c.Do(ctx, "DEL", keys[i:end]...)
		if err != nil {
			return total, err
		}
		n, err := rep.Int64()
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// Expire sets a TTL on key (rounded up to whole milliseconds via PEXPIRE, or
// whole seconds via EXPIRE when ttl is an exact multiple of time.Second).
func (c *ZAPClient) Expire(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	var (
		rep ZAPCmdReply
		err error
	)
	if ttl >= time.Second && ttl%time.Second == 0 {
		rep, err = c.Do(ctx, "EXPIRE", key, strconv.FormatInt(int64(ttl/time.Second), 10))
	} else {
		ms := max(ttl.Milliseconds(), 1)
		rep, err = c.Do(ctx, "PEXPIRE", key, strconv.FormatInt(ms, 10))
	}
	if err != nil {
		return false, err
	}
	n, err := rep.Int64()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Incr atomically increments key by 1 and returns the new value.
func (c *ZAPClient) Incr(ctx context.Context, key string) (int64, error) {
	rep, err := c.Do(ctx, "INCR", key)
	if err != nil {
		return 0, err
	}
	return rep.Int64()
}

// MGet returns values for keys in positional order (nil entry for missing keys).
// Uses /cmd MGET when the server returns a JSON array, and falls back seamlessly
// to /get per key for zap_module.c versions that flatten array replies to "ok".
func (c *ZAPClient) MGet(ctx context.Context, keys ...string) ([][]byte, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if len(keys) <= 8 {
		if rep, err := c.Do(ctx, "MGET", keys...); err == nil {
			if vals, ok := rep.NullableByteSlices(); ok && len(vals) == len(keys) {
				return vals, nil
			}
		}
	}
	out := make([][]byte, len(keys))
	for i, k := range keys {
		v, err := c.Get(ctx, k)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// HSet sets field to val in hash key and returns the number of new fields added.
func (c *ZAPClient) HSet(ctx context.Context, key, field string, val []byte) (int64, error) {
	rep, err := c.Do(ctx, "HSET", key, field, string(val))
	if err != nil {
		return 0, err
	}
	return rep.Int64()
}

// HGet returns the value of field in hash key, or ErrNotFound if absent.
func (c *ZAPClient) HGet(ctx context.Context, key, field string) ([]byte, error) {
	rep, err := c.Do(ctx, "HGET", key, field)
	if err != nil {
		return nil, err
	}
	if string(rep.Raw) == "null" || string(rep.Raw) == `"ok"` {
		// zap_module.c emits {"result":"ok"} for VALKEYMODULE_REPLY_NULL.
		if string(rep.Raw) == "null" {
			return nil, ErrNotFound
		}
	}
	s, err := rep.String()
	if err != nil {
		return nil, err
	}
	return []byte(s), nil
}

// HDel removes fields from hash key and returns the number of removed fields.
func (c *ZAPClient) HDel(ctx context.Context, key string, fields ...string) (int64, error) {
	if len(fields) == 0 {
		return 0, nil
	}
	var total int64
	for i := 0; i < len(fields); i += 7 {
		end := min(i+7, len(fields))
		args := make([]string, 0, 1+end-i)
		args = append(args, key)
		args = append(args, fields[i:end]...)
		rep, err := c.Do(ctx, "HDEL", args...)
		if err != nil {
			return total, err
		}
		n, err := rep.Int64()
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// Eval runs a Lua script via /cmd EVAL.
func (c *ZAPClient) Eval(ctx context.Context, script string, keys []string, args ...string) (ZAPCmdReply, error) {
	cmdArgs := make([]string, 0, 2+len(keys)+len(args))
	cmdArgs = append(cmdArgs, script, strconv.Itoa(len(keys)))
	cmdArgs = append(cmdArgs, keys...)
	cmdArgs = append(cmdArgs, args...)
	return c.Do(ctx, "EVAL", cmdArgs...)
}

// ---------------------------------------------------------------------------
// coord.Backend over Pure-PQ mTLS 1.3 ZAP
// ---------------------------------------------------------------------------

// zapCoordBackend implements coord.Backend over ZAPClient with the same
// fail-fast circuit breaker discipline as the RESP kv backend.
type zapCoordBackend struct {
	c       *ZAPClient
	openFor time.Duration

	mu       sync.Mutex
	openTill time.Time
	probing  bool
}

var _ coord.Backend = (*zapCoordBackend)(nil)

func newZAPCoordBackend(rawURL string, openFor time.Duration) (*zapCoordBackend, error) {
	opts, err := ParseZAPURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("coord: KV_URL: %w", err)
	}
	opts.Timeout = callTimeout
	cli, err := NewZAPClient(opts)
	if err != nil {
		return nil, fmt.Errorf("coord: KV_URL: %w", err)
	}
	return &zapCoordBackend{c: cli, openFor: openFor}, nil
}

func (b *zapCoordBackend) ask(caller context.Context, q func(context.Context) error) error {
	b.mu.Lock()
	switch {
	case b.openTill.IsZero():
	case b.probing || time.Now().Before(b.openTill):
		b.mu.Unlock()
		return coord.ErrUnavailable
	default:
		b.probing = true
	}
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(caller, callTimeout)
	defer cancel()
	err := q(ctx)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
	if err != nil && caller.Err() != nil {
		return err
	}
	if err != nil && zapUnanswered(err) {
		b.openTill = time.Now().Add(b.openFor)
		return fmt.Errorf("%w: %v", coord.ErrUnavailable, err)
	}
	b.openTill = time.Time{}
	return err
}

func zapUnanswered(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var srvErr *ZAPServerError
	if errors.As(err, &srvErr) {
		return false
	}
	return !errors.Is(err, ErrNotFound)
}

func (b *zapCoordBackend) Once(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	var first bool
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		first, err = b.c.SetNX(ctx, key, []byte("1"), ttl)
		return err
	})
	return first, err
}

func (b *zapCoordBackend) Counted(ctx context.Context, keys []string) ([]int, error) {
	var vals [][]byte
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		vals, err = b.c.MGet(ctx, keys...)
		return err
	})
	if err != nil {
		return nil, err
	}
	used := make([]int, len(keys))
	for i, v := range vals {
		if len(v) > 0 {
			used[i], _ = strconv.Atoi(string(v))
		}
	}
	return used, nil
}

func (b *zapCoordBackend) Uncommit(ctx context.Context, key, id string, cents int64) error {
	return b.ask(ctx, func(ctx context.Context) error {
		_, err := b.c.Do(ctx, "ZREM", key, holdMember(id, cents))
		return err
	})
}

func (b *zapCoordBackend) Commit(ctx context.Context, key, id string, cents int64, ttl time.Duration) (int64, error) {
	var total int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Eval(ctx, commitScriptSrc, []string{key}, holdMember(id, cents), strconv.FormatInt(max(ttl.Milliseconds(), 1), 10))
		if err != nil {
			return err
		}
		total, err = rep.Int64()
		return err
	})
	return total, err
}

func (b *zapCoordBackend) Committed(ctx context.Context, key string) (int64, error) {
	var total int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Eval(ctx, committedScriptSrc, []string{key})
		if err != nil {
			return err
		}
		total, err = rep.Int64()
		return err
	})
	return total, err
}

func (b *zapCoordBackend) Take(ctx context.Context, key string, perMin int) (bool, error) {
	if perMin <= 0 {
		return true, nil
	}
	var n int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Eval(ctx, takeScriptSrc, []string{key}, strconv.FormatInt((time.Minute/time.Duration(perMin)).Milliseconds(), 10))
		if err != nil {
			return err
		}
		n, err = rep.Int64()
		return err
	})
	return n == 1, err
}

func (b *zapCoordBackend) Span(ctx context.Context, key string, now, length int64, open bool) (int64, error) {
	mode := ""
	if open {
		mode = "open"
	}
	keep := (time.Duration(length)*time.Second + coord.SpanKeep).Milliseconds()
	var start int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Eval(ctx, spanScriptSrc, []string{key},
			strconv.FormatInt(now, 10),
			strconv.FormatInt(length, 10),
			mode,
			strconv.FormatInt(keep, 10))
		if err != nil {
			return err
		}
		start, err = rep.Int64()
		return err
	})
	return start, err
}

func (b *zapCoordBackend) Join(ctx context.Context, set string, r coord.Record, ttl time.Duration, force bool) (*coord.Record, error) {
	mode := ""
	if force {
		mode = "force"
	}
	var rep ZAPCmdReply
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		rep, err = b.c.Eval(ctx, joinScriptSrc, []string{set, set + ":addr", set + ":instance"},
			r.ID, r.Addr+"|"+strconv.FormatInt(r.At, 10)+"|"+r.Sig, r.Instance, strconv.FormatInt(ttl.Milliseconds(), 10), mode)
		return err
	})
	if err != nil {
		return nil, err
	}
	if parts, ok := rep.StringSlice(); ok && len(parts) == 3 {
		held := parseRecord(r.ID, parts[1], parts[2])
		return &held, nil
	}
	return nil, nil
}

func (b *zapCoordBackend) Leave(ctx context.Context, set, id, instance string) error {
	return b.ask(ctx, func(ctx context.Context) error {
		_, err := b.c.Eval(ctx, leaveScriptSrc, []string{set, set + ":addr", set + ":instance"}, id, instance)
		return err
	})
}

func (b *zapCoordBackend) Members(ctx context.Context, set string, ttl time.Duration) ([]coord.Record, error) {
	var rep ZAPCmdReply
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		rep, err = b.c.Eval(ctx, membersScriptSrc, []string{set, set + ":addr", set + ":instance"}, strconv.FormatInt(ttl.Milliseconds(), 10))
		return err
	})
	if err != nil {
		return nil, err
	}
	flat, ok := rep.StringSlice()
	if !ok {
		return nil, nil
	}
	out := make([]coord.Record, 0, len(flat)/3)
	for i := 0; i+2 < len(flat); i += 3 {
		out = append(out, parseRecord(flat[i], flat[i+1], flat[i+2]))
	}
	return out, nil
}

func (b *zapCoordBackend) Spend(ctx context.Context, keys []string, scales []int, limit int, period time.Duration) (int, time.Time, error) {
	args := make([]string, 0, 2+len(scales))
	args = append(args, strconv.Itoa(limit), strconv.FormatInt(period.Milliseconds(), 10))
	for _, s := range scales {
		args = append(args, strconv.Itoa(s))
	}
	var rep ZAPCmdReply
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		rep, err = b.c.Eval(ctx, spendScriptSrc, keys, args...)
		return err
	})
	if err != nil {
		return 0, time.Time{}, err
	}
	var res []int64
	if err := json.Unmarshal(rep.Raw, &res); err != nil || len(res) != 2 {
		return 0, time.Time{}, fmt.Errorf("coord: spend answered unexpected payload %s", string(rep.Raw))
	}
	return int(res[0]), time.UnixMilli(res[1]), nil
}

func (b *zapCoordBackend) Quota(ctx context.Context, keys []string, limits []int, ttls []time.Duration) ([]int, []time.Duration, bool, error) {
	args := make([]string, 0, 2*len(keys))
	for i := range keys {
		args = append(args, strconv.Itoa(limits[i]), strconv.FormatInt(max(ttls[i].Milliseconds(), 1), 10))
	}
	var rep ZAPCmdReply
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		rep, err = b.c.Eval(ctx, quotaScriptSrc, keys, args...)
		return err
	})
	if err != nil {
		return nil, nil, false, err
	}
	var res []int64
	n := len(keys)
	if err := json.Unmarshal(rep.Raw, &res); err != nil || len(res) != 2*n+1 {
		return nil, nil, false, fmt.Errorf("coord: quota answered %d values for %d windows", len(res), n)
	}
	used, wait := make([]int, n), make([]time.Duration, n)
	for i := range keys {
		used[i] = int(res[i])
		wait[i] = time.Duration(res[n+i]) * time.Millisecond
	}
	return used, wait, res[2*n] == 1, nil
}

func (b *zapCoordBackend) Unquota(ctx context.Context, keys []string) error {
	return b.ask(ctx, func(ctx context.Context) error {
		_, err := b.c.Eval(ctx, unquotaScriptSrc, keys)
		return err
	})
}

func (b *zapCoordBackend) Publish(ctx context.Context, channel string, msg []byte) (int, error) {
	var n int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Do(ctx, "PUBLISH", channel, string(msg))
		if err != nil {
			return err
		}
		n, err = rep.Int64()
		return err
	})
	return int(n), err
}

func (b *zapCoordBackend) Close() {
	_ = b.c.Close()
}

func (b *zapCoordBackend) Exact() bool { return true }

// Lua script sources shared with kv.go.
const (
	joinScriptSrc = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local dead = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', now)
for _, id in ipairs(dead) do
  redis.call('HDEL', KEYS[2], id)
  redis.call('HDEL', KEYS[3], id)
end
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if ARGV[5] ~= 'force' and redis.call('ZSCORE', KEYS[1], ARGV[1]) then
  local held = redis.call('HGET', KEYS[3], ARGV[1])
  if held and held ~= ARGV[3] then
    return {0, redis.call('HGET', KEYS[2], ARGV[1]) or '', held}
  end
end
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[4]), ARGV[1])
redis.call('HSET', KEYS[2], ARGV[1], ARGV[2])
redis.call('HSET', KEYS[3], ARGV[1], ARGV[3])
return {1}
`
	membersScriptSrc = `#!lua flags=no-writes
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local ids = redis.call('ZRANGEBYSCORE', KEYS[1], '(' .. now, now + tonumber(ARGV[1]))
local out = {}
for _, id in ipairs(ids) do
  local a = redis.call('HGET', KEYS[2], id)
  local i = redis.call('HGET', KEYS[3], id)
  if a and i then
    table.insert(out, id)
    table.insert(out, a)
    table.insert(out, i)
  end
end
return out
`
	leaveScriptSrc = `
if redis.call('HGET', KEYS[3], ARGV[1]) == ARGV[2] then
  redis.call('ZREM', KEYS[1], ARGV[1])
  redis.call('HDEL', KEYS[2], ARGV[1])
  redis.call('HDEL', KEYS[3], ARGV[1])
end
return 1
`
	spendScriptSrc = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local limit = tonumber(ARGV[1])
local period = tonumber(ARGV[2])
local left = nil
local tight = 0
local reset = 0
for i, k in ipairs(KEYS) do
  local refused = (left ~= nil and left < 0)
  local n = tonumber(redis.call('GET', k) or '0')
  local ttl = redis.call('PTTL', k)
  local fresh = (ttl <= 0)
  if not (fresh and refused) then
    if fresh then
      n = 0
      ttl = period
    end
    local room = limit * tonumber(ARGV[2 + i]) - n
    local r = now + ttl
    if not refused then
      if fresh then
        redis.call('SET', k, 1, 'PX', period)
      else
        redis.call('INCR', k)
      end
      room = room - 1
      if left == nil or room < left then
        left = room
        tight = r
      end
    end
    if room <= 0 and r > reset then reset = r end
  end
end
if reset == 0 then reset = tight end
if left == nil then left = 9007199254740991 end
return {left, reset}
`
	takeScriptSrc = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local interval = tonumber(ARGV[1])
local tat = tonumber(redis.call('GET', KEYS[1]) or '0')
if tat < now then tat = now end
local nxt = tat + interval
if nxt - now > 60000 then return 0 end
redis.call('SET', KEYS[1], nxt, 'PX', nxt - now)
return 1
`
	commitScriptSrc = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[2]), ARGV[1])
local last = redis.call('ZRANGE', KEYS[1], -1, -1, 'WITHSCORES')
redis.call('PEXPIRE', KEYS[1], math.max(tonumber(last[2]) - now, 1))
local sum = 0
for _, m in ipairs(redis.call('ZRANGE', KEYS[1], 0, -1)) do
  sum = sum + tonumber(string.match(m, ':(-?%d+)$'))
end
return sum
`
	committedScriptSrc = `#!lua flags=no-writes
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local sum = 0
for _, m in ipairs(redis.call('ZRANGEBYSCORE', KEYS[1], '(' .. now, '+inf')) do
  sum = sum + tonumber(string.match(m, ':(-?%d+)$'))
end
return sum
`
	quotaScriptSrc = `
local n = #KEYS
local out = {}
local room = true
for i = 1, n do
  out[i] = tonumber(redis.call('GET', KEYS[i]) or '0')
  if out[i] >= tonumber(ARGV[2 * i - 1]) then room = false end
end
if room then
  for i = 1, n do
    out[i] = redis.call('INCR', KEYS[i])
    if redis.call('PTTL', KEYS[i]) < 0 then redis.call('PEXPIRE', KEYS[i], ARGV[2 * i]) end
  end
end
for i = 1, n do
  local ttl = redis.call('PTTL', KEYS[i])
  if ttl < 0 then ttl = tonumber(ARGV[2 * i]) end
  out[n + i] = ttl
end
out[2 * n + 1] = room and 1 or 0
return out
`
	unquotaScriptSrc = `
for i = 1, #KEYS do
  if tonumber(redis.call('GET', KEYS[i]) or '0') > 0 then redis.call('DECR', KEYS[i]) end
end
return 1
`
	spanScriptSrc = `
local s = tonumber(redis.call('GET', KEYS[1]) or '0')
local now = tonumber(ARGV[1])
if s > 0 and now < s + tonumber(ARGV[2]) then return s end
if ARGV[3] ~= 'open' then return 0 end
redis.call('SET', KEYS[1], now, 'PX', ARGV[4])
return now
`
)
