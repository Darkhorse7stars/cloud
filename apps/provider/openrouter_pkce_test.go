package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"zap-proto.io/zip"

	"hanzo.ai/iam/pkg/pkce"
)

// openrouterEndpoint stands in for OpenRouter and records the body of each key
// exchange it is asked for.
type openrouterEndpoint struct {
	mu        sync.Mutex
	exchanges []map[string]string
}

func startOpenRouter(t *testing.T) *openrouterEndpoint {
	t.Helper()
	e := &openrouterEndpoint{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/keys" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		var body map[string]string
		_ = json.Unmarshal(b, &body)
		e.mu.Lock()
		e.exchanges = append(e.exchanges, body)
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"key":"sk-or-v1-flow-key-0123456789abcdef","user_id":"user-or-1"}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OPENROUTER_API_BASE", srv.URL)
	return e
}

func (e *openrouterEndpoint) seen() []map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]map[string]string(nil), e.exchanges...)
}

// signIn starts one OpenRouter sign-in for org and answers the challenge its consent
// URL carries and the signed state its callback will present.
func signIn(t *testing.T, app *zip.App, org string) (challenge, state string) {
	t.Helper()
	r := req(t, app, http.MethodPost, "/v1/provider/openrouter/connect", org, map[string]any{})
	if r.Code != http.StatusOK {
		t.Fatalf("connect want 200, got %d (%s)", r.Code, r.Body)
	}
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	if err := json.Unmarshal(r.Body, &out); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(out.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := url.Parse(u.Query().Get("callback_url"))
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("code_challenge"), cb.Query().Get("state")
}

func orCallback(t *testing.T, app *zip.App, code, state string) httpResult {
	t.Helper()
	return req(t, app, http.MethodGet,
		"/v1/provider/openrouter/callback?code="+code+"&state="+url.QueryEscape(state), "", nil)
}

// Every sign-in draws its own verifier: two sign-ins never share one, each is long
// enough for RFC 7636, and each exchange carries the verifier whose S256 challenge
// that sign-in's consent URL carried.
func TestOpenRouterVerifierIsPerSignIn(t *testing.T) {
	ep := startOpenRouter(t)
	app := newApp(t, newKMS(t))

	c1, s1 := signIn(t, app, "acme")
	c2, s2 := signIn(t, app, "acme")
	if c1 == "" || c1 == c2 {
		t.Fatalf("two sign-ins share a challenge: %q, %q", c1, c2)
	}
	// Completed out of order: each state finds its own verifier.
	if r := orCallback(t, app, "code-2", s2); r.Code != http.StatusFound {
		t.Fatalf("callback 2: %d", r.Code)
	}
	if r := orCallback(t, app, "code-1", s1); r.Code != http.StatusFound {
		t.Fatalf("callback 1: %d", r.Code)
	}
	got := ep.seen()
	if len(got) != 2 {
		t.Fatalf("want 2 exchanges, got %d", len(got))
	}
	v2, v1 := got[0]["code_verifier"], got[1]["code_verifier"]
	if v1 == v2 {
		t.Fatal("two sign-ins exchanged one verifier")
	}
	for _, v := range []string{v1, v2} {
		if len(v) < 43 || strings.Trim(v, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
			t.Fatalf("verifier %q is not 43+ characters of RFC 7636's alphabet", v)
		}
	}
	if pkce.Challenge(v1) != c1 || pkce.Challenge(v2) != c2 {
		t.Fatal("an exchange carried a verifier other than its own sign-in's")
	}
}

// A state is good for one callback.
func TestOpenRouterReplayedStateIsRefused(t *testing.T) {
	ep := startOpenRouter(t)
	app := newApp(t, newKMS(t))

	_, state := signIn(t, app, "acme")
	if r := orCallback(t, app, "code-1", state); r.Code != http.StatusFound || strings.Contains(r.Location, "error=") {
		t.Fatalf("first callback: %d %q", r.Code, r.Location)
	}
	r := orCallback(t, app, "code-1", state)
	if !strings.Contains(r.Location, "error=") {
		t.Fatalf("replayed state was not refused: %q", r.Location)
	}
	if n := len(ep.seen()); n != 1 {
		t.Fatalf("replay reached OpenRouter: %d exchanges", n)
	}
}

// A state validly signed for another person, carrying this sign-in's nonce, finds no
// verifier, and so no exchange happens.
func TestOpenRouterStateOfAnotherSubjectIsRefused(t *testing.T) {
	ep := startOpenRouter(t)
	app := newApp(t, newKMS(t))

	_, state := signIn(t, app, "acme")
	p, err := verify(mounted, state, "openrouter")
	if err != nil {
		t.Fatal(err)
	}
	other, err := signPayload(mounted, statePayload{Org: p.Org, User: p.User + "-mallory", Provider: p.Provider, Nonce: p.Nonce})
	if err != nil {
		t.Fatal(err)
	}
	r := orCallback(t, app, "code-x", other)
	if !strings.Contains(r.Location, "error=") {
		t.Fatalf("another subject's state was accepted: %q", r.Location)
	}
	if n := len(ep.seen()); n != 0 {
		t.Fatalf("another subject's state reached OpenRouter: %d exchanges", n)
	}
	// And another org's state, the same.
	otherOrg, _ := signPayload(mounted, statePayload{Org: "beta", User: p.User, Provider: p.Provider, Nonce: p.Nonce})
	if r := orCallback(t, app, "code-y", otherOrg); !strings.Contains(r.Location, "error=") || len(ep.seen()) != 0 {
		t.Fatalf("another org's state was accepted: %q", r.Location)
	}
}

// The verifier lives in the store, sealed, not in the process: a process that opens the
// database after the one that began the sign-in has gone completes it, and only for the
// org, person and provider that began it, and only once. (Replicas share the one
// hanzo-sql database; a file store has one process.)
func TestOpenRouterVerifierLivesInTheStore(t *testing.T) {
	dir := t.TempDir()
	a, err := openStore(dir, testMaster, newKMS(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const verifier = "Zm9vYmFyYmF6cXV4MTIzNDU2Nzg5MGFiY2RlZmdoaWo"
	if err := a.PutFlow(ctx, "n1", "acme", "alice", "openrouter", verifier); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := a.db.QueryRow(`SELECT verifier FROM oauth_flows`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if raw == "" || strings.Contains(raw, verifier) {
		t.Fatalf("the verifier is stored in the clear: %q", raw)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	b, err := openStore(dir, testMaster, newKMS(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	for _, who := range [][3]string{{"beta", "alice", "openrouter"}, {"acme", "bob", "openrouter"}, {"acme", "alice", "github"}} {
		if _, ok, err := b.TakeFlow(ctx, "n1", who[0], who[1], who[2]); err != nil || ok {
			t.Fatalf("%v took another's verifier: %v %v", who, ok, err)
		}
	}
	got, ok, err := b.TakeFlow(ctx, "n1", "acme", "alice", "openrouter")
	if err != nil || !ok || got != verifier {
		t.Fatalf("the verifier did not survive the process: %q %v %v", got, ok, err)
	}
	if _, ok, _ := b.TakeFlow(ctx, "n1", "acme", "alice", "openrouter"); ok {
		t.Fatal("a verifier was taken twice")
	}
}
