package workflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/cloud/sdk"
	tasks "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

func TestRewriteFlowNamespacePath(t *testing.T) {
	cases := map[string]string{
		"/v1/flows/namespaces/runs":                      "/v1/workflow/namespaces/gpu",
		"/v1/flows/namespaces/runs/activities":           "/v1/workflow/namespaces/gpu/activities",
		"/v1/flows/namespaces/runs/activities/w1/r1":     "/v1/workflow/namespaces/gpu/activities/w1/r1",
		"/v1/flows/namespaces/runs/schedules":            "/v1/workflow/namespaces/gpu/schedules",
		"/v1/flows/namespaces/runs/schedules/s1/trigger": "/v1/workflow/namespaces/gpu/schedules/s1/trigger",
		"/v1/flow/namespaces/runs/activities":            "/v1/workflow/namespaces/gpu/activities",
		"/v1/flows/namespaces/gpu/activities":            "/v1/workflow/namespaces/gpu/activities",
		"/v1/flows/namespaces/gpu-jobs/activities":       "/v1/workflow/namespaces/gpu-jobs/activities",
		"/v1/flows/namespaces/default/workflows":         "/v1/workflow/namespaces/default/workflows",
		"/v1/flows/namespaces/runs-custom/activities":    "/v1/workflow/namespaces/runs-custom/activities",
	}
	for in, want := range cases {
		if got := rewriteFlowNamespacePath(in); got != want {
			t.Errorf("rewriteFlowNamespacePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTasksNamespacesHandlerServesRunsViaLiveEngine(t *testing.T) {
	srv := testEngine(t)
	prev := engine
	engine = func() *tasks.Embedded { return srv }
	t.Cleanup(func() {
		engine = prev
		cloud.SetTasksNamespacesHandler(nil)
		cloud.SetTasksEventsHandler(nil)
		_ = Shutdown(context.Background())
	})

	app := zip.New(zip.Config{DisableStartupMessage: true})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	h := cloud.TasksNamespacesHandler()
	if h == nil {
		t.Fatal("TasksNamespacesHandler is nil after workflow.Use")
	}

	// Unauthenticated fails closed with 403.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/flows/namespaces/runs/activities", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated GET /v1/flows/namespaces/runs/activities = %d (%s), want 403", rec.Code, rec.Body.String())
	}

	// Authenticated caller reaches gpu-jobs activities and schedules cleanly.
	for _, p := range []string{"/v1/flows/namespaces/runs/activities", "/v1/flows/namespaces/runs/schedules"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("X-User-Id", "u1")
		req.Header.Set("X-Org-Id", "acme")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("authenticated GET %s = %d (%s), want 200", p, rec.Code, rec.Body.String())
		}
	}
}
