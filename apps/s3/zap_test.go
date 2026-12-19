// Copyright (c) 2026 Hanzo AI Inc.

package s3_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/apps/account"
	"hanzo.ai/cloud/apps/s3"
	"hanzo.ai/cloud/sdk"
	s3obj "hanzo.ai/s3/s3/svc/object"
	"zap-proto.io/zip"
	"zap-proto.io/zip/middleware"
)

type zapMemStore struct {
	mu      sync.Mutex
	buckets map[string]*zapMemBucket
	uploads map[string]*zapMemUpload
	nextID  int
	ops     int
}

type zapMemBucket struct {
	created time.Time
	objects map[string]*zapMemObj
}

type zapMemObj struct {
	data        []byte
	etag        string
	contentType string
	mod         time.Time
}

type zapMemUpload struct {
	bucket, key, contentType string
	parts                    map[uint32][]byte
}

func newZAPMemStore() *zapMemStore {
	return &zapMemStore{
		buckets: map[string]*zapMemBucket{},
		uploads: map[string]*zapMemUpload{},
	}
}

func zapMD5(b []byte) string {
	s := md5.Sum(b)
	return hex.EncodeToString(s[:])
}

func (m *zapMemStore) BucketExists(_ context.Context, bucket string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	_, ok := m.buckets[bucket]
	return ok, nil
}

func (m *zapMemStore) MakeBucket(_ context.Context, bucket, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	if _, ok := m.buckets[bucket]; ok {
		return s3obj.ErrBucketAlreadyOwnedByYou
	}
	m.buckets[strings.Clone(bucket)] = &zapMemBucket{created: time.Now().UTC(), objects: map[string]*zapMemObj{}}
	return nil
}

func (m *zapMemStore) ListBuckets(_ context.Context) ([]s3obj.BucketInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	out := make([]s3obj.BucketInfo, 0, len(m.buckets))
	for name, b := range m.buckets {
		out = append(out, s3obj.BucketInfo{Name: name, CreationDate: b.created})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *zapMemStore) RemoveBucket(_ context.Context, bucket string, force bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.ErrNoSuchBucket
	}
	if len(b.objects) > 0 && !force {
		return s3obj.ErrBucketNotEmpty
	}
	delete(m.buckets, bucket)
	return nil
}

func (m *zapMemStore) Stat(_ context.Context, bucket, key string) (s3obj.ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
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
		LastModified: o.mod,
	}, nil
}

func (m *zapMemStore) Get(_ context.Context, bucket, key string, opts s3obj.GetOptions) (s3obj.GetResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.GetResult{}, s3obj.ErrNoSuchBucket
	}
	o, ok := b.objects[key]
	if !ok {
		return s3obj.GetResult{}, s3obj.ErrNoSuchKey
	}
	data := append([]byte(nil), o.data...)
	if opts.HasRange {
		start := opts.RangeStart
		end := opts.RangeEnd
		if end < 0 || end >= int64(len(data)) {
			end = int64(len(data)) - 1
		}
		if start < 0 || start > end || start >= int64(len(data)) {
			return s3obj.GetResult{}, s3obj.ErrInvalidRange
		}
		data = data[start : end+1]
	}
	return s3obj.GetResult{
		Data:         data,
		Size:         int64(len(o.data)),
		ETag:         o.etag,
		ContentType:  o.contentType,
		LastModified: o.mod,
	}, nil
}

func (m *zapMemStore) Put(_ context.Context, bucket, key string, data []byte, opts s3obj.PutOptions) (s3obj.PutResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.PutResult{}, s3obj.ErrNoSuchBucket
	}
	cp := append([]byte(nil), data...)
	now := time.Now().UTC()
	et := zapMD5(cp)
	b.objects[strings.Clone(key)] = &zapMemObj{
		data:        cp,
		etag:        et,
		contentType: opts.ContentType,
		mod:         now,
	}
	return s3obj.PutResult{ETag: et, Size: int64(len(cp)), LastModified: now}, nil
}

func (m *zapMemStore) Delete(_ context.Context, bucket, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	b, ok := m.buckets[bucket]
	if !ok {
		return false, s3obj.ErrNoSuchBucket
	}
	_, existed := b.objects[key]
	delete(b.objects, key)
	return existed, nil
}

func (m *zapMemStore) List(_ context.Context, bucket string, opts s3obj.ListOptions) (s3obj.ListResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.ListResult{}, s3obj.ErrNoSuchBucket
	}
	keys := make([]string, 0, len(b.objects))
	for k := range b.objects {
		if strings.HasPrefix(k, opts.Prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var res s3obj.ListResult
	seenCP := map[string]bool{}
	for _, k := range keys {
		rest := strings.TrimPrefix(k, opts.Prefix)
		if opts.Delimiter != "" {
			if idx := strings.Index(rest, opts.Delimiter); idx >= 0 {
				cp := opts.Prefix + rest[:idx+len(opts.Delimiter)]
				if !seenCP[cp] {
					seenCP[cp] = true
					res.CommonPrefixes = append(res.CommonPrefixes, cp)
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
			LastModified: o.mod,
		})
	}
	return res, nil
}

func (m *zapMemStore) CreateMultipartUpload(_ context.Context, bucket, key string, opts s3obj.PutOptions) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	if _, ok := m.buckets[bucket]; !ok {
		return "", s3obj.ErrNoSuchBucket
	}
	m.nextID++
	id := "zap-up-" + strconv.Itoa(m.nextID)
	m.uploads[id] = &zapMemUpload{
		bucket:      strings.Clone(bucket),
		key:         strings.Clone(key),
		contentType: opts.ContentType,
		parts:       map[uint32][]byte{},
	}
	return id, nil
}

func (m *zapMemStore) UploadPart(_ context.Context, bucket, key, uploadID string, partNumber uint32, data []byte) (s3obj.PartInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	up, ok := m.uploads[uploadID]
	if !ok || up.bucket != bucket || up.key != key {
		return s3obj.PartInfo{}, s3obj.ErrNoSuchUpload
	}
	cp := append([]byte(nil), data...)
	up.parts[partNumber] = cp
	return s3obj.PartInfo{PartNumber: partNumber, ETag: zapMD5(cp), Size: int64(len(cp)), LastModified: time.Now().UTC()}, nil
}

func (m *zapMemStore) CompleteMultipartUpload(_ context.Context, bucket, key, uploadID string, parts []s3obj.CompletedPart) (s3obj.PutResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	up, ok := m.uploads[uploadID]
	if !ok || up.bucket != bucket || up.key != key {
		return s3obj.PutResult{}, s3obj.ErrNoSuchUpload
	}
	b, ok := m.buckets[bucket]
	if !ok {
		return s3obj.PutResult{}, s3obj.ErrNoSuchBucket
	}
	var whole bytes.Buffer
	for _, p := range parts {
		body, ok := up.parts[p.PartNumber]
		if !ok {
			return s3obj.PutResult{}, s3obj.ErrInvalidPart
		}
		whole.Write(body)
	}
	data := whole.Bytes()
	now := time.Now().UTC()
	et := zapMD5(data) + "-" + strconv.Itoa(len(parts))
	b.objects[strings.Clone(key)] = &zapMemObj{data: data, etag: et, contentType: up.contentType, mod: now}
	delete(m.uploads, uploadID)
	return s3obj.PutResult{ETag: et, Size: int64(len(data)), LastModified: now}, nil
}

func (m *zapMemStore) AbortMultipartUpload(_ context.Context, bucket, key, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	up, ok := m.uploads[uploadID]
	if !ok || up.bucket != bucket || up.key != key {
		return s3obj.ErrNoSuchUpload
	}
	delete(m.uploads, uploadID)
	return nil
}

func (m *zapMemStore) ListParts(_ context.Context, bucket, key, uploadID string, _, _ uint32) (s3obj.ListPartsResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ops++
	up, ok := m.uploads[uploadID]
	if !ok || up.bucket != bucket || up.key != key {
		return s3obj.ListPartsResult{}, s3obj.ErrNoSuchUpload
	}
	var nums []int
	for n := range up.parts {
		nums = append(nums, int(n))
	}
	sort.Ints(nums)
	out := s3obj.ListPartsResult{}
	for _, n := range nums {
		b := up.parts[uint32(n)]
		out.Parts = append(out.Parts, s3obj.PartInfo{PartNumber: uint32(n), ETag: zapMD5(b), Size: int64(len(b))})
	}
	return out, nil
}

func mintTestMLDSA65Bundle(t *testing.T, dir string) (caFile, cliCertFile, cliKeyFile string, caPool *x509.CertPool, srvCert tls.Certificate) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-s3-test-pq-ca"},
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
	caPool = x509.NewCertPool()
	caPool.AddCert(caCert)
	caFile = filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	mint := func(serial int64, cn string, eku x509.ExtKeyUsage) (string, string, tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			DNSNames:     []string{"localhost", "s3.hanzo.svc"},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		cPath := filepath.Join(dir, cn+".crt")
		kPath := filepath.Join(dir, cn+".key")
		if err := os.WriteFile(cPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
			t.Fatal(err)
		}
		pair, err := tls.LoadX509KeyPair(cPath, kPath)
		if err != nil {
			t.Fatal(err)
		}
		return cPath, kPath, pair
	}
	_, _, srvCert = mint(2, "s3.hanzo.svc", x509.ExtKeyUsageServerAuth)
	cliCertFile, cliKeyFile, _ = mint(3, "cloud-client", x509.ExtKeyUsageClientAuth)
	return
}

// TestAppsS3_AllInternalOpsUsePurePQZAP proves that every internal operation on
// /v1/s3/* (buckets, objects, blobs, multipart control) rides hanzoai/s3's
// Pure-PQ mTLS 1.3 ZAP (:18901) transport even while S3_ADMIN_ENDPOINT points
// at a dead HTTP port (127.0.0.1:1), and that browser presigned URLs continue
// signing cleanly against the public HTTPS host.
func TestAppsS3_AllInternalOpsUsePurePQZAP(t *testing.T) {
	dir := t.TempDir()
	caFile, cliCert, cliKey, caPool, srvCert := mintTestMLDSA65Bundle(t, dir)

	mem := newZAPMemStore()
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

	t.Setenv("CLOUD_S3_FEE_CENTS", "0")
	t.Setenv(account.KeyEnv, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	t.Setenv("S3_ADMIN_ACCESS_KEY", "AKIATEST")
	t.Setenv("S3_ADMIN_SECRET_KEY", "secrettest")
	// Unreachable HTTP port proves zero internal HTTP :9000 calls occur.
	t.Setenv("S3_ADMIN_ENDPOINT", "127.0.0.1:1")
	t.Setenv("S3_ZAP_ADDR", srv.Addr().String())
	t.Setenv("S3_ZAP_ENDPOINT", "")
	t.Setenv("S3_ZAP_TLS_CA", caFile)
	t.Setenv("S3_ZAP_TLS_CERT", cliCert)
	t.Setenv("S3_ZAP_TLS_KEY", cliKey)
	t.Setenv("S3_PUBLIC_ENDPOINT", "https://s3.example.test")
	t.Setenv("S3_PUBLIC_SECURE", "true")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.NewNoOpLogger()})
	app.Use(middleware.Recover())
	app.Use(cloud.Bridge())
	if err := s3.Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("s3.Use: %v", err)
	}

	// 1. Create bucket (admin) -> 201
	resp := do(t, app, http.MethodPost, "/v1/s3/buckets", "acme", `{"name":"assets"}`, true)
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("create bucket = %d (%s), want 201", resp.StatusCode, b)
	}
	_ = resp.Body.Close()

	// 2. List buckets -> sees "assets"
	resp = do(t, app, http.MethodGet, "/v1/s3/buckets", "acme", "", false)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("list buckets = %d (%s), want 200", resp.StatusCode, b)
	}
	list := decode(t, resp.Body)
	_ = resp.Body.Close()
	if int(list["total"].(float64)) != 1 {
		t.Fatalf("buckets list = %+v, want total=1", list)
	}

	// 3. PUT & GET blob over Pure-PQ ZAP
	payload := "pure-pq-zap-blob-payload"
	resp = do(t, app, http.MethodPut, "/v1/s3/buckets/assets/blob/dir/hello.txt", "acme", payload, false)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("put blob = %d (%s), want 200", resp.StatusCode, b)
	}
	_ = resp.Body.Close()

	resp = do(t, app, http.MethodGet, "/v1/s3/buckets/assets/blob/dir/hello.txt", "acme", "", false)
	gotBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(gotBytes) != payload {
		t.Fatalf("get blob = %d %q, want 200 %q", resp.StatusCode, gotBytes, payload)
	}

	// 4. List objects (shallow folder + recursive)
	resp = do(t, app, http.MethodGet, "/v1/s3/buckets/assets/objects", "acme", "", false)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("list objects shallow = %d (%s)", resp.StatusCode, b)
	}
	shallow := decode(t, resp.Body)
	_ = resp.Body.Close()
	if int(shallow["total"].(float64)) != 1 {
		t.Fatalf("shallow list = %+v, want 1 folder", shallow)
	}

	resp = do(t, app, http.MethodGet, "/v1/s3/buckets/assets/objects?recursive=true", "acme", "", false)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("list objects recursive = %d (%s)", resp.StatusCode, b)
	}
	rec := decode(t, resp.Body)
	_ = resp.Body.Close()
	if int(rec["total"].(float64)) != 1 {
		t.Fatalf("recursive list = %+v, want 1 object", rec)
	}

	// 5. Browser presigned URLs still sign against public HTTPS endpoint
	resp = do(t, app, http.MethodPost, "/v1/s3/buckets/assets/objects", "acme", `{"key":"dir/hello.txt"}`, false)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("presign upload = %d (%s)", resp.StatusCode, b)
	}
	upGrant := decode(t, resp.Body)
	_ = resp.Body.Close()
	u, err := url.Parse(upGrant["url"].(string))
	if err != nil || u.Scheme != "https" || u.Host != "s3.example.test" || u.Query().Get("X-Amz-Signature") == "" {
		t.Fatalf("presigned upload url = %q, want https://s3.example.test/... with X-Amz-Signature", upGrant["url"])
	}

	// 6. Multipart start + list parts + abandon over Pure-PQ ZAP
	resp = do(t, app, http.MethodPost, "/v1/s3/buckets/assets/uploads", "acme", `{"key":"big.bin","type":"application/octet-stream"}`, false)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("start upload = %d (%s)", resp.StatusCode, b)
	}
	started := decode(t, resp.Body)
	_ = resp.Body.Close()
	upID := started["upload"].(string)

	resp = do(t, app, http.MethodGet, "/v1/s3/buckets/assets/uploads/"+upID+"?key=big.bin", "acme", "", false)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("list parts = %d (%s)", resp.StatusCode, b)
	}
	_ = resp.Body.Close()

	resp = do(t, app, http.MethodDelete, "/v1/s3/buckets/assets/uploads/"+upID+"?key=big.bin", "acme", "", false)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("abandon upload = %d (%s)", resp.StatusCode, b)
	}
	_ = resp.Body.Close()

	// 7. Delete non-empty bucket -> 409, delete object -> 204, delete empty bucket -> 204
	resp = do(t, app, http.MethodDelete, "/v1/s3/buckets/assets", "acme", "", true)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete non-empty bucket = %d, want 409", resp.StatusCode)
	}

	resp = do(t, app, http.MethodDelete, "/v1/s3/buckets/assets/objects/dir/hello.txt", "acme", "", false)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete object = %d, want 204", resp.StatusCode)
	}

	resp = do(t, app, http.MethodDelete, "/v1/s3/buckets/assets", "acme", "", true)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete empty bucket = %d, want 204", resp.StatusCode)
	}

	mem.mu.Lock()
	totalOps := mem.ops
	mem.mu.Unlock()
	if totalOps < 10 {
		t.Fatalf("expected >= 10 ZAP RPCs on Pure-PQ server, got %d", totalOps)
	}
}
