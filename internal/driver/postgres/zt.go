// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package postgres

import (
	"context"
	"net"

	"github.com/hanzoai/pgx/v5"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

// ztDialFunc can be overridden in unit tests; production always uses cloudzt.DialContext.
var ztDialFunc = cloudzt.DialContext

// prepareZTDSN normalizes any Zero-Trust PostgreSQL DSN (e.g.
// postgres://user:pass@sql.zt:5435/cloud?sslmode=require,
// zt+postgres://user:pass@sql/cloud?sslmode=require, or
// zt://user:pass@sql/cloud?sslmode=require) into a standard postgres:// URL
// whose host ends in ".zt" so pgx.ParseConfig parses it cleanly.
func prepareZTDSN(dsn string) (string, bool) {
	norm, _, isZT := cloudzt.NormalizeURL(dsn, "postgres", "5435")
	return norm, isZT
}

// configureZTDial wires the canonical hanzozt fabric dialer into cfg when its
// host (or any fallback host) addresses a *.zt logical service. LookupFunc
// short-circuits DNS for *.zt hosts so CoreDNS is never queried, and DialFunc
// routes *.zt dials through ztDialFunc while non-ZT hosts keep pgx's dialer.
func configureZTDial(cfg *pgx.ConnConfig) {
	if cfg == nil {
		return
	}
	hasZT := cloudzt.IsHost(cfg.Host)
	for _, f := range cfg.Fallbacks {
		if cloudzt.IsHost(f.Host) {
			hasZT = true
			break
		}
	}
	if !hasZT {
		return
	}
	prevLookup := cfg.LookupFunc
	if prevLookup == nil {
		prevLookup = net.DefaultResolver.LookupHost
	}
	cfg.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
		if cloudzt.IsHost(host) {
			return []string{host}, nil
		}
		return prevLookup(ctx, host)
	}
	prevDial := cfg.DialFunc
	if prevDial == nil {
		d := &net.Dialer{}
		prevDial = d.DialContext
	}
	dialFn := ztDialFunc
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		if cloudzt.IsHost(host) {
			return dialFn(ctx, host)
		}
		return prevDial(ctx, network, addr)
	}
}
