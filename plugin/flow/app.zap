# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package flow

struct flowCreate {
    Name        text       @0
    Description text       @8
    Data        bytes      @16
    Enabled     list<bool> @24
    Schedule    text       @32
}

struct flowDeleted {
    ID      text @0
    Deleted bool @8
}

struct flowRef {
    Flow text @0
}

struct flowRun {
    Flow               text  @0
    Workflow           text  @8
    Input              text  @16
    Session            text  @24
    Tweaks             bytes @32
    OrgID              text  @40
    Stage              text  @48
    OpportunityID      text  @56
    PersonID           text  @64
    Action             text  @72
    Object             bytes @80
    ApprovalID         text  @88
    Approval           text  @96
    IdempotencyKey     text  @104
    FlowIdempotencyKey text  @112
}

struct flowRuns {
    Flow           text @0
    Workflow       text @8
    OpportunityID  text @16
    IdempotencyKey text @24
    Stage          text @32
}

struct flowStatus {
    Engine    text @0
    Schema    text @8
    Durable   bool @16
    Scheduler bool @17
}

struct flowTriggerRun {
    Flow               text  @0
    Input              text  @8
    Session            text  @16
    Tweaks             bytes @24
    OrgID              text  @32
    Stage              text  @40
    OpportunityID      text  @48
    PersonID           text  @56
    Action             text  @64
    Object             bytes @72
    ApprovalID         text  @80
    Approval           text  @88
    IdempotencyKey     text  @96
    FlowIdempotencyKey text  @104
}

struct flowUpdate {
    Flow        text       @0
    Name        list<text> @8
    Description list<text> @16
    Data        bytes      @24
    Locked      list<bool> @32
    Enabled     list<bool> @40
    Schedule    list<text> @48
}

struct flowWorkflow {
    ID          text  @0
    Name        text  @8
    Description text  @16
    Data        bytes @24
    Locked      bool  @32
    Enabled     bool  @33
    Schedule    text  @40
    CreatedAt   i64   @48
    UpdatedAt   i64   @56
}

struct flowWorkflowPage {
    Items list<bytes> @0
    Total i64         @8
    Page  i64         @16
    Size  i64         @24
    Pages i64         @32
}

struct flowWorkflows {
    Page text @0
    Size text @8
}

interface flow {
    # Deletes one of the caller's flows, disarms any durable schedule,
    # and removes its run records. Ownership is verified first; a foreign id
    # answers 404 and deletes nothing.
    delete_flows_by_flow(req: flowRef) returns (rep: flowDeleted)
    # Lists the caller's flows, newest first, paged. The store is the org's
    # own — the page can only ever hold the caller's flows.
    get_flows(req: flowWorkflows) returns (rep: flowWorkflowPage)
    # Reads one of the caller's flows — the full record, graph included. A
    # flow outside the caller's org answers 404, indistinguishable from one that
    # does not exist.
    get_flows_by_flow(req: flowRef) returns (rep: flowWorkflow)
    # Reads one flow's recorded runs: the durable stage, scheduled, and
    # idempotent runs from the org's store, then the recent traces held in memory.
    # Ownership is verified first — run records never cross the org boundary.
    get_flows_runs(req: flowRuns)
    # Names the engine and reports whether the caller's org store and shared
    # durable scheduler are open. Durable is measured by opening the store, never assumed.
    get_flows_status() returns (rep: flowStatus)
    # Patches one of the caller's flows: name, description, graph,
    # locked, enabled, or schedule — only the stated fields move. A locked flow
    # refuses every edit but unlocking. Any change moves updated_at, so an
    # approval granted on the previous version no longer binds. Updating enabled,
    # schedule, or a trigger node synchronizes the durable hanzoai/tasks schedule.
    patch_flows_by_flow(req: flowUpdate) returns (rep: flowWorkflow)
    # Creates a flow in the caller's org. The org comes from the
    # validated principal — there is no field by which a caller could place a flow
    # in another org. A graph, when given, must be a hanzo.flow/v1 document. If
    # enabled (or carrying an enabled cron/schedule trigger node), its durable
    # hanzoai/tasks schedule is armed immediately.
    post_flows(req: flowCreate) returns (rep: flowWorkflow)
    # Disables one of the caller's flows and disarms any durable
    # hanzoai/tasks schedule registered for it.
    post_flows_by_flow_disable(req: flowRef) returns (rep: flowWorkflow)
    # Enables one of the caller's flows and arms a durable hanzoai/tasks
    # schedule inside the caller's org shard whenever the flow carries a cron or
    # schedule trigger.
    post_flows_by_flow_enable(req: flowRef) returns (rep: flowWorkflow)
    # Executes the flow addressed by the URL path synchronously and
    # returns its trace. Supports the same durable idempotency, stage uniqueness,
    # and approval gates as POST /v1/flows/runs.
    post_flows_by_flow_run(req: flowTriggerRun)
    # Executes one of the caller's flows synchronously: the graph runs here,
    # in Go, and the response carries the run's session, every step's status and
    # the outputs. A step that fails reports its own error. Runs are bounded by a
    # five-minute ceiling.
    post_flows_runs(req: flowRun)
}

# ---------------------------------------------------------------------
# 11 op(s) here. What follows is what this schema does not carry.
#
# opaque (3) — crosses, arrives without its name:
#   flowRun.Object  flow.flowObject
#   flowTriggerRun.Object  flow.flowObject
#   flowWorkflowPage.Items  flow.flowWorkflow (list element)
