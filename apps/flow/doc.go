// Package flow is Hanzo Flow: build an agent workflow on a visual canvas, run it,
// and read every run.
//
// It is visual AI workflow orchestration — build, manage, and run agent workflows
// on the unified /v1 plane — and all of it is this Go: the workflows live in
// each org's durable store (store.go), the graphs run in the engine here
// (dag.go), and a protected run spends an apps/auto approval before its first
// step (gate.go). There is no second service behind it.
//
// THE GRAPH. A workflow's data is a hanzo.flow/v1 document: nodes (trigger, set,
// branch, agent, http, mcp, media, output and their aliases), edges, and the
// approval policy the workflow declares (requires_approval, gated_stages,
// stage_actions, action). A document of any other schema is refused when it is
// saved, so every stored workflow is one the engine runs.
//
// THE SURFACE. Eleven typed ops on top-level /v1/flows: flows CRUD,
// enable/disable with durable hanzoai/tasks scheduling (schedule.go),
// synchronous runs, run records, and a status lens. Each is a typed op, so
// each carries schema, prose, an MCP tool, a CLI command and an SDK method;
// typed_wire_test.go holds the untyped count at zero and pins the refusal
// ledger of families this plane does not serve.
//
// TENANT ISOLATION. The org is the VALIDATED principal's org, and it is NEVER
// an In field: principal.OrgFrom reads what cloud.Bridge parked from
// principal.Org — the X-Org-Id the identity boundary minted from a verified
// credential. Workflows are read from and written to that org's store only; a
// foreign or unknown id is the same 404, so existence never leaks. A step that
// calls a platform service (the AI gateway, Studio, MCP) carries the caller's
// own bearer and the validated org; a step that calls a tenant-supplied URL
// dials through hanzoai/outbound and carries no credential at all.
//
// PROTECTED RUNS. A workflow that declares requires_approval or any gated
// stage is protected as a whole: every run consumes one approval, bound to the
// server's digest of exactly what executes — the workflow record as stored,
// the input, session, canonical tweaks, stage, the server-derived action,
// target and object. The receipt is persisted on the run before the first
// step; an edit to the workflow moves updated_at and so unbinds every
// approval granted on the previous version.
package flow
