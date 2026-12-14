package social

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestPostizPoller_PrefersPublicAPIPrefixAndRejectsHTMLFallback(t *testing.T) {
	var mu sync.Mutex
	var seen []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path)
		mu.Unlock()

		switch r.URL.Path {
		case "/api/public/v1/integrations":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"int_1","name":"Hanzo","identifier":"x","connected":true}]`))
		case "/api/public/v1/posts":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"posts":[]}`))
		case "/api/public/v1/notifications":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>SPA</body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	old := postizBase
	postizBase = srv.URL
	t.Cleanup(func() { postizBase = old })

	p := &postizPoller{cl: srv.Client(), key: "test-key"}
	body, _, err := p.getPage(context.Background(), postizURL("/integrations", nil))
	if err != nil {
		t.Fatalf("getPage JSON failed: %v", err)
	}
	if _, err := decodePolledIntegrations(body); err != nil {
		t.Fatalf("decodePolledIntegrations failed: %v", err)
	}

	// HTML SPA fallback must be rejected as non-JSON instead of failing deep in decode.
	if _, _, err := p.getPage(context.Background(), postizURL("/notifications", nil)); err == nil {
		t.Fatal("expected HTML response to be rejected by getPage, got nil")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 || seen[0] != "/api/public/v1/integrations" || seen[1] != "/api/public/v1/notifications" {
		t.Fatalf("expected /api/public/v1 paths, saw %v", seen)
	}
}
