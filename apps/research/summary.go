package research

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strings"

	"zap-proto.io/zip"
)

const maxRecentVerdicts = 10

// summaryIn narrows the research overview summary.
type summaryIn struct {
	// Project narrows the summary to one project inside the caller org. Empty aggregates the whole org.
	Project string `json:"project"`
}

// SummaryVerdicts breaks down canonical non-retracted experiments by epistemic verdict.
type SummaryVerdicts struct {
	// Proven counts qualified wins (proven/win outside screening, dev, or exploratory stages).
	Proven int `json:"proven"`
	// PromisingInconclusive counts promising leads and screening-stage lifts not yet qualified.
	PromisingInconclusive int `json:"promising_inconclusive"`
	// Refuted counts experiments whose hypothesis was refuted or recorded as a loss.
	Refuted int `json:"refuted"`
	// Inconclusive counts canonical experiments with an inconclusive or unset verdict.
	Inconclusive int `json:"inconclusive"`
}

// RecentVerdict is one recent canonical experiment entry in the research overview summary.
type RecentVerdict struct {
	// ID is the experiment stable identifier (<kind>:<subject>:<task> by convention).
	ID string `json:"id"`
	// Project is the project sub-scope inside the org this experiment belongs to.
	Project string `json:"project"`
	// Kind is the experiment discriminator (for example benchmark, ab, training, or ablation).
	Kind string `json:"kind"`
	// Subject is the model, engine, or arm that was measured.
	Subject string `json:"subject"`
	// Task is the benchmark, dataset, or trial evaluated.
	Task string `json:"task"`
	// Metric names the unitless or domain-specific quantity carried in Value.
	Metric string `json:"metric"`
	// Value is the recorded measurement in Metric units, unnormalized.
	Value float64 `json:"value"`
	// Status is the execution status of the experiment (planning, running, complete, or faulted).
	Status string `json:"status"`
	// Verdict is the classified epistemic verdict (proven, promising_inconclusive, refuted, or inconclusive).
	Verdict string `json:"verdict"`
	// TS is the producer-reported unix timestamp in seconds for the experiment.
	TS int64 `json:"ts"`
	// ReceivedAt is the server-assigned unix timestamp in seconds when the version was recorded.
	ReceivedAt int64 `json:"received_at"`
}

// ResearchSummary is the org-scoped overview payload served by GET /v1/research/summary
// for the Science overview workspace.
type ResearchSummary struct {
	// Project echoes the project filter when narrowed. Absent means the summary spans the whole org.
	Project string `json:"project,omitempty"`
	// Projects is the number of distinct projects represented across the org research records.
	Projects int `json:"projects"`
	// Experiments counts canonical answered experiments (faulted and failed excluded), matching /v1/research/totals.
	Experiments int `json:"experiments"`
	// TotalExperiments counts all canonical non-retracted experiments regardless of execution status.
	TotalExperiments int `json:"total_experiments"`
	// ExperimentsRetained counts every experiment version stored, including superseded and retracted versions.
	ExperimentsRetained int `json:"experiments_retained"`
	// Evidence counts distinct evidence URIs filed in the org store.
	Evidence int `json:"evidence"`
	// EvidenceVersions counts all retained evidence versions filed across every URI in the org store.
	EvidenceVersions int `json:"evidence_versions"`
	// Studies counts canonical studies recorded in the scope.
	Studies int `json:"studies"`
	// Runs counts canonical benchmark runs recorded in the scope.
	Runs int `json:"runs"`
	// ActiveRuns counts in-flight experiments (planning or running) plus partial benchmark runs.
	ActiveRuns int `json:"active_runs"`
	// Benchmarks counts distinct benchmarks covered across benchmark definitions and canonical attempts.
	Benchmarks int `json:"benchmarks"`
	// CostUSD is the total spend in US dollars summed across canonical answered experiments.
	CostUSD float64 `json:"cost_usd"`
	// Verdicts is the epistemic verdict breakdown across canonical experiments.
	Verdicts SummaryVerdicts `json:"verdicts"`
	// ConfirmedImprovements counts verified improvement runs and experiments.
	ConfirmedImprovements int `json:"confirmed_improvements"`
	// FalsificationDiscoveries counts contradicted claims, leaked holdouts,
	// contamination findings, negative controls, and verified audit runs (1:1 equal credit).
	FalsificationDiscoveries int `json:"falsification_discoveries"`
	// FalsificationBreakdown breaks down FalsificationDiscoveries by discovery kind.
	FalsificationBreakdown map[string]int `json:"falsification_breakdown,omitempty"`
	// ScientificCredit is the equal-weight total ConfirmedImprovements + FalsificationDiscoveries.
	ScientificCredit int `json:"scientific_credit"`
	// RecentVerdicts lists up to 10 most recent canonical experiments ordered newest-first with classified verdicts.
	RecentVerdicts []RecentVerdict `json:"recent_verdicts"`
}

// GetResearchSummary returns the caller org overview summary — counts of experiments,
// evidence, studies, runs, and benchmarks, active run count, total cost, verdict breakdown,
// and recent verdicts. Org-scoped from the validated principal; ?project= narrows to one project.
func (o ops) getSummary(ctx context.Context, in *summaryIn) (*ResearchSummary, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	sum, err := st.summary(ctx, in.Project)
	if err != nil {
		o.s.Log.Error("research summary failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "research summary failed")
	}
	return &sum, nil
}

func (s *store) summary(ctx context.Context, project string) (ResearchSummary, error) {
	totals, err := s.totals(ctx, project)
	if err != nil {
		return ResearchSummary{}, err
	}
	exps, err := s.listExperiments(ctx, project, "")
	if err != nil {
		return ResearchSummary{}, err
	}
	evByURI, err := s.evidence(ctx)
	if err != nil {
		return ResearchSummary{}, err
	}
	studies, err := s.studies(ctx, project, "")
	if err != nil {
		return ResearchSummary{}, err
	}
	runs, err := s.runs(ctx, runFilter{Project: project})
	if err != nil {
		return ResearchSummary{}, err
	}
	benches, err := s.benchmarks(ctx, project, "")
	if err != nil {
		return ResearchSummary{}, err
	}

	evVersions := 0
	for _, vs := range evByURI {
		evVersions += len(vs)
	}

	projSet := map[string]bool{}
	for _, e := range exps {
		if e.Project != "" {
			projSet[e.Project] = true
		}
	}
	for _, st := range studies {
		if st.Project != "" {
			projSet[st.Project] = true
		}
	}
	for _, r := range runs {
		if r.Project != "" {
			projSet[r.Project] = true
		}
	}
	for _, b := range benches {
		if b.Project != "" {
			projSet[b.Project] = true
		}
	}
	projects := totals.Projects
	if len(projSet) > projects {
		projects = len(projSet)
	}

	benchCount := totals.Benchmarks
	if len(benches) > benchCount {
		benchCount = len(benches)
	}

	var verdicts SummaryVerdicts
	activeRuns := 0
	confirmedImps := 0
	falsifications := 0
	falsifBreakdown := map[string]int{}
	for _, e := range exps {
		if e.Status == "running" || e.Status == "planning" {
			activeRuns++
		}
		switch classifyExperimentVerdict(e) {
		case "proven":
			verdicts.Proven++
		case "promising_inconclusive":
			verdicts.PromisingInconclusive++
		case "refuted":
			verdicts.Refuted++
		default:
			verdicts.Inconclusive++
		}
		if ok, fKind := classifyExperimentDiscovery(e); ok {
			confirmedImps++
		} else if fKind != "" {
			falsifications++
			falsifBreakdown[fKind]++
		}
	}
	for _, r := range runs {
		if r.Completion == "partial" {
			activeRuns++
		}
		if ok, fKind := classifyRunDiscovery(r); ok {
			confirmedImps++
		} else if fKind != "" {
			falsifications++
			falsifBreakdown[fKind]++
		}
	}

	sorted := append([]Experiment(nil), exps...)
	sort.Slice(sorted, func(i, j int) bool {
		ti := experimentSortTime(sorted[i])
		tj := experimentSortTime(sorted[j])
		if ti != tj {
			return ti > tj
		}
		if sorted[i].Seq != sorted[j].Seq {
			return sorted[i].Seq > sorted[j].Seq
		}
		return sorted[i].ID < sorted[j].ID
	})
	limit := len(sorted)
	if limit > maxRecentVerdicts {
		limit = maxRecentVerdicts
	}
	recent := make([]RecentVerdict, 0, limit)
	for _, e := range sorted[:limit] {
		recent = append(recent, RecentVerdict{
			ID:         e.ID,
			Project:    e.Project,
			Kind:       e.Kind,
			Subject:    e.Subject,
			Task:       e.Task,
			Metric:     e.Metric,
			Value:      e.Value,
			Status:     e.Status,
			Verdict:    classifyExperimentVerdict(e),
			TS:         e.TS,
			ReceivedAt: e.ReceivedAt,
		})
	}

	if len(falsifBreakdown) == 0 {
		falsifBreakdown = nil
	}
	return ResearchSummary{
		Project:                  project,
		Projects:                 projects,
		Experiments:              totals.Experiments,
		TotalExperiments:         len(exps),
		ExperimentsRetained:      totals.ExperimentsRetained,
		Evidence:                 len(evByURI),
		EvidenceVersions:         evVersions,
		Studies:                  len(studies),
		Runs:                     len(runs),
		ActiveRuns:               activeRuns,
		Benchmarks:               benchCount,
		CostUSD:                  totals.CostUSD,
		Verdicts:                 verdicts,
		ConfirmedImprovements:    confirmedImps,
		FalsificationDiscoveries: falsifications,
		FalsificationBreakdown:   falsifBreakdown,
		ScientificCredit:         confirmedImps + falsifications,
		RecentVerdicts:           recent,
	}, nil
}

func experimentSortTime(e Experiment) int64 {
	if e.TS > 0 {
		return e.TS
	}
	return e.ReceivedAt
}

// classifyExperimentVerdict applies the same epistemic separation used by the
// Science overview: proven vs promising_inconclusive vs refuted vs inconclusive.
func classifyExperimentVerdict(e Experiment) string {
	var meta map[string]any
	if len(e.Meta) > 0 {
		_ = json.Unmarshal(e.Meta, &meta)
	}
	if len(meta) == 0 {
		return "inconclusive"
	}

	rawVerdict := strings.ToLower(strings.TrimSpace(metaString(meta, "verdict")))
	if rawVerdict == "refuted" || rawVerdict == "loss" {
		return "refuted"
	}
	if rawVerdict == "promising_inconclusive" ||
		rawVerdict == "promising" ||
		rawVerdict == "dev_lift" ||
		rawVerdict == "screening_lift" ||
		metaBool(meta, "promising_inconclusive") ||
		metaBool(meta, "promising") {
		return "promising_inconclusive"
	}

	stage := strings.ToLower(strings.TrimSpace(metaString(meta, "stage")))
	qual := strings.ToLower(strings.TrimSpace(metaString(meta, "qualification")))
	unqualified := stage == "screening" || stage == "dev" || stage == "exploratory" ||
		qual == "unqualified" || qual == "screening"

	if rawVerdict == "proven" || rawVerdict == "win" {
		if unqualified {
			return "promising_inconclusive"
		}
		return "proven"
	}

	if delta, ok := metaFloat(meta, "delta"); ok && !math.IsNaN(delta) && !math.IsInf(delta, 0) && delta > 0 {
		if rawVerdict == "" || rawVerdict == "inconclusive" {
			return "promising_inconclusive"
		}
	}
	return "inconclusive"
}

func metaString(meta map[string]any, key string) string {
	v, ok := meta[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func metaBool(meta map[string]any, key string) bool {
	v, ok := meta[key]
	if !ok || v == nil {
		return false
	}
	b, _ := v.(bool)
	return b
}

func metaFloat(meta map[string]any, key string) (float64, bool) {
	v, ok := meta[key]
	if !ok || v == nil {
		return 0, false
	}
	f, ok := v.(float64)
	return f, ok
}
