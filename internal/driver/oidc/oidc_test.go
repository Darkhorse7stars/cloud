package oidc

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"hanzo.ai/cloud/internal/session"
)

func TestOIDCSessionRelayAllowsDiscoveryAndJWKSAndRefusesOtherURLs(t *testing.T) {
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   upstream.URL,
				"jwks_uri": upstream.URL + "/.well-known/jwks.json",
			})
		case "/.well-known/jwks.json":
			_, _ = w.Write([]byte(`{"keys":[{"kid":"k1"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	dir, err := os.MkdirTemp("/tmp", "oidc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := session.NewServer(session.Config{
		Identify: func(session.Cred) (string, error) { return "learning", nil },
	})
	Serve(srv, upstream.Client(), func(raw string) bool {
		return raw == upstream.URL+"/.well-known/openid-configuration"
	})
	go func() { _ = srv.Serve(ln) }()

	conn := session.Dial(sock)
	defer conn.Close()

	client := &http.Client{Transport: &Transport{Conn: conn}}

	// 1. Discovery succeeds over session.sock and dynamically allowlists jwks_uri.
	resp, err := client.Get(upstream.URL + "/.well-known/openid-configuration")
	if err != nil {
		t.Fatalf("discovery failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(body) == 0 {
		t.Fatalf("unexpected discovery response: %d %q", resp.StatusCode, body)
	}

	// 2. Dynamically allowlisted jwks_uri succeeds over session.sock too.
	resp2, err := client.Get(upstream.URL + "/.well-known/jwks.json")
	if err != nil {
		t.Fatalf("jwks failed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 || len(body2) == 0 {
		t.Fatalf("unexpected jwks response: %d %q", resp2.StatusCode, body2)
	}

	// 3. Non-OIDC path is refused by host even if forced directly on the service.
	st, err := conn.Open(context.Background(), Service, []byte(upstream.URL+"/secret"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	msg, err := st.Recv(context.Background())
	if err != nil {
		t.Fatalf("recv forbidden response: %v", err)
	}
	var r wireResp
	if err := json.Unmarshal(msg, &r); err != nil || r.Status != http.StatusForbidden {
		t.Fatalf("want 403 for arbitrary URL, got %s (err=%v)", msg, err)
	}
}
