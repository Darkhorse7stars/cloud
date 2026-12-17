package forge

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/plane"
	"zap-proto.io/zip"
)

// admitting models the store's rule for a peer (apps/kms attest.go admit): a ref
// under orgs/<org>/ opens only for a call acting for <org>. It records the org
// each read acted for.
type admitting struct{ acted *[]string }

func (k admitting) GetSecret(ctx context.Context, ref string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	act := zip.CallerOf(ctx).Org
	*k.acted = append(*k.acted, act)
	if !strings.HasPrefix(ref, "orgs/"+act+"/") {
		return nil, errors.New("kms: ref " + ref + " belongs to another org than " + act)
	}
	if ref == HostKeyRef {
		return []byte("git.test ssh-ed25519 AAAAPINNED"), nil
	}
	return nil, errors.New("not found")
}

// THE PIN IS READ AS THE PLATFORM, WHOEVER ASKED. A tenant's request that finds
// the held client stale must not be the org the read acts for — that would leave
// every other org's client unpinned. Both ways a tenant reaches here are covered:
// a context that states it, and a request whose identity names it, which
// outranks anything stated on its context.
func TestClient_ReadsThePinAsThePlatform(t *testing.T) {
	f := standForge(t, 3600, nil, nil)
	var acted []string
	kms := admitting{&acted}

	s := &Source{Host: f.srv.URL}
	if _, err := s.Client(plane.For(t.Context(), "rt-verify"), kms, "api.hanzo.ai"); err != nil {
		t.Fatalf("stated tenant: %v", err)
	}
	if ok, why := s.Pinned(); !ok {
		t.Fatalf("stated tenant: pin not read: %s", why)
	}

	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Post("/probe", func(ctx context.Context, _ *struct{}) (*struct{ Pinned bool }, error) {
		s := &Source{Host: f.srv.URL}
		if _, err := s.Client(ctx, kms, "api.hanzo.ai"); err != nil {
			return nil, err
		}
		ok, _ := s.Pinned()
		return &struct{ Pinned bool }{ok}, nil
	})
	req := httptest.NewRequest("POST", "/probe", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(zip.HeaderOrg, "rt-verify")
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("request from a tenant: status %v err %v", resp.StatusCode, err)
	}

	if want := []string{"hanzo", "hanzo"}; strings.Join(acted, ",") != strings.Join(want, ",") {
		t.Fatalf("reads acted for %v, want the platform org for the pin both times", acted)
	}
}

// blocking answers only once its caller gives up, as a read over the plane does
// when the store is slow.
type blocking struct{}

func (blocking) GetSecret(ctx context.Context, _ string) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return []byte("git.test ssh-ed25519 AAAAPINNED"), nil
	}
}

// The read is still the caller's to bound: a caller that goes away takes the
// read with it rather than holding the source's lock for the store's timeout,
// and leaves no client held whose pin it cut short.
func TestClient_ReadStopsWithItsCaller(t *testing.T) {
	f := standForge(t, 3600, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	s := &Source{Host: f.srv.URL}
	if _, err := s.Client(ctx, blocking{}, "api.hanzo.ai"); err == nil {
		t.Fatal("a caller that went away was handed a client")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the read outlived its caller by %v", d)
	}
	if s.c != nil {
		t.Fatal("a client whose pin read was cut short is held for the next caller")
	}
}
