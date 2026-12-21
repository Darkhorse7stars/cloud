package flow

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

func TestFlowEventsRoutesAndFailClosedAuth(t *testing.T) {
	app := harness(t)
	t.Cleanup(func() { cloud.SetTasksEventsHandler(nil) })

	for _, path := range []string{"/v1/flows/events", "/v1/flows/runs/events"} {
		// Unauthenticated must fail closed with 403 (never fall into /:flow or /runs/:id).
		cloud.SetTasksEventsHandler(nil)
		code, body := do(t, app, http.MethodGet, path, "", "", "")
		if code != http.StatusForbidden {
			t.Fatalf("GET %s (no auth) = %d %s, want 403", path, code, body)
		}
		// Orgless user must also fail closed with 403.
		code, body = do(t, app, http.MethodGet, path, "u1", "", "")
		if code != http.StatusForbidden {
			t.Fatalf("GET %s (no org) = %d %s, want 403", path, code, body)
		}
		// Authenticated before workflow engine is wired returns 503.
		code, body = do(t, app, http.MethodGet, path, "u1", "acme", "")
		if code != http.StatusServiceUnavailable {
			t.Fatalf("GET %s (nil handler) = %d %s, want 503", path, code, body)
		}

		// When guarded workflow SSE handler is registered, both paths stream through it
		// with Last-Event-ID and query params intact.
		var gotQuery, gotLastID, gotOrg string
		cloud.SetTasksEventsHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			gotLastID = r.Header.Get("Last-Event-ID")
			gotOrg = r.Header.Get("X-Org-Id")
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("id: 42\ndata: {\"kind\":\"activity.completed\"}\n\n"))
		}))

		reqPath := path + "?types=activity.completed"
		req := httptest.NewRequest(http.MethodGet, reqPath, nil)
		req.Header.Set("X-User-Id", "u1")
		req.Header.Set("Authorization", "Bearer "+testBearer("u1"))
		req.Header.Set("X-Org-Id", "acme")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Last-Event-ID", "41")
		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("Test(GET %s): %v", reqPath, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		code, body = resp.StatusCode, string(b)
		if code != http.StatusOK {
			t.Fatalf("GET %s (wired) = %d %s, want 200", reqPath, code, body)
		}
		if !strings.Contains(body, `"activity.completed"`) {
			t.Fatalf("GET %s body = %q, want SSE frame", reqPath, body)
		}
		if gotQuery != "types=activity.completed" || gotLastID != "41" || gotOrg != "acme" {
			t.Fatalf("GET %s forwarded query=%q lastID=%q org=%q", reqPath, gotQuery, gotLastID, gotOrg)
		}
	}
}
