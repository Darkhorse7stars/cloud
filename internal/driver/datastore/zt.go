// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"context"
	"net"
	"strings"
	"time"

	datastore "github.com/hanzo-ds/go"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

// ztDialFunc can be overridden in unit tests; production always uses cloudzt.DialContext.
var ztDialFunc = cloudzt.DialContext

// PrepareAddr normalizes a bare Datastore address (e.g. "zt://datastore",
// "datastore.zt", or "datastore.zt:9010") into a driver-parseable host:port
// and returns a DialContext backed by the canonical hanzozt fabric when the
// address targets a Zero-Trust service. Non-ZT addresses return (raw, nil).
func PrepareAddr(raw string) (string, func(ctx context.Context, addr string) (net.Conn, error)) {
	norm, svc, isZT := cloudzt.NormalizeURL(raw, "", "9010")
	if !isZT {
		return strings.TrimSpace(raw), nil
	}
	dialFn := ztDialFunc
	return norm, func(ctx context.Context, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		if cloudzt.IsHost(host) {
			return dialFn(ctx, host)
		}
		return dialFn(ctx, svc)
	}
}

// ParseDSN parses a Datastore DSN (tcp://, http://, https://, zt://, or
// <proto>+zt://) and installs a hanzozt DialContext whenever any target host
// addresses a *.zt logical service.
func ParseDSN(dsn string) (*datastore.Options, error) {
	defPort := "9010"
	lower := strings.ToLower(strings.TrimSpace(dsn))
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "http+zt://") || strings.HasPrefix(lower, "https+zt://") {
		defPort = "8123"
	}
	norm, _, isZT := cloudzt.NormalizeURL(dsn, "tcp", defPort)
	opt, err := datastore.ParseDSN(norm)
	if err != nil {
		return nil, err
	}
	if !isZT {
		for _, a := range opt.Addr {
			if _, ok := cloudzt.ServiceName(a); ok {
				isZT = true
				break
			}
		}
	}
	if isZT {
		dialFn := ztDialFunc
		fallback := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
		opt.DialContext = func(ctx context.Context, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			if cloudzt.IsHost(host) {
				return dialFn(ctx, host)
			}
			return fallback(ctx, "tcp", addr)
		}
	}
	return opt, nil
}
