package host

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// basePublicHostEnabled mirrors apps/base's CLOUD_BASE_PUBLIC_HOST gate so the
// host only forwards published-site Base paths when the deployment opted in.
func basePublicHostEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(env.Or("CLOUD_BASE_PUBLIC_HOST", ""))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// planeBaseHost relays a published site's Base paths (/v1/base/*, /v1/realtime,
// /_/*) from the host's sites middleware over the internal unix socket of the
// `base` plugin process, stamping the server-resolved site org in HeaderSiteOrg
// (which SanitizeIdentity strips from every external request).
func planeBaseHost() func(org string, c *zip.Ctx) error {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	client := egress.ClientWithTransport(-1, func(tr *http.Transport) {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", zip.SocketPath("base"))
		}
		tr.ResponseHeaderTimeout = 30 * time.Second
	})
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return func(org string, c *zip.Ctx) error {
		if org == "" || principal.OrgHasUnsafeRune(org) {
			return zip.ErrNotFound("site base not found")
		}
		f := c.Fiber()
		uri := string(f.Request().RequestURI())
		if !strings.HasPrefix(uri, "/") {
			uri = "/" + uri
		}
		req, err := http.NewRequestWithContext(c.Context(), c.Method(), "http://base.local"+uri, bytes.NewReader(f.Body()))
		if err != nil {
			return zip.Errorf(http.StatusBadGateway, "base proxy: %v", err)
		}
		f.Request().Header.VisitAll(func(k, v []byte) {
			name := string(k)
			if isHopHeader(name) || strings.EqualFold(name, principal.HeaderSiteOrg) {
				return
			}
			req.Header.Add(name, string(v))
		})
		// Always set from the server-resolved site org; never trust client input.
		req.Header.Set(principal.HeaderSiteOrg, org)
		req.Host = string(f.Request().Host())

		resp, err := client.Do(req)
		if err != nil {
			return zip.Errorf(http.StatusBadGateway, "base service unavailable")
		}
		for k, vals := range resp.Header {
			if isHopHeader(k) {
				continue
			}
			for _, v := range vals {
				f.Response().Header.Add(k, v)
			}
		}
		f.Status(resp.StatusCode)
		if strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
			f.RequestCtx().SetBodyStreamWriter(func(w *bufio.Writer) {
				defer resp.Body.Close()
				buf := make([]byte, 4096)
				for {
					n, rerr := resp.Body.Read(buf)
					if n > 0 {
						if _, werr := w.Write(buf[:n]); werr != nil {
							return
						}
						if ferr := w.Flush(); ferr != nil {
							return
						}
					}
					if rerr != nil {
						return
					}
				}
			})
			return nil
		}
		defer resp.Body.Close()
		_, _ = io.Copy(f.Response().BodyWriter(), resp.Body)
		return nil
	}
}

func isHopHeader(k string) bool {
	switch strings.ToLower(k) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}
