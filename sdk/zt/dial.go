// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package zt delegates Hanzo Cloud's Zero Trust (hanzozt) fabric dialing to
// the canonical standalone module hanzo.ai/fabric, wiring Cloud's IAM machine
// token source (sdk/iam.Machine) and egress-aware HTTP transport
// (sdk/egress.CloneTransport).
package zt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"golang.org/x/oauth2"

	"hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/fabric"
)

func init() {
	fabric.SetTokenSourceProvider(iam.Machine)
	fabric.SetDefaultTransportClone(egress.CloneTransport)
}

// Suffix marks a hostname as a Hanzo Zero Trust fabric service name.
const Suffix = fabric.Suffix

// MeshInternalSNI is the shared CN/SAN on Hanzo's internal Pure-PQ ML-DSA-65
// mesh certificate bundle (Secret/hanzo-pq-zap-tls).
const MeshInternalSNI = fabric.MeshInternalSNI

// IsHost reports whether host addresses the Hanzo Zero Trust namespace.
func IsHost(host string) bool { return fabric.IsHost(host) }

// MeshServerName selects the TLS SNI/verification hostname for a dial target.
func MeshServerName(dialHost string, clientCert tls.Certificate) string {
	return fabric.MeshServerName(dialHost, clientCert)
}

// ServiceName extracts the logical hanzozt service name from an endpoint or host.
func ServiceName(endpoint string) (string, bool) { return fabric.ServiceName(endpoint) }

// NormalizeURL rewrites any ZT endpoint into a canonical "<svc>.zt" URL or host:port.
func NormalizeURL(raw, defaultScheme, defaultPort string) (normalized, service string, isZT bool) {
	return fabric.NormalizeURL(raw, defaultScheme, defaultPort)
}

// ParseLogicalService parses a bare logical service label.
func ParseLogicalService(raw string) (string, bool) { return fabric.ParseLogicalService(raw) }

// Context returns the cloud's authenticated fabric context.
func Context() (sdkzt.Context, error) { return fabric.Context() }

// Open builds a fabric context on the controller at base.
func Open(base string, src oauth2.TokenSource, roots *x509.CertPool) (sdkzt.Context, error) {
	return fabric.Open(base, src, roots)
}

// lastResetNs rate-limits fabric.Reset() during ZT controller/router rollouts
// so concurrent callers share a single reconnect instead of thrashing.
var lastResetNs atomic.Int64

const resetCooldown = 2 * time.Second

// isBrokenFabricErr reports whether a ZT dial error indicates that the
// underlying edge router channel was reset (e.g. during a deploy/zt rollout)
// rather than an invalid API session (which fabric.DialContext already retries
// once on its own).
func isBrokenFabricErr(err error) bool {
	if err == nil || fabric.IsInvalidSessionErr(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no edge routers available") ||
		strings.Contains(msg, "edge router") ||
		strings.Contains(msg, "channel closed") ||
		strings.Contains(msg, "failed to create network session") ||
		strings.Contains(msg, "unable to dial service") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "eof")
}

func resetOnceForRollout() {
	now := time.Now().UnixNano()
	prev := lastResetNs.Load()
	if now-prev < int64(resetCooldown) {
		return
	}
	if lastResetNs.CompareAndSwap(prev, now) {
		fabric.Reset()
	}
}

// DialContext dials a logical hanzozt service name over the fabric,
// transparently recovering from stale sessions or edge-router disconnects
// (e.g. during deploy/zt rollouts) without crashing the host process.
func DialContext(ctx context.Context, service string) (net.Conn, error) {
	conn, err := fabric.DialContext(ctx, service)
	if err == nil || ctx.Err() != nil || !isBrokenFabricErr(err) {
		return conn, err
	}
	resetOnceForRollout()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return fabric.DialContext(ctx, service)
}

// DialAddr dials a "<service>.zt[:port]" address over the fabric.
func DialAddr(ctx context.Context, network string, addr string) (net.Conn, error) {
	return fabric.DialAddr(ctx, network, addr)
}

// HTTPClient returns a timed-out *http.Client using the ZT-aware transport.
func HTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = egress.DefaultTimeout
	}
	return fabric.HTTPClient(timeout)
}

// HTTPTransport returns an *http.Transport whose DialContext routes *.zt and
// zt://<service> over the hanzozt fabric.
func HTTPTransport(base *http.Transport) *http.Transport {
	return fabric.HTTPTransport(base)
}
