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

func TestFlowNamespacesRoutesAndFailClosedAuth(t *testing.T) {
	app := harness(t)
	t.Cleanup(func() { cloud.SetTasksNamespacesHandler(nil) })

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/v1/flows/namespaces/runs/activities", ""},
		{http.MethodPost, "/v1/flows/namespaces/runs/activities", `{"activityId":"a1"}`},
		{http.MethodGet, "/v1/flows/namespaces/runs/schedules", ""},
		{http.MethodPost, "/v1/flows/namespaces/runs/schedules", `{"scheduleId":"s1"}`},
		{http.MethodDelete, "/v1/flows/namespaces/runs/schedules/s1", ""},
	}

	for _, tc := range cases {
		cloud.SetTasksNamespacesHandler(nil)
		// Unauthenticated must fail closed with 403 (never fall into /:flow).
		if code, body := do(t, app, tc.method, tc.path, "", "", tc.body); code != http.StatusForbidden {
			t.Fatalf("%s %s (no auth) = %d %s, want 403", tc.method, tc.path, code, body)
		}
		// Orgless validated user must fail closed with 403.
		if code, body := do(t, app, tc.method, tc.path, "u1", "", tc.body); code != http.StatusForbidden {
			t.Fatalf("%s %s (no org) = %d %s, want 403", tc.method, tc.path, code, body)
		}
		// Authenticated before workflow engine is wired returns 503.
		if code, body := do(t, app, tc.method, tc.path, "u1", "acme", tc.body); code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s (nil handler) = %d %s, want 503", tc.method, tc.path, code, body)
		}

		var gotMethod, gotPath, gotQuery, gotOrg, gotBody string
		cloud.SetTasksNamespacesHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			gotOrg = r.Header.Get("X-Org-Id")
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"activities":[]}`))
		}))

		reqPath := tc.path + "?pageSize=50"
		var rdr io.Reader
		if tc.body != "" {
			rdr = strings.NewReader(tc.body)
		}
		req := httptest.NewRequest(tc.method, reqPath, rdr)
		req.Header.Set("X-User-Id", "u1")
		req.Header.Set("Authorization", "Bearer "+testBearer("u1"))
		req.Header.Set("X-Org-Id", "acme")
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("Test(%s %s): %v", tc.method, reqPath, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s (wired) = %d %s, want 200", tc.method, tc.path, resp.StatusCode, string(b))
		}
		if gotMethod != tc.method || gotPath != tc.path || gotQuery != "pageSize=50" || gotOrg != "acme" || gotBody != tc.body {
			t.Fatalf("%s %s forwarded method=%q path=%q query=%q org=%q body=%q", tc.method, tc.path, gotMethod, gotPath, gotQuery, gotOrg, gotBody)
		}
	}
}
