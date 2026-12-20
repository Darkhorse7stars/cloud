// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"github.com/hanzozt/sdk-golang/zt/edge"
)

func TestServiceName(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"zt://mpc", "mpc", true},
		{"zt://mpc.zt", "mpc", true},
		{"zt://s3", "s3", true},
		{"zt://egress", "egress", true},
		{"zt://user:pass@pubsub", "pubsub", true},
		{"zt://datastore?username=hanzo", "datastore", true},
		{"tls://user:pass@pubsub.zt:4222", "pubsub", true},
		{"postgres://user:pass@sql.zt:5435/cloud?sslmode=require", "sql", true},
		{"zt+postgres://user:pass@sql/cloud?sslmode=require", "sql", true},
		{"postgres+zt://user:pass@sql/cloud", "sql", true},
		{"kv://user:pass@kv.zt:6381", "kv", true},
		{"kv+zt://user:pass@kv", "kv", true},
		{"kvs+zt://user:pass@kv", "kv", true},
		{"tcp://datastore.zt:9010?username=hanzo", "datastore", true},
		{"sql://sql-zap.zt:9655", "sql-zap", true},
		{"http://visor.zt:19000", "visor", true},
		{"http://kai.zt:8087", "kai", true},
		{"zap+pq+zt://mpc", "mpc", true},
		{"zap+purepq+zt://s3", "s3", true},
		{"zap+zt://mpc", "mpc", true},
		{"zap+pq://mpc.zt", "mpc", true},
		{"zap+pq://mpc.zt:9801", "mpc", true},
		{"zap+pq://s3.zt:18901", "s3", true},
		{"zap+pq://egress.zt:9653", "egress", true},
		{"https://k3s.acme.zt:6443", "k3s.acme", true},
		{"mpc.zt", "mpc", true},
		{"mpc.zt:9801", "mpc", true},
		{"s3-http.zt:9005", "s3-http", true},
		{"zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801", "", false},
		{"postgres://user:pass@sql-ha.hanzo.svc.cluster.local:5435/cloud", "", false},
		{"http://mpc:9800", "", false},
		{"mpc", "", false},
		{"", "", false},
		{".zt", "", false},
		{"zt://", "", false},
	}
	for _, tc := range cases {
		got, ok := ServiceName(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ServiceName(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestNormalizeURL(t *testing.T) {
	cases := []struct {
		raw       string
		defScheme string
		defPort   string
		wantNorm  string
		wantSvc   string
		wantIsZT  bool
	}{
		{
			raw:       "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			defScheme: "postgres",
			defPort:   "5435",
			wantNorm:  "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantSvc:   "sql",
			wantIsZT:  true,
		},
		{
			raw:       "zt+postgres://u:p@sql/cloud?sslmode=require",
			defScheme: "postgres",
			defPort:   "5435",
			wantNorm:  "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantSvc:   "sql",
			wantIsZT:  true,
		},
		{
			raw:       "zt://u:p@sql/cloud?sslmode=require",
			defScheme: "postgres",
			defPort:   "5435",
			wantNorm:  "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantSvc:   "sql",
			wantIsZT:  true,
		},
		{
			raw:       "zt://u:p@kv",
			defScheme: "kv",
			defPort:   "6381",
			wantNorm:  "kv://u:p@kv.zt:6381",
			wantSvc:   "kv",
			wantIsZT:  true,
		},
		{
			raw:       "kvs+zt://u:p@kv",
			defScheme: "kv",
			defPort:   "6381",
			wantNorm:  "kvs://u:p@kv.zt:6381",
			wantSvc:   "kv",
			wantIsZT:  true,
		},
		{
			raw:       "kv://u:p@kv.zt:6381",
			defScheme: "kv",
			defPort:   "6381",
			wantNorm:  "kv://u:p@kv.zt:6381",
			wantSvc:   "kv",
			wantIsZT:  true,
		},
		{
			raw:       "zt://datastore?username=hanzo",
			defScheme: "tcp",
			defPort:   "9010",
			wantNorm:  "tcp://datastore.zt:9010?username=hanzo",
			wantSvc:   "datastore",
			wantIsZT:  true,
		},
		{
			raw:       "zt://datastore",
			defScheme: "",
			defPort:   "9010",
			wantNorm:  "datastore.zt:9010",
			wantSvc:   "datastore",
			wantIsZT:  true,
		},
		{
			raw:       "datastore.zt",
			defScheme: "",
			defPort:   "9010",
			wantNorm:  "datastore.zt:9010",
			wantSvc:   "datastore",
			wantIsZT:  true,
		},
		{
			raw:       "s3-http.zt:9005",
			defScheme: "",
			defPort:   "9005",
			wantNorm:  "s3-http.zt:9005",
			wantSvc:   "s3-http",
			wantIsZT:  true,
		},
		{
			raw:       "postgres://u:p@127.0.0.1:5432/cloud?sslmode=disable",
			defScheme: "postgres",
			defPort:   "5435",
			wantNorm:  "postgres://u:p@127.0.0.1:5432/cloud?sslmode=disable",
			wantSvc:   "",
			wantIsZT:  false,
		},
	}
	for _, tc := range cases {
		norm, svc, isZT := NormalizeURL(tc.raw, tc.defScheme, tc.defPort)
		if isZT != tc.wantIsZT || svc != tc.wantSvc || norm != tc.wantNorm {
			t.Errorf("NormalizeURL(%q, %q, %q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.raw, tc.defScheme, tc.defPort, norm, svc, isZT, tc.wantNorm, tc.wantSvc, tc.wantIsZT)
		}
	}
}

func TestParseLogicalService(t *testing.T) {
	valid := []string{"mpc", "enso", "zen", "s3", "sql-ha", "kv", "datastore", "pubsub"}
	for _, v := range valid {
		if got, ok := ParseLogicalService(v); !ok || got != v {
			t.Errorf("ParseLogicalService(%q) = (%q, %v), want (%q, true)", v, got, ok, v)
		}
	}
	invalid := []string{"", "mpc.zt", "mpc:9801", "http://mpc", "-mpc", "mpc-", "mpc.hanzo.svc.cluster.local", "a/b"}
	for _, v := range invalid {
		if got, ok := ParseLogicalService(v); ok {
			t.Errorf("ParseLogicalService(%q) = (%q, true), want false", v, got)
		}
	}
}

type wrapRoundTripper struct{ base http.RoundTripper }

func (w wrapRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return w.base.RoundTrip(r)
}

func TestHTTPTransportHandlesWrappedDefaultTransport(t *testing.T) {
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })

	http.DefaultTransport = wrapRoundTripper{base: prev}
	if tr := HTTPTransport(nil); tr == nil || tr.DialContext == nil {
		t.Fatalf("HTTPTransport(nil) returned invalid transport with wrapped http.DefaultTransport: %#v", tr)
	}

	http.DefaultTransport = (*http.Transport)(nil)
	if tr := HTTPTransport(nil); tr == nil || tr.DialContext == nil {
		t.Fatalf("HTTPTransport(nil) returned invalid transport with typed-nil http.DefaultTransport: %#v", tr)
	}
}

// ── Fabric session authentication & invalid-session recovery tests ───────────

type fakeEdgeConn struct {
	edge.Conn
	nc net.Conn
}

func (f fakeEdgeConn) Close() error { return f.nc.Close() }

func newFakeEdgeConn() edge.Conn {
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return fakeEdgeConn{nc: c1}
}

type fakeZTX struct {
	sdkzt.Context
	id          int
	authErr     error
	dialErr     error
	authCalls   atomic.Int32
	dialCalls   atomic.Int32
	closeCalls  atomic.Int32
}

func (f *fakeZTX) Authenticate() error {
	f.authCalls.Add(1)
	return f.authErr
}

func (f *fakeZTX) Dial(serviceName string) (edge.Conn, error) {
	f.dialCalls.Add(1)
	if f.dialErr != nil {
		return nil, f.dialErr
	}
	return newFakeEdgeConn(), nil
}

func (f *fakeZTX) DialWithOptions(serviceName string, _ *sdkzt.DialOptions) (edge.Conn, error) {
	return f.Dial(serviceName)
}

func (f *fakeZTX) Close() {
	f.closeCalls.Add(1)
}

func installFakeFabric(t *testing.T, fn func() (sdkzt.Context, error)) {
	t.Helper()
	fabric.Lock()
	prevZtx := fabric.ztx
	prevOpen := fabric.openFn
	fabric.ztx = nil
	fabric.openFn = fn
	fabric.Unlock()

	t.Cleanup(func() {
		fabric.Lock()
		fabric.ztx = prevZtx
		fabric.openFn = prevOpen
		fabric.Unlock()
	})
}

func TestIsInvalidSessionErr(t *testing.T) {
	for _, msg := range []string{
		"failed to dial service pubsub: invalid session",
		"API error: INVALID_SESSION",
		"controller returned UNAUTHORIZED (401)",
		"previous apiSession expired: session expired",
		"not authenticated to controller",
		"no apiSession available",
		"session not found",
	} {
		if !isInvalidSessionErr(errors.New(msg)) {
			t.Errorf("isInvalidSessionErr(%q) = false, want true", msg)
		}
	}
	for _, msg := range []string{
		"connection refused",
		"i/o timeout",
		"service not found",
	} {
		if isInvalidSessionErr(errors.New(msg)) {
			t.Errorf("isInvalidSessionErr(%q) = true, want false", msg)
		}
	}
}

func TestContextAuthenticateFailureDoesNotCacheBrokenSingleton(t *testing.T) {
	preBoot := &fakeZTX{id: 1, authErr: errors.New("mint the IAM token: dial tcp 127.0.0.1:8000: connect: connection refused")}
	ready := &fakeZTX{id: 2}

	var opens atomic.Int32
	installFakeFabric(t, func() (sdkzt.Context, error) {
		if opens.Add(1) == 1 {
			return preBoot, nil
		}
		return ready, nil
	})

	// 1. Pre-boot call before IAM is ready fails Authenticate, closes preBoot,
	//    and MUST NOT cache it in fabric.ztx.
	if _, err := Context(); err == nil {
		t.Fatal("expected pre-boot Context() to fail when Authenticate() fails")
	}
	if preBoot.closeCalls.Load() != 1 {
		t.Fatalf("failed pre-boot context closeCalls = %d, want 1", preBoot.closeCalls.Load())
	}
	fabric.Lock()
	cachedAfterFail := fabric.ztx
	fabric.Unlock()
	if cachedAfterFail != nil {
		t.Fatalf("fabric.ztx was poisoned after failed Authenticate(): %#v", cachedAfterFail)
	}

	// 2. Subsequent call after IAM is up authenticates fresh context and dials cleanly.
	conn, err := DialContext(context.Background(), "s3.zt")
	if err != nil {
		t.Fatalf("post-boot DialContext failed: %v", err)
	}
	_ = conn.Close()
	if ready.authCalls.Load() != 1 || ready.dialCalls.Load() != 1 {
		t.Fatalf("ready context authCalls=%d dialCalls=%d, want 1, 1", ready.authCalls.Load(), ready.dialCalls.Load())
	}
}

func TestDialContextRecoversFromInvalidSessionOnce(t *testing.T) {
	stale := &fakeZTX{id: 1, dialErr: errors.New("unable to dial service 'pubsub': invalid session")}
	fresh := &fakeZTX{id: 2}

	var opens atomic.Int32
	installFakeFabric(t, func() (sdkzt.Context, error) {
		if opens.Add(1) == 1 {
			return stale, nil
		}
		return fresh, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := DialContext(ctx, "pubsub.zt")
	if err != nil {
		t.Fatalf("DialContext did not recover from invalid session: %v", err)
	}
	_ = conn.Close()

	if opens.Load() != 2 {
		t.Fatalf("opens = %d, want 2 (initial + 1 reauth)", opens.Load())
	}
	if stale.closeCalls.Load() != 1 {
		t.Fatalf("stale.closeCalls = %d, want 1", stale.closeCalls.Load())
	}
	if fresh.authCalls.Load() != 1 || fresh.dialCalls.Load() != 1 {
		t.Fatalf("fresh authCalls=%d dialCalls=%d, want 1, 1", fresh.authCalls.Load(), fresh.dialCalls.Load())
	}
}

func TestDialContextPersistentInvalidSessionBoundedToOneRetry(t *testing.T) {
	var opens atomic.Int32
	var dials atomic.Int32
	var ctxs []*fakeZTX
	var mu sync.Mutex
	installFakeFabric(t, func() (sdkzt.Context, error) {
		f := &fakeZTX{
			id:      int(opens.Add(1)),
			dialErr: errors.New("UNAUTHORIZED: invalid session"),
		}
		mu.Lock()
		ctxs = append(ctxs, f)
		mu.Unlock()
		return f, nil
	})

	_, err := DialContext(context.Background(), "s3")
	if err == nil {
		t.Fatal("expected persistent invalid session to fail after 1 retry")
	}
	if opens.Load() != 2 {
		t.Fatalf("opens = %d, want exactly 2 (initial + 1 bounded retry)", opens.Load())
	}
	for _, c := range ctxs {
		dials.Add(c.dialCalls.Load())
	}
	if dials.Load() != 2 {
		t.Fatalf("total dial attempts = %d, want exactly 2", dials.Load())
	}
}

func TestDialContextConcurrentInvalidSessionRecoveryRaceFree(t *testing.T) {
	stale := &fakeZTX{id: 1, dialErr: errors.New("invalid session")}
	fresh := &fakeZTX{id: 2}

	var opens atomic.Int32
	installFakeFabric(t, func() (sdkzt.Context, error) {
		if opens.Add(1) == 1 {
			return stale, nil
		}
		return fresh, nil
	})

	// Seed the singleton with stale before launching the concurrent swarm so all
	// goroutines hit stale simultaneously.
	if _, err := Context(); err != nil {
		t.Fatalf("seed Context(): %v", err)
	}

	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := DialContext(context.Background(), "pubsub.zt")
			if err != nil {
				errs <- err
				return
			}
			_ = conn.Close()
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent DialContext failed: %v", err)
	}
	if stale.closeCalls.Load() != 1 {
		t.Fatalf("stale context closed %d times, want exactly 1 (no concurrent double-reset)", stale.closeCalls.Load())
	}
	if opens.Load() != 2 {
		t.Fatalf("opens = %d, want exactly 2 (single-flight reauth)", opens.Load())
	}
}
