package egress

import (
	"net/http"
	"time"
)

// DefaultTimeout bounds outbound HTTP requests when a caller does not specify one.
const DefaultTimeout = 30 * time.Second

// Client returns a pooled *http.Client with a finite timeout that delegates to
// http.DefaultTransport (ensuring egress.Install and Pure-PQ mTLS govern every call).
// If timeout <= 0, DefaultTimeout is applied.
func Client(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &http.Client{Timeout: timeout}
}

// CloneTransport returns an isolated *http.Transport cloned from http.DefaultTransport
// when it is an *http.Transport, or a tuned pooled transport preserving proxy, HTTP/2,
// and handshake timeouts when http.DefaultTransport has been replaced (e.g. by egress.Install).
// Use this instead of bare &http.Transport{} literals whenever a caller genuinely requires
// custom TLS, dialer, or connection-limit overrides.
func CloneTransport() *http.Transport {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok && tr != nil {
		return tr.Clone()
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// ClientWithTransport creates a timed-out *http.Client backed by CloneTransport()
// customized via configure. If timeout < 0, no client-wide timeout is set (e.g. streaming).
// If timeout == 0, DefaultTimeout is applied.
func ClientWithTransport(timeout time.Duration, configure func(*http.Transport)) *http.Client {
	tr := CloneTransport()
	if configure != nil {
		configure(tr)
	}
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	if timeout < 0 {
		timeout = 0
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}
