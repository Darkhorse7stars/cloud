// Copyright (c) 2026 Hanzo AI Inc.

package s3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

const s3XMLNS = "http://s3.amazonaws.com/doc/2006-03-01/"

// WrapHTTPTransport wraps tr so EVERY internal Hanzo S3 host (s3.zt,
// s3-http.zt, s3-ha.zt, s3-archive.zt, s3*.hanzo.svc*, and virtual-hosted
// <bucket>.<internal-host> forms) rides an in-process S3-to-ZAP bridge backed
// by the native binary Pure-PQ mTLS 1.3 ZAP client (zt://s3). Zero internal
// HTTP S3 packets leave the pod and zero DNS lookups occur for internal S3.
//
// Non-S3 *.zt hosts fall through to cloudzt.HTTPTransport; external BYO S3
// hosts (e.g. s3.amazonaws.com, customer S3, local test servers) pass straight
// through to the underlying transport untouched.
func WrapHTTPTransport(tr *http.Transport) *http.Transport {
	return wrapHTTPTransport(tr, nil)
}

func wrapHTTPTransportForStore(tr *http.Transport, store *zapStore) *http.Transport {
	if store == nil {
		return WrapHTTPTransport(tr)
	}
	return wrapHTTPTransport(tr, newZAPBridge(store))
}

func wrapHTTPTransport(tr *http.Transport, dedicated *zapBridge) *http.Transport {
	ztTR := cloudzt.HTTPTransport(tr)
	baseDial := ztTR.DialContext
	if baseDial == nil {
		baseDial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	ztTR.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		zapEP, ok := InternalZAPEndpoint(addr)
		if !ok {
			return baseDial(ctx, network, addr)
		}
		b := dedicated
		if b == nil {
			var err error
			b, err = cachedZAPBridge(zapEP)
			if err != nil {
				return nil, err
			}
		}
		return b.dial(ctx)
	}
	return ztTR
}

type bridgeCacheKey struct {
	zapEP      string
	ak         string
	sk         string
	region     string
	certFile   string
	keyFile    string
	caFile     string
	serverName string
}

var (
	bridgeMu    sync.Mutex
	bridgeCache = map[bridgeCacheKey]*zapBridge{}
)

// ResetZAPBridgeForTest closes and clears all cached in-process S3-to-ZAP
// bridges. Intended for unit tests that swap fabric openers or TLS fixtures.
func ResetZAPBridgeForTest() {
	bridgeMu.Lock()
	old := bridgeCache
	bridgeCache = map[bridgeCacheKey]*zapBridge{}
	bridgeMu.Unlock()
	for _, b := range old {
		b.close()
	}
}

func cachedZAPBridge(targetZAP string) (*zapBridge, error) {
	zapEP := targetZAP
	if override := env.First("S3_ZAP_ENDPOINT", "S3_ZAP_ADDR"); override != "" {
		if !strings.Contains(strings.ToLower(targetZAP), "s3-archive") || strings.Contains(strings.ToLower(override), "s3-archive") {
			zapEP = override
		}
	}
	ak := env.First("S3_ADMIN_ACCESS_KEY", "S3_ACCESS_KEY")
	sk := env.First("S3_ADMIN_SECRET_KEY", "S3_SECRET_KEY")
	if ak == "" || sk == "" {
		return nil, fmt.Errorf("s3 zap bridge: S3_ADMIN_ACCESS_KEY/S3_ACCESS_KEY not set for %s", zapEP)
	}
	region := env.Or("S3_REGION", "us-east-1")
	certFile, keyFile, caFile, serverName, err := resolveZAPTLSEnv()
	if err != nil {
		return nil, err
	}
	key := bridgeCacheKey{
		zapEP:      zapEP,
		ak:         ak,
		sk:         sk,
		region:     region,
		certFile:   certFile,
		keyFile:    keyFile,
		caFile:     caFile,
		serverName: serverName,
	}
	bridgeMu.Lock()
	if b, ok := bridgeCache[key]; ok {
		bridgeMu.Unlock()
		return b, nil
	}
	bridgeMu.Unlock()

	zs, err := openZAP(Admin{
		endpoint:    targetZAP,
		zapEndpoint: zapEP,
		ak:          ak,
		sk:          sk,
		region:      region,
	})
	if err != nil {
		return nil, err
	}
	nb := newZAPBridge(zs)

	bridgeMu.Lock()
	if existing, ok := bridgeCache[key]; ok {
		bridgeMu.Unlock()
		nb.close()
		return existing, nil
	}
	bridgeCache[key] = nb
	bridgeMu.Unlock()
	return nb, nil
}

// pipeListener feeds in-memory net.Pipe connections to an in-process
// http.Server with zero listening sockets, zero OS file descriptors, and zero
// DNS lookups.
type pipeListener struct {
	ch        chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:     make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "zap-pipe" }
func (pipeAddr) String() string  { return "in-process://s3-zap" }

type zapBridge struct {
	store *zapStore
	ln    *pipeListener
	srv   *http.Server
}

func newZAPBridge(store *zapStore) *zapBridge {
	b := &zapBridge{
		store: store,
		ln:    newPipeListener(),
	}
	b.srv = &http.Server{
		Handler:           b,
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		_ = b.srv.Serve(b.ln)
	}()
	return b
}

func (b *zapBridge) dial(ctx context.Context) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case b.ln.ch <- serverConn:
		return clientConn, nil
	case <-b.ln.closed:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, ctx.Err()
	}
}

func (b *zapBridge) close() {
	_ = b.ln.Close()
	_ = b.srv.Close()
	if b.store != nil {
		_ = b.store.Close()
	}
}

func (b *zapBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key := splitBridgeBucketKey(r)
	q := r.URL.Query()
	ctx := r.Context()

	if bucket == "" {
		if r.Method == http.MethodGet {
			b.handleListBuckets(ctx, w, r)
			return
		}
		writeS3Error(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "method not allowed on service root")
		return
	}

	if key == "" {
		switch r.Method {
		case http.MethodHead:
			ok, err := b.store.Has(ctx, bucket)
			if err != nil {
				writeStoreErr(w, r, err)
				return
			}
			if !ok {
				writeS3Error(w, r, http.StatusNotFound, "NoSuchBucket", "bucket does not exist")
				return
			}
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			if err := b.store.Ensure(ctx, bucket); err != nil {
				writeStoreErr(w, r, err)
				return
			}
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			if err := b.store.Drop(ctx, bucket); err != nil {
				writeStoreErr(w, r, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			if q.Has("location") {
				region := b.store.admin.region
				if region == "" {
					region = "us-east-1"
				}
				writeXML(w, http.StatusOK, xmlLocationConstraint{
					XMLNS:  s3XMLNS,
					Region: region,
				})
				return
			}
			b.handleListObjects(ctx, w, r, bucket, q)
		case http.MethodPost:
			if q.Has("delete") {
				b.handleDeleteObjects(ctx, w, r, bucket)
				return
			}
			writeS3Error(w, r, http.StatusNotImplemented, "NotImplemented", "unsupported bucket POST")
		default:
			writeS3Error(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported bucket method")
		}
		return
	}

	switch r.Method {
	case http.MethodHead:
		info, err := b.store.Stat(ctx, bucket, key)
		if err != nil {
			writeStoreErr(w, r, err)
			return
		}
		writeObjectHeaders(w.Header(), info)
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		if uploadID := q.Get("uploadId"); uploadID != "" {
			b.handleListParts(ctx, w, r, bucket, key, uploadID)
			return
		}
		b.handleGetObject(ctx, w, r, bucket, key)

	case http.MethodPut:
		if uploadID := q.Get("uploadId"); uploadID != "" && q.Get("partNumber") != "" {
			b.handleUploadPart(ctx, w, r, bucket, key, uploadID, q.Get("partNumber"))
			return
		}
		if copySrc := r.Header.Get("X-Amz-Copy-Source"); copySrc != "" {
			b.handleCopyObject(ctx, w, r, bucket, key, copySrc)
			return
		}
		b.handlePutObject(ctx, w, r, bucket, key)

	case http.MethodPost:
		if q.Has("uploads") {
			b.handleCreateMultipart(ctx, w, r, bucket, key)
			return
		}
		if uploadID := q.Get("uploadId"); uploadID != "" {
			b.handleCompleteMultipart(ctx, w, r, bucket, key, uploadID)
			return
		}
		writeS3Error(w, r, http.StatusNotImplemented, "NotImplemented", "unsupported object POST")

	case http.MethodDelete:
		if uploadID := q.Get("uploadId"); uploadID != "" {
			if err := b.store.Abort(ctx, bucket, key, uploadID); err != nil {
				writeStoreErr(w, r, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := b.store.Remove(ctx, bucket, key); err != nil {
			writeStoreErr(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		writeS3Error(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported object method")
	}
}

func splitBridgeBucketKey(r *http.Request) (bucket, key string) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if vhBucket, _, ok := splitInternalS3Host(host); ok && vhBucket != "" {
		return vhBucket, p
	}
	if p == "" {
		return "", ""
	}
	b, k, found := strings.Cut(p, "/")
	if !found {
		return b, ""
	}
	return b, k
}

func (b *zapBridge) handleListBuckets(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	buckets, err := b.store.Buckets(ctx)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	out := xmlListAllMyBucketsResult{XMLNS: s3XMLNS}
	for _, bk := range buckets {
		created := ""
		if !bk.Created.IsZero() {
			created = bk.Created.UTC().Format(time.RFC3339)
		}
		out.Buckets.Bucket = append(out.Buckets.Bucket, xmlBucket{
			Name:         bk.Name,
			CreationDate: created,
		})
	}
	writeXML(w, http.StatusOK, out)
}

func (b *zapBridge) handleListObjects(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket string, q url.Values) {
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	maxKeys := 1000
	if raw := q.Get("max-keys"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			maxKeys = n
		}
	}
	after := q.Get("continuation-token")
	if after == "" {
		after = q.Get("start-after")
	}
	if after == "" {
		after = q.Get("marker")
	}

	out := xmlListBucketResult{
		XMLNS:     s3XMLNS,
		Name:      bucket,
		Prefix:    prefix,
		Delimiter: delimiter,
		MaxKeys:   maxKeys,
	}

	var count int
	for oi, err := range b.store.List(ctx, bucket, object.List{
		Prefix:  prefix,
		Shallow: delimiter == "/",
	}) {
		if err != nil {
			writeStoreErr(w, r, err)
			return
		}
		if after != "" && oi.Key <= after {
			continue
		}
		if maxKeys > 0 && count >= maxKeys {
			out.IsTruncated = true
			if len(out.Contents) > 0 {
				last := out.Contents[len(out.Contents)-1].Key
				out.NextContinuationToken = last
				out.NextMarker = last
			}
			break
		}
		count++
		if oi.Dir {
			out.CommonPrefixes = append(out.CommonPrefixes, xmlCommonPrefix{Prefix: oi.Key})
			continue
		}
		mod := ""
		if !oi.Modified.IsZero() {
			mod = oi.Modified.UTC().Format(time.RFC3339)
		}
		etag := oi.ETag
		if etag != "" && !strings.HasPrefix(etag, `"`) {
			etag = `"` + etag + `"`
		}
		out.Contents = append(out.Contents, xmlObject{
			Key:          oi.Key,
			LastModified: mod,
			ETag:         etag,
			Size:         oi.Size,
			StorageClass: "STANDARD",
		})
	}
	out.KeyCount = count
	writeXML(w, http.StatusOK, out)
}

func (b *zapBridge) handleGetObject(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket, key string) {
	var opts object.Get
	var totalSize int64 = -1
	if rng := strings.TrimSpace(r.Header.Get("Range")); rng != "" {
		first, last, suffix, ok := parseHTTPRange(rng)
		if ok {
			if suffix > 0 {
				st, err := b.store.Stat(ctx, bucket, key)
				if err != nil {
					writeStoreErr(w, r, err)
					return
				}
				totalSize = st.Size
				first = max(int64(0), st.Size-suffix)
				last = max(int64(0), st.Size-1)
			}
			opts = object.Get{Ranged: true, First: first, Last: last}
		}
	}
	body, err := b.store.Open(ctx, bucket, key, opts)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	defer func() { _ = body.Close() }()

	writeObjectHeaders(w.Header(), body.Info)
	if opts.Ranged {
		if totalSize < 0 {
			if st, serr := b.store.Stat(ctx, bucket, key); serr == nil {
				totalSize = st.Size
			} else {
				totalSize = opts.First + body.Info.Size
			}
		}
		end := opts.First + body.Info.Size - 1
		if body.Info.Size == 0 {
			end = opts.First
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", opts.First, end, totalSize))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_, _ = io.Copy(w, body)
}

func (b *zapBridge) handlePutObject(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket, key string) {
	body, size := decodePutBody(r)
	putOpts := extractPutOpts(r)
	info, err := b.store.Put(ctx, bucket, key, body, size, putOpts)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	if info.ETag != "" {
		w.Header().Set("ETag", `"`+strings.Trim(info.ETag, `"`)+`"`)
	}
	w.WriteHeader(http.StatusOK)
}

func (b *zapBridge) handleCopyObject(ctx context.Context, w http.ResponseWriter, r *http.Request, dstBucket, dstKey, rawSrc string) {
	src := strings.TrimPrefix(rawSrc, "/")
	if unesc, err := url.PathUnescape(src); err == nil {
		src = strings.TrimPrefix(unesc, "/")
	}
	srcBucket, srcKey, ok := strings.Cut(src, "/")
	if !ok || srcBucket == "" || srcKey == "" {
		writeS3Error(w, r, http.StatusBadRequest, "InvalidArgument", "invalid x-amz-copy-source")
		return
	}
	copyOpts := object.Copy{
		IfMatch: strings.Trim(r.Header.Get("X-Amz-Copy-Source-If-Match"), `"`),
	}
	if strings.EqualFold(r.Header.Get("X-Amz-Metadata-Directive"), "REPLACE") {
		p := extractPutOpts(r)
		copyOpts.Replace = true
		copyOpts.ContentType = p.ContentType
		copyOpts.CacheControl = p.CacheControl
		copyOpts.Meta = p.Meta
	}
	info, err := b.store.Copy(ctx, object.Ref{Bucket: dstBucket, Key: dstKey}, object.Ref{Bucket: srcBucket, Key: srcKey}, copyOpts)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	mod := ""
	if !info.Modified.IsZero() {
		mod = info.Modified.UTC().Format(time.RFC3339)
	}
	writeXML(w, http.StatusOK, xmlCopyObjectResult{
		XMLNS:        s3XMLNS,
		ETag:         `"` + strings.Trim(info.ETag, `"`) + `"`,
		LastModified: mod,
	})
}

func (b *zapBridge) handleDeleteObjects(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket string) {
	var req xmlDeleteRequest
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		writeS3Error(w, r, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}
	keys := make([]string, 0, len(req.Objects))
	for _, o := range req.Objects {
		if o.Key != "" {
			keys = append(keys, o.Key)
		}
	}
	if err := b.store.RemoveMany(ctx, bucket, keys); err != nil {
		writeStoreErr(w, r, err)
		return
	}
	res := xmlDeleteResult{XMLNS: s3XMLNS}
	for _, k := range keys {
		res.Deleted = append(res.Deleted, xmlDeletedObject{Key: k})
	}
	writeXML(w, http.StatusOK, res)
}

func (b *zapBridge) handleCreateMultipart(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket, key string) {
	id, err := b.store.Begin(ctx, bucket, key, extractPutOpts(r))
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	writeXML(w, http.StatusOK, xmlInitiateMultipartUploadResult{
		XMLNS:    s3XMLNS,
		Bucket:   bucket,
		Key:      key,
		UploadId: id,
	})
}

func (b *zapBridge) handleUploadPart(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket, key, uploadID, partStr string) {
	pn, err := strconv.ParseUint(partStr, 10, 32)
	if err != nil || pn == 0 {
		writeS3Error(w, r, http.StatusBadRequest, "InvalidArgument", "invalid partNumber")
		return
	}
	body, _ := decodePutBody(r)
	data, err := io.ReadAll(body)
	if err != nil {
		writeS3Error(w, r, http.StatusBadRequest, "InvalidRequest", err.Error())
		return
	}
	etag, err := b.store.UploadPart(ctx, bucket, key, uploadID, uint32(pn), data)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	if etag != "" {
		w.Header().Set("ETag", `"`+strings.Trim(etag, `"`)+`"`)
	}
	w.WriteHeader(http.StatusOK)
}

func (b *zapBridge) handleListParts(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) {
	parts, err := b.store.Parts(ctx, bucket, key, uploadID)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	out := xmlListPartsResult{
		XMLNS:    s3XMLNS,
		Bucket:   bucket,
		Key:      key,
		UploadId: uploadID,
		MaxParts: 1000,
	}
	for _, p := range parts {
		out.Parts = append(out.Parts, xmlPart{
			PartNumber: p.Number,
			ETag:       `"` + strings.Trim(p.ETag, `"`) + `"`,
			Size:       p.Size,
		})
	}
	writeXML(w, http.StatusOK, out)
}

func (b *zapBridge) handleCompleteMultipart(ctx context.Context, w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) {
	var req xmlCompleteMultipartUpload
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		writeS3Error(w, r, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}
	parts := make([]object.Part, 0, len(req.Parts))
	for _, p := range req.Parts {
		parts = append(parts, object.Part{
			Number: p.PartNumber,
			ETag:   strings.Trim(p.ETag, `"`),
		})
	}
	info, err := b.store.Join(ctx, bucket, key, uploadID, parts)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	writeXML(w, http.StatusOK, xmlCompleteMultipartUploadResult{
		XMLNS:  s3XMLNS,
		Bucket: bucket,
		Key:    key,
		ETag:   `"` + strings.Trim(info.ETag, `"`) + `"`,
	})
}

const (
	metaKeySSE      = "__hanzo_sse"
	metaKeySSEKMSID = "__hanzo_sse_kms_key_id"
)

func extractPutOpts(r *http.Request) object.Put {
	opts := object.Put{
		ContentType:  r.Header.Get("Content-Type"),
		CacheControl: r.Header.Get("Cache-Control"),
	}
	if r.Header.Get("If-None-Match") == "*" {
		opts.IfAbsent = true
	} else if im := strings.Trim(r.Header.Get("If-Match"), `"`); im != "" {
		opts.IfMatch = im
	}
	for k, vals := range r.Header {
		if len(vals) == 0 {
			continue
		}
		if name, ok := strings.CutPrefix(http.CanonicalHeaderKey(k), "X-Amz-Meta-"); ok && name != "" {
			if opts.Meta == nil {
				opts.Meta = map[string]string{}
			}
			opts.Meta[strings.ToLower(name)] = vals[0]
		}
	}
	if sse := r.Header.Get("X-Amz-Server-Side-Encryption"); sse != "" {
		if opts.Meta == nil {
			opts.Meta = map[string]string{}
		}
		opts.Meta[metaKeySSE] = sse
	}
	if kmsID := r.Header.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"); kmsID != "" {
		if opts.Meta == nil {
			opts.Meta = map[string]string{}
		}
		opts.Meta[metaKeySSEKMSID] = kmsID
	}
	return opts
}

func writeObjectHeaders(h http.Header, info object.Info) {
	if info.ContentType != "" {
		h.Set("Content-Type", info.ContentType)
	} else {
		h.Set("Content-Type", "application/octet-stream")
	}
	if info.CacheControl != "" {
		h.Set("Cache-Control", info.CacheControl)
	}
	if info.ETag != "" {
		h.Set("ETag", `"`+strings.Trim(info.ETag, `"`)+`"`)
	}
	if !info.Modified.IsZero() {
		h.Set("Last-Modified", info.Modified.UTC().Format(http.TimeFormat))
	}
	if info.Size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(info.Size, 10))
	}
	h.Set("Accept-Ranges", "bytes")
	for k, v := range info.Meta {
		switch k {
		case metaKeySSE:
			h.Set("X-Amz-Server-Side-Encryption", v)
		case metaKeySSEKMSID:
			h.Set("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", v)
		default:
			h.Set("X-Amz-Meta-"+k, v)
		}
	}
}

func decodePutBody(r *http.Request) (io.Reader, int64) {
	sha := strings.ToUpper(strings.TrimSpace(r.Header.Get("X-Amz-Content-Sha256")))
	ce := strings.ToLower(r.Header.Get("Content-Encoding"))
	if strings.HasPrefix(sha, "STREAMING-") || strings.Contains(ce, "aws-chunked") {
		size := int64(-1)
		if raw := strings.TrimSpace(r.Header.Get("X-Amz-Decoded-Content-Length")); raw != "" {
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
				size = n
			}
		}
		return newAWSChunkedReader(r.Body), size
	}
	return r.Body, r.ContentLength
}

// awsChunkedReader decodes AWS SigV4 streaming chunked transfer payloads
// ("<hex-len>[;chunk-signature=...]\r\n<bytes>\r\n...0[;...]\r\n\r\n").
type awsChunkedReader struct {
	br  *bufio.Reader
	rem int64
	eof bool
}

func newAWSChunkedReader(r io.Reader) *awsChunkedReader {
	return &awsChunkedReader{br: bufio.NewReader(r)}
}

func (c *awsChunkedReader) Read(p []byte) (int, error) {
	if c.eof {
		return 0, io.EOF
	}
	for c.rem == 0 {
		line, err := c.br.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && strings.TrimSpace(line) == "" {
				c.eof = true
				return 0, io.EOF
			}
			return 0, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if semi := strings.IndexByte(line, ';'); semi >= 0 {
			line = line[:semi]
		}
		n, err := strconv.ParseInt(strings.TrimSpace(line), 16, 64)
		if err != nil {
			return 0, fmt.Errorf("s3 zap bridge: invalid aws-chunked header %q: %w", line, err)
		}
		if n == 0 {
			c.eof = true
			return 0, io.EOF
		}
		c.rem = n
	}
	if int64(len(p)) > c.rem {
		p = p[:c.rem]
	}
	n, err := c.br.Read(p)
	c.rem -= int64(n)
	if c.rem == 0 && err == nil {
		// Consume trailing CRLF after the chunk payload.
		_, _ = c.br.ReadString('\n')
	}
	return n, err
}

func parseHTTPRange(v string) (first, last, suffix int64, ok bool) {
	if !strings.HasPrefix(v, "bytes=") {
		return 0, 0, 0, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(v, "bytes="))
	if comma := strings.IndexByte(spec, ','); comma >= 0 {
		spec = spec[:comma]
	}
	s, e, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, 0, false
	}
	s, e = strings.TrimSpace(s), strings.TrimSpace(e)
	if s == "" {
		n, err := strconv.ParseInt(e, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, 0, false
		}
		return 0, 0, n, true
	}
	f, err := strconv.ParseInt(s, 10, 64)
	if err != nil || f < 0 {
		return 0, 0, 0, false
	}
	if e == "" {
		return f, -1, 0, true
	}
	l, err := strconv.ParseInt(e, 10, 64)
	if err != nil || l < f {
		return 0, 0, 0, false
	}
	return f, l, 0, true
}

func writeStoreErr(w http.ResponseWriter, r *http.Request, err error) {
	if ze, ok := errors.AsType[*zapError](err); ok {
		status := int(ze.Status)
		if status < 400 || status > 599 {
			status = statusForS3Code(ze.Code)
		}
		writeS3Error(w, r, status, ze.Code, ze.Message)
		return
	}
	switch {
	case object.NoBucket(err):
		writeS3Error(w, r, http.StatusNotFound, "NoSuchBucket", err.Error())
	case object.NoKey(err):
		writeS3Error(w, r, http.StatusNotFound, "NoSuchKey", err.Error())
	case object.NoUpload(err):
		writeS3Error(w, r, http.StatusNotFound, "NoSuchUpload", err.Error())
	case object.NotEmpty(err):
		writeS3Error(w, r, http.StatusConflict, "BucketNotEmpty", err.Error())
	case object.Conflict(err):
		writeS3Error(w, r, http.StatusPreconditionFailed, "PreconditionFailed", err.Error())
	default:
		writeS3Error(w, r, http.StatusBadGateway, "InternalError", err.Error())
	}
}

func statusForS3Code(code string) int {
	switch code {
	case "NoSuchBucket", "NoSuchKey", "NoSuchUpload":
		return http.StatusNotFound
	case "BucketAlreadyExists", "BucketAlreadyOwnedByYou", "BucketNotEmpty":
		return http.StatusConflict
	case "PreconditionFailed":
		return http.StatusPreconditionFailed
	case "AccessDenied":
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}

func writeS3Error(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	writeXML(w, status, xmlError{Code: code, Message: msg})
}

func writeXML(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	_ = xml.NewEncoder(&buf).Encode(v)
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

type xmlError struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
}

type xmlLocationConstraint struct {
	XMLName xml.Name `xml:"LocationConstraint"`
	XMLNS   string   `xml:"xmlns,attr"`
	Region  string   `xml:",chardata"`
}

type xmlListAllMyBucketsResult struct {
	XMLName xml.Name   `xml:"ListAllMyBucketsResult"`
	XMLNS   string     `xml:"xmlns,attr"`
	Buckets xmlBuckets `xml:"Buckets"`
}

type xmlBuckets struct {
	Bucket []xmlBucket `xml:"Bucket"`
}

type xmlBucket struct {
	Name         string `xml:"Name"`
	CreationDate string `xml:"CreationDate,omitempty"`
}

type xmlListBucketResult struct {
	XMLName               xml.Name          `xml:"ListBucketResult"`
	XMLNS                 string            `xml:"xmlns,attr"`
	Name                  string            `xml:"Name"`
	Prefix                string            `xml:"Prefix"`
	Delimiter             string            `xml:"Delimiter,omitempty"`
	MaxKeys               int               `xml:"MaxKeys"`
	KeyCount              int               `xml:"KeyCount"`
	IsTruncated           bool              `xml:"IsTruncated"`
	NextMarker            string            `xml:"NextMarker,omitempty"`
	NextContinuationToken string            `xml:"NextContinuationToken,omitempty"`
	Contents              []xmlObject       `xml:"Contents"`
	CommonPrefixes        []xmlCommonPrefix `xml:"CommonPrefixes"`
}

type xmlObject struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified,omitempty"`
	ETag         string `xml:"ETag,omitempty"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass,omitempty"`
}

type xmlCommonPrefix struct {
	Prefix string `xml:"Prefix"`
}

type xmlCopyObjectResult struct {
	XMLName      xml.Name `xml:"CopyObjectResult"`
	XMLNS        string   `xml:"xmlns,attr"`
	LastModified string   `xml:"LastModified,omitempty"`
	ETag         string   `xml:"ETag,omitempty"`
}

type xmlDeleteRequest struct {
	Objects []struct {
		Key string `xml:"Key"`
	} `xml:"Object"`
}

type xmlDeleteResult struct {
	XMLName xml.Name           `xml:"DeleteResult"`
	XMLNS   string             `xml:"xmlns,attr"`
	Deleted []xmlDeletedObject `xml:"Deleted"`
}

type xmlDeletedObject struct {
	Key string `xml:"Key"`
}

type xmlInitiateMultipartUploadResult struct {
	XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
	XMLNS    string   `xml:"xmlns,attr"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadId string   `xml:"UploadId"`
}

type xmlListPartsResult struct {
	XMLName  xml.Name  `xml:"ListPartsResult"`
	XMLNS    string    `xml:"xmlns,attr"`
	Bucket   string    `xml:"Bucket"`
	Key      string    `xml:"Key"`
	UploadId string    `xml:"UploadId"`
	MaxParts int       `xml:"MaxParts"`
	Parts    []xmlPart `xml:"Part"`
}

type xmlPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
	Size       int64  `xml:"Size"`
}

type xmlCompleteMultipartUpload struct {
	Parts []struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	} `xml:"Part"`
}

type xmlCompleteMultipartUploadResult struct {
	XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
	XMLNS   string   `xml:"xmlns,attr"`
	Bucket  string   `xml:"Bucket"`
	Key     string   `xml:"Key"`
	ETag    string   `xml:"ETag"`
}
