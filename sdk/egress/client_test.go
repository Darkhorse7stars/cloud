package egress

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestClientDefaultsAndCloneTransport(t *testing.T) {
	c := Client(0)
	if c.Timeout != DefaultTimeout {
		t.Fatalf("Client(0).Timeout = %v, want %v", c.Timeout, DefaultTimeout)
	}
	if c.Transport != nil {
		t.Fatalf("Client(0).Transport = %T, want nil (delegates to http.DefaultTransport)", c.Transport)
	}

	c2 := Client(5 * time.Second)
	if c2.Timeout != 5*time.Second {
		t.Fatalf("Client(5s).Timeout = %v, want 5s", c2.Timeout)
	}

	tr := CloneTransport()
	if tr == nil || tr.MaxIdleConns == 0 || tr.TLSHandshakeTimeout == 0 {
		t.Fatalf("CloneTransport returned untuned transport: %+v", tr)
	}

	// Verify CloneTransport still returns a tuned transport when http.DefaultTransport is *egress.Transport.
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	Install(func(context.Context, []byte) (Stream, error) { return nil, ErrRefused })

	tr2 := CloneTransport()
	if tr2 == nil || tr2.MaxIdleConns != 100 || !tr2.ForceAttemptHTTP2 {
		t.Fatalf("CloneTransport under egress.Transport = %+v", tr2)
	}

	c3 := ClientWithTransport(12*time.Second, func(tr *http.Transport) {
		tr.MaxIdleConnsPerHost = 32
	})
	if c3.Timeout != 12*time.Second {
		t.Fatalf("ClientWithTransport timeout = %v, want 12s", c3.Timeout)
	}
	if got := c3.Transport.(*http.Transport).MaxIdleConnsPerHost; got != 32 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want 32", got)
	}
	if cStream := ClientWithTransport(-1, nil); cStream.Timeout != 0 {
		t.Fatalf("streaming timeout = %v, want 0", cStream.Timeout)
	}
}
