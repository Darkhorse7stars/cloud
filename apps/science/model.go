package science

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// slugRE bounds program, study, and run slugs.
var slugRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// StudyMode declares the epistemic contract a study operates under.
// Exploratory results cannot silently mutate into confirmatory claims.
type StudyMode string

const (
	ModeExploratory   StudyMode = "exploratory"
	ModeConfirmatory  StudyMode = "confirmatory"
	ModeReplication   StudyMode = "replication"
	ModeQualification StudyMode = "qualification"
	ModeMonitoring    StudyMode = "monitoring"
)

// Valid reports whether m is one of the five canonical study modes.
func (m StudyMode) Valid() bool {
	switch m {
	case ModeExploratory, ModeConfirmatory, ModeReplication, ModeQualification, ModeMonitoring:
		return true
	}
	return false
}

// IsConfirmatoryClass reports whether m can support confirmatory claims or
// promotion qualification (requires pre-registration and complete expected runs).
func (m StudyMode) IsConfirmatoryClass() bool {
	switch m {
	case ModeConfirmatory, ModeReplication, ModeQualification:
		return true
	}
	return false
}

// OperationKind names one of the nine composable scientific workflow stages.
type OperationKind string

const (
	OpDesign    OperationKind = "design"
	OpExecute   OperationKind = "execute"
	OpObserve   OperationKind = "observe"
	OpScore     OperationKind = "score"
	OpAggregate OperationKind = "aggregate"
	OpCompare   OperationKind = "compare"
	OpInfer     OperationKind = "infer"
	OpReview    OperationKind = "review"
	OpPublish   OperationKind = "publish"
)

// Valid reports whether k is one of the nine canonical composable operations.
func (k OperationKind) Valid() bool {
	_, ok := operationSurfaces[k]
	return ok
}

// OperationStatus classifies the execution outcome of a linked operation.
// Failed, partial, inconsistent, and aborted runs are ALWAYS preserved.
type OperationStatus string

const (
	StatusPlanned      OperationStatus = "planned"
	StatusRunning      OperationStatus = "running"
	StatusComplete     OperationStatus = "complete"
	StatusPartial      OperationStatus = "partial"
	StatusFailed       OperationStatus = "failed"
	StatusInconsistent OperationStatus = "inconsistent"
	StatusAborted      OperationStatus = "aborted"
)

// Valid reports whether s is a recognized operation status.
func (s OperationStatus) Valid() bool {
	switch s {
	case StatusPlanned, StatusRunning, StatusComplete, StatusPartial, StatusFailed, StatusInconsistent, StatusAborted:
		return true
	}
	return false
}

// IsFailureOrPartial reports whether s represents an incomplete or failed execution.
func (s OperationStatus) IsFailureOrPartial() bool {
	switch s {
	case StatusPartial, StatusFailed, StatusInconsistent, StatusAborted:
		return true
	}
	return false
}

// AllSurfaces lists the eight existing Hanzo API surfaces composed by /v1/science.
var AllSurfaces = []string{
	"/v1/research",
	"/v1/dataset",
	"/v1/benchmark",
	"/v1/eval",
	"/v1/experiment",
	"/v1/o11y",
	"/v1/analytics",
	"/v1/flag",
}

// operationSurfaces maps each of the nine composable operations to the existing
// Hanzo API surfaces it orchestrates — never a duplicate evidence database.
var operationSurfaces = map[OperationKind][]string{
	OpDesign:    {"/v1/research", "/v1/dataset", "/v1/experiment", "/v1/flag"},
	OpExecute:   {"/v1/benchmark", "/v1/eval", "/v1/experiment"},
	OpObserve:   {"/v1/o11y", "/v1/analytics"},
	OpScore:     {"/v1/eval", "/v1/benchmark"},
	OpAggregate: {"/v1/analytics", "/v1/research"},
	OpCompare:   {"/v1/benchmark", "/v1/research"},
	OpInfer:     {"/v1/experiment", "/v1/research"},
	OpReview:    {"/v1/research"},
	OpPublish:   {"/v1/research", "/v1/benchmark"},
}

// CanonicalOperationOrder is the canonical stage order for run lineage and topology.
var CanonicalOperationOrder = []OperationKind{
	OpDesign, OpExecute, OpObserve, OpScore, OpAggregate, OpCompare, OpInfer, OpReview, OpPublish,
}

// AcceptancePolicy states the quantitative and governance gates a program
// requires before results qualify or publish.
type AcceptancePolicy struct {
	// MinQuestions is the minimum completed item count required for qualification.
	MinQuestions int `json:"minQuestions"`
	// RequireIntervals requires non-overlapping confidence intervals for primary metrics.
	RequireIntervals bool `json:"requireIntervals"`
	// RequireConfirmatory blocks publication/promotion unless backed by a confirmatory,
	// replication, or qualification study (never exploratory).
	RequireConfirmatory bool `json:"requireConfirmatory"`
	// MaxRegression is the maximum permitted degradation on any guardrail metric.
	MaxRegression float64 `json:"maxRegression"`
	// RequiredApprovals is how many independent approvers must sign off on promotions.
	RequiredApprovals int `json:"requiredApprovals"`
	// AllowedModes lists which study modes may run under this program.
	AllowedModes []StudyMode `json:"allowedModes"`
}

// Program governs one scientific portfolio (charter, owner, compute budget,
// acceptance policy, and composed Hanzo API surfaces).
type Program struct {
	// Project is the server-stamped project scope within the org.
	Project string `json:"project"`
	// ID is the program slug (e.g. zen, kai, enso, hanzo-engine, hanzo-agents).
	ID string `json:"id"`
	// Name is the human-readable program title.
	Name string `json:"name"`
	// Owner is the accountable technical or research owner for this program.
	Owner string `json:"owner"`
	// Charter states the program's scientific scope and mission.
	Charter string `json:"charter"`
	// ComputeBudgetUSD is the approved compute budget ceiling in USD.
	ComputeBudgetUSD float64 `json:"computeBudgetUsd"`
	// ComputeSpentUSD is the cumulative compute spend attributed to this program.
	ComputeSpentUSD float64 `json:"computeSpentUsd"`
	// AcceptancePolicy defines the minimum rigor and approval gates for this program.
	AcceptancePolicy AcceptancePolicy `json:"acceptancePolicy"`
	// Surfaces lists the existing Hanzo API prefixes this program composes.
	Surfaces []string `json:"surfaces"`
	// BuiltIn is true when served from the canonical Hanzo Science default catalog
	// and not yet overridden in the tenant's store.
	BuiltIn bool `json:"builtIn"`
	// CreatedBy is the credential that registered or updated this program.
	CreatedBy string `json:"createdBy,omitempty"`
	// CreatedAt is when this program was registered, RFC3339 UTC.
	CreatedAt string `json:"createdAt,omitempty"`
	// UpdatedAt is when this program was last updated, RFC3339 UTC.
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// DefaultPrograms returns the eight canonical Hanzo Science programs.
func DefaultPrograms() []Program {
	allModes := []StudyMode{ModeExploratory, ModeConfirmatory, ModeReplication, ModeQualification, ModeMonitoring}
	strict := AcceptancePolicy{
		MinQuestions:        100,
		RequireIntervals:    true,
		RequireConfirmatory: true,
		MaxRegression:       0.01,
		RequiredApprovals:   1,
		AllowedModes:        allModes,
	}
	return []Program{
		{
			ID: "zen", Name: "Zen Model Family", Owner: "zen-research",
			Charter:          "Foundation model training, post-training, reasoning, and benchmark qualification for the Zen model family.",
			ComputeBudgetUSD: 250000, AcceptancePolicy: strict, Surfaces: slices.Clone(AllSurfaces), BuiltIn: true,
		},
		{
			ID: "kai", Name: "Kai Decision Intelligence", Owner: "kai-research",
			Charter:          "Typed decision policies, false-alarm bounds, stability, and capability isolation for Kai.",
			ComputeBudgetUSD: 75000, AcceptancePolicy: strict, Surfaces: slices.Clone(AllSurfaces), BuiltIn: true,
		},
		{
			ID: "enso", Name: "Enso Routing & Context", Owner: "enso-research",
			Charter:          "Adaptive multi-model routing, retrieval, context compression, and Pareto quality/cost frontiers for Enso.",
			ComputeBudgetUSD: 100000, AcceptancePolicy: strict, Surfaces: slices.Clone(AllSurfaces), BuiltIn: true,
		},
		{
			ID: "hanzo-engine", Name: "Hanzo Engine", Owner: "engine-systems",
			Charter:          "Kernel performance, quantization, GPU/Vulkan/Metal execution, and serving throughput/latency studies for Hanzo Engine.",
			ComputeBudgetUSD: 120000, AcceptancePolicy: strict, Surfaces: slices.Clone(AllSurfaces), BuiltIn: true,
		},
		{
			ID: "hanzo-agents", Name: "Hanzo Agents", Owner: "agents-research",
			Charter:          "Agent harnesses, tool-use reliability, coding benchmarks, and autonomous workflow evaluation for Hanzo Agents.",
			ComputeBudgetUSD: 100000, AcceptancePolicy: strict, Surfaces: slices.Clone(AllSurfaces), BuiltIn: true,
		},
		{
			ID: "infrastructure", Name: "Infrastructure", Owner: "infra-systems",
			Charter:          "Distributed storage, durability, failover recovery, network latency, and fleet efficiency studies.",
			ComputeBudgetUSD: 60000, AcceptancePolicy: strict, Surfaces: slices.Clone(AllSurfaces), BuiltIn: true,
		},
		{
			ID: "product-science", Name: "Product Science", Owner: "product-science",
			Charter:          "Controlled online A/B experiments, causal inference, retention, and conversion measurement.",
			ComputeBudgetUSD: 40000, AcceptancePolicy: strict, Surfaces: slices.Clone(AllSurfaces), BuiltIn: true,
		},
		{
			ID: "research-methods", Name: "Research Methods", Owner: "research-methods",
			Charter:          "Statistical methodology, contamination detection, grader calibration, and reproducibility standards across Hanzo Science.",
			ComputeBudgetUSD: 30000, AcceptancePolicy: strict, Surfaces: slices.Clone(AllSurfaces), BuiltIn: true,
		},
	}
}

// RunRef is the shared typed execution reference linking every composable
// science operation across /v1/research, /v1/benchmark, /v1/eval,
// /v1/experiment, /v1/o11y, /v1/analytics, /v1/dataset, and /v1/flag.
// StudyID (inquiry) and BenchmarkID (task) remain strictly distinct.
type RunRef struct {
	// RunID is the shared execution identifier linking every stage of a run.
	RunID string `json:"runId" validate:"required"`
	// StudyID is the inquiry identifier (always distinct from BenchmarkID).
	StudyID string `json:"studyId,omitempty"`
	// BenchmarkID is the task/benchmark identifier (always distinct from StudyID).
	BenchmarkID string `json:"benchmarkId,omitempty"`
	// CandidateID is the evolution candidate digest evaluated by this run.
	CandidateID string `json:"candidateId,omitempty"`
	// ItemID is the dataset or benchmark item identifier, when scoped to one item.
	ItemID string `json:"itemId,omitempty"`
	// TraceID is the model-call or observability trace identifier for this execution.
	TraceID string `json:"traceId,omitempty"`
	// AgentModel identifies the AI model that executed or authored this run
	// (e.g. "gpt6.3-astra", "fable-5.2", "zen7", "antigravity").
	AgentModel string `json:"agentModel,omitempty"`
	// AgentHarness identifies the agent harness that drove execution
	// (e.g. "antigravity", "claude-code", "codex", "hanzo-dev", "gen").
	AgentHarness string `json:"agentHarness,omitempty"`
	// MCPClient identifies the MCP client that submitted this operation (e.g. "hanzo-mcp@1.1.43").
	MCPClient string `json:"mcpClient,omitempty"`
	// ExperimentGroup ties head-to-head runs across different agents together.
	ExperimentGroup string `json:"experimentGroup,omitempty"`
}

// Validate checks RunRef invariants, including strict separation of StudyID and BenchmarkID.
func (r RunRef) Validate() error {
	if !slugRE.MatchString(strings.TrimSpace(r.RunID)) {
		return fmt.Errorf("runId must be a valid slug [A-Za-z0-9][A-Za-z0-9._:-]{0,127}")
	}
	s := strings.TrimSpace(r.StudyID)
	b := strings.TrimSpace(r.BenchmarkID)
	if s != "" && b != "" && strings.EqualFold(s, b) {
		return fmt.Errorf("studyId %q and benchmarkId %q must be distinct identities", s, b)
	}
	return nil
}

// PlannedRun declares an expected execution registered before a study runs so
// missing, partial, or failed executions are reconciled rather than ignored.
type PlannedRun struct {
	// RunID is the expected run identifier.
	RunID string `json:"runId"`
	// BenchmarkID is the benchmark task identifier (distinct from the study id).
	BenchmarkID string `json:"benchmarkId"`
	// CandidateID optionally names the evolution candidate digest evaluated by this run.
	CandidateID string `json:"candidateId,omitempty"`
	// AgentModel optionally names the planned agent model for this run.
	AgentModel string `json:"agentModel,omitempty"`
	// AgentHarness optionally names the planned agent harness for this run.
	AgentHarness string `json:"agentHarness,omitempty"`
	// ExperimentGroup optionally ties this planned run to a head-to-head experiment group.
	ExperimentGroup string `json:"experimentGroup,omitempty"`
}

// Study declares an epistemic inquiry under a Program with a locked StudyMode
// and pre-registered expected runs.
type Study struct {
	// Project is the server-stamped project scope within the org.
	Project string `json:"project"`
	// ID is the study slug, unique within the project.
	ID string `json:"id"`
	// ProgramID names the governing Program this study belongs to.
	ProgramID string `json:"programId"`
	// Title is the human-readable title of the study.
	Title string `json:"title"`
	// Question is the falsifiable question or hypothesis this study investigates.
	Question string `json:"question"`
	// Mode is exploratory, confirmatory, replication, qualification, or monitoring.
	// Exploratory studies can never be mutated in-place into confirmatory modes.
	Mode StudyMode `json:"mode"`
	// ParentStudyID optionally links a new confirmatory or replication study back
	// to the exploratory or prior study that motivated it.
	ParentStudyID string `json:"parentStudyId,omitempty"`
	// ExpectedRuns lists the runs registered BEFORE execution begins so missing,
	// partial, or failed runs are reconciled visibly.
	ExpectedRuns []PlannedRun `json:"expectedRuns,omitempty"`
	// PreregistrationHash is sha256:<hex> over the frozen study design for
	// confirmatory, replication, and qualification studies.
	PreregistrationHash string `json:"preregistrationHash,omitempty"`
	// PreregisteredAt is when the design was frozen, RFC3339 UTC.
	PreregisteredAt string `json:"preregisteredAt,omitempty"`
	// CreatedBy is the credential that registered this study.
	CreatedBy string `json:"createdBy,omitempty"`
	// CreatedAt is when this study was created, RFC3339 UTC.
	CreatedAt string `json:"createdAt,omitempty"`
	// UpdatedAt is when this study was last updated, RFC3339 UTC.
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// computePreregistrationHash freezes a deterministic digest over a study's
// pre-registered design (program, id, mode, question, expected runs).
func computePreregistrationHash(s Study) string {
	planned := slices.Clone(s.ExpectedRuns)
	sort.Slice(planned, func(i, j int) bool {
		if planned[i].RunID != planned[j].RunID {
			return planned[i].RunID < planned[j].RunID
		}
		return planned[i].BenchmarkID < planned[j].BenchmarkID
	})
	payload, _ := json.Marshal(struct {
		ProgramID    string       `json:"programId"`
		ID           string       `json:"id"`
		Mode         StudyMode    `json:"mode"`
		Question     string       `json:"question"`
		ExpectedRuns []PlannedRun `json:"expectedRuns"`
	}{
		ProgramID:    s.ProgramID,
		ID:           s.ID,
		Mode:         s.Mode,
		Question:     strings.TrimSpace(s.Question),
		ExpectedRuns: planned,
	})
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Operation is one append-only orchestration pointer linking a composable stage
// (design..publish) to its authoritative upstream Hanzo surface via RunRef.
// It stores pointers and summaries only — never duplicating raw evidence.
type Operation struct {
	// ID is the unique append-only operation record identifier.
	ID string `json:"id"`
	// Project is the server-stamped project scope within the org.
	Project string `json:"project"`
	// ProgramID names the governing program for this operation.
	ProgramID string `json:"programId,omitempty"`
	// Kind is one of design, execute, observe, score, aggregate, compare, infer, review, or publish.
	Kind OperationKind `json:"kind"`
	// Surface is the authoritative existing Hanzo API surface (e.g. /v1/research, /v1/eval).
	Surface string `json:"surface"`
	// UpstreamRef is the resource address or id on Surface (e.g. /v1/research/runs?id=...).
	UpstreamRef string `json:"upstreamRef,omitempty"`
	// Ref is the shared typed execution reference (runId plus distinct studyId,
	// benchmarkId, candidateId, itemId, and traceId).
	Ref RunRef `json:"runRef"`
	// Status is planned, running, complete, partial, failed, inconsistent, or aborted.
	// Failed and partial executions are preserved permanently.
	Status OperationStatus `json:"status"`
	// ConfirmatoryClaim marks a review or publish operation as making a confirmatory
	// or qualification claim (refused on exploratory studies or incomplete expected runs).
	ConfirmatoryClaim bool `json:"confirmatoryClaim,omitempty"`
	// Summary is a concise human-readable note about what this stage produced or why it failed.
	Summary string `json:"summary,omitempty"`
	// Metadata carries optional structured pointers (never bulk evidence payloads).
	Metadata json.RawMessage `json:"metadata,omitempty"`
	// RecordedBy is the validated credential that recorded this operation.
	RecordedBy string `json:"recordedBy,omitempty"`
	// RecordedAt is when this operation was recorded, RFC3339 UTC.
	RecordedAt string `json:"recordedAt"`
}

// RunLineage aggregates every append-only composable operation linked by one
// shared run_id across all nine stages and all eight upstream Hanzo surfaces.
type RunLineage struct {
	// RunID is the shared execution identifier queried.
	RunID string `json:"runId"`
	// StudyIDs lists distinct study identifiers linked to this run.
	StudyIDs []string `json:"studyIds"`
	// BenchmarkIDs lists distinct benchmark identifiers linked to this run.
	BenchmarkIDs []string `json:"benchmarkIds"`
	// CandidateIDs lists distinct candidate digests linked to this run.
	CandidateIDs []string `json:"candidateIds"`
	// ItemIDs lists distinct item identifiers linked to this run.
	ItemIDs []string `json:"itemIds"`
	// TraceIDs lists distinct trace identifiers linked to this run.
	TraceIDs []string `json:"traceIds"`
	// StagesCovered lists the workflow operations observed for this run in canonical order.
	StagesCovered []OperationKind `json:"stagesCovered"`
	// SurfacesTouched lists the authoritative upstream Hanzo API surfaces referenced.
	SurfacesTouched []string `json:"surfacesTouched"`
	// HasFailedOrPartial is true if any linked operation recorded failed, partial, inconsistent, or aborted status.
	HasFailedOrPartial bool `json:"hasFailedOrPartial"`
	// Operations are every append-only operation record linked to this run, chronological.
	Operations []Operation `json:"operations"`
}

// ExpectedRunState reports the reconciled status of one pre-registered run.
type ExpectedRunState struct {
	// RunID is the planned run identifier.
	RunID string `json:"runId"`
	// BenchmarkID is the planned benchmark task identifier.
	BenchmarkID string `json:"benchmarkId"`
	// CandidateID is the planned candidate digest, if any.
	CandidateID string `json:"candidateId,omitempty"`
	// Status is complete, missing, planned, running, partial, failed, inconsistent, or aborted.
	Status string `json:"status"`
	// PreservedFailures counts how many failed, partial, inconsistent, or aborted operations were retained for this run.
	PreservedFailures int `json:"preservedFailures"`
	// Operations counts all retained operations linked to this run.
	Operations int `json:"operations"`
}

// StudyReconciliation reconciles a study's pre-registered expected runs against
// all retained operations, preserving failed and partial executions visibly.
type StudyReconciliation struct {
	// Study is the study definition being reconciled.
	Study Study `json:"study"`
	// ReadyForConfirmatory is true only when Mode is confirmatory/replication/qualification
	// AND every expected run is complete with zero missing/failed/partial expected runs.
	ReadyForConfirmatory bool `json:"readyForConfirmatory"`
	// Blocks explains every reason this study is not ready for confirmatory claims.
	Blocks []string `json:"blocks"`
	// Expected lists reconciliation state for each pre-registered run.
	Expected []ExpectedRunState `json:"expected"`
	// Complete is how many expected runs reached complete status.
	Complete int `json:"complete"`
	// Missing is how many expected runs have zero recorded operations.
	Missing int `json:"missing"`
	// FailedOrPartial is how many retained operations across the study are failed, partial, inconsistent, or aborted.
	FailedOrPartial int `json:"failedOrPartial"`
	// TotalOperations is the total append-only operations retained for this study.
	TotalOperations int `json:"totalOperations"`
}

// OperationBinding describes how one composable stage maps to existing Hanzo APIs.
type OperationBinding struct {
	// Operation is the stage name (design..publish).
	Operation OperationKind `json:"operation"`
	// Surfaces are the existing authoritative Hanzo API prefixes composed by this stage.
	Surfaces []string `json:"surfaces"`
}

// Topology describes the Unified Hanzo Science composition architecture.
type Topology struct {
	// Subsystem names this composition surface ("science").
	Subsystem string `json:"subsystem"`
	// DuplicateEvidenceStore is always false: /v1/science composes existing APIs
	// and never forks a second evidence database.
	DuplicateEvidenceStore bool `json:"duplicateEvidenceStore"`
	// Surfaces lists the eight composed Hanzo API prefixes.
	Surfaces []string `json:"surfaces"`
	// StudyModes lists the five enforced epistemic study modes.
	StudyModes []StudyMode `json:"studyModes"`
	// Operations maps the nine composable operations onto existing Hanzo APIs.
	Operations []OperationBinding `json:"operations"`
	// Programs lists the canonical default Hanzo Science program slugs.
	Programs []string `json:"programs"`
}
