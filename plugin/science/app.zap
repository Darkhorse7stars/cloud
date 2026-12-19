# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package science

struct Operation {
    ID                text  @0
    Project           text  @8
    ProgramID         text  @16
    Kind              text  @24
    Surface           text  @32
    UpstreamRef       text  @40
    Ref               bytes @48
    Status            text  @56
    ConfirmatoryClaim bool  @64
    Summary           text  @72
    Metadata          bytes @80
    RecordedBy        text  @88
    RecordedAt        text  @96
}

struct Program {
    Project          text       @0
    ID               text       @8
    Name             text       @16
    Owner            text       @24
    Charter          text       @32
    ComputeBudgetUSD f64        @40
    ComputeSpentUSD  f64        @48
    AcceptancePolicy bytes      @56
    Surfaces         list<text> @64
    BuiltIn          bool       @72
    CreatedBy        text       @80
    CreatedAt        text       @88
    UpdatedAt        text       @96
}

struct RunLineage {
    RunID              text        @0
    StudyIDs           list<text>  @8
    BenchmarkIDs       list<text>  @16
    CandidateIDs       list<text>  @24
    ItemIDs            list<text>  @32
    TraceIDs           list<text>  @40
    StagesCovered      list<text>  @48
    SurfacesTouched    list<text>  @56
    HasFailedOrPartial bool        @64
    Operations         list<bytes> @72
}

struct Study {
    Project             text        @0
    ID                  text        @8
    ProgramID           text        @16
    Title               text        @24
    Question            text        @32
    Mode                text        @40
    ParentStudyID       text        @48
    ExpectedRuns        list<bytes> @56
    PreregistrationHash text        @64
    PreregisteredAt     text        @72
    CreatedBy           text        @80
    CreatedAt           text        @88
    UpdatedAt           text        @96
}

struct StudyReconciliation {
    Study                bytes       @0
    ReadyForConfirmatory bool        @8
    Blocks               list<text>  @16
    Expected             list<bytes> @24
    Complete             i64         @32
    Missing              i64         @40
    FailedOrPartial      i64         @48
    TotalOperations      i64         @56
}

struct Topology {
    Subsystem              text        @0
    DuplicateEvidenceStore bool        @8
    Surfaces               list<text>  @16
    StudyModes             list<text>  @24
    Operations             list<bytes> @32
    Programs               list<text>  @40
}

struct healthOut {
    OK        bool @0
    Subsystem text @8
}

struct idRef {
    ID text @0
}

struct operationFilter {
    ProgramID       text @0
    RunID           text @8
    StudyID         text @16
    BenchmarkID     text @24
    CandidateID     text @32
    AgentModel      text @40
    AgentHarness    text @48
    MCPClient       text @56
    ExperimentGroup text @64
    Kind            text @72
    Status          text @80
}

struct operationIn {
    ProgramID         text  @0
    Kind              text  @8
    Surface           text  @16
    UpstreamRef       text  @24
    Ref               bytes @32
    Status            text  @40
    ConfirmatoryClaim bool  @48
    Summary           text  @56
    Metadata          bytes @64
}

struct operationList {
    Data  list<bytes> @0
    Total i64         @8
}

struct programIn {
    ID               text       @0
    Name             text       @8
    Owner            text       @16
    Charter          text       @24
    ComputeBudgetUSD f64        @32
    ComputeSpentUSD  f64        @40
    AcceptancePolicy bytes      @48
    Surfaces         list<text> @56
}

struct programList {
    Data  list<bytes> @0
    Total i64         @8
}

struct runIDRef {
    RunID text @0
}

struct studyFilter {
    ProgramID text @0
    Mode      text @8
}

struct studyIn {
    ID            text        @0
    ProgramID     text        @8
    Title         text        @16
    Question      text        @24
    Mode          text        @32
    ParentStudyID text        @40
    ExpectedRuns  list<bytes> @48
}

struct studyList {
    Data  list<bytes> @0
    Total i64         @8
}

interface science {
    # Reports liveness of the /v1/science composition surface.
    get_science_health() returns (rep: healthOut)
    # Returns append-only science operation pointers filtered by
    # program, runId, studyId, benchmarkId, candidateId, kind, or status.
    get_science_operations(req: operationFilter) returns (rep: operationList)
    # Returns every Hanzo Science program for the caller's org and
    # project, overlaying tenant customizations onto the canonical eight default programs.
    get_science_programs() returns (rep: programList)
    # Returns one Hanzo Science program by slug.
    get_science_programs_by_id(req: idRef) returns (rep: Program)
    # Returns the complete cross-surface lineage for one shared
    # run_id, preserving distinct study_id, benchmark_id, candidate_id, item_id,
    # and trace_id links as well as every retained failed or partial operation.
    get_science_runs_by_run_id(req: runIDRef) returns (rep: RunLineage)
    # Lists scientific studies in the caller's org and project.
    get_science_studies(req: studyFilter) returns (rep: studyList)
    # Returns one study definition by id.
    get_science_studies_by_id(req: idRef) returns (rep: Study)
    # Reconciles a study's pre-registered expected runs against all
    # append-only operations recorded for it, preserving failed and partial runs visibly.
    get_science_studies_by_id_reconcile(req: idRef) returns (rep: StudyReconciliation)
    # Returns the Unified Hanzo Science composition map linking the nine
    # canonical operations (design..publish) onto the eight existing Hanzo APIs
    # with zero duplicate evidence databases.
    get_science_topology() returns (rep: Topology)
    # Appends one composable science operation pointer linking a
    # shared RunRef to its authoritative existing Hanzo API surface. Failed and
    # partial runs are retained permanently, and confirmatory review/publish claims
    # are refused for exploratory studies or studies with missing/incomplete expected runs.
    post_science_operations(req: operationIn) returns (rep: Operation)
    # Registers or updates a Hanzo Science program (owner, charter,
    # compute budget, and acceptance policy) for the caller's org and project.
    post_science_programs(req: programIn) returns (rep: Program)
    # Registers or updates a scientific study while strictly enforcing
    # epistemic mode invariants: exploratory studies can NEVER silently become
    # confirmatory, replication, or qualification studies, and confirmatory-class
    # studies freeze a deterministic pre-registration hash.
    post_science_studies(req: studyIn) returns (rep: Study)
}

# ---------------------------------------------------------------------
# 12 op(s) here. What follows is what this schema does not carry.
#
# opaque (13) — crosses, arrives without its name:
#   Operation.Ref  science.RunRef
#   Program.AcceptancePolicy  science.AcceptancePolicy
#   RunLineage.Operations  science.Operation (list element)
#   Study.ExpectedRuns  science.PlannedRun (list element)
#   StudyReconciliation.Expected  science.ExpectedRunState (list element)
#   StudyReconciliation.Study  science.Study
#   Topology.Operations  science.OperationBinding (list element)
#   operationIn.Ref  science.RunRef
#   operationList.Data  science.Operation (list element)
#   programIn.AcceptancePolicy  science.AcceptancePolicy
#   programList.Data  science.Program (list element)
#   studyIn.ExpectedRuns  science.PlannedRun (list element)
#   studyList.Data  science.Study (list element)
