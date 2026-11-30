package bot

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"testing"
)

// A DEPLOYMENT WITH NO RUNTIME SAYS SO. bot-gateway was retired on 2026-11-27 and
// its Service deleted; /v1/bot/runs then answered 502 "dial tcp: lookup
// bot-gateway.hanzo.svc: no such host" (hanzo-inc/cloud#1142), which reads as a
// runtime that broke and reaches a person as Cloudflare's "try again" page. A
// name the resolver says does not exist is a 503 with its own code.
func TestNoRuntimeDeployedIsATypedServiceUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		set                func(*fakeRuntime)
	}{
		{"list", http.MethodGet, "/v1/bot/runs", func(f *fakeRuntime) { f.listErr = fmt.Errorf("%w: lookup", ErrNotDeployed) }},
		{"stop", http.MethodPost, "/v1/bot/runs/r1/stop", func(f *fakeRuntime) { f.stopErr = fmt.Errorf("%w: lookup", ErrNotDeployed) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := newFake()
			tc.set(rt)
			code, body := call(t, mountWith(t, rt), tc.method, tc.path, "acme")
			if code != http.StatusServiceUnavailable {
				t.Fatalf("want 503, got %d (%s)", code, body)
			}
			if p := readProblem(t, body); p.Code != codeNotDeployed {
				t.Fatalf("want code %q, got %q (%s)", codeNotDeployed, p.Code, body)
			}
		})
	}
}

// Only the resolver's own "no such host" counts: a refused connection or a DNS
// timeout is a runtime that may come back, and stays a 502.
func TestOnlyANameThatDoesNotExistIsAbsent(t *testing.T) {
	gone := &url.Error{Op: "Get", URL: "http://bot-gateway.hanzo.svc/v1/bots", Err: &net.OpError{
		Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "bot-gateway.hanzo.svc", IsNotFound: true},
	}}
	if !absent(gone) {
		t.Fatal("a name the resolver says does not exist was not read as absent")
	}
	slow := &net.DNSError{Err: "i/o timeout", Name: "bot-gateway.hanzo.svc", IsTimeout: true}
	if absent(slow) || absent(errors.New("connection refused")) || absent(nil) {
		t.Fatal("a runtime that may come back was read as not deployed")
	}
}
