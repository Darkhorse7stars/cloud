package flow

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// timeoutRun bounds one synchronous run: the ceiling a platform call inside a
// step may take, so a stuck model or connector can never hold a run open
// forever.
const timeoutRun = 305 * time.Second

// idRE is the shape of a workflow id this plane mints (mint.ID("wf")). It is
// checked before any store lookup, so a hostile path segment never reaches SQL.
var idRE = regexp.MustCompile(`^wf_[0-9a-f]{32}$`)

// emptyGraph is the canvas a workflow created without a graph starts from.
var emptyGraph = json.RawMessage(`{"schema":"` + unifiedSchema + `","nodes":[],"edges":[]}`)

// state is this subsystem's own data: a bounded per-org ring of recent run
// traces, and the per-org durable store that holds workflows, runs and the
// idempotency ledger.
type state struct {
	runs   *dagRunStore
	stores *cloud.OrgStore[*flowStore]
}

// Use wires /v1/flow/* onto app. Workflows, runs and the idempotency ledger live
// in per-org durable SQLite/PostgreSQL stores under DataDir, so every record
// survives process restarts.
func Use(app cloud.Router, deps cloud.Deps) error {
	return cloud.Use(app, deps, "flow",
		func(b cloud.Base) (state, error) {
			var stores *cloud.OrgStore[*flowStore]
			if b.DataDir != "" {
				stores = cloud.NewOrgStore(b, flowStoreSubsystem, openFlowStore)
				mountedMu.Lock()
				mountedStores = stores
				mountedMu.Unlock()
			}
			return state{runs: newDAGRunStore(), stores: stores}, nil
		},
		routes)
}

// ops binds the service to every op on this plane. A TypedHandler is
// func(context.Context, *In) (*Out, error) — no parameter for the service — so
// it arrives as a RECEIVER and each op is a method value (o.workflows), the
// only bound form cmd/zipdoc can lift prose from.
type ops struct{ s *cloud.Service[state] }

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches the published
// document and the MCP tool list — Go drops comments at compile time. Run by
// `make -C apps/flow generate` (a prerequisite of build).
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// routes registers the served /v1/flow surface: eight typed ops, nothing
// untyped. Ops are declared on the GROUP, so each op's path is the group's
// prefix composed with its leaf — the identity every projection (document, MCP
// tool, CLI command, SDK method) keys on.
func routes(app cloud.Router, s *cloud.Service[state]) {
	o := ops{s: s}

	// cloud.Bridge is not installed here: the composer owns it — the fused
	// host installs it once at its root, and the plugin constructor does the
	// same for a plugin program — and typed ops read the validated principal
	// it parks on the context.

	g := app.Group("/v1/flow")
	g.Get("/status", o.status)

	g.Get("/workflows", o.workflows)
	g.Post("/workflows", o.workflowCreate)
	g.Get("/workflows/:workflow", o.workflow)
	g.Patch("/workflows/:workflow", o.workflowUpdate)
	g.Delete("/workflows/:workflow", o.workflowDelete)

	g.Post("/runs", o.run)
	g.Get("/runs", o.runs)
}

// ── the shapes the ops take and give ────────────────────────────────────────
//
// A typed op's Go type name IS its schema name and the fleet's schema namespace
// is FLAT, so every name below carries the product prefix — apps/automations
// already publishes Flow/flowPage/runIn for ITS workflow plane, and
// openapi.Compose refuses one name with two shapes.

// flowNoInput is the In of an op that takes nothing off the wire. Its whole
// input is the caller's validated principal.
type flowNoInput struct{}

// flowStatus names the engine that runs workflows and reports whether the
// caller's org store opened — an honest lens for "is the workflow plane up".
type flowStatus struct {
	// Engine is the executor every run goes through.
	Engine string `json:"engine"`
	// Schema is the graph document the engine runs.
	Schema string `json:"schema"`
	// Durable is true when the org's workflow and run store is open.
	Durable bool `json:"durable"`
}

// flowResult is an opaque JSON document — a run's trace or a run history page —
// emitted exactly as produced, so an int64 beyond float64 reaches the caller
// intact.
type flowResult struct{ raw json.RawMessage }

// MarshalJSON emits the document as-is.
func (r flowResult) MarshalJSON() ([]byte, error) {
	if len(r.raw) == 0 {
		return []byte(`{}`), nil
	}
	return r.raw, nil
}

// flowWorkflow is one workflow: a hanzo.flow/v1 graph and the metadata around
// it. Times are Unix milliseconds.
type flowWorkflow struct {
	// ID is the workflow's id, minted here on create.
	ID string `json:"id"`
	// Name is the workflow's display name.
	Name string `json:"name"`
	// Description says what the workflow does.
	Description string `json:"description"`
	// Data is the workflow graph: a hanzo.flow/v1 document of nodes and edges,
	// plus the approval policy it declares (requires_approval, gated_stages,
	// stage_actions, action).
	Data json.RawMessage `json:"data"`
	// Locked freezes the workflow against edits.
	Locked bool `json:"locked"`
	// CreatedAt is when the workflow was created.
	CreatedAt int64 `json:"created_at"`
	// UpdatedAt is when the workflow last changed; an approval is bound to the
	// version it was granted on, so a change invalidates it.
	UpdatedAt int64 `json:"updated_at"`
}

// flowWorkflows pages the caller's workflow list. Both fields are optional and
// ride the query string.
type flowWorkflows struct {
	// Page is the 1-based page of workflows to return.
	Page string `json:"page"`
	// Size is how many workflows one page holds, at most 100.
	Size string `json:"size"`
}

// flowWorkflowPage is one page of the caller's workflows, newest first.
type flowWorkflowPage struct {
	// Items are the workflows on this page.
	Items []flowWorkflow `json:"items"`
	// Total is how many workflows the org holds.
	Total int `json:"total"`
	// Page is the page returned.
	Page int `json:"page"`
	// Size is the page size applied.
	Size int `json:"size"`
	// Pages is how many pages the org's workflows fill.
	Pages int `json:"pages"`
}

// flowCreate names a new workflow. The graph is optional — a workflow created
// without one is an empty canvas the visual builder fills in.
type flowCreate struct {
	// Name is the workflow's display name.
	Name string `json:"name"`
	// Description says what the workflow does.
	Description string `json:"description"`
	// Data is the workflow graph, a hanzo.flow/v1 document. Omit it to create
	// an empty workflow.
	Data json.RawMessage `json:"data,omitempty"`
}

// flowRef addresses one workflow by id. The id is the path segment: the URL is
// the addressing authority, so it binds from there whatever a body says.
type flowRef struct {
	// Workflow is the workflow's id, taken from the path.
	Workflow string `json:"workflow"`
}

// flowUpdate patches one workflow. Absent fields are left untouched — only
// what the caller states moves.
type flowUpdate struct {
	// Workflow is the workflow's id, taken from the path.
	Workflow string `json:"workflow"`
	// Name renames the workflow when present.
	Name *string `json:"name,omitempty"`
	// Description replaces the description when present.
	Description *string `json:"description,omitempty"`
	// Data replaces the workflow graph when present; it must be a
	// hanzo.flow/v1 document.
	Data json.RawMessage `json:"data,omitempty"`
	// Locked freezes or unfreezes the workflow against edits when present.
	Locked *bool `json:"locked,omitempty"`
}

// flowDeleted confirms a deletion.
type flowDeleted struct {
	// ID is the workflow that was deleted.
	ID string `json:"id"`
	// Deleted is true: the workflow and its run records are gone.
	Deleted bool `json:"deleted"`
}

// flowObject identifies the target record bound to a gated workflow stage run.
type flowObject struct {
	// Type is the record collection name (e.g. "opportunities").
	Type string `json:"type"`
	// ID is the record identifier within Type.
	ID string `json:"id"`
}

// flowRun starts one synchronous run: the workflow's graph executes here, in
// Go, and the run's trace comes back in the response. When Idempotency-Key,
// stage, or approval fields are supplied, execution is durably persisted before
// answering, with idempotent replay, single-stage uniqueness, and atomic
// approval consumption.
type flowRun struct {
	// Workflow is the id of the workflow to run.
	Workflow string `json:"workflow"`
	// Input is the run's input value, handed to the graph's trigger node.
	Input string `json:"input"`
	// Session groups runs into one conversation; one is minted when absent and
	// returned in the response.
	Session string `json:"session,omitempty"`
	// Tweaks override node fields for this run only, verbatim.
	Tweaks json.RawMessage `json:"tweaks,omitempty"`
	// OrgID optionally echoes the caller's org; tenant comes strictly from the
	// validated principal and a mismatch is refused with 403.
	OrgID string `json:"org_id,omitempty"`
	// Stage names the durable workflow stage; at most one active or completed
	// run is permitted per (org, workflow, stage).
	Stage string `json:"stage,omitempty"`
	// OpportunityID optionally links this run to a CRM opportunity for durable reconciliation.
	OpportunityID string `json:"opportunity_id,omitempty"`
	// PersonID optionally links this run to a CRM person.
	PersonID string `json:"person_id,omitempty"`
	// Action names the exact authorized action when consuming a server approval.
	Action string `json:"action,omitempty"`
	// Object identifies the target record bound to the server approval.
	Object *flowObject `json:"object,omitempty"`
	// ApprovalID is the server-issued approval id to atomically consume before execution.
	ApprovalID string `json:"approval_id,omitempty"`
	// Approval is an alias for ApprovalID.
	Approval string `json:"approval,omitempty"`
	// IdempotencyKey optionally carries the stage-level idempotency key for reconciliation.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// FlowIdempotencyKey optionally carries the flow-step idempotency key for reconciliation.
	FlowIdempotencyKey string `json:"flow_idempotency_key,omitempty"`
}

// flowRuns reads the recorded runs of one workflow — what ran, when, and each
// step's result.
type flowRuns struct {
	// Workflow is the id of the workflow whose run records to read. It rides
	// the query string.
	Workflow string `json:"workflow"`
	// OpportunityID optionally filters durable runs to one opportunity (exact match).
	OpportunityID string `json:"opportunity_id,omitempty"`
	// IdempotencyKey optionally filters durable runs to one exact idempotency key.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// Stage optionally filters durable runs to one exact stage name.
	Stage string `json:"stage,omitempty"`
}

// ── the ops ─────────────────────────────────────────────────────────────────

// Status names the engine and reports whether the caller's org store is open.
// Durable is measured by opening the store, never assumed.
func (o ops) status(ctx context.Context, _ *flowNoInput) (*flowStatus, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	out := &flowStatus{Engine: nativeEngineName, Schema: unifiedSchema}
	if st, err := o.storeForOrg(org); err == nil && st != nil {
		out.Durable = true
	}
	return out, nil
}

// Workflows lists the caller's workflows, newest first, paged. The store is the
// org's own — the page can only ever hold the caller's workflows.
func (o ops) workflows(ctx context.Context, in *flowWorkflows) (*flowWorkflowPage, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	page, err := pageArg("page", in.Page, 1)
	if err != nil {
		return nil, err
	}
	size, err := pageArg("size", in.Size, 50)
	if err != nil {
		return nil, err
	}
	size = min(size, 100)
	st, err := o.store(org)
	if err != nil {
		return nil, err
	}
	items, total, err := st.ListWorkflows(ctx, org, page, size)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "flow: list workflows: %v", err)
	}
	if items == nil {
		items = []flowWorkflow{}
	}
	return &flowWorkflowPage{Items: items, Total: total, Page: page, Size: size, Pages: (total + size - 1) / size}, nil
}

// WorkflowCreate creates a workflow in the caller's org. The org comes from the
// validated principal — there is no field by which a caller could place a
// workflow in another org. A graph, when given, must be a hanzo.flow/v1
// document.
//
// Example: {"name": "support-triage", "description": "route tickets"}
func (o ops) workflowCreate(ctx context.Context, in *flowCreate) (*flowWorkflow, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	data := in.Data
	if len(bytes.TrimSpace(data)) == 0 {
		data = emptyGraph
	}
	data, err = checkGraph(data)
	if err != nil {
		return nil, err
	}
	st, err := o.store(org)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	w := flowWorkflow{ID: mint.ID("wf"), Name: name, Description: in.Description, Data: data, CreatedAt: now, UpdatedAt: now}
	if err := st.PutWorkflow(ctx, org, w); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "flow: store workflow: %v", err)
	}
	return &w, nil
}

// Workflow reads one of the caller's workflows — the full record, graph
// included. A workflow outside the caller's org answers 404, indistinguishable
// from one that does not exist.
func (o ops) workflow(ctx context.Context, in *flowRef) (*flowWorkflow, error) {
	_, w, err := o.load(ctx, in.Workflow)
	return w, err
}

// WorkflowUpdate patches one of the caller's workflows: name, description,
// graph, or the locked flag — only the stated fields move. A locked workflow
// refuses every edit but unlocking. Any change moves updated_at, so an
// approval granted on the previous version no longer binds.
//
// Example: {"description": "route tickets to the right queue"}
func (o ops) workflowUpdate(ctx context.Context, in *flowUpdate) (*flowWorkflow, error) {
	org, w, err := o.load(ctx, in.Workflow)
	if err != nil {
		return nil, err
	}
	edits := in.Name != nil || in.Description != nil || len(bytes.TrimSpace(in.Data)) > 0
	if w.Locked && edits && (in.Locked == nil || *in.Locked) {
		return nil, zip.ErrConflict("workflow is locked")
	}
	if !edits && in.Locked == nil {
		return w, nil
	}
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			return nil, zip.ErrBadRequest("name is required")
		}
		w.Name = name
	}
	if in.Description != nil {
		w.Description = *in.Description
	}
	if len(bytes.TrimSpace(in.Data)) > 0 {
		data, err := checkGraph(in.Data)
		if err != nil {
			return nil, err
		}
		w.Data = data
	}
	if in.Locked != nil {
		w.Locked = *in.Locked
	}
	w.UpdatedAt = time.Now().UnixMilli()
	st, err := o.store(org)
	if err != nil {
		return nil, err
	}
	if err := st.UpdateWorkflow(ctx, org, *w); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "flow: update workflow: %v", err)
	}
	return w, nil
}

// WorkflowDelete deletes one of the caller's workflows and its run records.
// Ownership is verified first; a foreign id answers 404 and deletes nothing.
func (o ops) workflowDelete(ctx context.Context, in *flowRef) (*flowDeleted, error) {
	org, w, err := o.load(ctx, in.Workflow)
	if err != nil {
		return nil, err
	}
	st, err := o.store(org)
	if err != nil {
		return nil, err
	}
	if err := st.DeleteWorkflow(ctx, org, w.ID); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "flow: delete workflow: %v", err)
	}
	o.s.State.runs.delete(org, w.ID)
	return &flowDeleted{ID: w.ID, Deleted: true}, nil
}

// Run executes one of the caller's workflows synchronously: the graph runs
// here, in Go, and the response carries the run's session, every step's
// status and the outputs. A step that fails reports its own error. Runs are
// bounded by a five-minute ceiling.
//
// Example: {"workflow": "wf_3f7a…", "input": "summarize today's tickets"}
func (o ops) run(ctx context.Context, in *flowRun) (*flowResult, error) {
	return o.runGatedOrDurable(ctx, in)
}

// executeOwned runs an owned workflow's graph. The caller pays before the
// graph runs, not after — a run the caller cannot afford must never reach the
// steps that bill a model provider (billing.go).
func (o ops) executeOwned(ctx context.Context, org, id string, raw json.RawMessage, in *flowRun) (*flowResult, error) {
	g, ok, parseErr := parseUnifiedGraph(raw)
	if !ok {
		return nil, zip.ErrBadRequest(`unsupported_schema: data.schema must be "` + unifiedSchema + `"`)
	}
	if parseErr != nil {
		return nil, zip.ErrBadRequest(parseErr.Error())
	}
	compiled, err := compileDAG(g)
	if err != nil {
		return nil, err
	}
	if err := o.gate(ctx); err != nil {
		return nil, err
	}
	trace, runErr := o.executeUnified(ctx, org, id, g, compiled, in)
	o.s.State.runs.record(org, id, trace)
	if runErr != nil {
		return nil, runErr
	}
	o.meter(ctx)
	encoded, err := json.Marshal(trace)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "flow: encode run trace")
	}
	return &flowResult{raw: encoded}, nil
}

// Runs reads one workflow's recorded runs: the durable stage and idempotent
// runs from the org's store, then the recent traces held in memory. Ownership
// is verified first — run records never cross the org boundary.
func (o ops) runs(ctx context.Context, in *flowRuns) (*flowResult, error) {
	org, w, err := o.load(ctx, in.Workflow)
	if err != nil {
		return nil, err
	}
	st, err := o.store(org)
	if err != nil {
		return nil, err
	}
	durable, err := st.ListRuns(ctx, org, w.ID, in.OpportunityID, in.IdempotencyKey, in.Stage)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "flow: list runs: %v", err)
	}
	hasFilter := strings.TrimSpace(in.OpportunityID) != "" || strings.TrimSpace(in.IdempotencyKey) != "" || strings.TrimSpace(in.Stage) != ""
	items := make([]any, 0, len(durable))
	seen := make(map[string]bool, len(durable))
	for _, r := range durable {
		seen[r.ID] = true
		items = append(items, r.toMap())
	}
	if !hasFilter {
		for _, nr := range o.s.State.runs.list(org, w.ID) {
			if !seen[nr.RunID] {
				items = append(items, nr)
			}
		}
	}
	encoded, err := json.Marshal(map[string]any{"engine": nativeEngineName, "schema": unifiedSchema, "runs": items})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "flow: encode runs")
	}
	return &flowResult{raw: encoded}, nil
}

// ── tenancy ─────────────────────────────────────────────────────────────────

// flowIdempotencyHeader reads Idempotency-Key off the HTTP request (empty off-HTTP).
func flowIdempotencyHeader(ctx context.Context) string {
	c, ok := cloud.Request(ctx)
	if !ok {
		return ""
	}
	return strings.TrimSpace(c.Header("Idempotency-Key"))
}

// store opens the caller org's durable store. A deployment without a data
// directory has no workflow plane, and says so.
func (o ops) store(org string) (*flowStore, error) {
	st, err := o.storeForOrg(org)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "flow: %v", err)
	}
	return st, nil
}

// load is the ownership gate every per-workflow op passes through: validate
// the id shape, then read the workflow from the caller's org store. A foreign
// or unknown id is the SAME 404 — existence is not leaked.
func (o ops) load(ctx context.Context, id string) (string, *flowWorkflow, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", nil, err
	}
	id = strings.TrimSpace(id)
	if !idRE.MatchString(id) {
		return "", nil, zip.ErrBadRequest("workflow must be a workflow id (wf_…)")
	}
	st, err := o.store(org)
	if err != nil {
		return "", nil, err
	}
	w, ok, err := st.GetWorkflow(ctx, org, id)
	if err != nil {
		return "", nil, zip.Errorf(http.StatusInternalServerError, "flow: read workflow: %v", err)
	}
	if !ok {
		return "", nil, zip.Errorf(http.StatusNotFound, "workflow not found")
	}
	return org, &w, nil
}

// owned is load for the run path: it returns the validated id and the
// workflow record as JSON, the bytes the approval digest and the executor both
// read, so what was approved is exactly what runs.
func (o ops) owned(ctx context.Context, id string) (string, json.RawMessage, error) {
	_, w, err := o.load(ctx, id)
	if err != nil {
		return "", nil, err
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return "", nil, zip.Errorf(http.StatusInternalServerError, "flow: encode workflow")
	}
	return w.ID, raw, nil
}

// checkGraph admits a graph document: it must parse as hanzo.flow/v1. It is
// returned compacted, so the stored bytes and the bytes every read emits are
// one and the same. Shape beyond that — cycles, limits — is judged when the
// graph runs, so an unfinished canvas can be saved.
func checkGraph(data json.RawMessage) (json.RawMessage, error) {
	rec, _ := json.Marshal(struct {
		Data json.RawMessage `json:"data"`
	}{Data: data})
	_, ok, err := parseUnifiedGraph(rec)
	if !ok {
		return nil, zip.ErrBadRequest(`unsupported_schema: data.schema must be "` + unifiedSchema + `"`)
	}
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, data); err != nil {
		return nil, zip.ErrBadRequest("data is not valid JSON")
	}
	return json.RawMessage(buf.Bytes()), nil
}

// pageArg reads a positive integer off the query string, def when absent.
func pageArg(name, v string, def int) (int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, zip.ErrBadRequest(name + " must be a positive integer")
	}
	return n, nil
}
