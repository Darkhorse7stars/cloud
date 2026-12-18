package sandbox

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"hanzo.ai/cloud/sdk/env"
)

// Accept a controller host[:port], HTTPS origin or full Edge Client API URL.
func ztControllerOrigin(raw string) string {
	u, err := url.Parse(ztClientAPIURL(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.EscapedPath() != ztClientBase ||
		strings.HasSuffix(u.Host, ":") {
		return ""
	}
	return "https://" + strings.TrimSuffix(strings.ToLower(u.Host), ":443")
}

// Only local configuration chooses the tunnel destination. The issuer claim
// can confirm a configured origin, never introduce a new destination.
func (cl *ztClient) enrollmentAPI(issuer string) string {
	base := ztControllerOrigin(cl.target)
	target := ztControllerOrigin(env.Or("SANDBOX_ZT_CONTROLLER_URL", cl.target))
	if base == "" || target == "" {
		return ""
	}
	if issuer != "" {
		got := ztControllerOrigin(issuer)
		if got != base && got != target {
			return ""
		}
	}
	return target + ztClientBase
}

// Use a per-request client so shared transports retain connection pooling,
// but no controller token or CA bootstrap request can follow a redirect.
func (cl *ztClient) controllerDo(req *http.Request) (*http.Response, error) {
	base := ztControllerOrigin(cl.target)
	if base == "" || req.URL.User != nil || req.URL.Scheme != "https" ||
		ztControllerOrigin("https://"+req.URL.Host) != base ||
		(req.Host != "" && !strings.EqualFold(req.Host, req.URL.Host)) {
		return nil, errors.New("invalid ZT controller origin")
	}
	transport := cl.cc.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	tr, ok := transport.(*http.Transport)
	if !ok || tr.DialTLSContext != nil || tr.DialTLS != nil {
		return nil, errors.New("unsupported ZT controller transport")
	}
	if cfg := tr.TLSClientConfig; cfg != nil && (cfg.InsecureSkipVerify ||
		(cfg.ServerName != "" && !strings.EqualFold(cfg.ServerName, req.URL.Hostname()))) {
		return nil, errors.New("invalid ZT controller TLS settings")
	}
	cc := http.Client{
		Timeout: cl.cc.Timeout, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := cc.Do(req)
	if err != nil {
		return nil, errors.New("ZT controller request failed")
	}
	if resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0 || (resp.StatusCode >= 300 && resp.StatusCode < 400) {
		_ = resp.Body.Close()
		return nil, errors.New("unverified or redirected ZT controller response")
	}
	return resp, nil
}
