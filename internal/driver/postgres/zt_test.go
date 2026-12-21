// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package postgres

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/hanzoai/pgx/v5"
)

func TestPrepareZTDSN(t *testing.T) {
	cases := []struct {
		in       string
		want     string
		wantIsZT bool
	}{
		{
			in:       "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			want:     "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantIsZT: true,
		},
		{
			in:       "postgres://u:p@sql.zt/cloud?sslmode=require",
			want:     "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantIsZT: true,
		},
		{
			in:       "zt+postgres://u:p@sql/cloud?sslmode=require",
			want:     "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantIsZT: true,
		},
		{
			in:       "postgres+zt://u:p@sql-ro:5436/cloud?sslmode=require",
			want:     "postgres://u:p@sql-ro.zt:5436/cloud?sslmode=require",
			wantIsZT: true,
		},
		{
			in:       "zt://u:p@sql/cloud?sslmode=require",
			want:     "postgres://u:p@sql.zt:5435/cloud?sslmode=require",
			wantIsZT: true,
		},
		{
			in:       "postgres://u:p@127.0.0.1:5432/cloud?sslmode=disable",
			want:     "postgres://u:p@127.0.0.1:5432/cloud?sslmode=disable",
			wantIsZT: false,
		},
	}
	for _, tc := range cases {
		got, isZT := prepareZTDSN(tc.in)
		if isZT != tc.wantIsZT || got != tc.want {
			t.Errorf("prepareZTDSN(%q) = (%q, %v), want (%q, %v)", tc.in, got, isZT, tc.want, tc.wantIsZT)
		}
	}
}

func TestAdminURLAcceptsZT(t *testing.T) {
	for _, raw := range []string{
		"postgres://admin:pw@sql.zt:5435/postgres?sslmode=require",
		"zt+postgres://admin:pw@sql/postgres?sslmode=require",
		"zt://admin:pw@sql/postgres?sslmode=require",
	} {
		u, ok := adminURL(raw)
		if !ok {
			t.Fatalf("adminURL(%q) = false, want true", raw)
		}
		if u.Scheme != "postgres" || u.Hostname() != "sql.zt" || u.Port() != "5435" {
			t.Fatalf("adminURL(%q) = %q, want postgres://...@sql.zt:5435/...", raw, u.Redacted())
		}
	}
}

func TestConfigureZTDial(t *testing.T) {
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

	norm, isZT := prepareZTDSN("zt+postgres://user:pass@sql/cloud?sslmode=require")
	if !isZT {
		t.Fatal("expected ZT DSN")
	}
	cfg, err := pgx.ParseConfig(norm)
	if err != nil {
		t.Fatalf("pgx.ParseConfig(%q): %v", norm, err)
	}
	configureZTDial(cfg)

	// LookupFunc short-circuits DNS for *.zt hosts.
	addrs, err := cfg.LookupFunc(context.Background(), "sql.zt")
	if err != nil || len(addrs) != 1 || addrs[0] != "sql.zt" {
		t.Fatalf("LookupFunc(sql.zt) = (%v, %v), want ([sql.zt], nil)", addrs, err)
	}

	// DialFunc routes concurrent dials through ztDialFunc.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := cfg.DialFunc(context.Background(), "tcp", "sql.zt:5435")
			if err != nil {
				t.Errorf("DialFunc(sql.zt:5435): %v", err)
				return
			}
			_ = c.Close()
		}()
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 4 {
		t.Fatalf("dialed count = %d, want 4 (%v)", len(dialed), dialed)
	}
	for _, s := range dialed {
		if s != "sql.zt" {
			t.Errorf("dialed service = %q, want sql.zt", s)
		}
	}
}
