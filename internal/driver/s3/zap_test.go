// Copyright (c) 2026 Hanzo AI Inc.

package s3

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/pq"
	"hanzo.ai/cloud/sdk/object"
	"hanzo.ai/cloud/sdk/object/objecttest"
	s3obj "hanzo.ai/s3/s3/svc/object"
	"zap-proto.io/go/transport"
)

// memObjectStore is a full in-memory s3obj.ObjectStore backing a live
// hanzo.ai/s3/s3/svc/object ZAP server (:18901 protocol) in tests.
type memObjectStore struct {
	mu      sync.Mutex
	buckets map[string]*memBucket
	uploads map[string]*memUpload
	nextID  int
}

type memBucket struct {
	created time.Time
	objects map[string]*memObj
}

type memObj struct {
	data         []byte
	etag         string
	contentType  string
	cacheControl string
	meta         map[string]string
	mod          time.Time
}

type memUpload struct {
	bucket       string
	key          string
	contentType  string
	cacheControl string
	meta         map[string]string
	parts        map[uint32]memPart
}

type memPart struct {
	data []byte
	etag string
	mod  time.Time
}

func newMemObjectStore() *memObjectStore {
	return &memObjectStore{
		buckets: map[string]*memBucket{},
		uploads: map[string]*memUpload{},
	}
}

func md5Hex(b []byte) string {
	h := md5.Sum(b)
	return hex.EncodeToString(h[:])
}

func cloneMeta(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[strings.ToLower(strings.Clone(k))] = strings.Clone(v)
	}
	return out
}

func (m *memObjectStore) BucketExists(_ context.Context, bucket string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.buckets[bucket]
	return ok, nil
}

func (m *memObjectStore) MakeBucket(_ context.Context, bucket, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[bucket]; ok {
		return s3obj.ErrBucketAlreadyOwnedByYou
	}
	m.buckets[strings.Clone(bucket)] = &memBucket{created: time.Now().UTC(), objects: map[string]*memObj{}}
	return nil
}

func (m *memObjectStore) ListBuckets(_ context.Context) ([]s3obj.BucketInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]s3obj.BucketInfo, 0, len(m.buckets))
	for name, b := range m.buckets {
		out = append(out, s3obj.BucketInfo{Name: name, CreationDate: b.created})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *memObjectStore) RemoveBucket(_ context.Context, bucket string, force bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.ErrNoSuchBucket
	}
	if !force && len(b.objects) > 0 {
		return s3obj.ErrBucketNotEmpty
	}
	delete(m.buckets, bucket)
	return nil
}

func (m *memObjectStore) Stat(_ context.Context, bucket, key string) (s3obj.ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.ObjectInfo{}, s3obj.ErrNoSuchBucket
	}
	o, ok := b.objects[key]
	if !ok {
		return s3obj.ObjectInfo{}, s3obj.ErrNoSuchKey
	}
	return s3obj.ObjectInfo{
		Key:          key,
		Size:         int64(len(o.data)),
		ETag:         o.etag,
		ContentType:  o.contentType,
		CacheControl: o.cacheControl,
		Metadata:     cloneMeta(o.meta),
		LastModified: o.mod,
	}, nil
}

func (m *memObjectStore) Get(_ context.Context, bucket, key string, opts s3obj.GetOptions) (s3obj.GetResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.GetResult{}, s3obj.ErrNoSuchBucket
	}
	o, ok := b.objects[key]
	if !ok {
		return s3obj.GetResult{}, s3obj.ErrNoSuchKey
	}
	if opts.IfMatch != "" && strings.Trim(opts.IfMatch, `"`) != o.etag {
		return s3obj.GetResult{}, s3obj.ErrPreconditionFailed
	}
	if opts.IfNoneMatch != "" && strings.Trim(opts.IfNoneMatch, `"`) == o.etag {
		return s3obj.GetResult{}, s3obj.ErrNotModified
	}
	data := o.data
	var partial bool
	var rs, re int64
	if opts.HasRange {
		n := int64(len(o.data))
		start := opts.RangeStart
		end := opts.RangeEnd
		if end < 0 || end >= n {
			end = n - 1
		}
		if start < 0 || start >= n || start > end {
			return s3obj.GetResult{}, s3obj.ErrInvalidRange
		}
		data = o.data[start : end+1]
		partial = true
		rs, re = start, end
	}
	return s3obj.GetResult{
		ObjectInfo: s3obj.ObjectInfo{
			Key:          key,
			Size:         int64(len(o.data)),
			ETag:         o.etag,
			ContentType:  o.contentType,
			CacheControl: o.cacheControl,
			Metadata:     cloneMeta(o.meta),
			LastModified: o.mod,
		},
		Data:              append([]byte(nil), data...),
		IsPartial:         partial,
		ContentRangeStart: rs,
		ContentRangeEnd:   re,
	}, nil
}

func (m *memObjectStore) Put(_ context.Context, bucket, key string, data []byte, opts s3obj.PutOptions) (s3obj.PutResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.PutResult{}, s3obj.ErrNoSuchBucket
	}
	existing, exists := b.objects[key]
	if opts.IfNoneMatch == "*" && exists {
		return s3obj.PutResult{}, s3obj.ErrPreconditionFailed
	}
	if opts.IfMatch != "" {
		if !exists || existing.etag != strings.Trim(opts.IfMatch, `"`) {
			return s3obj.PutResult{}, s3obj.ErrPreconditionFailed
		}
	}
	cp := append([]byte(nil), data...)
	etag := md5Hex(cp)
	now := time.Now().UTC()
	b.objects[strings.Clone(key)] = &memObj{
		data:         cp,
		etag:         etag,
		contentType:  strings.Clone(opts.ContentType),
		cacheControl: strings.Clone(opts.CacheControl),
		meta:         cloneMeta(opts.Metadata),
		mod:          now,
	}
	return s3obj.PutResult{ETag: etag, Size: int64(len(cp)), LastModified: now}, nil
}

func (m *memObjectStore) Delete(_ context.Context, bucket, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.buckets[bucket]
	if !ok {
		return false, s3obj.ErrNoSuchBucket
	}
	_, existed := b.objects[key]
	delete(b.objects, key)
	return existed, nil
}

func (m *memObjectStore) List(_ context.Context, bucket string, opts s3obj.ListOptions) (s3obj.ListResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.ListResult{}, s3obj.ErrNoSuchBucket
	}
	keys := make([]string, 0, len(b.objects))
	for k := range b.objects {
		if strings.HasPrefix(k, opts.Prefix) && k > opts.Marker {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	maxKeys := int(opts.MaxKeys)
	if maxKeys <= 0 {
		maxKeys = 1000
	}
	var res s3obj.ListResult
	seenPrefixes := map[string]bool{}
	count := 0
	for i, k := range keys {
		if opts.Delimiter != "" {
			rest := strings.TrimPrefix(k, opts.Prefix)
			if idx := strings.Index(rest, opts.Delimiter); idx >= 0 {
				cp := opts.Prefix + rest[:idx+len(opts.Delimiter)]
				if !seenPrefixes[cp] {
					seenPrefixes[cp] = true
					res.CommonPrefixes = append(res.CommonPrefixes, cp)
					count++
				}
				if count >= maxKeys && i < len(keys)-1 {
					res.IsTruncated = true
					res.NextMarker = k
					break
				}
				continue
			}
		}
		o := b.objects[k]
		res.Objects = append(res.Objects, s3obj.ObjectInfo{
			Key:          k,
			Size:         int64(len(o.data)),
			ETag:         o.etag,
			ContentType:  o.contentType,
			CacheControl: o.cacheControl,
			Metadata:     cloneMeta(o.meta),
			LastModified: o.mod,
		})
		count++
		if count >= maxKeys && i < len(keys)-1 {
			res.IsTruncated = true
			res.NextMarker = k
			break
		}
	}
	return res, nil
}

func (m *memObjectStore) CreateMultipartUpload(_ context.Context, bucket, key string, opts s3obj.PutOptions) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[bucket]; !ok {
		return "", s3obj.ErrNoSuchBucket
	}
	m.nextID++
	id := "u-" + strconv.Itoa(m.nextID)
	m.uploads[id] = &memUpload{
		bucket:       strings.Clone(bucket),
		key:          strings.Clone(key),
		contentType:  strings.Clone(opts.ContentType),
		cacheControl: strings.Clone(opts.CacheControl),
		meta:         cloneMeta(opts.Metadata),
		parts:        map[uint32]memPart{},
	}
	return id, nil
}

func (m *memObjectStore) UploadPart(_ context.Context, bucket, key, uploadID string, partNumber uint32, data []byte) (s3obj.PartInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[uploadID]
	if !ok || u.bucket != bucket || u.key != key {
		return s3obj.PartInfo{}, s3obj.ErrNoSuchUpload
	}
	cp := append([]byte(nil), data...)
	etag := md5Hex(cp)
	now := time.Now().UTC()
	u.parts[partNumber] = memPart{data: cp, etag: etag, mod: now}
	return s3obj.PartInfo{PartNumber: partNumber, ETag: etag, Size: int64(len(cp)), LastModified: now}, nil
}

func (m *memObjectStore) CompleteMultipartUpload(_ context.Context, bucket, key, uploadID string, parts []s3obj.CompletedPart) (s3obj.PutResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.PutResult{}, s3obj.ErrNoSuchBucket
	}
	u, ok := m.uploads[uploadID]
	if !ok || u.bucket != bucket || u.key != key {
		return s3obj.PutResult{}, s3obj.ErrNoSuchUpload
	}
	var buf bytes.Buffer
	var etagHash bytes.Buffer
	for _, p := range parts {
		mp, ok := u.parts[p.PartNumber]
		if !ok || strings.Trim(p.ETag, `"`) != mp.etag {
			return s3obj.PutResult{}, s3obj.ErrInvalidPart
		}
		buf.Write(mp.data)
		raw, _ := hex.DecodeString(mp.etag)
		etagHash.Write(raw)
	}
	etag := fmt.Sprintf("%s-%d", md5Hex(etagHash.Bytes()), len(parts))
	now := time.Now().UTC()
	b.objects[strings.Clone(key)] = &memObj{
		data:         buf.Bytes(),
		etag:         etag,
		contentType:  u.contentType,
		cacheControl: u.cacheControl,
		meta:         cloneMeta(u.meta),
		mod:          now,
	}
	delete(m.uploads, uploadID)
	return s3obj.PutResult{ETag: etag, Size: int64(buf.Len()), LastModified: now}, nil
}

func (m *memObjectStore) AbortMultipartUpload(_ context.Context, bucket, key, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[uploadID]
	if !ok || u.bucket != bucket || u.key != key {
		return s3obj.ErrNoSuchUpload
	}
	delete(m.uploads, uploadID)
	return nil
}

func (m *memObjectStore) ListParts(_ context.Context, bucket, key, uploadID string, marker, maxParts uint32) (s3obj.ListPartsResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[uploadID]
	if !ok || u.bucket != bucket || u.key != key {
		return s3obj.ListPartsResult{}, s3obj.ErrNoSuchUpload
	}
	nums := make([]int, 0, len(u.parts))
	for n := range u.parts {
		if n > marker {
			nums = append(nums, int(n))
		}
	}
	sort.Ints(nums)
	limit := int(maxParts)
	if limit <= 0 {
		limit = 1000
	}
	var out s3obj.ListPartsResult
	for i, n := range nums {
		p := u.parts[uint32(n)]
		out.Parts = append(out.Parts, s3obj.PartInfo{
			PartNumber:   uint32(n),
			ETag:         p.etag,
			Size:         int64(len(p.data)),
			LastModified: p.mod,
		})
		if len(out.Parts) >= limit && i < len(nums)-1 {
			out.IsTruncated = true
			out.NextPartNumberMarker = uint32(n)
			break
		}
	}
	return out, nil
}

func mintMLDSA65Files(tb testing.TB, dir string) (caFile, cliCertFile, cliKeyFile string, caPool *x509.CertPool, srvCert tls.Certificate) {
	tb.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		tb.Fatalf("mldsa CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-s3-zap-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		tb.Fatalf("create CA: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		tb.Fatalf("parse CA: %v", err)
	}
	caFile = filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		tb.Fatal(err)
	}
	caPool = x509.NewCertPool()
	caPool.AddCert(caCert)

	mint := func(serial int64, name string, eku x509.ExtKeyUsage) (string, string, tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			tb.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			DNSNames:     []string{"localhost", name},
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			tb.Fatal(err)
		}
		kb, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			tb.Fatal(err)
		}
		cf := filepath.Join(dir, name+".crt")
		kf := filepath.Join(dir, name+".key")
		if err := os.WriteFile(cf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			tb.Fatal(err)
		}
		pair, err := tls.LoadX509KeyPair(cf, kf)
		if err != nil {
			tb.Fatal(err)
		}
		return cf, kf, pair
	}

	_, _, srvCert = mint(2, "s3.hanzo.svc", x509.ExtKeyUsageServerAuth)
	cliCertFile, cliKeyFile, _ = mint(3, "cloud.hanzo.svc", x509.ExtKeyUsageClientAuth)
	return
}

func mintP256Files(tb testing.TB, dir string) (caFile, certFile, keyFile string, srvCert tls.Certificate) {
	tb.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(10),
		Subject:               pkix.Name{CommonName: "classical-p256"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		tb.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		tb.Fatal(err)
	}
	caFile = filepath.Join(dir, "p256-ca.crt")
	certFile = filepath.Join(dir, "p256.crt")
	keyFile = filepath.Join(dir, "p256.key")
	_ = os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600)
	srvCert, err = tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		tb.Fatal(err)
	}
	return
}

func clearZAPEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"S3_ZAP_ENDPOINT",
		"S3_ZAP_ADDR",
		envS3ZAPTLSCert, envS3ZAPTLSKey, envS3ZAPTLSCA, envS3ZAPTLSServerName,
		envHanzoZAPTLSCert, envHanzoZAPTLSKey, envHanzoZAPTLSCA, envHanzoZAPTLSServerName,
		envHanzoPQTLSDIR, pq.RequirePQEnv,
	} {
		t.Setenv(k, "")
	}
}

func TestZAPStore_PurePQ_ConformanceAndAuth(t *testing.T) {
	clearZAPEnv(t)
	dir := t.TempDir()
	caFile, cliCert, cliKey, caPool, srvCert := mintMLDSA65Files(t, dir)

	mem := newMemObjectStore()
	auth := s3obj.AuthorizerFunc(func(_ context.Context, creds s3obj.Credentials, _, _, _ string) error {
		if creds.AccessKey != "AKIATEST" || creds.SecretKey != "secrettest" {
			return s3obj.ErrAccessDenied
		}
		return nil
	})
	srv, err := s3obj.ServePurePQ("tcp", "127.0.0.1:0", mem, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    caPool,
	}, s3obj.WithAuthorizer(auth))
	if err != nil {
		t.Fatalf("ServePurePQ: %v", err)
	}
	defer srv.Close()

	t.Setenv("S3_ADMIN_ENDPOINT", "127.0.0.1:1") // unreachable HTTP port proves ZAP is used, never HTTP
	t.Setenv("S3_ZAP_ENDPOINT", "zap+pq://"+srv.Addr().String())
	t.Setenv("S3_ADMIN_ACCESS_KEY", "AKIATEST")
	t.Setenv("S3_ADMIN_SECRET_KEY", "secrettest")
	t.Setenv("S3_PUBLIC_ENDPOINT", "https://s3.example.test")
	t.Setenv(envS3ZAPTLSCA, caFile)
	t.Setenv(envS3ZAPTLSCert, cliCert)
	t.Setenv(envS3ZAPTLSKey, cliKey)

	a := New()
	if !a.ZAPConfigured() {
		t.Fatal("expected Admin.ZAPConfigured() == true")
	}
	st, err := Open(a)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	zs, ok := st.(*zapStore)
	if !ok {
		t.Fatalf("Open returned %T, want *zapStore", st)
	}
	defer zs.Close()

	// Run the entire sdk/object conformance suite (Put/Get/Range/Stat/Remove/List/Copy/CAS/Multipart).
	objecttest.Run(t, zs, objecttest.Options{Conditional: true, Links: false})

	// Verify the live connection negotiated 100% Pure-PQ TLS 1.3 (MLKEM1024 + ML-DSA-65).
	if err := transport.VerifyPurePQTLSState(zs.TLSState()); err != nil {
		t.Fatalf("VerifyPurePQTLSState: %v", err)
	}

	// Verify presigned browser links still sign locally for the public host.
	link, err := zs.Share(context.Background(), object.Share{Bucket: "bkt", Key: "k", TTL: time.Minute})
	if err != nil || !strings.HasPrefix(link.URL, "https://s3.example.test/") {
		t.Fatalf("Share = %+v, err=%v", link, err)
	}

	// Verify multipart Begin -> UploadPart (via direct ZAP client) -> Parts -> Join -> Stat.
	ctx := context.Background()
	if err := zs.Ensure(ctx, "mp-bkt"); err != nil {
		t.Fatal(err)
	}
	uploadID, err := zs.Begin(ctx, "mp-bkt", "joined.bin", object.Put{ContentType: "application/octet-stream"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	p1, err := mem.UploadPart(ctx, "mp-bkt", "joined.bin", uploadID, 1, []byte("hello-"))
	if err != nil {
		t.Fatal(err)
	}
	p2, err := mem.UploadPart(ctx, "mp-bkt", "joined.bin", uploadID, 2, []byte("zap"))
	if err != nil {
		t.Fatal(err)
	}
	listed, err := zs.Parts(ctx, "mp-bkt", "joined.bin", uploadID)
	if err != nil || len(listed) != 2 || listed[0].Number != 1 || listed[1].Number != 2 {
		t.Fatalf("Parts = %+v, err=%v", listed, err)
	}
	joined, err := zs.Join(ctx, "mp-bkt", "joined.bin", uploadID, []object.Part{
		{Number: 1, ETag: p1.ETag},
		{Number: 2, ETag: p2.ETag},
	})
	if err != nil || joined.Size != 9 {
		t.Fatalf("Join = %+v, err=%v", joined, err)
	}
	body, err := zs.Open(ctx, "mp-bkt", "joined.bin", object.Get{})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(body)
	_ = body.Close()
	if string(got) != "hello-zap" {
		t.Fatalf("joined body = %q, want hello-zap", got)
	}

	// Verify wrong credentials fail closed with ErrRefused (403 AccessDenied).
	t.Setenv("S3_ADMIN_SECRET_KEY", "wrong-secret")
	badStore, err := Open(New())
	if err != nil {
		t.Fatal(err)
	}
	defer badStore.(*zapStore).Close()
	if _, err := badStore.Buckets(ctx); !object.Refused(err) {
		t.Fatalf("wrong creds: err = %v, want object.Refused", err)
	}
}

func TestZAPStore_ConcurrentRace_AndReconnect(t *testing.T) {
	clearZAPEnv(t)
	dir := t.TempDir()
	caFile, cliCert, cliKey, caPool, srvCert := mintMLDSA65Files(t, dir)

	mem := newMemObjectStore()
	srv, err := s3obj.ServePurePQ("tcp", "127.0.0.1:0", mem, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    caPool,
	})
	if err != nil {
		t.Fatalf("ServePurePQ: %v", err)
	}
	defer srv.Close()

	// Exercise HANZO_PQ_TLS_DIR discovery and S3_ADMIN_ENDPOINT=zap+pq:// auto-selection.
	tlsDir := t.TempDir()
	for dst, src := range map[string]string{
		"ca.crt":  caFile,
		"tls.crt": cliCert,
		"tls.key": cliKey,
	} {
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tlsDir, dst), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("S3_ADMIN_ENDPOINT", "zap+pq://"+srv.Addr().String())
	t.Setenv("S3_ADMIN_ACCESS_KEY", "AKIATEST")
	t.Setenv("S3_ADMIN_SECRET_KEY", "secrettest")
	t.Setenv(envHanzoPQTLSDIR, tlsDir)

	st, err := Open(New())
	if err != nil {
		t.Fatalf("Open via zap+pq:// S3_ADMIN_ENDPOINT: %v", err)
	}
	zs := st.(*zapStore)
	defer zs.Close()

	ctx := context.Background()
	if err := zs.Ensure(ctx, "race"); err != nil {
		t.Fatal(err)
	}

	const workers = 16
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("k/%02d", idx)
			val := fmt.Sprintf("payload-%02d", idx)
			if _, err := zs.Put(ctx, "race", key, strings.NewReader(val), int64(len(val)), object.Put{ContentType: "text/plain"}); err != nil {
				t.Errorf("put %s: %v", key, err)
				return
			}
			st, err := zs.Stat(ctx, "race", key)
			if err != nil || st.Size != int64(len(val)) {
				t.Errorf("stat %s: %+v %v", key, st, err)
				return
			}
			body, err := zs.Open(ctx, "race", key, object.Get{})
			if err != nil {
				t.Errorf("open %s: %v", key, err)
				return
			}
			got, _ := io.ReadAll(body)
			_ = body.Close()
			if string(got) != val {
				t.Errorf("get %s = %q, want %q", key, got, val)
			}
		}(i)
	}
	wg.Wait()

	// List all keys.
	var count int
	for _, err := range zs.List(ctx, "race", object.List{Prefix: "k/"}) {
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		count++
	}
	if count != workers {
		t.Fatalf("list count = %d, want %d", count, workers)
	}

	// Simulate connection drop and verify transparent redial on next RPC.
	_ = zs.Close()
	if ok, err := zs.Has(ctx, "race"); err != nil || !ok {
		t.Fatalf("after reconnect Has(race) = %v, %v", ok, err)
	}
	for i := 0; i < workers; i++ {
		if err := zs.Remove(ctx, "race", fmt.Sprintf("k/%02d", i)); err != nil {
			t.Fatalf("remove %d: %v", i, err)
		}
	}
}

func TestZAPStore_FailClosedSecurityAndHTTPFallback(t *testing.T) {
	clearZAPEnv(t)

	t.Run("http_fallback_when_zap_unset", func(t *testing.T) {
		clearZAPEnv(t)
		var httpHits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits++
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		t.Setenv("S3_ADMIN_ENDPOINT", strings.TrimPrefix(srv.URL, "http://"))
		t.Setenv("S3_ADMIN_ACCESS_KEY", "id")
		t.Setenv("S3_ADMIN_SECRET_KEY", "secret")
		t.Setenv("S3_SECURE", "false")

		a := New()
		if a.ZAPConfigured() {
			t.Fatal("ZAPConfigured must be false for HTTP endpoint")
		}
		st, err := Open(a)
		if err != nil {
			t.Fatalf("Open HTTP fallback: %v", err)
		}
		if _, ok := st.(*store); !ok {
			t.Fatalf("Open returned %T, want HTTP *store fallback", st)
		}
		ok, err := st.Has(context.Background(), "fallback-bkt")
		if err != nil || !ok || httpHits == 0 {
			t.Fatalf("HTTP fallback Has = %v, %v (hits=%d)", ok, err, httpHits)
		}
	})

	t.Run("plaintext_and_classical_downgrade_refused_unconditionally", func(t *testing.T) {
		for _, ep := range []string{
			"zap://127.0.0.1:18901",
			"zap://s3.hanzo.svc:18901",
			"zap://s3.zt",
			"zap+tls://127.0.0.1:18901",
			"zap+tls://s3.zt",
			"http://s3.hanzo.svc:9000",
			"https://s3.hanzo.svc:9000",
		} {
			clearZAPEnv(t)
			t.Setenv("S3_ZAP_ENDPOINT", ep)
			t.Setenv("S3_ADMIN_ACCESS_KEY", "id")
			t.Setenv("S3_ADMIN_SECRET_KEY", "secret")

			_, err := Open(New())
			if !errors.Is(err, transport.ErrPurePQRequired) || !errors.Is(err, pq.ErrPQRequired) {
				t.Fatalf("Open(%q) without any toggle: err=%v, want ErrPurePQRequired/ErrPQRequired", ep, err)
			}
		}
	})

	t.Run("internal_hanzo_s3_defaults_to_pure_pq_zap_and_byo_stays_http", func(t *testing.T) {
		internalCases := []struct {
			adminEP string
			wantZAP string
		}{
			{"", "zap+pq://s3.hanzo.svc:18901"},
			{"s3.hanzo.svc:9000", "zap+pq://s3.hanzo.svc:18901"},
			{"http://s3.hanzo.svc.cluster.local:9000", "zap+pq://s3.hanzo.svc.cluster.local:18901"},
			{"s3-ha.hanzo.svc.cluster.local:9005", "zap+pq://s3.hanzo.svc.cluster.local:18901"},
			{"s3-archive.hanzo.svc:9000", "zap+pq://s3-archive.hanzo.svc:18911"},
			{"127.0.0.1:18901", "zap+pq://127.0.0.1:18901"},
		}
		for _, tc := range internalCases {
			clearZAPEnv(t)
			t.Setenv("S3_ADMIN_ENDPOINT", tc.adminEP)
			t.Setenv("S3_ADMIN_ACCESS_KEY", "id")
			t.Setenv("S3_ADMIN_SECRET_KEY", "secret")

			a := New()
			if !a.ZAPConfigured() || a.ZAPEndpoint() != tc.wantZAP {
				t.Fatalf("S3_ADMIN_ENDPOINT=%q => ZAPConfigured=%t ZAPEndpoint=%q, want true %q",
					tc.adminEP, a.ZAPConfigured(), a.ZAPEndpoint(), tc.wantZAP)
			}
			st, err := Open(a)
			if err != nil {
				t.Fatalf("Open(%q): %v", tc.adminEP, err)
			}
			zs, ok := st.(*zapStore)
			if !ok {
				t.Fatalf("Open(%q) returned %T, want *zapStore", tc.adminEP, st)
			}
			if zs.Lanes() != transport.DefaultLanes() {
				t.Fatalf("Lanes() = %d, want %d", zs.Lanes(), transport.DefaultLanes())
			}
			_ = zs.Close()
		}

		// S3_ZAP_ADDR alias selects Pure-PQ ZAP unconditionally.
		clearZAPEnv(t)
		t.Setenv("S3_ADMIN_ENDPOINT", "s3.amazonaws.com")
		t.Setenv("S3_ZAP_ADDR", "s3.hanzo.svc.cluster.local:18901")
		t.Setenv("S3_ADMIN_ACCESS_KEY", "id")
		t.Setenv("S3_ADMIN_SECRET_KEY", "secret")
		a := New()
		if !a.ZAPConfigured() || a.ZAPEndpoint() != "s3.hanzo.svc.cluster.local:18901" {
			t.Fatalf("S3_ZAP_ADDR => ZAPConfigured=%t ZAPEndpoint=%q", a.ZAPConfigured(), a.ZAPEndpoint())
		}
		st, err := Open(a)
		if err != nil {
			t.Fatalf("Open(S3_ZAP_ADDR): %v", err)
		}
		if _, ok := st.(*zapStore); !ok {
			t.Fatalf("Open(S3_ZAP_ADDR) returned %T, want *zapStore", st)
		}
		_ = st.(*zapStore).Close()

		// External BYO S3 endpoints preserve external HTTP S3 adapter cleanly.
		for _, byo := range []string{"s3.amazonaws.com", "s3.us-west-2.amazonaws.com", "minio.customer.internal:9000"} {
			clearZAPEnv(t)
			t.Setenv("S3_ADMIN_ENDPOINT", byo)
			t.Setenv("S3_ADMIN_ACCESS_KEY", "id")
			t.Setenv("S3_ADMIN_SECRET_KEY", "secret")
			a := New()
			if a.ZAPConfigured() {
				t.Fatalf("BYO S3 endpoint %q must stay on external HTTP S3 adapter, got ZAPEndpoint=%q", byo, a.ZAPEndpoint())
			}
		}
	})

	t.Run("pure_pq_rejects_p256_client_cert", func(t *testing.T) {
		clearZAPEnv(t)
		dir := t.TempDir()
		p256CA, p256Cert, p256Key, _ := mintP256Files(t, dir)
		t.Setenv("S3_ZAP_ENDPOINT", "zap+pq://127.0.0.1:18901")
		t.Setenv("S3_ADMIN_ACCESS_KEY", "id")
		t.Setenv("S3_ADMIN_SECRET_KEY", "secret")
		t.Setenv(envS3ZAPTLSCA, p256CA)
		t.Setenv(envS3ZAPTLSCert, p256Cert)
		t.Setenv(envS3ZAPTLSKey, p256Key)

		if _, err := Open(New()); !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("Open zap+pq with P-256 client cert: err=%v, want ErrPurePQRequired", err)
		}
	})

	t.Run("pure_pq_rejects_plaintext_tcp_server", func(t *testing.T) {
		clearZAPEnv(t)
		dir := t.TempDir()
		caFile, cliCert, cliKey, _, _ := mintMLDSA65Files(t, dir)

		// Spin up a plaintext (non-TLS) ZAP object server.
		mem := newMemObjectStore()
		plainSrv, err := s3obj.Serve("tcp", "127.0.0.1:0", mem)
		if err != nil {
			t.Fatal(err)
		}
		defer plainSrv.Close()

		t.Setenv("S3_ZAP_ADDR", plainSrv.Addr().String())
		t.Setenv("S3_ADMIN_ACCESS_KEY", "id")
		t.Setenv("S3_ADMIN_SECRET_KEY", "secret")
		t.Setenv(envS3ZAPTLSCA, caFile)
		t.Setenv(envS3ZAPTLSCert, cliCert)
		t.Setenv(envS3ZAPTLSKey, cliKey)

		st, err := Open(New())
		if err != nil {
			t.Fatal(err)
		}
		defer st.(*zapStore).Close()
		if _, err := st.Has(context.Background(), "bkt"); err == nil {
			t.Fatal("Pure-PQ ZAP client MUST reject plaintext TCP ZAP server")
		}
	})

	t.Run("pure_pq_rejects_hybrid_x25519mlkem768_server", func(t *testing.T) {
		clearZAPEnv(t)
		dir := t.TempDir()
		caFile, cliCert, cliKey, caPool, srvCert := mintMLDSA65Files(t, dir)

		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		hybridLn := tls.NewListener(rawLn, &tls.Config{
			Certificates:     []tls.Certificate{srvCert},
			ClientCAs:        caPool,
			ClientAuth:       tls.RequireAndVerifyClientCert,
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		})
		defer hybridLn.Close()
		go func() {
			for {
				c, err := hybridLn.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(io.Discard, nc)
				}(c)
			}
		}()

		t.Setenv("S3_ZAP_ENDPOINT", "zap+pq://"+rawLn.Addr().String())
		t.Setenv("S3_ADMIN_ACCESS_KEY", "id")
		t.Setenv("S3_ADMIN_SECRET_KEY", "secret")
		t.Setenv(envS3ZAPTLSCA, caFile)
		t.Setenv(envS3ZAPTLSCert, cliCert)
		t.Setenv(envS3ZAPTLSKey, cliKey)

		st, err := Open(New())
		if err != nil {
			t.Fatal(err)
		}
		defer st.(*zapStore).Close()
		if _, err := st.Has(context.Background(), "bkt"); err == nil {
			t.Fatal("Pure-PQ ZAP client MUST reject hybrid X25519MLKEM768-only server")
		}
	})

	t.Run("pure_pq_rejects_classical_server", func(t *testing.T) {
		clearZAPEnv(t)
		dir := t.TempDir()
		caFile, cliCert, cliKey, _, _ := mintMLDSA65Files(t, dir)
		_, _, _, p256SrvCert := mintP256Files(t, dir)

		// Spin up a classical TLS 1.3 (CurveP256 + P-256 cert) ZAP server.
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		classicalLn := tls.NewListener(rawLn, &tls.Config{
			Certificates:     []tls.Certificate{p256SrvCert},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.CurveP256},
		})
		defer classicalLn.Close()
		go func() {
			for {
				c, err := classicalLn.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(io.Discard, nc)
				}(c)
			}
		}()

		t.Setenv("S3_ZAP_ENDPOINT", "zap+pq://"+rawLn.Addr().String())
		t.Setenv("S3_ADMIN_ACCESS_KEY", "id")
		t.Setenv("S3_ADMIN_SECRET_KEY", "secret")
		t.Setenv(envS3ZAPTLSCA, caFile)
		t.Setenv(envS3ZAPTLSCert, cliCert)
		t.Setenv(envS3ZAPTLSKey, cliKey)

		st, err := Open(New())
		if err != nil {
			t.Fatal(err)
		}
		defer st.(*zapStore).Close()
		if _, err := st.Has(context.Background(), "bkt"); err == nil {
			t.Fatal("zap+pq:// MUST reject classical P-256 server")
		}
	})
}

func TestS3ZAP_ZTServiceParsingAndPurePQDial(t *testing.T) {
	t.Run("uri_parsing", func(t *testing.T) {
		cases := []struct {
			raw      string
			wantAddr string
			wantZT   string
		}{
			{"zt://s3", "zt://s3", "s3"},
			{"zt://s3.zt", "zt://s3", "s3"},
			{"zap+pq+zt://s3", "zt://s3", "s3"},
			{"zap+purepq+zt://s3", "zt://s3", "s3"},
			{"zap+zt://s3", "zt://s3", "s3"},
			{"zap+pq://s3.zt", "zt://s3", "s3"},
			{"zap+pq://s3.zt:18901", "zt://s3", "s3"},
			{"zap+pq://s3.hanzo.svc.cluster.local:18901", "s3.hanzo.svc.cluster.local:18901", ""},
			{"s3.hanzo.svc.cluster.local:18901", "s3.hanzo.svc.cluster.local:18901", ""},
			{"s3.hanzo.svc.cluster.local", "s3.hanzo.svc.cluster.local:18901", ""},
			{"s3-archive.hanzo.svc.cluster.local", "s3-archive.hanzo.svc.cluster.local:18911", ""},
		}
		for _, tc := range cases {
			addr, ztSvc, err := parseZAPEndpoint(tc.raw)
			if err != nil {
				t.Errorf("parseZAPEndpoint(%q) unexpected err: %v", tc.raw, err)
				continue
			}
			if addr != tc.wantAddr || ztSvc != tc.wantZT {
				t.Errorf("parseZAPEndpoint(%q) = (addr=%q, zt=%q), want (addr=%q, zt=%q)", tc.raw, addr, ztSvc, tc.wantAddr, tc.wantZT)
			}
		}
		for _, bad := range []string{"zap+tls://s3.zt", "zap://s3.zt", "zap://127.0.0.1:18901", "zap+tls://127.0.0.1:18901"} {
			if _, _, err := parseZAPEndpoint(bad); !errors.Is(err, transport.ErrPurePQRequired) {
				t.Errorf("parseZAPEndpoint(%q) err=%v, want ErrPurePQRequired", bad, err)
			}
		}
	})

	t.Run("end_to_end_zt_s3_pure_pq_mtls", func(t *testing.T) {
		clearZAPEnv(t)
		dir := t.TempDir()

		// Mint ML-DSA-65 mesh cert matching Secret/hanzo-pq-zap-tls (CN=hanzo-pq-zap.internal).
		caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		caTmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "hanzo-pq-ca"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		caCert, err := x509.ParseCertificate(caDER)
		if err != nil {
			t.Fatal(err)
		}
		caPool := x509.NewCertPool()
		caPool.AddCert(caCert)
		caFile := filepath.Join(dir, "ca.crt")
		if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
			t.Fatal(err)
		}

		leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		leafTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(2),
			Subject:      pkix.Name{CommonName: "hanzo-pq-zap.internal"},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
			DNSNames:     []string{"hanzo-pq-zap.internal", "s3"},
		}
		leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		leafKeyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
		if err != nil {
			t.Fatal(err)
		}
		certFile := filepath.Join(dir, "tls.crt")
		keyFile := filepath.Join(dir, "tls.key")
		if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafKeyDER}), 0o600); err != nil {
			t.Fatal(err)
		}
		meshCert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			t.Fatal(err)
		}

		mem := newMemObjectStore()
		srv, err := s3obj.ServePurePQ("tcp", "127.0.0.1:0", mem, &tls.Config{
			Certificates: []tls.Certificate{meshCert},
			ClientCAs:    caPool,
		})
		if err != nil {
			t.Fatalf("ServePurePQ: %v", err)
		}
		defer srv.Close()

		t.Setenv("S3_ZAP_ENDPOINT", "zt://s3")
		t.Setenv("S3_ADMIN_ACCESS_KEY", "ak-zt")
		t.Setenv("S3_ADMIN_SECRET_KEY", "sk-zt")
		t.Setenv(envHanzoPQTLSDIR, dir)

		st, err := Open(New())
		if err != nil {
			t.Fatalf("Open(zt://s3): %v", err)
		}
		zs := st.(*zapStore)
		defer zs.Close()

		var mu sync.Mutex
		var dialed []string
		zs.ztDial = func(ctx context.Context, service string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, service)
			mu.Unlock()
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", srv.Addr().String())
		}

		ctx := context.Background()
		if err := st.Ensure(ctx, "zt-bucket"); err != nil {
			t.Fatalf("Ensure over zt://s3: %v", err)
		}
		payload := []byte("zero-trust-pq-s3-payload")
		if _, err := st.Put(ctx, "zt-bucket", "hello.txt", bytes.NewReader(payload), int64(len(payload)), object.Put{ContentType: "text/plain"}); err != nil {
			t.Fatalf("Put over zt://s3: %v", err)
		}
		body, err := st.Open(ctx, "zt-bucket", "hello.txt", object.Get{})
		if err != nil {
			t.Fatalf("Open over zt://s3: %v", err)
		}
		got, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("Open got %q, want %q", got, payload)
		}
		mu.Lock()
		gotDialed := append([]string(nil), dialed...)
		mu.Unlock()
		if len(gotDialed) != zs.Lanes() {
			t.Fatalf("ztDial count = %d (%v), want %d striped lanes reused across RPCs", len(gotDialed), gotDialed, zs.Lanes())
		}
		for i, svc := range gotDialed {
			if svc != "s3" {
				t.Fatalf("ztDial[%d] = %q, want %q", i, svc, "s3")
			}
		}
	})

	t.Run("zt_s3_rejects_classical_server", func(t *testing.T) {
		clearZAPEnv(t)
		dir := t.TempDir()
		caFile, cliCert, cliKey, _, _ := mintMLDSA65Files(t, dir)
		_, _, _, p256SrvCert := mintP256Files(t, dir)

		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		classicalLn := tls.NewListener(rawLn, &tls.Config{
			Certificates:     []tls.Certificate{p256SrvCert},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.CurveP256},
		})
		defer classicalLn.Close()
		go func() {
			for {
				c, err := classicalLn.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(io.Discard, nc)
				}(c)
			}
		}()

		t.Setenv("S3_ZAP_ENDPOINT", "zt://s3")
		t.Setenv("S3_ADMIN_ACCESS_KEY", "ak-zt")
		t.Setenv("S3_ADMIN_SECRET_KEY", "sk-zt")
		t.Setenv(envS3ZAPTLSCA, caFile)
		t.Setenv(envS3ZAPTLSCert, cliCert)
		t.Setenv(envS3ZAPTLSKey, cliKey)

		st, err := Open(New())
		if err != nil {
			t.Fatal(err)
		}
		zs := st.(*zapStore)
		defer zs.Close()
		zs.ztDial = func(ctx context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", rawLn.Addr().String())
		}
		if _, err := st.Has(context.Background(), "bkt"); err == nil {
			t.Fatal("zt://s3 MUST reject classical P-256 server")
		}
	})
}

func BenchmarkS3_Loopback_PurePQZAP_vs_HTTP(b *testing.B) {
	dir := b.TempDir()
	caFile, cliCert, cliKey, caPool, srvCert := mintMLDSA65Files(b, dir)
	mem := newMemObjectStore()
	_ = mem.MakeBucket(context.Background(), "bench", "us-east-1")

	zapSrv, err := s3obj.ServePurePQ("tcp", "127.0.0.1:0", mem, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    caPool,
	})
	if err != nil {
		b.Fatalf("ServePurePQ: %v", err)
	}
	defer zapSrv.Close()

	// Minimal in-memory HTTP S3 server for loopback comparison (PUT/GET).
	var httpMu sync.RWMutex
	httpData := map[string][]byte{}
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			etag := md5Hex(body)
			httpMu.Lock()
			httpData[key] = body
			httpMu.Unlock()
			w.Header().Set("ETag", `"`+etag+`"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			httpMu.RLock()
			data, ok := httpData[key]
			httpMu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", `"`+md5Hex(data)+`"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer httpSrv.Close()

	for _, sz := range []int{4 << 10, 64 << 10} {
		payload := bytes.Repeat([]byte("z"), sz)
		label := fmt.Sprintf("%dKiB", sz>>10)

		b.Run("PurePQ_ZAP_PutGet_"+label, func(b *testing.B) {
			b.Setenv("S3_ZAP_ENDPOINT", "zap+pq://"+zapSrv.Addr().String())
			b.Setenv("S3_ADMIN_ACCESS_KEY", "AKIATEST")
			b.Setenv("S3_ADMIN_SECRET_KEY", "secrettest")
			b.Setenv(envS3ZAPTLSCA, caFile)
			b.Setenv(envS3ZAPTLSCert, cliCert)
			b.Setenv(envS3ZAPTLSKey, cliKey)
			st, err := Open(New())
			if err != nil {
				b.Fatal(err)
			}
			defer st.(*zapStore).Close()
			ctx := context.Background()
			// Warm up Pure-PQ mTLS handshake.
			if _, err := st.Put(ctx, "bench", "warm", bytes.NewReader(payload), int64(len(payload)), object.Put{}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := st.Put(ctx, "bench", "k", bytes.NewReader(payload), int64(len(payload)), object.Put{}); err != nil {
					b.Fatal(err)
				}
				rc, err := st.Open(ctx, "bench", "k", object.Get{})
				if err != nil {
					b.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, rc)
				_ = rc.Close()
			}
		})

		b.Run("HTTP_S3_PutGet_"+label, func(b *testing.B) {
			b.Setenv("S3_ZAP_ENDPOINT", "")
			b.Setenv("S3_ADMIN_ENDPOINT", strings.TrimPrefix(httpSrv.URL, "http://"))
			b.Setenv("S3_ADMIN_ACCESS_KEY", "AKIATEST")
			b.Setenv("S3_ADMIN_SECRET_KEY", "secrettest")
			b.Setenv("S3_SECURE", "false")
			b.Setenv(pq.RequirePQEnv, "")
			st, err := Open(New())
			if err != nil {
				b.Fatal(err)
			}
			ctx := context.Background()
			if _, err := st.Put(ctx, "bench", "warm", bytes.NewReader(payload), int64(len(payload)), object.Put{}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := st.Put(ctx, "bench", "k", bytes.NewReader(payload), int64(len(payload)), object.Put{}); err != nil {
					b.Fatal(err)
				}
				rc, err := st.Open(ctx, "bench", "k", object.Get{})
				if err != nil {
					b.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, rc)
				_ = rc.Close()
			}
		})
	}
}
