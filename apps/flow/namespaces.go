package flow

import (
	"net/http"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

func init() {
	const behind = "\n\nDelegates directly to the ONE shared guarded durable-workflow engine " +
		"(apps/workflow). Requires a validated principal with an org (403 otherwise) and " +
		"enforces the engine's per-caller machine-ownership and reservation guards. " +
		"The canonical namespace `runs` maps onto the canonical live worker namespace `gpu`, " +
		"so `/v1/flow/namespaces/runs/{activities,schedules}` and " +
		"`/v1/workflow/namespaces/gpu/{activities,schedules}` address the same queue."

	spec.Describe("/v1/flows/namespaces/*", http.MethodGet,
		"Read durable flow namespace state",
		"Reads activities, workflows, schedules, and task queues inside a durable namespace."+behind)
	spec.Describe("/v1/flows/namespaces/*", http.MethodPost,
		"Submit or act on durable flow namespace runs and schedules",
		"Submits, claims, heartbeats, completes, or cancels activities and manages durable schedules."+behind)
	spec.Describe("/v1/flows/namespaces/*", http.MethodDelete,
		"Delete a durable flow namespace resource",
		"Removes a durable schedule or namespace resource inside the caller's org shard."+behind)
}

// flowNamespacesHandler serves /v1/flows/namespaces/* (aliased from
// /v1/flow/namespaces/*) by failing closed on missing org/user identity and
// delegating to the ONE shared guarded durable-engine handler registered by
// apps/workflow.
func flowNamespacesHandler() zip.Handler {
	return zip.AdaptNetHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Header.Get("X-User-Id")
		if _, ok := principal.OrgOf(user, r.Header.Get("X-Org-Id")); !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"identity required","code":403}`))
			return
		}
		h := cloud.TasksNamespacesHandler()
		if h == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"workflow engine not ready","code":503}`))
			return
		}
		h.ServeHTTP(w, r)
	}))
}
