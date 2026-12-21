// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPrepareAddrZT(t *testing.T) {
	addr, dial := PrepareAddr("datastore.hanzo.svc.cluster.local:9010")
	if addr != "datastore.hanzo.svc.cluster.local:9010" || dial != nil {
		t.Fatalf("non-ZT PrepareAddr = (%q, dial!=nil:%v), want passthrough with nil dial", addr, dial != nil)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	orig := ztDialFunc
	t.Cleanup(func() { ztDialFunc = orig })

	var mu sync.Mutex
	var dialed []string
	ztDialFunc = func(ctx context.Context, service string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, service)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	}

	for _, raw := range []string{"zt://datastore", "datastore.zt", "datastore.zt:9010"} {
		norm, d := PrepareAddr(raw)
		if norm != "datastore.zt:9010" || d == nil {
			t.Fatalf("PrepareAddr(%q) = (%q, d!=nil:%v), want (datastore.zt:9010, non-nil)", raw, norm, d != nil)
		}
		c, err := d(context.Background(), norm)
		if err != nil {
			t.Fatalf("dial(%q): %v", raw, err)
		}
		_ = c.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 3 {
		t.Fatalf("dialed count = %d, want 3 (%v)", len(dialed), dialed)
	}
}

func TestParseDSNZT(t *testing.T) {
	nonZT, err := ParseDSN("tcp://datastore.hanzo.svc.cluster.local:9010?username=hanzo")
	if err != nil {
		t.Fatalf("ParseDSN non-ZT: %v", err)
	}
	if nonZT.DialContext != nil {
		t.Fatal("expected nil DialContext for non-ZT DSN")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	orig := ztDialFunc
	t.Cleanup(func() { ztDialFunc = orig })

	var mu sync.Mutex
	var dialed []string
	ztDialFunc = func(ctx context.Context, service string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, service)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	}

	cases := []struct {
		dsn      string
		wantAddr string
		wantUser string
	}{
		{"zt://datastore?username=hanzo", "datastore.zt:9010", "hanzo"},
		{"tcp://datastore.zt:9010?username=hanzo", "datastore.zt:9010", "hanzo"},
		{"http://datastore-http.zt:8123?username=hanzo", "datastore-http.zt:8123", "hanzo"},
		{"http+zt://datastore-http?username=hanzo", "datastore-http.zt:8123", "hanzo"},
	}
	for _, tc := range cases {
		opt, err := ParseDSN(tc.dsn)
		if err != nil {
			t.Fatalf("ParseDSN(%q): %v", tc.dsn, err)
		}
		if opt.DialContext == nil {
			t.Fatalf("ParseDSN(%q): expected non-nil DialContext", tc.dsn)
		}
		if len(opt.Addr) != 1 || opt.Addr[0] != tc.wantAddr {
			t.Fatalf("ParseDSN(%q): Addr = %v, want [%s]", tc.dsn, opt.Addr, tc.wantAddr)
		}
		if opt.Auth.Username != tc.wantUser {
			t.Fatalf("ParseDSN(%q): Username = %q, want %q", tc.dsn, opt.Auth.Username, tc.wantUser)
		}
		c, err := opt.DialContext(context.Background(), tc.wantAddr)
		if err != nil {
			t.Fatalf("DialContext(%q): %v", tc.dsn, err)
		}
		_ = c.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != len(cases) {
		t.Fatalf("dialed = %v, want %d dials", dialed, len(cases))
	}
}

func TestDialZAPLane_RoutesDotZTThroughFabricZeroDNS(t *testing.T) {
	opts, err := ParseZAPURL("zap+pq+zt://datastore/hanzo?username=hanzo")
	if err != nil {
		t.Fatalf("ParseZAPURL(zap+pq+zt://datastore): %v", err)
	}
	if opts.Addr != "datastore.zt:9996" {
		t.Fatalf("ParseZAPURL Addr = %q, want datastore.zt:9996", opts.Addr)
	}

	orig := ztDialFunc
	t.Cleanup(func() { ztDialFunc = orig })

	var (
		mu     sync.Mutex
		dialed []string
	)
	ztDialFunc = func(_ context.Context, service string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, service)
		mu.Unlock()
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = dialZAPLane(ctx, "datastore.zt:9996", &tls.Config{ServerName: "datastore.zt"}, 2*time.Second, ZAPAuthCredentials{})
	if err == nil {
		t.Fatal("expected TLS handshake error on closed pipe")
	}
	if strings.Contains(err.Error(), "no such host") || strings.Contains(err.Error(), "lookup ") {
		t.Fatalf("dialZAPLane fell back to stdlib DNS instead of sdk/zt: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "datastore" {
		t.Fatalf("ztDialFunc called with %v, want [datastore]", dialed)
	}
}
