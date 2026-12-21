// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package s3

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	hs3 "github.com/hanzos3/go"
	"github.com/hanzos3/go/pkg/credentials"
	"github.com/hanzos3/go/pkg/encrypt"
	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"hanzo.ai/base/tools/filesystem"
	"hanzo.ai/cloud/internal/driver/pq"
	"hanzo.ai/fabric"
	s3obj "hanzo.ai/s3/s3/svc/object"
)

type fabricS3TestEdgeConn struct {
	edge.Conn
	nc net.Conn
}

func (c fabricS3TestEdgeConn) Read(p []byte) (int, error)         { return c.nc.Read(p) }
func (c fabricS3TestEdgeConn) Write(p []byte) (int, error)        { return c.nc.Write(p) }
func (c fabricS3TestEdgeConn) Close() error                       { return c.nc.Close() }
func (c fabricS3TestEdgeConn) LocalAddr() net.Addr                { return c.nc.LocalAddr() }
func (c fabricS3TestEdgeConn) RemoteAddr() net.Addr               { return c.nc.RemoteAddr() }
func (c fabricS3TestEdgeConn) SetDeadline(t time.Time) error      { return c.nc.SetDeadline(t) }
func (c fabricS3TestEdgeConn) SetReadDeadline(t time.Time) error  { return c.nc.SetReadDeadline(t) }
func (c fabricS3TestEdgeConn) SetWriteDeadline(t time.Time) error { return c.nc.SetWriteDeadline(t) }

type fabricS3TestZTX struct {
	sdkzt.Context
	mu       sync.Mutex
	dialed   []string
	backends map[string]string
}

func (f *fabricS3TestZTX) Authenticate() error { return nil }
func (f *fabricS3TestZTX) Close()              {}
func (f *fabricS3TestZTX) Dial(service string) (edge.Conn, error) {
	return f.DialWithOptions(service, nil)
}
func (f *fabricS3TestZTX) DialWithOptions(service string, _ *sdkzt.DialOptions) (edge.Conn, error) {
	f.mu.Lock()
	f.dialed = append(f.dialed, service)
	addr := f.backends[service]
	f.mu.Unlock()
	if addr == "" {
		return nil, &net.DNSError{Err: "unexpected service", Name: service}
	}
	nc, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return nil, err
	}
	return fabricS3TestEdgeConn{nc: nc}, nil
}

func (f *fabricS3TestZTX) services() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.dialed))
	copy(out, f.dialed)
	return out
}

func TestInternalZAPEndpointMapping(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"s3-http.zt:9005", "zt://s3", true},
		{"http://s3-http.zt:9005", "zt://s3", true},
		{"s3.zt", "zt://s3", true},
		{"s3.zt:9005", "zt://s3", true},
		{"s3-ha.zt:9005", "zt://s3", true},
		{"commerce.s3-http.zt:9005", "zt://s3", true},
		{"zt://s3", "zt://s3", true},
		{"zt://s3-http", "zt://s3", true},
		{"s3-archive.zt:9005", "zt://s3-archive", true},
		{"zt://s3-archive", "zt://s3-archive", true},
		{"s3.hanzo.svc:9000", "zap+pq://s3.hanzo.svc:18901", true},
		{"s3-ha.hanzo.svc.cluster.local:9005", "zap+pq://s3.hanzo.svc.cluster.local:18901", true},
		{"s3.amazonaws.com", "", false},
		{"https://s3.us-west-2.amazonaws.com", "", false},
		{"127.0.0.1:9000", "", false},
	}
	for _, tc := range cases {
		got, ok := InternalZAPEndpoint(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("InternalZAPEndpoint(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	clearZAPEnv(t)
	t.Setenv("S3_ADMIN_ACCESS_KEY", "ak")
	t.Setenv("S3_ADMIN_SECRET_KEY", "sk")
	t.Setenv("S3_ADMIN_ENDPOINT", "http://s3-http.zt:9005")
	adm := New()
	if !adm.ZAPConfigured() || adm.ZAPEndpoint() != "zt://s3" {
		t.Fatalf("http://s3-http.zt:9005 => ZAPConfigured=%v ZAPEndpoint=%q, want (true, zt://s3)", adm.ZAPConfigured(), adm.ZAPEndpoint())
	}
	deleg, ok := adm.Delegate()
	if !ok || deleg.URL != "http://s3.zt:9005" {
		t.Fatalf("Admin.Delegate() = (%+v, %v), want URL http://s3.zt:9005", deleg, ok)
	}

	t.Setenv("S3_ADMIN_ENDPOINT", "https://s3.amazonaws.com")
	ext := New()
	if ext.ZAPConfigured() {
		t.Fatalf("external BYO S3 must not force ZAP, got %q", ext.ZAPEndpoint())
	}
}

func TestInternalS3CallersRouteOverPurePQZAPZeroHTTP(t *testing.T) {
	clearZAPEnv(t)
	t.Cleanup(ResetZAPBridgeForTest)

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
	t.Cleanup(func() { _ = srv.Close() })

	// Register ONLY native ZAP service "s3" — never "s3-http". Any accidental
	// HTTP dial to s3-http.zt immediately fails the test.
	ztx := &fabricS3TestZTX{
		backends: map[string]string{
			"s3": srv.Addr().String(),
		},
	}
	restore := fabric.SetOpenerForTest(func() (sdkzt.Context, error) {
		return ztx, nil
	})
	t.Cleanup(restore)

	t.Setenv("S3_ADMIN_ENDPOINT", "http://s3-http.zt:9005")
	t.Setenv("S3_ZAP_ENDPOINT", "")
	t.Setenv("S3_ADMIN_ACCESS_KEY", "AKIATEST")
	t.Setenv("S3_ADMIN_SECRET_KEY", "secrettest")
	t.Setenv("S3_SECURE", "false")
	t.Setenv(pq.RequirePQEnv, "true")
	t.Setenv(envS3ZAPTLSCA, caFile)
	t.Setenv(envS3ZAPTLSCert, cliCert)
	t.Setenv(envS3ZAPTLSKey, cliKey)
	t.Setenv(envS3ZAPTLSServerName, "s3.hanzo.svc")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Bare hs3.New("s3-http.zt:9005", ...) — exact hanzo.ai/commerce S3_ENDPOINT code path.
	commerceCli, err := hs3.New("s3-http.zt:9005", &hs3.Options{
		Creds:  credentials.NewStaticV4("AKIATEST", "secrettest", ""),
		Secure: false,
		Region: "us-east-1",
	})
	if err != nil {
		t.Fatalf("hs3.New(s3-http.zt:9005): %v", err)
	}
	exists, err := commerceCli.BucketExists(ctx, "commerce")
	if err != nil || exists {
		t.Fatalf("initial BucketExists(commerce) = (%v, %v), want (false, nil)", exists, err)
	}
	if err := commerceCli.MakeBucket(ctx, "commerce", hs3.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		t.Fatalf("MakeBucket(commerce): %v", err)
	}
	exists, err = commerceCli.BucketExists(ctx, "commerce")
	if err != nil || !exists {
		t.Fatalf("after MakeBucket, BucketExists(commerce) = (%v, %v), want (true, nil)", exists, err)
	}
	payload := []byte("commerce-asset-over-native-pq-zap")
	if _, err := commerceCli.PutObject(ctx, "commerce", "img/logo.txt", bytes.NewReader(payload), int64(len(payload)), hs3.PutObjectOptions{
		ContentType: "text/plain",
	}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	st, err := commerceCli.StatObject(ctx, "commerce", "img/logo.txt", hs3.StatObjectOptions{})
	if err != nil || st.Size != int64(len(payload)) {
		t.Fatalf("StatObject = (%+v, %v), want size %d", st, err, len(payload))
	}
	obj, err := commerceCli.GetObject(ctx, "commerce", "img/logo.txt", hs3.GetObjectOptions{})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	got, err := io.ReadAll(obj)
	_ = obj.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("GetObject body = (%q, %v), want %q", got, err, payload)
	}
	var listed []string
	for o := range commerceCli.ListObjects(ctx, "commerce", hs3.ListObjectsOptions{Prefix: "img/", Recursive: true}) {
		if o.Err != nil {
			t.Fatalf("ListObjects err: %v", o.Err)
		}
		listed = append(listed, o.Key)
	}
	if len(listed) != 1 || listed[0] != "img/logo.txt" {
		t.Fatalf("ListObjects = %v, want [img/logo.txt]", listed)
	}
	if err := commerceCli.RemoveObject(ctx, "commerce", "img/logo.txt", hs3.RemoveObjectOptions{}); err != nil {
		t.Fatalf("RemoveObject: %v", err)
	}

	// 2. Admin.Client() — exact apps/train code path (with RequirePQ=true & SSE-KMS metadata).
	adm := New()
	admCli, err := adm.Client()
	if err != nil {
		t.Fatalf("Admin.Client() with ZAP + RequirePQ=true: %v", err)
	}
	if err := admCli.MakeBucket(ctx, "hanzo-train", hs3.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		t.Fatalf("Admin.Client MakeBucket: %v", err)
	}
	enc, err := encrypt.NewSSEKMS("kms-key-acme", nil)
	if err != nil {
		t.Fatalf("NewSSEKMS: %v", err)
	}
	trainData := []byte(`{"prompt":"hi"}`)
	if _, err := admCli.PutObject(ctx, "hanzo-train", "acme/ds.jsonl", bytes.NewReader(trainData), int64(len(trainData)), hs3.PutObjectOptions{
		ContentType:          "application/jsonl",
		ServerSideEncryption: enc,
	}); err != nil {
		t.Fatalf("Admin.Client PutObject: %v", err)
	}
	trainStat, err := admCli.StatObject(ctx, "hanzo-train", "acme/ds.jsonl", hs3.StatObjectOptions{})
	if err != nil {
		t.Fatalf("Admin.Client StatObject: %v", err)
	}
	if trainStat.Metadata.Get(encrypt.SseGenericHeader) != "aws:kms" || trainStat.Metadata.Get(encrypt.SseKmsKeyID) != "kms-key-acme" {
		t.Fatalf("SSE-KMS headers lost over ZAP bridge: %v", trainStat.Metadata)
	}

	// 3. hanzo.ai/base/tools/filesystem.NewS3 + Admin.Delegate() — exact apps/commerce/base.go & apps/base/files.go path.
	origDefaultRT := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = origDefaultRT })
	if tr, ok := origDefaultRT.(*http.Transport); ok {
		http.DefaultTransport = WrapHTTPTransport(tr)
	}
	if err := admCli.MakeBucket(ctx, "hanzo-commerce", hs3.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		t.Fatalf("MakeBucket(hanzo-commerce): %v", err)
	}
	deleg, ok := adm.Delegate()
	if !ok {
		t.Fatal("Admin.Delegate() returned false")
	}
	fsys, err := filesystem.NewS3("hanzo-commerce", deleg.Region, deleg.URL, deleg.AccessKey, deleg.Secret, deleg.PathStyle)
	if err != nil {
		t.Fatalf("filesystem.NewS3: %v", err)
	}
	defer func() { _ = fsys.Close() }()
	fsys.SetContext(ctx)

	basePayload := []byte("base-file-over-native-pq-zap")
	if err := fsys.Upload(basePayload, "uploads/hello.txt"); err != nil {
		t.Fatalf("filesystem.Upload: %v", err)
	}
	ex, err := fsys.Exists("uploads/hello.txt")
	if err != nil || !ex {
		t.Fatalf("filesystem.Exists = (%v, %v), want (true, nil)", ex, err)
	}
	r, err := fsys.GetReader("uploads/hello.txt")
	if err != nil {
		t.Fatalf("filesystem.GetReader: %v", err)
	}
	readBack, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil || !bytes.Equal(readBack, basePayload) {
		t.Fatalf("filesystem.GetReader = (%q, %v), want %q", readBack, err, basePayload)
	}
	if err := fsys.Delete("uploads/hello.txt"); err != nil {
		t.Fatalf("filesystem.Delete: %v", err)
	}

	// Verify EVERY wire dial targeted native ZAP service "s3" — zero "s3-http" dials!
	services := ztx.services()
	if len(services) == 0 {
		t.Fatal("expected native ZAP dials to service \"s3\", got 0")
	}
	for _, svc := range services {
		if svc != "s3" {
			t.Fatalf("unexpected ZT service dialed %q (all=%v); want strictly \"s3\" native PQ-ZAP", svc, services)
		}
	}
}
