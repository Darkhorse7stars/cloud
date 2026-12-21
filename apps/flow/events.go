package flow

import (
	"net/http"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

func init() {
	const summary = "Stream realtime durable flow and run events (SSE)"
	const desc = "Holds one text/event-stream open and pushes a frame each time a durable flow, " +
		"run, activity, or schedule in the caller's org transitions state (queued, started, " +
		"heartbeat, completed, failed, canceled). Supports Last-Event-ID for lossless reconnect. " +
		"Requires a validated principal with an org (403 otherwise) and filters every frame " +
		"through the engine's per-caller machine-ownership guard. Canonical replacement for " +
		"GET /v1/workflow/events; also reachable via /v1/flow/events and /v1/flow/runs/events."

	for _, p := range []string{"/v1/flows/events", "/v1/flows/runs/events"} {
		spec.Register(p, http.MethodGet, nil, spec.Bytes{Type: "text/event-stream"})
		spec.Describe(p, http.MethodGet, summary, desc)
	}
}

// flowEventsHandler serves GET /v1/flows/events and GET /v1/flows/runs/events
// by failing closed on missing org/user identity and delegating to the ONE
// shared guarded durable-engine SSE stream registered by apps/workflow.
func flowEventsHandler() zip.Handler {
	return zip.AdaptNetHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Header.Get("X-User-Id")
		if _, ok := principal.OrgOf(user, r.Header.Get("X-Org-Id")); !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"identity required","code":403}`))
			return
		}
		h := cloud.TasksEventsHandler()
		if h == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"workflow engine not ready","code":503}`))
			return
		}
		h.ServeHTTP(w, r)
	}))
}
