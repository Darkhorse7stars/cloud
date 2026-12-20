// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package zt provides the single shared Hanzo Zero Trust (hanzozt) fabric
// dialer for Hanzo Cloud. Every internal service dial — BYO cluster apiservers
// (*.zt), MPC threshold custody (mpc / zt://mpc / zap+pq://mpc.zt), and
// subsequent internal platform services — reuses one lazily opened,
// IAM-authenticated zt.Context per process.
package zt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-openapi/runtime"
	"github.com/go-openapi/strfmt"
	"github.com/hanzozt/edge-api/rest_util"
	apis "github.com/hanzozt/sdk-golang/edge-apis"
	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"golang.org/x/oauth2"

	"hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/iam"
)

// Suffix marks a hostname as a Hanzo Zero Trust fabric service name rather
// than a public or cluster DNS name (e.g. "mpc.zt", "k3s.acme.zt").
const Suffix = ".zt"

// MeshInternalSNI is the shared CN/SAN on Hanzo's internal Pure-PQ ML-DSA-65
// mesh certificate bundle (Secret/hanzo-pq-zap-tls).
const MeshInternalSNI = "hanzo-pq-zap.internal"

// IsHost reports whether host addresses the Hanzo Zero Trust namespace.
func IsHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return len(h) > len(Suffix) && strings.HasSuffix(h, Suffix)
}

// MeshServerName selects the TLS SNI/verification hostname for a dial target
// authenticated with clientCert. Logical hanzozt service names (e.g. "s3",
// "egress", "mpc.zt") and cross-namespace cluster services sharing the internal
// hanzo-pq-zap.internal ML-DSA-65 mesh cert verify against MeshInternalSNI when
// clientCert itself carries that CN, leaving test and external certs untouched.
func MeshServerName(dialHost string, clientCert tls.Certificate) string {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(dialHost), "."))
	if h == "" {
		return ""
	}
	isCrossNamespaceSvc := (strings.HasSuffix(h, ".svc.cluster.local") || strings.HasSuffix(h, ".svc")) &&
		!strings.HasSuffix(h, ".hanzo.svc.cluster.local") &&
		!strings.HasSuffix(h, ".hanzo.svc")
	isMeshLogical := IsHost(h) || !strings.Contains(h, ".")
	if (isCrossNamespaceSvc || isMeshLogical) && len(clientCert.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(clientCert.Certificate[0]); err == nil && leaf.Subject.CommonName == MeshInternalSNI {
			return MeshInternalSNI
		}
	}
	return dialHost
}

// hasZTScheme reports whether a URL scheme explicitly selects the hanzozt
// fabric — either bare "zt" or any "+"-delimited compound scheme containing a
// "zt" token (e.g. "zap+pq+zt", "zt+postgres", "kv+zt", "kvs+zt").
func hasZTScheme(scheme string) bool {
	s := strings.ToLower(strings.TrimSpace(scheme))
	if s == "" {
		return false
	}
	if s == "zt" {
		return true
	}
	for _, tok := range strings.Split(s, "+") {
		if tok == "zt" {
			return true
		}
	}
	return false
}

// stripZTScheme removes the "zt" token from a scheme (e.g. "zt+postgres" ->
// "postgres", "kvs+zt" -> "kvs", "zt" -> "").
func stripZTScheme(scheme string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(scheme)), "+")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" && p != "zt" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "+")
}

// ServiceName extracts the logical hanzozt service name from an endpoint or
// host:
//   - "zt://mpc" or "zt://mpc.zt" -> "mpc", true
//   - "zap+pq+zt://mpc", "zt+postgres://u:p@sql/db", "kv+zt://kv" -> "mpc"/"sql"/"kv", true
//   - "postgres://u:p@sql.zt:5435/cloud" or "https://k3s.acme.zt:6443" -> "sql"/"k3s.acme", true
//   - "mpc.zt" or "mpc.zt:9801" -> "mpc", true
//
// Bare names without a scheme or ".zt" suffix return ("", false); callers that
// accept bare logical names (such as CLOUD_WALLETS_MPC_ZAP_ADDR=mpc) should
// check ParseLogicalService explicitly.
func ServiceName(endpoint string) (string, bool) {
	s := strings.TrimSpace(endpoint)
	if s == "" {
		return "", false
	}
	explicitZT := false
	if idx := strings.Index(s, "://"); idx >= 0 {
		explicitZT = hasZTScheme(s[:idx])
		s = s[idx+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if at := strings.LastIndexByte(s, '@'); at >= 0 {
		s = s[at+1:]
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
	if s == "" {
		return "", false
	}
	if strings.HasSuffix(s, Suffix) {
		name := strings.TrimSuffix(s, Suffix)
		if name == "" {
			return "", false
		}
		return name, true
	}
	if explicitZT {
		return s, true
	}
	return "", false
}

// NormalizeURL rewrites any ZT endpoint (zt://<svc>, <proto>+zt://<svc>,
// zt+<proto>://<svc>, <proto>://<svc>.zt[:port], or bare <svc>.zt[:port]) into
// a standard driver-parseable URL or host:port with a canonical "<svc>.zt" host
// and optional defaultScheme / defaultPort. Credentials, path, and query
// parameters are preserved verbatim. Non-ZT inputs are returned unchanged with
// isZT == false.
func NormalizeURL(raw, defaultScheme, defaultPort string) (normalized, service string, isZT bool) {
	trimmed := strings.TrimSpace(raw)
	svc, ok := ServiceName(trimmed)
	if !ok {
		return raw, "", false
	}
	host := svc + Suffix

	// Bare host / host:port mode (no scheme requested, or bare host:port input).
	if !strings.Contains(trimmed, "://") {
		_, port, err := net.SplitHostPort(trimmed)
		if err != nil {
			port = defaultPort
		}
		if port == "" {
			port = defaultPort
		}
		h := host
		if port != "" {
			h = net.JoinHostPort(host, port)
		}
		if defaultScheme != "" {
			return defaultScheme + "://" + h, svc, true
		}
		return h, svc, true
	}

	u, err := neturl.Parse(trimmed)
	if err != nil {
		return raw, "", false
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	if defaultScheme == "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" {
		if port != "" {
			return net.JoinHostPort(host, port), svc, true
		}
		return host, svc, true
	}
	scheme := stripZTScheme(u.Scheme)
	if scheme == "" {
		scheme = defaultScheme
	}
	if scheme != "" {
		u.Scheme = scheme
	}
	if port != "" {
		u.Host = net.JoinHostPort(host, port)
	} else {
		u.Host = host
	}
	return u.String(), svc, true
}

// ParseLogicalService parses a bare logical service label (e.g. "mpc", "enso",
// "sql-ha") with no scheme, port, slash, or dot.
func ParseLogicalService(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || len(s) > 63 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isDash := c == '-' && i > 0 && i < len(s)-1
		if !isLower && !isDigit && !isDash {
			return "", false
		}
	}
	return s, true
}

// fabric holds the cloud's process-wide hanzozt fabric context once opened and
// authenticated. openFn is overridden only in unit tests.
var fabric struct {
	sync.Mutex
	ztx    sdkzt.Context
	openFn func() (sdkzt.Context, error)
}

func openDefaultContext() (sdkzt.Context, error) {
	src := iam.Machine()
	if src == nil {
		return nil, fmt.Errorf("dialing a %s service requires the cloud's own IAM identity (IAM_CLIENT_ID, IAM_CLIENT_SECRET)", Suffix)
	}
	roots, err := systemCertPoolWithDefaultPQCA()
	if err != nil {
		return nil, fmt.Errorf("read the system roots: %w", err)
	}
	base := strings.TrimRight(env.Or("ZT_CONTROLLER_URL", "https://zt-api.hanzo.ai"), "/")
	return Open(base, src, roots)
}

// Context returns the cloud's authenticated fabric context, opening and
// authenticating it lazily on first use. A failed open or Authenticate() closes
// the context and is NOT cached, so pre-boot calls before embedded IAM is ready
// or transient controller outages never poison the singleton.
func Context() (sdkzt.Context, error) {
	fabric.Lock()
	defer fabric.Unlock()
	if fabric.ztx != nil {
		return fabric.ztx, nil
	}
	opener := fabric.openFn
	if opener == nil {
		opener = openDefaultContext
	}
	ztx, err := opener()
	if err != nil {
		return nil, err
	}
	if err := ztx.Authenticate(); err != nil {
		ztx.Close()
		return nil, fmt.Errorf("authenticate fabric session: %w", err)
	}
	fabric.ztx = ztx
	return ztx, nil
}

// resetContext clears fabric.ztx ONLY if it is still the failed instance
// (preventing concurrent double-reset), then closes the stale context outside
// the lock so concurrent callers do not block on teardown.
func resetContext(failed sdkzt.Context) {
	if failed == nil {
		return
	}
	fabric.Lock()
	var stale sdkzt.Context
	if fabric.ztx == failed {
		fabric.ztx = nil
		stale = failed
	}
	fabric.Unlock()
	if stale != nil {
		stale.Close()
	}
}

// isInvalidSessionErr reports whether a fabric dial error indicates a stale,
// revoked, or unauthenticated controller/edge session that warrants resetting
// the cached fabric context and retrying once.
func isInvalidSessionErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "invalid session") ||
		strings.Contains(msg, "invalid_session") ||
		strings.Contains(msg, "invalid api session") ||
		strings.Contains(msg, "session expired") ||
		strings.Contains(msg, "session not found") ||
		strings.Contains(msg, "no apisession") ||
		strings.Contains(msg, "not authenticated") ||
		strings.Contains(msg, "unauthorized")
}

// Open builds a fabric context on the controller at base that logs in by
// ext-jwt with tokens from src. roots verify the controller; the CAs it
// publishes at /.well-known/est/cacerts join them to verify its edge routers.
func Open(base string, src oauth2.TokenSource, roots *x509.CertPool) (sdkzt.Context, error) {
	cas, err := rest_util.GetControllerWellKnownCasWithTlsConfig(base, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})
	if err != nil {
		return nil, fmt.Errorf("read the fabric CAs from %s: %w", base, err)
	}
	pool := roots.Clone()
	for _, ca := range cas {
		pool.AddCert(ca)
	}
	cred := &bearer{src: src}
	cred.CaPool = pool
	ztx, err := sdkzt.NewContext(&sdkzt.Config{ZtAPI: base + "/edge/client/v1", Credentials: cred})
	if err != nil {
		return nil, fmt.Errorf("open the fabric context: %w", err)
	}
	ctrl := ztx.(*sdkzt.ContextImpl).CtrlClt
	// Wait for controller version discovery before Authenticate() (every login
	// rewrites the TLS config that version discovery dials with). When the
	// controller advertises edge-oidc (zt >= 1.7), keep OIDC mode enabled so
	// service sessions are stateless signed JWTs (z_leg=false): concurrent
	// striped dials (e.g. zt://s3 multi-lane ZAP) never race on legacy BoltDB
	// session rows and long-lived pods never trip the 30m BoltDB session TTL.
	// Controllers without edge-oidc fall back to legacy ext-jwt.
	ctrl.SetUseOidc(ctrl.API.ControllerSupportsOidc())
	return ztx, nil
}

// bearer is the ext-jwt credential with its token read from src at every
// login, never fixed when the context opened.
type bearer struct {
	apis.JwtCredentials
	src oauth2.TokenSource
}

// AuthenticateRequest writes a login's headers with a current IAM token.
func (b *bearer) AuthenticateRequest(r runtime.ClientRequest, reg strfmt.Registry) error {
	t, err := b.src.Token()
	if err != nil {
		return fmt.Errorf("mint the IAM token: %w", err)
	}
	if err := b.BaseCredentials.AuthenticateRequest(r, reg); err != nil {
		return err
	}
	return r.SetHeaderParam("Authorization", "Bearer "+t.AccessToken)
}

func dialWithContext(ctx context.Context, ztx sdkzt.Context, name string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		timeout := time.Until(deadline)
		if timeout <= 0 {
			return nil, context.DeadlineExceeded
		}
		return ztx.DialWithOptions(name, &sdkzt.DialOptions{ConnectTimeout: timeout})
	}
	return ztx.Dial(name)
}

// DialContext dials a logical hanzozt service name (e.g. "mpc", "k3s.acme")
// over the fabric, honoring ctx deadlines via DialOptions.ConnectTimeout.
// If the dial fails with an invalid/expired session error, it resets the stale
// singleton context (only if unchanged), re-authenticates, and retries once.
func DialContext(ctx context.Context, service string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(service)), Suffix)
	if name == "" {
		return nil, fmt.Errorf("zt: empty service name")
	}
	ztx, err := Context()
	if err != nil {
		return nil, err
	}
	conn, err := dialWithContext(ctx, ztx, name)
	if err == nil || !isInvalidSessionErr(err) {
		return conn, err
	}
	resetContext(ztx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fresh, err := Context()
	if err != nil {
		return nil, err
	}
	return dialWithContext(ctx, fresh, name)
}

// DialAddr dials a "<service>.zt[:port]" address over the fabric using a
// net.Dialer.DialContext-compatible signature.
func DialAddr(ctx context.Context, _ string, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	return DialContext(ctx, host)
}

// HTTPTransport returns a cloned *http.Transport whose DialContext routes *.zt
// hosts through the shared hanzozt fabric (and registers the "zt" scheme so
// zt://<service>/... URLs dial over the fabric too), while all non-ZT hosts
// continue dialing through base.
// HTTPClient returns a timed-out *http.Client using the ZT-aware transport.
func HTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = egress.DefaultTimeout
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: HTTPTransport(nil),
	}
}

// HTTPTransport returns an *http.Transport cloned from base (or egress.CloneTransport)
// whose DialContext routes *.zt and zt://<service> over the OpenZiti fabric while
// all non-ZT hosts continue dialing through base.
func HTTPTransport(base *http.Transport) *http.Transport {
	var tr *http.Transport
	if base != nil {
		tr = base.Clone()
	} else {
		tr = egress.CloneTransport()
	}
	fallback := tr.DialContext
	if fallback == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		fallback = d.DialContext
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		if IsHost(host) {
			return DialContext(ctx, host)
		}
		return fallback(ctx, network, addr)
	}
	tr.RegisterProtocol("zt", ztHTTPRoundTripper{tr: tr})
	return tr
}

type ztHTTPRoundTripper struct {
	tr *http.Transport
}

func (z ztHTTPRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	u := *req.URL
	u.Scheme = "http"
	if !IsHost(u.Hostname()) && u.Hostname() != "" {
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort(u.Hostname()+Suffix, port)
		} else {
			u.Host = u.Hostname() + Suffix
		}
	}
	clone.URL = &u
	if clone.Host == "" {
		clone.Host = u.Host
	}
	return z.tr.RoundTrip(clone)
}
