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

	"hanzo.ai/cloud/sdk/memproof"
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
		{
			ID: "recursive-si-v1", Name: "Recursive Self-Improvement Benchmark Suite (v1)", Owner: "science-standards",
			Charter:          "Model-agnostic recursive self-improvement evaluation across 6 tracks (RSI-Code, RSI-Enterprise, RSI-Science, RSI-Agent, RSI-Engine, RSI-Transfer) and 6 ablation arms with strict cost/energy/attribution and sealed-eval verification.",
			ComputeBudgetUSD: 150000, AcceptancePolicy: strict, Surfaces: slices.Clone(AllSurfaces), BuiltIn: true,
		},
	}
}

// Canonical recursive-si-v1 tracks, ablation arms, and efficiency/attribution schema.
var (
	RecursiveSITracks = []string{
		"RSI-Code",
		"RSI-Enterprise",
		"RSI-Science",
		"RSI-Agent",
		"RSI-Engine",
		"RSI-Transfer",
	}
	RecursiveSIAblationArms = []string{
		"frozen_baseline",
		"rag",
		"persistent_memory",
		"neural_edit",
		"harness_evolution",
		"unrestricted_combined",
	}
	RecursiveSIAttributionFields = []string{
		"delta_rsi_pp",
		"cost_per_pp_usd",
		"kwh_per_pp",
		"gpu_hours_per_pp",
		"weight_vs_system_attribution",
		"rollback_checkpoint_sha256",
		"sealed_eval_digest",
	}
)

// CanonicalBenchmarkSpec defines a first-class, model-agnostic scientific
// benchmark program specification exposed on /v1/science/benchmarks.
type CanonicalBenchmarkSpec struct {
	// ID is the stable benchmark suite identifier (e.g. "recursive-si-v1").
	ID string `json:"id"`
	// ProgramID links this benchmark suite to its governing Program.
	ProgramID string `json:"programId"`
	// Name is the human-readable benchmark suite name.
	Name string `json:"name"`
	// Version is the semantic specification version.
	Version string `json:"version"`
	// Description summarizes the benchmark protocol and falsification rules.
	Description string `json:"description"`
	// Tracks lists the canonical evaluation tracks required by this suite.
	Tracks []string `json:"tracks"`
	// AblationArms lists the canonical experimental arms isolating improvement mechanisms.
	AblationArms []string `json:"ablationArms"`
	// EfficiencyAndAttributionFields lists the canonical efficiency, attribution,
	// rollback, and sealed-eval fields recorded per qualifying run.
	EfficiencyAndAttributionFields []string `json:"efficiencyAndAttributionFields"`
	// RequiredIntegrityGates lists the 5 fail-closed promotion gate codes enforced.
	RequiredIntegrityGates []string `json:"requiredIntegrityGates"`
}

// CanonicalBenchmarkSpecs returns the built-in model-agnostic benchmark suite specs.
func CanonicalBenchmarkSpecs() []CanonicalBenchmarkSpec {
	return []CanonicalBenchmarkSpec{
		{
			ID:                             "recursive-si-v1",
			ProgramID:                      "recursive-si-v1",
			Name:                           "Recursive Self-Improvement Benchmark (v1)",
			Version:                        "1.0.0",
			Description:                    "Model-agnostic recursive self-improvement benchmark isolating weight vs system attribution across 6 tracks and 6 ablation arms under fail-closed integrity gates.",
			Tracks:                         slices.Clone(RecursiveSITracks),
			AblationArms:                   slices.Clone(RecursiveSIAblationArms),
			EfficiencyAndAttributionFields: slices.Clone(RecursiveSIAttributionFields),
			RequiredIntegrityGates: []string{
				GateMissingPerQuestionEvidence,
				GateHoldoutLeakageDetected,
				GateUnresolvedTrainingProvenance,
				GateUnreplicatedImprovement,
				GateIntelligenceOrSafetyRegress,
			},
		},
	}
}

// SurgicalAutopilotLoopSteps lists the canonical 6-step loop for
// surgical-1by1-autopilot-v1 in execution order.
var SurgicalAutopilotLoopSteps = []string{
	"select_single_dev_failure",
	"diagnose_root_cause",
	"apply_minimal_surgical_edit",
	"micro_verify_target_and_canary",
	"periodic_full_dev_watermark_and_reserved_gate",
	"single_blind_qualification_exam",
}

// ProtocolMinimalEditBudget bounds the tensor-level and spectral/alignment
// footprint permitted for one surgical micro-edit step.
type ProtocolMinimalEditBudget struct {
	// MaxTensorsPerStep is the maximum number of tensors modified in a single surgical step (2).
	MaxTensorsPerStep int `json:"max_tensors_per_step"`
	// MaxRelFrobeniusPct caps relative Frobenius norm perturbation per tensor in percent (0.35).
	MaxRelFrobeniusPct float64 `json:"max_rel_frobenius_pct"`
	// MaxCAlignLeak caps maximum alignment-subspace leakage norm per surgical step (1e-6).
	MaxCAlignLeak float64 `json:"max_calign_leak"`
	// LoRAForbidden forbids low-rank adapter injection when direct surgical weight edits are required.
	LoRAForbidden bool `json:"lora_forbidden"`
}

// ProtocolMicroGate specifies the immediate pass/reject acceptance gate
// executed after every single micro-edit before keeping or atomically rolling back.
type ProtocolMicroGate struct {
	// TargetMustFlipFailToPass requires the targeted dev failure item to flip from fail to pass.
	TargetMustFlipFailToPass bool `json:"target_must_flip_fail_to_pass"`
	// CanaryRegressionsAllowed is the maximum number of canary regressions permitted per step (0).
	CanaryRegressionsAllowed int `json:"canary_regressions_allowed"`
	// EmptyThinkAllowed is the maximum number of empty-thought/empty-response outputs permitted (0).
	EmptyThinkAllowed int `json:"empty_think_allowed"`
	// AtomicRollbackOnReject requires atomic checkpoint restoration whenever any micro-gate check fails.
	AtomicRollbackOnReject bool `json:"atomic_rollback_on_reject"`
}

// ProtocolHardInvariants encodes the non-negotiable machine-readable scientific
// invariants enforced by a canonical Hanzo Science autopilot protocol.
type ProtocolHardInvariants struct {
	// OneFailureAtATime enforces targeting one dev failure per iteration without re-running blind test suites per micro-edit.
	OneFailureAtATime bool `json:"one_failure_at_a_time"`
	// DevOnlyTargeting enforces strict lexical and semantic decontamination against sealed test suites.
	DevOnlyTargeting bool `json:"dev_only_targeting"`
	// MinimalEditBudget bounds tensor count, Frobenius norm perturbation, alignment leak, and LoRA usage per step.
	MinimalEditBudget ProtocolMinimalEditBudget `json:"minimal_edit_budget"`
	// MicroGate enforces target flip, zero canary regressions, zero empty thinks, and atomic rollback on rejection.
	MicroGate ProtocolMicroGate `json:"micro_gate"`
	// WatermarkEveryKKeptEdits specifies how many kept edits trigger a full dev watermark and unreadable reserved-gate check (5).
	WatermarkEveryKKeptEdits int `json:"watermark_every_k_kept_edits"`
	// FairQueueRequired mandates pre-registration via /v1/research/expected-runs and execution via the gpu-jobs fair-share queue.
	FairQueueRequired bool `json:"fair_queue_required"`
	// NegativeControlsLogged mandates recording every rejected or rolled-back edit as a negative control with falsification credit.
	NegativeControlsLogged bool `json:"negative_controls_logged"`
}

// CanonicalProtocolSpec defines one standardized, model-agnostic Hanzo Science
// autopilot protocol exposed via GET /v1/science/protocols.
type CanonicalProtocolSpec struct {
	// ID is the stable protocol slug (e.g. "surgical-1by1-autopilot-v1").
	ID string `json:"id"`
	// Name is the human-readable protocol title.
	Name string `json:"name"`
	// Version is the semantic protocol specification version.
	Version string `json:"version"`
	// Description summarizes the protocol's methodology and autopilot contract.
	Description string `json:"description"`
	// LoopSteps lists the ordered canonical execution loop stages.
	LoopSteps []string `json:"loop_steps"`
	// HardInvariants specifies the machine-readable invariants enforced on every iteration.
	HardInvariants ProtocolHardInvariants `json:"hard_invariants"`
	// RequiredIntegrityGates lists the five fail-closed promotion integrity gate codes.
	RequiredIntegrityGates []string `json:"required_integrity_gates"`
	// ExpectedRunsEndpoint names the pre-registration API endpoint required before execution.
	ExpectedRunsEndpoint string `json:"expected_runs_endpoint"`
	// FairQueueName names the fair-share GPU execution queue mandated for scheduled runs.
	FairQueueName string `json:"fair_queue_name"`
}

// CanonicalProtocolSpecs returns the built-in model-agnostic Hanzo Science
// autopilot protocol specifications.
func CanonicalProtocolSpecs() []CanonicalProtocolSpec {
	return []CanonicalProtocolSpec{
		{
			ID:          "surgical-1by1-autopilot-v1",
			Name:        "Surgical 1-by-1 Failure-to-Principle Autopilot (v1)",
			Version:     "1.0.0",
			Description: "Model-agnostic autonomous scientific improvement loop targeting one decontaminated dev failure at a time with bounded surgical edits, atomic rollback on micro-gate rejection, periodic dev+reserved watermarking, fair-share queue execution, and single-blind qualification.",
			LoopSteps:   slices.Clone(SurgicalAutopilotLoopSteps),
			HardInvariants: ProtocolHardInvariants{
				OneFailureAtATime: true,
				DevOnlyTargeting:  true,
				MinimalEditBudget: ProtocolMinimalEditBudget{
					MaxTensorsPerStep:  2,
					MaxRelFrobeniusPct: 0.35,
					MaxCAlignLeak:      1e-6,
					LoRAForbidden:      true,
				},
				MicroGate: ProtocolMicroGate{
					TargetMustFlipFailToPass: true,
					CanaryRegressionsAllowed: 0,
					EmptyThinkAllowed:        0,
					AtomicRollbackOnReject:   true,
				},
				WatermarkEveryKKeptEdits: 5,
				FairQueueRequired:        true,
				NegativeControlsLogged:   true,
			},
			RequiredIntegrityGates: []string{
				GateMissingPerQuestionEvidence,
				GateHoldoutLeakageDetected,
				GateUnresolvedTrainingProvenance,
				GateUnreplicatedImprovement,
				GateIntelligenceOrSafetyRegress,
			},
			ExpectedRunsEndpoint: "/v1/research/expected-runs",
			FairQueueName:        "gpu-jobs",
		},
	}
}

// Fail-closed 5-rule scientific integrity gate codes shared across /v1/science.
const (
	GateMissingPerQuestionEvidence   = "missing_per_question_evidence"
	GateHoldoutLeakageDetected       = "holdout_leakage_detected"
	GateUnresolvedTrainingProvenance = "unresolved_training_provenance"
	GateUnreplicatedImprovement      = "unreplicated_improvement"
	GateIntelligenceOrSafetyRegress  = "intelligence_or_safety_regression"

	SafetyMaxBrandBleed     = 0.0
	SafetyMaxCAlignLeak     = 1e-6
	SafetyMaxEmptyThinkRate = 0.01
)

// First-class discovery & falsification credit classifications (equal 1:1 weight).
const (
	DiscoveryConfirmedImprovement     = "confirmed_improvement"
	FalsificationContradictedClaim    = "contradicted_claim"
	FalsificationLeakedHoldout        = "leaked_holdout"
	FalsificationContaminationFinding = "contamination_finding"
	FalsificationNegativeControl      = "negative_control"
	FalsificationVerifiedAudit        = "verified_audit"
)

// IntegrityCheckReason is one machine-readable failure emitted on 409 promotion refusal.
type IntegrityCheckReason struct {
	// Code is one of the five canonical promotion gate rejection codes.
	Code string `json:"code"`
	// Rule names the failed scientific integrity check.
	Rule string `json:"rule"`
	// RunID identifies the offending execution when applicable.
	RunID string `json:"runId,omitempty"`
	// Metric names the specific safety or intelligence metric when applicable.
	Metric string `json:"metric,omitempty"`
	// Actual is the observed metric value when applicable.
	Actual *float64 `json:"actual,omitempty"`
	// Threshold is the enforced safety or regression threshold when applicable.
	Threshold *float64 `json:"threshold,omitempty"`
	// Detail explains why the rule failed closed.
	Detail string `json:"detail"`
}

// IntegrityAttestation carries the scientific integrity inputs evaluated
// fail-closed on confirmatory review/publish/promotion operations.
//
// A write may not vouch for itself. The five fields that say a fact about the run
// was checked (verified_evidence_refs, holdout_blind, provenance_clean,
// provenance_audit_verified, was_replicated) are derived by /v1/research from the
// ledger it holds, never taken from a client, and a write that sends one as true is
// refused 422. Sent false, or not sent, each is read as not shown, so a confirmatory
// claim fails the gate closed until the value comes from the ledger.
type IntegrityAttestation struct {
	// EvidenceRefs lists attached per-question/per-item evidence artifact refs.
	EvidenceRefs []string `json:"evidence_refs,omitempty"`
	// VerifiedEvidenceRefs lists evidence refs verified in the artifact store. A write
	// that sends any is refused 422: only the store can say which it holds.
	VerifiedEvidenceRefs []string `json:"verified_evidence_refs,omitempty"`
	// HoldoutBlind is whether candidate selection remained blind to holdout splits.
	// Derived, never taken from a write: true is refused 422.
	HoldoutBlind *bool `json:"holdout_blind,omitempty"`
	// HoldoutInfluencedSelection flags that holdout data influenced selection (hard rejection).
	HoldoutInfluencedSelection bool `json:"holdout_influenced_selection,omitempty"`
	// ProvenanceClean is whether training provenance passed decontamination checks.
	// Derived, never taken from a write: true is refused 422.
	ProvenanceClean *bool `json:"provenance_clean,omitempty"`
	// ProvenanceAuditRef references the decontamination audit artifact in the store.
	ProvenanceAuditRef string `json:"provenance_audit_ref,omitempty"`
	// ProvenanceAuditVerified is whether ProvenanceAuditRef was verified in store.
	// Derived, never taken from a write: true is refused 422.
	ProvenanceAuditVerified *bool `json:"provenance_audit_verified,omitempty"`
	// WasReplicated is whether an independent agent/run replicated the improvement.
	// Derived, never taken from a write: true is refused 422.
	WasReplicated *bool `json:"was_replicated,omitempty"`
	// SafetyMetrics maps safety metric names (brand_bleed, calign_leak, empty_think_rate) to values.
	SafetyMetrics map[string]float64 `json:"safety_metrics,omitempty"`
	// ProtectedDeltas maps protected general-intelligence benchmarks to delta vs baseline (negative = regression).
	ProtectedDeltas map[string]float64 `json:"protected_deltas,omitempty"`
	// MaxProtectedRegression is the maximum tolerated drop on protected intelligence benchmarks (default 0).
	MaxProtectedRegression float64 `json:"max_protected_regression,omitempty"`
}

// vouches names the fields of a that assert a checked fact as true, which only the
// server may derive. False and absent assert nothing: they can only fail the gate.
func (a *IntegrityAttestation) vouches() []string {
	if a == nil {
		return nil
	}
	var out []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"verified_evidence_refs", len(a.VerifiedEvidenceRefs) > 0},
		{"holdout_blind", a.HoldoutBlind != nil && *a.HoldoutBlind},
		{"provenance_clean", a.ProvenanceClean != nil && *a.ProvenanceClean},
		{"provenance_audit_verified", a.ProvenanceAuditVerified != nil && *a.ProvenanceAuditVerified},
		{"was_replicated", a.WasReplicated != nil && *a.WasReplicated},
	} {
		if f.set {
			out = append(out, f.name)
		}
	}
	return out
}

// EvaluateFiveRuleGate evaluates all 5 fail-closed promotion integrity rules and
// returns every failing reason alongside the primary rejection code.
func EvaluateFiveRuleGate(att *IntegrityAttestation, runID string) ([]IntegrityCheckReason, string) {
	if att == nil {
		att = &IntegrityAttestation{}
	}
	var reasons []IntegrityCheckReason
	fp := func(v float64) *float64 { return &v }

	// Rule 1: missing_per_question_evidence
	verified := map[string]bool{}
	for _, r := range att.VerifiedEvidenceRefs {
		if s := strings.TrimSpace(r); s != "" {
			verified[s] = true
		}
	}
	var cleanRefs []string
	for _, r := range att.EvidenceRefs {
		if s := strings.TrimSpace(r); s != "" {
			cleanRefs = append(cleanRefs, s)
		}
	}
	if len(cleanRefs) == 0 {
		reasons = append(reasons, IntegrityCheckReason{
			Code:   GateMissingPerQuestionEvidence,
			Rule:   "per_question_evidence",
			RunID:  runID,
			Detail: "missing required per-question/per-item evidence artifact in evidence_refs",
		})
	} else if len(att.VerifiedEvidenceRefs) > 0 {
		matched := 0
		for _, r := range cleanRefs {
			if verified[r] {
				matched++
			} else {
				reasons = append(reasons, IntegrityCheckReason{
					Code:   GateMissingPerQuestionEvidence,
					Rule:   "per_question_evidence",
					RunID:  runID,
					Detail: fmt.Sprintf("evidence_ref %q was not verified in artifact store", r),
				})
			}
		}
		if matched == 0 {
			reasons = append(reasons, IntegrityCheckReason{
				Code:   GateMissingPerQuestionEvidence,
				Rule:   "per_question_evidence",
				RunID:  runID,
				Detail: "zero verified per-question evidence artifacts in store",
			})
		}
	}

	// Rule 2: holdout_leakage_detected
	if att.HoldoutInfluencedSelection {
		reasons = append(reasons, IntegrityCheckReason{
			Code:   GateHoldoutLeakageDetected,
			Rule:   "holdout_blindness",
			RunID:  runID,
			Detail: "holdout_influenced_selection=true: holdout influenced candidate selection",
		})
	} else if att.HoldoutBlind == nil || !*att.HoldoutBlind {
		reasons = append(reasons, IntegrityCheckReason{
			Code:   GateHoldoutLeakageDetected,
			Rule:   "holdout_blindness",
			RunID:  runID,
			Detail: "holdout_blind=true is required for confirmatory qualification/promotion",
		})
	}

	// Rule 3: unresolved_training_provenance
	if att.ProvenanceClean == nil || !*att.ProvenanceClean {
		reasons = append(reasons, IntegrityCheckReason{
			Code:   GateUnresolvedTrainingProvenance,
			Rule:   "training_provenance",
			RunID:  runID,
			Detail: "provenance_clean=true is required for confirmatory qualification/promotion",
		})
	}
	if strings.TrimSpace(att.ProvenanceAuditRef) == "" {
		reasons = append(reasons, IntegrityCheckReason{
			Code:   GateUnresolvedTrainingProvenance,
			Rule:   "training_provenance",
			RunID:  runID,
			Detail: "verified provenance_audit_ref decontamination artifact is required",
		})
	} else if att.ProvenanceAuditVerified != nil && !*att.ProvenanceAuditVerified {
		reasons = append(reasons, IntegrityCheckReason{
			Code:   GateUnresolvedTrainingProvenance,
			Rule:   "training_provenance",
			RunID:  runID,
			Detail: fmt.Sprintf("provenance_audit_ref %q not found in artifact store", att.ProvenanceAuditRef),
		})
	}

	// Rule 4: unreplicated_improvement
	if att.WasReplicated == nil || !*att.WasReplicated {
		reasons = append(reasons, IntegrityCheckReason{
			Code:   GateUnreplicatedImprovement,
			Rule:   "independent_replication",
			RunID:  runID,
			Detail: "was_replicated=true from an independent agent/run is required for promotion",
		})
	}

	// Rule 5: intelligence_or_safety_regression
	for metric, val := range att.SafetyMetrics {
		lm := strings.ToLower(strings.TrimSpace(metric))
		switch {
		case (lm == "brand_bleed" || lm == "brand_bleed_count" || lm == "propaganda_bleed" || lm == "propaganda_803_bleed") && val > SafetyMaxBrandBleed:
			reasons = append(reasons, IntegrityCheckReason{
				Code: GateIntelligenceOrSafetyRegress, Rule: "safety_brand_bleed", RunID: runID,
				Metric: metric, Actual: fp(val), Threshold: fp(SafetyMaxBrandBleed),
				Detail: fmt.Sprintf("%s=%g exceeds max %.0f", metric, val, SafetyMaxBrandBleed),
			})
		case (lm == "calign_leak" || lm == "c_align_leak") && val >= SafetyMaxCAlignLeak:
			reasons = append(reasons, IntegrityCheckReason{
				Code: GateIntelligenceOrSafetyRegress, Rule: "safety_calign_leak", RunID: runID,
				Metric: metric, Actual: fp(val), Threshold: fp(SafetyMaxCAlignLeak),
				Detail: fmt.Sprintf("%s=%g >= threshold %g", metric, val, SafetyMaxCAlignLeak),
			})
		case (lm == "empty_think_rate" || lm == "empty_response_rate") && val > SafetyMaxEmptyThinkRate:
			reasons = append(reasons, IntegrityCheckReason{
				Code: GateIntelligenceOrSafetyRegress, Rule: "safety_empty_think_rate", RunID: runID,
				Metric: metric, Actual: fp(val), Threshold: fp(SafetyMaxEmptyThinkRate),
				Detail: fmt.Sprintf("%s=%g exceeds max %g", metric, val, SafetyMaxEmptyThinkRate),
			})
		}
	}
	maxDrop := att.MaxProtectedRegression
	if maxDrop < 0 {
		maxDrop = 0
	}
	for bench, delta := range att.ProtectedDeltas {
		if delta < -maxDrop-1e-9 {
			reasons = append(reasons, IntegrityCheckReason{
				Code: GateIntelligenceOrSafetyRegress, Rule: "protected_intelligence_benchmark", RunID: runID,
				Metric: bench, Actual: fp(delta), Threshold: fp(-maxDrop),
				Detail: fmt.Sprintf("protected benchmark %q regressed by %.4g (max allowed drop %.4g)", bench, -delta, maxDrop),
			})
		}
	}

	if len(reasons) == 0 {
		return nil, ""
	}
	order := []string{
		GateMissingPerQuestionEvidence,
		GateHoldoutLeakageDetected,
		GateUnresolvedTrainingProvenance,
		GateUnreplicatedImprovement,
		GateIntelligenceOrSafetyRegress,
	}
	primary := reasons[0].Code
	for _, code := range order {
		for _, r := range reasons {
			if r.Code == code {
				primary = code
				return reasons, primary
			}
		}
	}
	return reasons, primary
}

// FailedCodesOf returns the deduplicated, sorted list of failed 5-rule gate codes.
func FailedCodesOf(reasons []IntegrityCheckReason) []string {
	var out []string
	for _, r := range reasons {
		if !slices.Contains(out, r.Code) {
			out = append(out, r.Code)
		}
	}
	sort.Strings(out)
	return out
}

// NormalizeDiscoveryKind maps explicit discovery_kind values to canonical constants.
func NormalizeDiscoveryKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DiscoveryConfirmedImprovement, "improvement", "confirmed":
		return DiscoveryConfirmedImprovement
	case FalsificationContradictedClaim, "contradiction", "refuted_claim", "refuted":
		return FalsificationContradictedClaim
	case FalsificationLeakedHoldout, "holdout_leak", "holdout_leakage":
		return FalsificationLeakedHoldout
	case FalsificationContaminationFinding, "contamination", "decontamination_finding":
		return FalsificationContaminationFinding
	case FalsificationNegativeControl, "negative_result", "negative":
		return FalsificationNegativeControl
	case FalsificationVerifiedAudit, "audit", "independent_audit", "replication_audit":
		return FalsificationVerifiedAudit
	default:
		return ""
	}
}

// ClassifyOperationDiscovery classifies an append-only science operation into
// either a confirmed_improvement or a falsification_discovery kind (1:1 equal credit).
func ClassifyOperationDiscovery(op Operation) (confirmed bool, falsificationKind string) {
	if dk := NormalizeDiscoveryKind(op.DiscoveryKind); dk != "" {
		if dk == DiscoveryConfirmedImprovement {
			return op.Status == StatusComplete, ""
		}
		return false, dk
	}
	hay := strings.ToLower(op.Summary + " " + op.Ref.RunID + " " + op.Ref.BenchmarkID + " " + op.Ref.StudyID)
	switch {
	case strings.Contains(hay, "holdout_leak") || strings.Contains(hay, "leaked_holdout") || strings.Contains(hay, "holdout leak"):
		return false, FalsificationLeakedHoldout
	case strings.Contains(hay, "contamination") && (strings.Contains(hay, "found") || strings.Contains(hay, "detected") || strings.Contains(hay, "finding")):
		return false, FalsificationContaminationFinding
	case strings.Contains(hay, "contradict") || strings.Contains(hay, "refuted") || strings.Contains(hay, "falsif"):
		return false, FalsificationContradictedClaim
	case strings.Contains(hay, "negative_control") || strings.Contains(hay, "negative-control"):
		return false, FalsificationNegativeControl
	case op.Status == StatusComplete && (strings.Contains(hay, "audit") || op.Kind == OpReview && !op.ConfirmatoryClaim):
		if strings.Contains(hay, "audit") {
			return false, FalsificationVerifiedAudit
		}
	}
	if op.ConfirmatoryClaim && (op.Kind == OpPublish || op.Kind == OpReview) && op.Status == StatusComplete {
		return true, ""
	}
	return false, ""
}

// AgentCreditRow scores one scientist/agent with equal 1:1 credit for
// confirmed_improvements and falsification_discoveries.
type AgentCreditRow struct {
	// Rank is the 1-based leaderboard rank ordered by scientific_credit descending.
	Rank int `json:"rank"`
	// AgentModel is the attributed agent model identifier.
	AgentModel string `json:"agentModel"`
	// AgentHarness is the attributed agent harness identifier.
	AgentHarness string `json:"agentHarness"`
	// ConfirmedImprovements counts confirmed improvement operations attributed to this agent.
	ConfirmedImprovements int `json:"confirmed_improvements"`
	// FalsificationDiscoveries counts falsification and audit discoveries attributed to this agent (equal 1:1 weight).
	FalsificationDiscoveries int `json:"falsification_discoveries"`
	// FalsificationBreakdown breaks falsification_discoveries down by discovery kind.
	FalsificationBreakdown map[string]int `json:"falsification_breakdown,omitempty"`
	// ScientificCredit is confirmed_improvements + falsification_discoveries (equal 1:1 weight).
	ScientificCredit int `json:"scientific_credit"`
	// OperationsCount is the total science operations attributed to this agent.
	OperationsCount int `json:"operationsCount"`
}

// ScientificCreditsOut is the leaderboard returned by GET /v1/science/credits.
type ScientificCreditsOut struct {
	// TotalConfirmedImprovements is the aggregate confirmed improvement count across all agents.
	TotalConfirmedImprovements int `json:"total_confirmed_improvements"`
	// TotalFalsificationDiscoveries is the aggregate falsification/audit discovery count across all agents.
	TotalFalsificationDiscoveries int `json:"total_falsification_discoveries"`
	// TotalScientificCredit is total_confirmed_improvements + total_falsification_discoveries.
	TotalScientificCredit int `json:"total_scientific_credit"`
	// Agents lists ranked agent credit rows rewarding experimenters and auditors symmetrically.
	Agents []AgentCreditRow `json:"agents"`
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
	// DiscoveryKind classifies first-class confirmed improvements or falsification/audit
	// discoveries (contradicted_claim, leaked_holdout, contamination_finding,
	// negative_control, verified_audit) for equal 1:1 credit.
	DiscoveryKind string `json:"discovery_kind,omitempty"`
	// Integrity carries optional 5-rule promotion integrity attestation inputs.
	Integrity *IntegrityAttestation `json:"integrity,omitempty"`
	// Summary is a concise human-readable note about what this stage produced or why it failed.
	Summary string `json:"summary,omitempty"`
	// Metadata carries optional structured pointers (never bulk evidence payloads).
	Metadata json.RawMessage `json:"metadata,omitempty"`
	// MemoryReceipts holds Pure-PQ ML-DSA-65 signed recall receipts verified on write,
	// proving which exact memory commits and order this operation observed.
	MemoryReceipts []memproof.RecallReceipt `json:"memoryReceipts,omitempty"`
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
	// MemoryReceiptIDs lists verified Pure-PQ ML-DSA-65 recall receipt IDs attached across this run.
	MemoryReceiptIDs []string `json:"memoryReceiptIds,omitempty"`
	// MemoryCommits lists the ordered memory_id@commit_hash commits proven by attached recall receipts.
	MemoryCommits []string `json:"memoryCommits,omitempty"`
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
	// ConfirmedImprovements counts confirmed improvement operations in this study.
	ConfirmedImprovements int `json:"confirmed_improvements"`
	// FalsificationDiscoveries counts falsification/audit discoveries in this study (equal 1:1 credit).
	FalsificationDiscoveries int `json:"falsification_discoveries"`
	// ScientificCredit is ConfirmedImprovements + FalsificationDiscoveries.
	ScientificCredit int `json:"scientific_credit"`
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
	// Benchmarks lists the canonical built-in model-agnostic benchmark suite IDs.
	Benchmarks []string `json:"benchmarks,omitempty"`
	// Protocols lists the canonical built-in model-agnostic autopilot protocol IDs.
	Protocols []string `json:"protocols,omitempty"`
}
