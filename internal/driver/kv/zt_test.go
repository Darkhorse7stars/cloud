// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kv

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	kvc "github.com/hanzokv/go/v9"
)

func TestParseKVURLZT(t *testing.T) {
	// Non-ZT URL leaves Dialer nil.
	nonZT, err := parseKVURL("kv://user:pass@127.0.0.1:6379/0")
	if err != nil {
		t.Fatalf("parse non-ZT KV URL: %v", err)
	}
	if nonZT.Dialer != nil {
		t.Fatal("expected nil Dialer for non-ZT KV URL")
	}

	cases := []struct {
		raw      string
		wantAddr string
		wantTLS  bool
	}{
		{"kv://:secret@kv.zt:6381", "kv.zt:6381", false},
		{"zt://:secret@kv", "kv.zt:6381", false},
		{"kv+zt://:secret@kv", "kv.zt:6381", false},
		{"kvs://:secret@kv.zt:6381", "kv.zt:6381", true},
		{"kvs+zt://:secret@kv", "kv.zt:6381", true},
	}
	for _, tc := range cases {
		opt, err := parseKVURL(tc.raw)
		if err != nil {
			t.Fatalf("parseKVURL(%q): %v", tc.raw, err)
		}
		if opt.Addr != tc.wantAddr {
			t.Errorf("parseKVURL(%q) Addr = %q, want %q", tc.raw, opt.Addr, tc.wantAddr)
		}
		if opt.Dialer == nil {
			t.Errorf("parseKVURL(%q) Dialer = nil, want ZT dialer", tc.raw)
		}
		if (opt.TLSConfig != nil) != tc.wantTLS {
			t.Errorf("parseKVURL(%q) TLS = %v, want %v", tc.raw, opt.TLSConfig != nil, tc.wantTLS)
		}
		if opt.Password != "secret" {
			t.Errorf("parseKVURL(%q) Password not preserved", tc.raw)
		}
	}
}

func TestKVDialsOverZTMock(t *testing.T) {
	// Minimal RESP server answering HELLO/PING with valid RESP2 replies.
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
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					// Read command array elements
					var args []string
					var n int
					for _, ch := range strings.TrimSpace(line[1:]) {
						n = n*10 + int(ch-'0')
					}
					for i := 0; i < n; i++ {
						if _, err := r.ReadString('\n'); err != nil {
							return
						}
						arg, err := r.ReadString('\n')
						if err != nil {
							return
						}
						args = append(args, strings.TrimSpace(arg))
					}
					if len(args) == 0 {
						continue
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						_, _ = conn.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
					case "CLIENT":
						_, _ = conn.Write([]byte("+OK\r\n"))
					case "PING":
						_, _ = conn.Write([]byte("+PONG\r\n"))
					default:
						_, _ = conn.Write([]byte("+OK\r\n"))
					}
				}
			}(c)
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

	opt, err := parseKVURL("zt://kv")
	if err != nil {
		t.Fatal(err)
	}
	opt.Protocol = 2
	opt.DialTimeout = 2 * time.Second
	opt.ReadTimeout = 2 * time.Second
	opt.WriteTimeout = 2 * time.Second
	client := kvc.NewClient(opt)
	defer func() { _ = client.Close() }()

	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("KV Ping over ZT mock: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) == 0 || dialed[0] != "kv.zt" {
		t.Fatalf("dialed services = %v, want [kv.zt]", dialed)
	}
}
