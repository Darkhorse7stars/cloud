# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package science

struct CanonicalBenchmarkSpec {
    ID                             text       @0
    ProgramID                      text       @8
    Name                           text       @16
    Version                        text       @24
    Description                    text       @32
    Tracks                         list<text> @40
    AblationArms                   list<text> @48
    EfficiencyAndAttributionFields list<text> @56
    RequiredIntegrityGates         list<text> @64
}

struct CanonicalProtocolSpec {
    ID                     text       @0
    Name                   text       @8
    Version                text       @16
    Description            text       @24
    LoopSteps              list<text> @32
    HardInvariants         bytes      @40
    RequiredIntegrityGates list<text> @48
    ExpectedRunsEndpoint   text       @56
    FairQueueName          text       @64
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
    Study                    bytes       @0
    ReadyForConfirmatory     bool        @8
    Blocks                   list<text>  @16
    Expected                 list<bytes> @24
    Complete                 i64         @32
    Missing                  i64         @40
    FailedOrPartial          i64         @48
    TotalOperations          i64         @56
    ConfirmedImprovements    i64         @64
    FalsificationDiscoveries i64         @72
    ScientificCredit         i64         @80
}

struct Topology {
    Subsystem              text        @0
    DuplicateEvidenceStore bool        @8
    Surfaces               list<text>  @16
    StudyModes             list<text>  @24
    Operations             list<bytes> @32
    Programs               list<text>  @40
    Benchmarks             list<text>  @48
    Protocols              list<text>  @56
}

struct benchmarkSpecList {
    Data  list<bytes> @0
    Total i64         @8
}

struct creditsFilter {
    ProgramID       text @0
    StudyID         text @8
    ExperimentGroup text @16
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

struct protocolSpecList {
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
    # Returns the canonical model-agnostic Hanzo Science benchmark
    # specifications (including recursive-si-v1 with its 6 tracks, 6 ablation arms,
    # and efficiency/attribution schema).
    get_science_benchmarks() returns (rep: benchmarkSpecList)
    # Returns one canonical Hanzo Science benchmark specification by id.
    get_science_benchmarks_by_id(req: idRef) returns (rep: CanonicalBenchmarkSpec)
    # Reports liveness of the /v1/science composition surface.
    get_science_health() returns (rep: healthOut)
    # Returns every Hanzo Science program for the caller's org and
    # project, overlaying tenant customizations onto the canonical eight default programs.
    get_science_programs() returns (rep: programList)
    # Returns one Hanzo Science program by slug.
    get_science_programs_by_id(req: idRef) returns (rep: Program)
    # Returns all canonical model-agnostic Hanzo Science autopilot
    # protocol specifications (including surgical-1by1-autopilot-v1).
    get_science_protocols() returns (rep: protocolSpecList)
    # Returns one canonical Hanzo Science autopilot protocol specification by id.
    get_science_protocols_by_id(req: idRef) returns (rep: CanonicalProtocolSpec)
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
# 13 op(s) here. What follows is what this schema does not carry.
#
# blocked (5) — the op is absent; the field has no wire form:
#   get_science_credits  ScientificCreditsOut.Agents  []science.AgentCreditRow  (no wire form)
#   get_science_operations  operationList.Data  []science.Operation  (no wire form)
#   get_science_runs_by_run_id  RunLineage.Operations  []science.Operation  (no wire form)
#   post_science_operations  Operation.Integrity  science.IntegrityAttestation  (reaches one)
#   post_science_operations  operationIn.Integrity  science.IntegrityAttestation  (reaches one)
#
# opaque (12) — crosses, arrives without its name:
#   CanonicalProtocolSpec.HardInvariants  science.ProtocolHardInvariants
#   Program.AcceptancePolicy  science.AcceptancePolicy
#   Study.ExpectedRuns  science.PlannedRun (list element)
#   StudyReconciliation.Expected  science.ExpectedRunState (list element)
#   StudyReconciliation.Study  science.Study
#   Topology.Operations  science.OperationBinding (list element)
#   benchmarkSpecList.Data  science.CanonicalBenchmarkSpec (list element)
#   programIn.AcceptancePolicy  science.AcceptancePolicy
#   programList.Data  science.Program (list element)
#   protocolSpecList.Data  science.CanonicalProtocolSpec (list element)
#   studyIn.ExpectedRuns  science.PlannedRun (list element)
#   studyList.Data  science.Study (list element)
