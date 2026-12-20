// Package oidc relays read-only OIDC discovery and public JWKS fetches from
// confined plugin children through the host over session.sock.
//
// Confined plugins run under /confine (seccomp + Landlock: no TCP or UDP
// sockets), yet still cryptographically verify incoming Bearer JWTs inside
// IdentityMiddleware. Serving ONLY trusted brand discovery and JWKS URLs over
// the host's session keeps confinement intact (zero direct network, zero
// arbitrary egress) while allowing every confined child to validate tokens.
package oidc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/internal/session"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/env"
)

// Service is the session.sock service name for read-only OIDC discovery & JWKS.
const Service = "oidc"

const (
	maxBody  = 2 << 20 // 2 MiB ceiling for discovery/JWKS JSON
	cacheTTL = 30 * time.Second
	fetchTTL = 15 * time.Second
)

type wireResp struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type,omitempty"`
	Body        []byte `json:"body,omitempty"`
	Error       string `json:"error,omitempty"`
}

type cachedResp struct {
	status      int
	contentType string
	body        []byte
	expires     time.Time
}

// Serve registers the read-only OIDC discovery & JWKS service on srv.
// If client is nil, a default 15s http.Client is used. If allow is nil,
// DefaultAllow is used.
func Serve(srv *session.Server, client *http.Client, allow func(string) bool) {
	if client == nil {
		client = &http.Client{Timeout: fetchTTL}
	}
	if allow == nil {
		allow = DefaultAllow()
	}
	var (
		mu      sync.RWMutex
		cache   = map[string]cachedResp{}
		dynJWKS = map[string]bool{}
	)
	isAllowed := func(raw string) bool {
		if allow(raw) {
			return true
		}
		mu.RLock()
		ok := dynJWKS[raw]
		mu.RUnlock()
		return ok
	}
	sendResp := func(ctx context.Context, st *session.Stream, r wireResp) {
		b, _ := json.Marshal(r)
		_ = st.Send(ctx, b)
	}
	srv.Handle(Service, func(ctx context.Context, _ session.Peer, open []byte, st *session.Stream) {
		rawURL := strings.TrimSpace(string(open))
		if !isAllowed(rawURL) {
			sendResp(ctx, st, wireResp{Status: http.StatusForbidden, Error: "oidc: URL is not a trusted discovery or JWKS endpoint"})
			return
		}
		now := time.Now()
		mu.RLock()
		hit, ok := cache[rawURL]
		mu.RUnlock()
		if ok && now.Before(hit.expires) {
			sendResp(ctx, st, wireResp{Status: hit.status, ContentType: hit.contentType, Body: hit.body})
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			sendResp(ctx, st, wireResp{Status: http.StatusBadGateway, Error: err.Error()})
			return
		}
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			sendResp(ctx, st, wireResp{Status: http.StatusBadGateway, Error: err.Error()})
			return
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		_ = resp.Body.Close()
		if rerr != nil {
			sendResp(ctx, st, wireResp{Status: http.StatusBadGateway, Error: rerr.Error()})
			return
		}
		ct := resp.Header.Get("Content-Type")
		if resp.StatusCode == http.StatusOK {
			var doc struct {
				JWKSURI string `json:"jwks_uri"`
			}
			_ = json.Unmarshal(body, &doc)
			mu.Lock()
			cache[rawURL] = cachedResp{status: resp.StatusCode, contentType: ct, body: body, expires: time.Now().Add(cacheTTL)}
			if jwks := strings.TrimSpace(doc.JWKSURI); jwks != "" && isHTTPSOrLocal(jwks) {
				dynJWKS[jwks] = true
			}
			mu.Unlock()
		}
		sendResp(ctx, st, wireResp{Status: resp.StatusCode, ContentType: ct, Body: body})
	})
}

func isHTTPSOrLocal(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	host := u.Hostname()
	return u.Scheme == "http" && (host == "127.0.0.1" || host == "localhost" || host == "::1")
}

// DefaultAllow permits ONLY the configured CLOUD_OIDC_DISCOVERY URL, all
// registered brand discovery URLs, and standard JWKS/discovery paths on those
// same trusted hosts.
func DefaultAllow() func(string) bool {
	exact := map[string]bool{}
	hosts := map[string]bool{}
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return
		}
		exact[raw] = true
		hosts[strings.ToLower(u.Host)] = true
	}
	add(env.Or("CLOUD_OIDC_DISCOVERY", ""))
	add(brand.DiscoveryFor(env.Or("CLOUD_BRAND", brand.Default)))
	for _, u := range brand.Discoveries() {
		add(u)
	}
	return func(raw string) bool {
		if !isHTTPSOrLocal(raw) {
			return false
		}
		if exact[raw] {
			return true
		}
		u, err := url.Parse(raw)
		if err != nil {
			return false
		}
		if !hosts[strings.ToLower(u.Host)] {
			return false
		}
		return IsOIDCPath(u.Path)
	}
}

// IsOIDCPath reports whether path is a read-only OIDC discovery or public JWKS path.
func IsOIDCPath(p string) bool {
	return strings.HasSuffix(p, "/.well-known/openid-configuration") ||
		strings.HasSuffix(p, "/.well-known/jwks") ||
		strings.HasSuffix(p, "/.well-known/jwks.json") ||
		strings.HasSuffix(p, "/oauth/jwks") ||
		strings.HasSuffix(p, "/oauth/jwks.json") ||
		strings.HasSuffix(p, "/jwks") ||
		strings.HasSuffix(p, "/jwks.json")
}

// Transport wraps base and routes read-only OIDC discovery and public JWKS GET
// requests over the child's session.sock to the host's oidc service.
type Transport struct {
	Conn *session.Conn
	Base http.RoundTripper
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && req.URL != nil && IsOIDCPath(req.URL.Path) && t.Conn != nil {
		st, err := t.Conn.Open(req.Context(), Service, []byte(req.URL.String()))
		if err != nil {
			return nil, fmt.Errorf("oidc session: %w", err)
		}
		defer st.Close()
		msg, err := st.Recv(req.Context())
		if err != nil {
			return nil, fmt.Errorf("oidc session recv: %w", err)
		}
		var r wireResp
		if err := json.Unmarshal(msg, &r); err != nil {
			return nil, fmt.Errorf("oidc session decode: %w", err)
		}
		if r.Error != "" {
			return nil, errors.New(r.Error)
		}
		hdr := make(http.Header)
		if r.ContentType != "" {
			hdr.Set("Content-Type", r.ContentType)
		}
		return &http.Response{
			StatusCode:    r.Status,
			Status:        fmt.Sprintf("%d %s", r.Status, http.StatusText(r.Status)),
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        hdr,
			Body:          io.NopCloser(bytes.NewReader(r.Body)),
			ContentLength: int64(len(r.Body)),
			Request:       req,
		}, nil
	}
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	if base == t {
		return nil, errors.New("oidc: no underlying transport")
	}
	return base.RoundTrip(req)
}
