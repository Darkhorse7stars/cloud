// Copyright (c) 2026 Hanzo AI Inc.

package s3

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/object"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	objectwire "hanzo.ai/s3/s3/wire/object"
	"zap-proto.io/go/transport"
)

const (
	zapSchemePlain  = "zap://"
	zapSchemeTLS    = "zap+tls://"
	zapSchemePQ     = "zap+pq://"
	zapSchemePurePQ = "zap+purepq://"

	zapDialTimeout = 15 * time.Second

	envS3ZAPTLSCert       = "S3_ZAP_TLS_CERT"
	envS3ZAPTLSKey        = "S3_ZAP_TLS_KEY"
	envS3ZAPTLSCA         = "S3_ZAP_TLS_CA"
	envS3ZAPTLSServerName = "S3_ZAP_TLS_SERVER_NAME"

	envHanzoZAPTLSCert       = "HANZO_ZAP_TLS_CERT"
	envHanzoZAPTLSKey        = "HANZO_ZAP_TLS_KEY"
	envHanzoZAPTLSCA         = "HANZO_ZAP_TLS_CA"
	envHanzoZAPTLSServerName = "HANZO_ZAP_TLS_SERVER_NAME"
	envHanzoPQTLSDIR         = "HANZO_PQ_TLS_DIR"
)

// zapError is a structured S3 error decoded from a ZAP HanzoS3Object RPCError
// ("[S3:Code] message"), preserving the S3 error code and status in the chain.
type zapError struct {
	Code    string
	Status  uint32
	Message string
}

func (e *zapError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("[S3:%s] %s", e.Code, e.Message)
	}
	return fmt.Sprintf("[S3:%s]", e.Code)
}

func decodeZAPError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *objectwire.RPCError
	if !errors.As(err, &rpcErr) {
		return err
	}
	body := strings.TrimSpace(rpcErr.Body)
	if strings.HasPrefix(body, "[S3:") {
		if end := strings.IndexByte(body, ']'); end > 4 {
			return &zapError{
				Code:    body[4:end],
				Status:  rpcErr.Status,
				Message: strings.TrimSpace(body[end+1:]),
			}
		}
	}
	return err
}

func hasZAPScheme(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		return false
	}
	if _, ok := cloudzt.ServiceName(raw); ok {
		return true
	}
	return strings.HasPrefix(s, zapSchemePurePQ) ||
		strings.HasPrefix(s, zapSchemePQ) ||
		strings.HasPrefix(s, zapSchemeTLS) ||
		strings.HasPrefix(s, zapSchemePlain)
}

// parseZAPEndpoint validates and normalizes a native ZAP S3 endpoint.
// Pure-PQ mTLS 1.3 (ML-KEM-1024 + ML-DSA-65) is enforced unconditionally;
// plaintext (zap://, http://) and non-Pure-PQ (zap+tls://, https://)
// downgrade schemes are refused fail-closed with transport.ErrPurePQRequired.
func parseZAPEndpoint(raw string) (addr, ztService string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", errors.New("s3 zap: empty endpoint")
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, zapSchemePlain), strings.HasPrefix(lower, "http://"):
		return "", "", fmt.Errorf("s3 zap: plaintext endpoint %q refused: %w", s, transport.ErrPurePQRequired)
	case strings.HasPrefix(lower, zapSchemeTLS), strings.HasPrefix(lower, "https://"):
		return "", "", fmt.Errorf("s3 zap: non-pure-PQ endpoint %q refused: %w", s, transport.ErrPurePQRequired)
	}
	if svc, ok := cloudzt.ServiceName(s); ok {
		// zt://s3, zap+pq+zt://s3, zap+purepq+zt://s3, zap+zt://s3,
		// zap+pq://s3.zt, zap+purepq://s3.zt, and s3.zt all enforce Pure-PQ mTLS.
		return "zt://" + svc, svc, nil
	}
	switch {
	case strings.HasPrefix(lower, zapSchemePurePQ):
		addr = strings.TrimRight(s[len(zapSchemePurePQ):], "/")
	case strings.HasPrefix(lower, zapSchemePQ):
		addr = strings.TrimRight(s[len(zapSchemePQ):], "/")
	default:
		addr = strings.TrimRight(s, "/")
	}
	if addr == "" {
		return "", "", fmt.Errorf("s3 zap: missing host:port in %q", raw)
	}
	if _, _, splitErr := net.SplitHostPort(addr); splitErr != nil {
		port := "18901"
		if strings.HasPrefix(strings.ToLower(addr), "s3-archive.") || strings.EqualFold(addr, "s3-archive") {
			port = "18911"
		}
		addr = net.JoinHostPort(addr, port)
	}
	return addr, "", nil
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func resolveZAPTLSEnv() (certFile, keyFile, caFile, serverName string, err error) {
	certFile = firstEnv(envS3ZAPTLSCert, envHanzoZAPTLSCert)
	keyFile = firstEnv(envS3ZAPTLSKey, envHanzoZAPTLSKey)
	caFile = firstEnv(envS3ZAPTLSCA, envHanzoZAPTLSCA)
	serverName = firstEnv(envS3ZAPTLSServerName, envHanzoZAPTLSServerName)

	if dir := strings.TrimSpace(os.Getenv(envHanzoPQTLSDIR)); dir != "" {
		if caFile == "" {
			p := filepath.Join(dir, "ca.crt")
			if _, statErr := os.Stat(p); statErr == nil {
				caFile = p
			}
		}
		if certFile == "" && keyFile == "" {
			c := filepath.Join(dir, "tls.crt")
			k := filepath.Join(dir, "tls.key")
			if _, cErr := os.Stat(c); cErr == nil {
				if _, kErr := os.Stat(k); kErr == nil {
					certFile, keyFile = c, k
				}
			}
		}
	}
	if (certFile == "") != (keyFile == "") {
		return "", "", "", "", fmt.Errorf("s3 zap: partial TLS client keypair config (cert=%t key=%t)", certFile != "", keyFile != "")
	}
	return certFile, keyFile, caFile, serverName, nil
}

func loadZAPTLSConfig(addr, ztService, certFile, keyFile, caFile, serverName string) (*tls.Config, error) {
	base := &tls.Config{}

	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("s3 zap: read CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("s3 zap: no certificates found in CA %s", caFile)
		}
		base.RootCAs = pool
	}

	var pair tls.Certificate
	if certFile != "" {
		var err error
		pair, err = tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("s3 zap: load client keypair (%s, %s): %w", certFile, keyFile, err)
		}
		for i, der := range pair.Certificate {
			parsed, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, fmt.Errorf("%w: s3 zap parse client cert[%d]: %v", transport.ErrPurePQRequired, i, err)
			}
			if !transport.IsPQCert(parsed) {
				return nil, fmt.Errorf("%w: s3 zap client cert[%d] uses %v/%v, want FIPS 204 ML-DSA",
					transport.ErrPurePQRequired, i, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
			}
		}
		base.Certificates = []tls.Certificate{pair}
	}

	if serverName == "" {
		if ztService != "" {
			serverName = cloudzt.MeshServerName(ztService, pair)
		} else if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
			serverName = host
		}
	}
	base.ServerName = serverName

	return transport.PurePQTLSConfig(base), nil
}

// zapStore implements sdk/object.Store natively over the 14-RPC HanzoS3Object
// Pure-PQ mTLS 1.3 ZAP binary protocol (:18901 / :18911), eliminating internal
// HTTP JSON/XML hops. Connections are dialed lazily on first RPC and pooled
// across multi-lane striped Pure-PQ connections via zap-proto.io/go/transport.
type zapStore struct {
	admin     Admin
	addr      string
	ztService string
	ztDial    func(context.Context, string) (net.Conn, error)
	tlsCfg    *tls.Config
	cap       []byte
	lanes     int
	pool      *transport.Pool

	mu   sync.RWMutex
	last transport.Conn
}

var (
	_ object.Store     = (*zapStore)(nil)
	_ object.Delegator = (*zapStore)(nil)
	_ io.Closer        = (*zapStore)(nil)
)

func openZAP(a Admin) (*zapStore, error) {
	if !a.Configured() {
		return nil, fmt.Errorf("s3: S3_ADMIN_ACCESS_KEY/SECRET_KEY not set")
	}
	certFile, keyFile, caFile, serverName, err := resolveZAPTLSEnv()
	if err != nil {
		return nil, err
	}
	addr, ztService, err := parseZAPEndpoint(a.zapEndpoint)
	if err != nil {
		return nil, err
	}
	tlsCfg, err := loadZAPTLSConfig(addr, ztService, certFile, keyFile, caFile, serverName)
	if err != nil {
		return nil, err
	}
	capBytes := objectwire.NewAuthCapability(objectwire.AuthCapabilityInput{
		AccessKey: a.ak,
		SecretKey: a.sk,
	})
	zs := &zapStore{
		admin:     a,
		addr:      addr,
		ztService: ztService,
		tlsCfg:    tlsCfg,
		cap:       capBytes,
		lanes:     transport.DefaultLanes(),
	}
	zs.pool = transport.NewPool(zs.dialPooled)
	return zs, nil
}

func (s *zapStore) dialZT(ctx context.Context, service string) (net.Conn, error) {
	if s.ztDial != nil {
		return s.ztDial(ctx, service)
	}
	return cloudzt.DialContext(ctx, service)
}

func (s *zapStore) dialPooled(addr string) (transport.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), zapDialTimeout)
	defer cancel()
	if s.ztService != "" {
		return s.dialStripedZT(ctx)
	}
	conn, err := transport.DialContextStripedPurePQ(ctx, "tcp", addr, s.tlsCfg, s.lanes)
	if err != nil {
		return nil, fmt.Errorf("s3 zap pure-pq dial %s: %w", addr, err)
	}
	if err := transport.VerifyPurePQTLSState(conn.TLS()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("s3 zap pure-pq verify %s: %w", addr, err)
	}
	return conn, nil
}

func (s *zapStore) dialOneZT(ctx context.Context) (transport.Conn, error) {
	rawConn, err := s.dialZT(ctx, s.ztService)
	if err != nil {
		return nil, fmt.Errorf("s3 zap zt dial %s: %w", s.ztService, err)
	}
	tc := tls.Client(rawConn, s.tlsCfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("s3 zap zt pure-pq handshake %s: %w", s.addr, err)
	}
	cs := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&cs); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("s3 zap zt pure-pq verify %s: %w", s.addr, err)
	}
	return transport.NewConn(tc, nil), nil
}

func (s *zapStore) dialStripedZT(ctx context.Context) (transport.Conn, error) {
	n := max(1, s.lanes)
	if n == 1 {
		return s.dialOneZT(ctx)
	}
	conns := make([]transport.Conn, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			conns[i], errs[i] = s.dialOneZT(ctx)
		}(i)
	}
	wg.Wait()
	var firstErr error
	for _, err := range errs {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
		return nil, firstErr
	}
	return transport.NewStripedConn(conns...), nil
}

func (s *zapStore) acquire(ctx context.Context) (transport.Conn, *objectwire.HanzoS3ObjectClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	conn, err := s.pool.Get(s.addr)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	s.last = conn
	s.mu.Unlock()
	return conn, objectwire.NewHanzoS3ObjectClient(conn, s.cap), nil
}

func (s *zapStore) dropConn(conn transport.Conn) {
	if conn == nil {
		return
	}
	s.pool.Evict(s.addr, conn)
	s.mu.Lock()
	if s.last == conn {
		s.last = nil
	}
	s.mu.Unlock()
	_ = conn.Close()
}

func (s *zapStore) finishErr(conn transport.Conn, err error) error {
	if err == nil {
		return nil
	}
	if conn != nil && (conn.IsClosed() || errors.Is(err, transport.ErrClosed)) {
		s.dropConn(conn)
	}
	return wrap(decodeZAPError(err))
}

// Close closes every pooled Pure-PQ ZAP lane.
func (s *zapStore) Close() error {
	s.mu.Lock()
	s.last = nil
	s.mu.Unlock()
	s.pool.Close()
	return nil
}

// TLSState returns the active striped pool's Pure-PQ TLS state, or nil if not
// yet connected.
func (s *zapStore) TLSState() *tls.ConnectionState {
	s.mu.RLock()
	conn := s.last
	s.mu.RUnlock()
	if conn == nil || conn.IsClosed() {
		return nil
	}
	return conn.TLS()
}

// Lanes returns the configured multi-lane Pure-PQ striping width.
func (s *zapStore) Lanes() int { return s.lanes }

func (s *zapStore) Delegate() (object.Delegation, bool) { return s.admin.Delegate() }

func (s *zapStore) Share(ctx context.Context, sh object.Share) (object.Link, error) {
	return shareLink(s.admin, ctx, sh)
}

func (s *zapStore) Form(ctx context.Context, f object.Form) (object.Link, error) {
	return formLink(s.admin, ctx, f)
}

func (s *zapStore) Ensure(ctx context.Context, bucket string) error {
	ok, err := s.Has(ctx, bucket)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	req := objectwire.NewMakeBucketRequest(objectwire.MakeBucketRequestInput{
		Bucket: bucket,
		Region: s.admin.region,
	})
	if _, _, err := cli.MakeBucket(req); err != nil {
		zerr := decodeZAPError(err)
		if ze, ok := errors.AsType[*zapError](zerr); ok && (ze.Code == "BucketAlreadyExists" || ze.Code == "BucketAlreadyOwnedByYou") {
			return nil
		}
		if ctx.Err() == nil {
			if ex, e2 := s.Has(ctx, bucket); e2 == nil && ex {
				return nil
			}
		}
		return s.finishErr(conn, err)
	}
	return nil
}

func (s *zapStore) Has(ctx context.Context, bucket string) (bool, error) {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return false, err
	}
	req := objectwire.NewBucketExistsRequest(objectwire.BucketExistsRequestInput{Bucket: bucket})
	_, body, err := cli.BucketExists(req)
	if err != nil {
		return false, s.finishErr(conn, err)
	}
	resp, err := objectwire.WrapBucketExistsResponse(body)
	if err != nil {
		return false, err
	}
	return resp.Exists(), nil
}

func (s *zapStore) Buckets(ctx context.Context) ([]object.Bucket, error) {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	_, body, err := cli.ListBuckets(objectwire.NewListBucketsRequest())
	if err != nil {
		return nil, s.finishErr(conn, err)
	}
	resp, err := objectwire.WrapListBucketsResponse(body)
	if err != nil {
		return nil, err
	}
	bl := resp.Buckets()
	out := make([]object.Bucket, bl.Length())
	for i := 0; i < bl.Length(); i++ {
		b := objectwire.BucketInfoFromObject(bl.ObjectAt(i))
		var created time.Time
		if ts := b.CreationDateUnix(); ts > 0 {
			created = time.Unix(ts, 0).UTC()
		}
		out[i] = object.Bucket{Name: b.Name(), Created: created}
	}
	return out, nil
}

func (s *zapStore) Drop(ctx context.Context, bucket string) error {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	req := objectwire.NewRemoveBucketRequest(objectwire.RemoveBucketRequestInput{
		Bucket: bucket,
		Force:  false,
	})
	_, _, err = cli.RemoveBucket(req)
	return s.finishErr(conn, err)
}

func (s *zapStore) Put(ctx context.Context, bucket, key string, body io.Reader, size int64, o object.Put) (object.Info, error) {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return object.Info{}, err
	}
	var data []byte
	if body != nil {
		if size >= 0 {
			data = make([]byte, size)
			n, err := io.ReadFull(body, data)
			if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
				return object.Info{}, err
			}
			data = data[:n]
		} else {
			data, err = io.ReadAll(body)
			if err != nil {
				return object.Info{}, err
			}
		}
	}
	in := objectwire.PutObjectRequestInput{
		Bucket:       bucket,
		Key:          key,
		Data:         data,
		ContentType:  o.ContentType,
		CacheControl: o.CacheControl,
		Metadata:     zapMetaIn(o.Meta),
	}
	switch {
	case o.IfAbsent:
		in.IfNoneMatch = "*"
	case o.IfMatch != "":
		in.IfMatch = strings.Trim(o.IfMatch, `"`)
	}
	_, respBody, err := cli.PutObject(objectwire.NewPutObjectRequest(in))
	if err != nil {
		err = s.finishErr(conn, err)
		if ze, ok := errors.AsType[*zapError](err); ok && ze.Status == 409 && (o.IfAbsent || o.IfMatch != "") && !object.Absent(err) && !object.NotEmpty(err) && !object.Conflict(err) {
			err = fmt.Errorf("%w: %w", object.ErrConflict, err)
		}
		return object.Info{}, err
	}
	resp, err := objectwire.WrapPutObjectResponse(respBody)
	if err != nil {
		return object.Info{}, err
	}
	var mod time.Time
	if ts := resp.LastModifiedUnix(); ts > 0 {
		mod = time.Unix(ts, 0).UTC()
	}
	return object.Info{
		Key:          key,
		Size:         resp.Size(),
		ETag:         strings.Trim(resp.Etag(), `"`),
		ContentType:  o.ContentType,
		CacheControl: o.CacheControl,
		Meta:         lowerMeta(o.Meta),
		Modified:     mod,
	}, nil
}

func (s *zapStore) Open(ctx context.Context, bucket, key string, o object.Get) (*object.Body, error) {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	in := objectwire.GetObjectRequestInput{
		Bucket: bucket,
		Key:    key,
	}
	if o.Ranged {
		in.HasRange = true
		in.RangeStart = o.First
		if o.Last >= o.First {
			in.RangeEnd = o.Last
		} else {
			in.RangeEnd = -1
		}
	}
	_, respBody, err := cli.GetObject(objectwire.NewGetObjectRequest(in))
	if err != nil {
		return nil, s.finishErr(conn, err)
	}
	resp, err := objectwire.WrapGetObjectResponse(respBody)
	if err != nil {
		return nil, err
	}
	data := append([]byte(nil), resp.Data()...)
	var mod time.Time
	if ts := resp.LastModifiedUnix(); ts > 0 {
		mod = time.Unix(ts, 0).UTC()
	}
	ml := resp.Metadata()
	oi := object.Info{
		Key:          key,
		Size:         resp.Size(),
		ETag:         strings.Trim(resp.Etag(), `"`),
		ContentType:  resp.ContentType(),
		CacheControl: resp.CacheControl(),
		Meta:         zapMetaOut(ml.Length(), func(i int) objectwire.MetadataEntry { return objectwire.MetadataEntryFromObject(ml.ObjectAt(i)) }),
		Modified:     mod,
	}
	if o.Ranged {
		oi.Size = int64(len(data))
	}
	return &object.Body{
		ReadCloser: io.NopCloser(bytes.NewReader(data)),
		Info:       oi,
	}, nil
}

func (s *zapStore) Stat(ctx context.Context, bucket, key string) (object.Info, error) {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return object.Info{}, err
	}
	_, respBody, err := cli.StatObject(objectwire.NewStatObjectRequest(objectwire.StatObjectRequestInput{
		Bucket: bucket,
		Key:    key,
	}))
	if err != nil {
		return object.Info{}, s.finishErr(conn, err)
	}
	resp, err := objectwire.WrapStatObjectResponse(respBody)
	if err != nil {
		return object.Info{}, err
	}
	var mod time.Time
	if ts := resp.LastModifiedUnix(); ts > 0 {
		mod = time.Unix(ts, 0).UTC()
	}
	ml := resp.Metadata()
	return object.Info{
		Key:          resp.Key(),
		Size:         resp.Size(),
		ETag:         strings.Trim(resp.Etag(), `"`),
		ContentType:  resp.ContentType(),
		CacheControl: resp.CacheControl(),
		Meta:         zapMetaOut(ml.Length(), func(i int) objectwire.MetadataEntry { return objectwire.MetadataEntryFromObject(ml.ObjectAt(i)) }),
		Modified:     mod,
	}, nil
}

func (s *zapStore) Remove(ctx context.Context, bucket, key string) error {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	_, _, err = cli.DeleteObject(objectwire.NewDeleteObjectRequest(objectwire.DeleteObjectRequestInput{
		Bucket: bucket,
		Key:    key,
	}))
	err = s.finishErr(conn, err)
	if object.NoKey(err) {
		return nil
	}
	return err
}

func (s *zapStore) RemoveMany(ctx context.Context, bucket string, keys []string) error {
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.Remove(ctx, bucket, k); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *zapStore) List(ctx context.Context, bucket string, o object.List) iter.Seq2[object.Info, error] {
	return func(yield func(object.Info, error) bool) {
		delimiter := ""
		if o.Shallow {
			delimiter = "/"
		}
		var (
			level     []object.Info
			seenDirs  map[string]bool
			marker    string
			yielded   int
		)
		if o.Shallow {
			seenDirs = map[string]bool{}
		}
		for {
			if err := ctx.Err(); err != nil {
				yield(object.Info{}, err)
				return
			}
			conn, cli, err := s.acquire(ctx)
			if err != nil {
				yield(object.Info{}, err)
				return
			}
			_, respBody, err := cli.ListObjects(objectwire.NewListObjectsRequest(objectwire.ListObjectsRequestInput{
				Bucket:    bucket,
				Prefix:    o.Prefix,
				Delimiter: delimiter,
				Marker:    marker,
				MaxKeys:   1000,
			}))
			if err != nil {
				yield(object.Info{}, s.finishErr(conn, err))
				return
			}
			resp, err := objectwire.WrapListObjectsResponse(respBody)
			if err != nil {
				yield(object.Info{}, err)
				return
			}
			ol := resp.Objects()
			for i := 0; i < ol.Length(); i++ {
				item := objectwire.ObjectInfoFromObject(ol.ObjectAt(i))
				var mod time.Time
				if ts := item.LastModifiedUnix(); ts > 0 {
					mod = time.Unix(ts, 0).UTC()
				}
				ml := item.Metadata()
				oi := object.Info{
					Key:          item.Key(),
					Size:         item.Size(),
					ETag:         strings.Trim(item.Etag(), `"`),
					ContentType:  item.ContentType(),
					CacheControl: item.CacheControl(),
					Meta:         zapMetaOut(ml.Length(), func(j int) objectwire.MetadataEntry { return objectwire.MetadataEntryFromObject(ml.ObjectAt(j)) }),
					Modified:     mod,
				}
				if o.Shallow {
					if strings.HasSuffix(oi.Key, "/") && oi.Key != o.Prefix {
						if !seenDirs[oi.Key] {
							seenDirs[oi.Key] = true
							level = append(level, object.Info{Key: oi.Key, Dir: true})
						}
					} else {
						level = append(level, oi)
					}
					continue
				}
				if o.Max > 0 && yielded >= o.Max {
					return
				}
				yielded++
				if !yield(oi, nil) {
					return
				}
			}
			if o.Shallow {
				cpl := resp.CommonPrefixes()
				for i := 0; i < cpl.Length(); i++ {
					p := string(cpl.BytesAt(i))
					if p != "" && p != o.Prefix && !seenDirs[p] {
						seenDirs[p] = true
						level = append(level, object.Info{Key: p, Dir: true})
					}
				}
			}
			if !resp.IsTruncated() {
				break
			}
			next := resp.NextMarker()
			if next == "" || next == marker {
				break
			}
			marker = next
		}
		if err := ctx.Err(); err != nil {
			yield(object.Info{}, err)
			return
		}
		if o.Shallow {
			slices.SortFunc(level, func(a, b object.Info) int { return strings.Compare(a.Key, b.Key) })
			for _, oi := range level {
				if o.Max > 0 && yielded >= o.Max {
					return
				}
				yielded++
				if !yield(oi, nil) {
					return
				}
			}
		}
	}
}

func (s *zapStore) Copy(ctx context.Context, dst, src object.Ref, o object.Copy) (object.Info, error) {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return object.Info{}, err
	}
	getIn := objectwire.GetObjectRequestInput{
		Bucket:  src.Bucket,
		Key:     src.Key,
		IfMatch: strings.Trim(o.IfMatch, `"`),
	}
	_, getBody, err := cli.GetObject(objectwire.NewGetObjectRequest(getIn))
	if err != nil {
		return object.Info{}, s.finishErr(conn, err)
	}
	getResp, err := objectwire.WrapGetObjectResponse(getBody)
	if err != nil {
		return object.Info{}, err
	}
	ml := getResp.Metadata()
	putOpts := object.Put{
		ContentType:  getResp.ContentType(),
		CacheControl: getResp.CacheControl(),
		Meta:         zapMetaOut(ml.Length(), func(i int) objectwire.MetadataEntry { return objectwire.MetadataEntryFromObject(ml.ObjectAt(i)) }),
	}
	if o.Replace {
		putOpts.ContentType = o.ContentType
		putOpts.CacheControl = o.CacheControl
		putOpts.Meta = o.Meta
	}
	data := append([]byte(nil), getResp.Data()...)
	return s.Put(ctx, dst.Bucket, dst.Key, bytes.NewReader(data), int64(len(data)), putOpts)
}

func (s *zapStore) Begin(ctx context.Context, bucket, key string, o object.Put) (string, error) {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return "", err
	}
	req := objectwire.NewCreateMultipartUploadRequest(objectwire.CreateMultipartUploadRequestInput{
		Bucket:       bucket,
		Key:          key,
		ContentType:  o.ContentType,
		CacheControl: o.CacheControl,
		Metadata:     zapMetaIn(o.Meta),
	})
	_, body, err := cli.CreateMultipartUpload(req)
	if err != nil {
		return "", s.finishErr(conn, err)
	}
	resp, err := objectwire.WrapCreateMultipartUploadResponse(body)
	if err != nil {
		return "", err
	}
	return resp.UploadId(), nil
}

func (s *zapStore) Parts(ctx context.Context, bucket, key, id string) ([]object.Part, error) {
	var out []object.Part
	for marker := uint32(0); ; {
		conn, cli, err := s.acquire(ctx)
		if err != nil {
			return nil, err
		}
		req := objectwire.NewListPartsRequest(objectwire.ListPartsRequestInput{
			Bucket:           bucket,
			Key:              key,
			UploadId:         id,
			PartNumberMarker: marker,
			MaxParts:         1000,
		})
		_, body, err := cli.ListParts(req)
		if err != nil {
			return nil, s.finishErr(conn, err)
		}
		resp, err := objectwire.WrapListPartsResponse(body)
		if err != nil {
			return nil, err
		}
		pl := resp.Parts()
		for i := 0; i < pl.Length(); i++ {
			p := objectwire.PartInfoFromObject(pl.ObjectAt(i))
			out = append(out, object.Part{
				Number: int(p.PartNumber()),
				ETag:   strings.Trim(p.Etag(), `"`),
				Size:   p.Size(),
			})
		}
		if !resp.IsTruncated() {
			return out, nil
		}
		marker = resp.NextPartNumberMarker()
	}
}

func (s *zapStore) Join(ctx context.Context, bucket, key, id string, parts []object.Part) (object.Info, error) {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return object.Info{}, err
	}
	wireParts := make([]objectwire.CompletedPartInput, len(parts))
	for i, p := range parts {
		wireParts[i] = objectwire.CompletedPartInput{
			PartNumber: uint32(p.Number),
			Etag:       p.ETag,
		}
	}
	req := objectwire.NewCompleteMultipartUploadRequest(objectwire.CompleteMultipartUploadRequestInput{
		Bucket:   bucket,
		Key:      key,
		UploadId: id,
		Parts:    wireParts,
	})
	_, body, err := cli.CompleteMultipartUpload(req)
	if err != nil {
		return object.Info{}, s.finishErr(conn, err)
	}
	resp, err := objectwire.WrapCompleteMultipartUploadResponse(body)
	if err != nil {
		return object.Info{}, err
	}
	if in, err := s.Stat(ctx, bucket, key); err == nil {
		return in, nil
	}
	var mod time.Time
	if ts := resp.LastModifiedUnix(); ts > 0 {
		mod = time.Unix(ts, 0).UTC()
	}
	return object.Info{
		Key:      key,
		Size:     resp.Size(),
		ETag:     strings.Trim(resp.Etag(), `"`),
		Modified: mod,
	}, nil
}

func (s *zapStore) Abort(ctx context.Context, bucket, key, id string) error {
	conn, cli, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	req := objectwire.NewAbortMultipartUploadRequest(objectwire.AbortMultipartUploadRequestInput{
		Bucket:   bucket,
		Key:      key,
		UploadId: id,
	})
	_, _, err = cli.AbortMultipartUpload(req)
	return s.finishErr(conn, err)
}

func zapMetaIn(m map[string]string) []objectwire.MetadataEntryInput {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]objectwire.MetadataEntryInput, 0, len(keys))
	for _, k := range keys {
		out = append(out, objectwire.MetadataEntryInput{Key: strings.ToLower(k), Value: m[k]})
	}
	return out
}

func zapMetaOut(n int, at func(int) objectwire.MetadataEntry) map[string]string {
	if n == 0 {
		return nil
	}
	out := make(map[string]string, n)
	for i := 0; i < n; i++ {
		e := at(i)
		if k := strings.ToLower(strings.TrimSpace(e.Key())); k != "" {
			out[k] = e.Value()
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func lowerMeta(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[strings.ToLower(k)] = v
	}
	return out
}
