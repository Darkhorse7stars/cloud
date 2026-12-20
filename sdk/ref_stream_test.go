package cloud

import (
	"bufio"
	"context"
	"crypto/mldsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/internal/session"
	"hanzo.ai/cloud/manifest"
	"zap-proto.io/zip"
)

type streamRefRig struct {
	app   *zip.App
	refs  *session.RefTable
	owner string
	path  string
	key   *mldsa.PrivateKey
}

func newStreamRefRig(t *testing.T) *streamRefRig {
	t.Helper()
	key, err := authz.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []authz.JWK{authz.PublicJWK("test-key", key.PublicKey())},
		})
	}))
	t.Cleanup(jwks.Close)

	v := newIdentityValidator(testIssuer, jwks.URL, 0)
	r := &streamRefRig{refs: session.NewRefTable(), key: key}
	for _, a := range manifest.Apps {
		if len(a.Prefixes) > 0 && !strings.Contains(a.Prefixes[0], ":") {
			r.owner, r.path = a.Name, a.Prefixes[0]
			break
		}
	}
	if r.owner == "" || manifest.OwnerOf(r.path) != r.owner {
		t.Fatal("no routed app in the manifest")
	}
	gate, issue := IssueRefs(context.Background(), v, r.refs)
	r.app = zip.New(zip.Config{ReadBufferSize: 16 << 10})
	r.app.Use(gate)
	r.app.Use(issue)
	return r
}

func (r *streamRefRig) token(t *testing.T, owner string) string {
	t.Helper()
	c := tokenClaims("hanzo-console", owner, owner+"@x.io", false, time.Now().Add(time.Hour))
	tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, c.Claims)
	tok.Header["kid"] = "test-key"
	raw, err := tok.SignedString(r.key)
	if err != nil {
		t.Fatalf("sign ML-DSA-65: %v", err)
	}
	return raw
}

// TestIssueRefsStreamsAdaptNetHTTPWithValidMLDSA65 reproduces the production
// 502/520 where IssueRefs called resp.SetBodyStream to wrap an active body
// stream (*io.PipeReader from zip.AdaptNetHTTP): fasthttp.Response.SetBodyStream
// calls ResetBody first, closing the live PipeReader before fasthttp writes the
// response.
func TestIssueRefsStreamsAdaptNetHTTPWithValidMLDSA65(t *testing.T) {
	rig := newStreamRefRig(t)
	var (
		ref           session.Ref
		aliveMidWrite bool
	)
	rig.app.Raw(http.MethodGet, rig.path+"/settings", zip.AdaptNetHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ref = session.Ref(r.Header.Get(HeaderRef))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, aliveMidWrite = rig.refs.Resolve(rig.owner, ref)
		_, _ = w.Write([]byte(`"ok"}`))
	})))

	req := httptest.NewRequest(http.MethodGet, rig.path+"/settings", nil)
	req.Header.Set("Authorization", "Bearer "+rig.token(t, "acme"))
	resp, err := rig.app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("AdaptNetHTTP request with valid ML-DSA-65 JWT failed: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading streamed body failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != `{"status":"ok"}` {
		t.Fatalf("got status=%d body=%q, want 200 %q", resp.StatusCode, string(body), `{"status":"ok"}`)
	}
	if ref == "" {
		t.Fatal("expected session ref on authenticated AdaptNetHTTP request")
	}
	if !aliveMidWrite {
		t.Fatal("session ref was revoked before streamed response finished writing")
	}
	if _, ok := rig.refs.Resolve(rig.owner, ref); ok {
		t.Fatal("session ref still resolves after streamed response closed")
	}
}

// TestIssueRefsStreamsBodyStreamWriterWithValidMLDSA65 verifies that a
// SetBodyStreamWriter (SSE) response with a valid ML-DSA-65 JWT streams cleanly
// and revokes its reference only once the stream closes.
func TestIssueRefsStreamsBodyStreamWriterWithValidMLDSA65(t *testing.T) {
	rig := newStreamRefRig(t)
	var ref session.Ref
	rig.app.Raw(http.MethodGet, rig.path+"/events", func(c *zip.Ctx) error {
		ref = session.Ref(c.Header(HeaderRef))
		c.Fiber().Response().Header.SetContentType("text/event-stream")
		c.Fiber().Response().SetBodyStreamWriter(func(w *bufio.Writer) {
			_, _ = w.WriteString("data: one\n\n")
			_ = w.Flush()
			_, _ = w.WriteString("data: two\n\n")
			_ = w.Flush()
		})
		return nil
	})

	req := httptest.NewRequest(http.MethodGet, rig.path+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+rig.token(t, "acme"))
	resp, err := rig.app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("SetBodyStreamWriter request with valid ML-DSA-65 JWT failed: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading SSE body failed: %v", err)
	}
	want := "data: one\n\ndata: two\n\n"
	if resp.StatusCode != http.StatusOK || string(body) != want {
		t.Fatalf("got status=%d body=%q, want 200 %q", resp.StatusCode, string(body), want)
	}
	if ref == "" {
		t.Fatal("expected session ref on authenticated SSE request")
	}
	if _, ok := rig.refs.Resolve(rig.owner, ref); ok {
		t.Fatal("session ref still resolves after SSE stream closed")
	}
}
