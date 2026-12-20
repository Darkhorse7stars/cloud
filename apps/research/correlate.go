package research

// correlate.go implements cross-agent research provenance disambiguation
// (preventing duplicate-run collisions when retrying or comparing different
// agent_model / agent_harness runs on the same task) and the head-to-head
// correlation & leaderboard read (GET /v1/research/correlate).

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"zap-proto.io/zip"
)

// byScientist is the structured scientist/v1 provenance envelope persisted in
// Run.By when runners record attribution inside the by column rather than
// top-level agent_model / agent_harness columns.
type byScientist struct {
	Schema        string `json:"schema"`
	AgentID       string `json:"agent_id"`
	Model         string `json:"model"`
	ModelRevision string `json:"model_revision"`
	AgentModel    string `json:"agent_model"`
	Harness       string `json:"harness"`
	AgentHarness  string `json:"agent_harness"`
}

// knownPlainHarnesses maps recognized plain-string agent harness names and
// aliases stored in Run.By to their canonical lowercase harness identifier.
// Non-matching plain strings (humans, emails, cron/ci/system jobs) remain
// unattributed rather than being misclassified as agents.
var knownPlainHarnesses = map[string]string{
	"antigravity": "antigravity",
	"codex":       "codex",
	"codex-cli":   "codex",
	"claude-code": "claude-code",
	"claude_code": "claude-code",
	"claudecode":  "claude-code",
	"hanzo-dev":   "hanzo-dev",
	"hanzo_dev":   "hanzo-dev",
	"hanzo-code":  "hanzo-dev",
	"cursor":      "cursor",
	"aider":       "aider",
	"opencode":    "opencode",
	"windsurf":    "windsurf",
	"gemini-cli":  "gemini-cli",
	"gemini_cli":  "gemini-cli",
	"gen":         "gen",
}

// cleanAttribution trims whitespace and treats sentinel placeholders
// ("unknown", "unattributed") as absent so fallback attribution can resolve.
func cleanAttribution(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "unknown") || strings.EqualFold(s, "unattributed") {
		return ""
	}
	return s
}

func firstAttribution(vals ...string) string {
	for _, v := range vals {
		if c := cleanAttribution(v); c != "" {
			return c
		}
	}
	return ""
}

func normalizeKnownHarness(s string) string {
	s = cleanAttribution(s)
	if s == "" {
		return ""
	}
	if canonical, ok := knownPlainHarnesses[strings.ToLower(s)]; ok {
		return canonical
	}
	return s
}

// parseByAttribution extracts fallback (agent_model, agent_harness) attribution
// from a Run.By value. JSON objects (e.g. scientist/v1 envelopes) are parsed for
// model/model_revision/agent_model and harness/agent_harness/agent_id. Known
// plain-string harness values (and safe "<harness>/<model>", "<model>/<harness>",
// or "<harness>@<version>" forms) are normalized; empty, malformed, human, and
// system values return ("", "").
func parseByAttribution(by string) (model, harness string) {
	raw := strings.TrimSpace(by)
	if raw == "" {
		return "", ""
	}
	if strings.HasPrefix(raw, "{") {
		var doc byScientist
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return "", ""
		}
		return firstAttribution(doc.Model, doc.ModelRevision, doc.AgentModel),
			normalizeKnownHarness(firstAttribution(doc.Harness, doc.AgentHarness, doc.AgentID))
	}
	if strings.ContainsAny(raw, " \t\r\n[]{}\"'") {
		return "", ""
	}
	if canonical, ok := knownPlainHarnesses[strings.ToLower(raw)]; ok {
		return "", canonical
	}
	if left, _, ok := strings.Cut(raw, "@"); ok {
		if canonical, ok := knownPlainHarnesses[strings.ToLower(left)]; ok {
			return "", canonical
		}
		return "", ""
	}
	if left, right, ok := strings.Cut(raw, "/"); ok && !strings.Contains(right, "/") {
		if canonical, ok := knownPlainHarnesses[strings.ToLower(left)]; ok {
			return cleanAttribution(right), canonical
		}
		if canonical, ok := knownPlainHarnesses[strings.ToLower(right)]; ok {
			return cleanAttribution(left), canonical
		}
	}
	return "", ""
}

// resolveAgentAttribution returns the effective (agent_model, agent_harness)
// for correlation. Explicit non-empty values (other than "unknown"/"unattributed")
// take precedence; missing fields independently fall back to Run.By.
func resolveAgentAttribution(explicitModel, explicitHarness, by string) (string, string) {
	model := cleanAttribution(explicitModel)
	harness := cleanAttribution(explicitHarness)
	if model != "" && harness != "" {
		return model, harness
	}
	byModel, byHarness := parseByAttribution(by)
	if model == "" {
		model = byModel
	}
	if harness == "" {
		harness = byHarness
	}
	return model, harness
}

func matchesAnyFold(want []string, got string) bool {
	for _, w := range want {
		if strings.EqualFold(w, got) {
			return true
		}
	}
	return false
}

// agentIdentityKey returns the normalized (agent_model, agent_harness) identity
// of a run or experiment. Both empty means legacy/unattributed provenance.
func agentIdentityKey(model, harness string) (string, string) {
	return strings.TrimSpace(model), strings.TrimSpace(harness)
}

func sameAgentIdentity(m1, h1, m2, h2 string) bool {
	a1, b1 := agentIdentityKey(m1, h1)
	a2, b2 := agentIdentityKey(m2, h2)
	return strings.EqualFold(a1, a2) && strings.EqualFold(b1, b2)
}

func sanitizeIDToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' {
			b.WriteByte(c)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// agentIDSuffix builds a deterministic, URL-safe suffix for disambiguating
// cross-agent runs that share a requested run ID.
func agentIDSuffix(model, harness string) string {
	ms := sanitizeIDToken(model)
	hs := sanitizeIDToken(harness)
	switch {
	case ms != "" && hs != "":
		return ms + "--" + hs
	case ms != "":
		return ms
	case hs != "":
		return hs
	default:
		return ""
	}
}

// resolveRunIDs prevents duplicate-run collisions when two different
// (agent_model, agent_harness) pairs record under the same requested run ID
// (either across requests or within one batch). Retries from the SAME agent
// identity keep the same ID (so byte-identical retries remain idempotent no-ops
// and updated retries supersede cleanly). Legacy runs without agent provenance
// keep their exact requested ID.
func (s *store) resolveRunIDs(ctx context.Context, project string, in []Run) ([]Run, map[string]string, error) {
	needsCheck := false
	for i := range in {
		if strings.TrimSpace(in[i].AgentModel) != "" || strings.TrimSpace(in[i].AgentHarness) != "" {
			needsCheck = true
			break
		}
	}
	if !needsCheck {
		return in, nil, nil
	}

	existingRecs, err := loadAll[runRecord](ctx, s, kindRun)
	if err != nil {
		return nil, nil, err
	}
	ownerByID := map[string][2]string{}
	for _, r := range canonical(existingRecs) {
		if r.Project != project {
			continue
		}
		m, h := agentIdentityKey(r.AgentModel, r.AgentHarness)
		ownerByID[r.ID] = [2]string{m, h}
	}

	out := make([]Run, len(in))
	copy(out, in)
	var resolved map[string]string

	for i := range out {
		r := &out[i]
		m, h := agentIdentityKey(r.AgentModel, r.AgentHarness)
		r.AgentModel, r.AgentHarness = m, h
		r.MCPClient = strings.TrimSpace(r.MCPClient)
		r.ExperimentGroup = strings.TrimSpace(r.ExperimentGroup)
		if m == "" && h == "" {
			continue
		}
		rev := revisionOf(r.Revision)
		if rev == "corrected" || rev == "retracted" {
			continue
		}
		origID := r.ID
		if owner, taken := ownerByID[origID]; taken {
			if !sameAgentIdentity(owner[0], owner[1], m, h) {
				if suf := agentIDSuffix(m, h); suf != "" {
					r.ID = origID + "--" + suf
					if resolved == nil {
						resolved = map[string]string{}
					}
					resolved[origID] = r.ID
				}
			}
		}
		if _, already := ownerByID[r.ID]; !already {
			ownerByID[r.ID] = [2]string{m, h}
		}
	}
	return out, resolved, nil
}

// resolveExperimentIDs applies the same deterministic cross-agent ID
// disambiguation to Experiment batches on POST /v1/research/experiments.
func (s *store) resolveExperimentIDs(ctx context.Context, project string, in []Experiment) ([]Experiment, map[string]string, error) {
	needsCheck := false
	for i := range in {
		if strings.TrimSpace(in[i].AgentModel) != "" || strings.TrimSpace(in[i].AgentHarness) != "" {
			needsCheck = true
			break
		}
	}
	if !needsCheck {
		return in, nil, nil
	}

	exps, err := s.allExp(ctx)
	if err != nil {
		return nil, nil, err
	}
	ownerByID := map[string][2]string{}
	for _, r := range canonicalExp(exps) {
		if r.Project != project {
			continue
		}
		m, h := agentIdentityKey(r.AgentModel, r.AgentHarness)
		ownerByID[r.ID] = [2]string{m, h}
	}

	out := make([]Experiment, len(in))
	copy(out, in)
	var resolved map[string]string

	for i := range out {
		e := &out[i]
		m, h := agentIdentityKey(e.AgentModel, e.AgentHarness)
		e.AgentModel, e.AgentHarness = m, h
		e.MCPClient = strings.TrimSpace(e.MCPClient)
		e.ExperimentGroup = strings.TrimSpace(e.ExperimentGroup)
		if m == "" && h == "" {
			continue
		}
		rev := revisionOf(e.Revision)
		if rev == "corrected" || rev == "retracted" {
			continue
		}
		origID := e.ID
		if owner, taken := ownerByID[origID]; taken {
			if !sameAgentIdentity(owner[0], owner[1], m, h) {
				if suf := agentIDSuffix(m, h); suf != "" {
					e.ID = origID + "--" + suf
					if resolved == nil {
						resolved = map[string]string{}
					}
					resolved[origID] = e.ID
				}
			}
		}
		if _, already := ownerByID[e.ID]; !already {
			ownerByID[e.ID] = [2]string{m, h}
		}
	}
	return out, resolved, nil
}

// ── GET /v1/research/correlate ────────────────────────────────────────────────

// correlateIn filters and parameterizes a cross-agent correlation and ranking query.
type correlateIn struct {
	// Project narrows to one project within the org. Empty correlates across all projects.
	Project string `json:"project"`
	// ExperimentGroup narrows to runs and experiments sharing one head-to-head experiment_group.
	ExperimentGroup string `json:"experiment_group"`
	// Benchmark narrows to one or more comma-separated benchmark/task IDs.
	Benchmark string `json:"benchmark"`
	// Study narrows to runs belonging to one study ID.
	Study string `json:"study"`
	// Metric selects the primary metric used for scoring, delta, and ranking.
	// When omitted, all matched metrics are aggregated and the primary metric is inferred.
	Metric string `json:"metric"`
	// Category narrows run measures to one category (or prefix). Empty prefers "all" when present.
	Category string `json:"category"`
	// AgentModel narrows to one or more comma-separated agent_model values.
	AgentModel string `json:"agent_model"`
	// AgentHarness narrows to one or more comma-separated agent_harness values.
	AgentHarness string `json:"agent_harness"`
	// MCPClient narrows to records submitted by a specific mcp_client identifier.
	MCPClient string `json:"mcp_client"`
	// Completion narrows runs by derived completion status (complete, partial, inconsistent, unknown).
	Completion string `json:"completion"`
	// BaselineModel names the reference agent_model to compute delta_vs_baseline and improvement_pct against.
	BaselineModel string `json:"baseline_model"`
	// BaselineHarness optionally pairs with BaselineModel to pinpoint a specific (agent_model, agent_harness) baseline.
	BaselineHarness string `json:"baseline_harness"`
	// Source restricts input records to "runs", "experiments", or "all" (default "all").
	Source string `json:"source"`
	// Since bounds correlation to runs/experiments timestamped at or after this RFC3339 instant.
	Since string `json:"since"`
	// SinceHours bounds correlation to runs/experiments within the trailing N hours (positive number).
	SinceHours float64 `json:"since_hours"`
	// Visibility narrows to one or more comma-separated visibility levels (private, org, public).
	Visibility string `json:"visibility"`
}

// MetricStats summarizes one metric across a grouped (agent_model, agent_harness) cohort.
type MetricStats struct {
	// Count is how many measurements contributed to this metric summary.
	Count int `json:"count"`
	// Mean is the arithmetic mean across the group's measurements.
	Mean float64 `json:"mean"`
	// Min is the minimum observed value in this group.
	Min float64 `json:"min"`
	// Max is the maximum observed value in this group.
	Max float64 `json:"max"`
	// DeltaVsBaseline is Mean minus the baseline group's Mean for this same metric, when a baseline exists.
	DeltaVsBaseline *float64 `json:"delta_vs_baseline,omitempty"`
	// ImprovementPct is ((Mean - baseline) / |baseline|) * 100 when baseline != 0.
	ImprovementPct *float64 `json:"improvement_pct,omitempty"`
}

// AgentCorrelationGroup aggregates and ranks outcomes for one (agent_model, agent_harness) pair.
type AgentCorrelationGroup struct {
	// Rank is the 1-based deterministic rank within this correlation query (1 = highest mean_score).
	Rank int `json:"rank"`
	// AgentModel is the agent model identifier for this group ("unattributed" when empty).
	AgentModel string `json:"agent_model"`
	// AgentHarness is the agent harness identifier for this group ("unattributed" when empty).
	AgentHarness string `json:"agent_harness"`
	// IsBaseline is true when this group served as the baseline for delta calculations.
	IsBaseline bool `json:"is_baseline,omitempty"`
	// MCPClients lists every distinct mcp_client observed in this group.
	MCPClients []string `json:"mcp_clients,omitempty"`
	// ExperimentGroups lists every distinct experiment_group observed in this group.
	ExperimentGroups []string `json:"experiment_groups,omitempty"`
	// Benchmarks lists every distinct benchmark/task observed in this group.
	Benchmarks []string `json:"benchmarks,omitempty"`
	// RunCount is the total number of canonical runs + experiments matched for this group.
	RunCount int `json:"run_count"`
	// CompleteCount is how many matched runs/experiments reached complete status.
	CompleteCount int `json:"complete_count"`
	// PassRate is CompleteCount / RunCount (0..1).
	PassRate float64 `json:"pass_rate"`
	// ConfirmedImprovements counts verified improvement runs/experiments credited to this agent.
	ConfirmedImprovements int `json:"confirmed_improvements"`
	// FalsificationDiscoveries counts first-class falsification and audit discoveries
	// (contradicted claims, leaked holdouts, contamination findings, negative controls,
	// verified audit runs) credited 1:1 alongside confirmed improvements.
	FalsificationDiscoveries int `json:"falsification_discoveries"`
	// FalsificationBreakdown breaks down FalsificationDiscoveries by discovery kind.
	FalsificationBreakdown map[string]int `json:"falsification_breakdown,omitempty"`
	// ScientificCredit is the equal-weight sum ConfirmedImprovements + FalsificationDiscoveries.
	ScientificCredit int `json:"scientific_credit"`
	// MeanScore is the arithmetic mean of the selected primary metric across this group's records.
	MeanScore *float64 `json:"mean_score,omitempty"`
	// MinScore is the lowest primary metric score observed in this group.
	MinScore *float64 `json:"min_score,omitempty"`
	// MaxScore is the highest primary metric score observed in this group.
	MaxScore *float64 `json:"max_score,omitempty"`
	// DeltaVsBaseline is MeanScore minus the baseline group's MeanScore.
	DeltaVsBaseline *float64 `json:"delta_vs_baseline,omitempty"`
	// ImprovementPct is ((MeanScore - baseline) / |baseline|) * 100 when baseline != 0.
	ImprovementPct *float64 `json:"improvement_pct,omitempty"`
	// TotalCostUSD is the summed execution cost in USD across this group.
	TotalCostUSD float64 `json:"total_cost_usd"`
	// MeanCostUSD is the mean cost per cost-bearing record (or per run) in USD.
	MeanCostUSD float64 `json:"mean_cost_usd"`
	// TotalDurationMS is the summed wall-clock duration in milliseconds across this group.
	TotalDurationMS int64 `json:"total_duration_ms"`
	// MeanDurationMS is the mean wall-clock duration in milliseconds across timed records.
	MeanDurationMS float64 `json:"mean_duration_ms"`
	// Metrics breaks down every observed metric (mean, min, max, count, delta) for this group.
	Metrics map[string]MetricStats `json:"metrics,omitempty"`
	// RunIDs lists the canonical run and experiment IDs included in this group.
	RunIDs []string `json:"run_ids"`
}

// correlateOut is the ranked cross-agent correlation response returned by GET /v1/research/correlate.
type correlateOut struct {
	// Project is the project filter applied, if any.
	Project string `json:"project,omitempty"`
	// ExperimentGroup is the experiment_group filter applied, if any.
	ExperimentGroup string `json:"experiment_group,omitempty"`
	// Benchmark is the benchmark filter applied, if any.
	Benchmark string `json:"benchmark,omitempty"`
	// Study is the study filter applied, if any.
	Study string `json:"study,omitempty"`
	// Metric is the primary metric used for ranking and headline delta calculations.
	Metric string `json:"metric,omitempty"`
	// Baseline identifies the (agent_model, agent_harness) baseline group used for delta calculation, if any.
	Baseline string `json:"baseline,omitempty"`
	// TotalRuns is the total number of canonical runs + experiments folded across all groups.
	TotalRuns int `json:"total_runs"`
	// TotalGroups is len(groups).
	TotalGroups int `json:"total_groups"`
	// TotalConfirmedImprovements is the total confirmed improvements across all groups.
	TotalConfirmedImprovements int `json:"total_confirmed_improvements"`
	// TotalFalsificationDiscoveries is the total falsification/audit discoveries across all groups.
	TotalFalsificationDiscoveries int `json:"total_falsification_discoveries"`
	// Groups are the ranked (agent_model, agent_harness) cohorts, ordered by rank ascending.
	Groups []AgentCorrelationGroup `json:"groups"`
}

type corrSample struct {
	id                string
	benchmark         string
	agentModel        string
	agentHarness      string
	mcpClient         string
	experimentGroup   string
	complete          bool
	baseline          bool
	costUSD           float64
	hasCost           bool
	durationMS        int64
	hasDuration       bool
	confirmedImp      bool
	falsificationKind string
	metrics           map[string][]float64
}

func runDurationMS(r Run) (int64, bool) {
	if r.DurationMS != nil && *r.DurationMS > 0 {
		return *r.DurationMS, true
	}
	if r.When != "" && r.Ended != "" {
		t0, err0 := time.Parse(time.RFC3339Nano, r.When)
		t1, err1 := time.Parse(time.RFC3339Nano, r.Ended)
		if err0 == nil && err1 == nil && !t1.Before(t0) {
			return t1.Sub(t0).Milliseconds(), true
		}
	}
	return 0, false
}

func runCostUSD(r Run) (float64, bool) {
	if r.CostUSD != nil {
		return *r.CostUSD, true
	}
	for _, m := range r.Measures {
		if m.Metric == "cost_usd" && (m.Category == "" || m.Category == "all") {
			return m.Value, true
		}
	}
	return 0, false
}

// CorrelateResearchAgents aggregates and ranks research runs and experiments by
// (agent_model, agent_harness), computing mean/min/max score, delta and percent
// improvement vs baseline, pass rate, count, cost, and duration. When top-level
// agent_model or agent_harness is empty or "unknown", attribution falls back to
// structured scientist/v1 JSON or recognized plain-string harness values in the
// run's by column. Filterable by ?experiment_group=, ?benchmark=, ?study=,
// ?project=, ?metric=, ?agent_model=, ?agent_harness=, ?mcp_client=,
// ?completion=, ?since=, ?since_hours=, and ?visibility=.
func (o ops) correlateAgents(ctx context.Context, in *correlateIn) (*correlateOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if in.Completion != "" && !completions[in.Completion] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"completion must be complete, partial, inconsistent, or unknown")
	}
	src := strings.ToLower(strings.TrimSpace(in.Source))
	if src == "" {
		src = "all"
	}
	if src != "all" && src != "runs" && src != "experiments" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "source must be all, runs, or experiments")
	}

	var (
		hasSince    bool
		sinceCutoff time.Time
	)
	if raw := strings.TrimSpace(in.Since); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "since must be RFC3339")
		}
		sinceCutoff = t.UTC()
		hasSince = true
	}
	if math.IsNaN(in.SinceHours) || math.IsInf(in.SinceHours, 0) || in.SinceHours < 0 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "since_hours must be non-negative")
	}
	if in.SinceHours > 0 {
		cutoff := time.Now().UTC().Add(-time.Duration(in.SinceHours * float64(time.Hour)))
		if !hasSince || cutoff.After(sinceCutoff) {
			sinceCutoff = cutoff
			hasSince = true
		}
	}
	sinceFilter := ""
	if hasSince {
		sinceFilter = sinceCutoff.Format(time.RFC3339Nano)
	}

	wantVisibilities := items(in.Visibility)
	for i, v := range wantVisibilities {
		v = strings.ToLower(v)
		if !visibilities[v] {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "visibility must be private, org, or public")
		}
		wantVisibilities[i] = v
	}

	benches := items(in.Benchmark)
	wantModels := items(in.AgentModel)
	wantHarnesses := items(in.AgentHarness)
	wantMCP := strings.TrimSpace(in.MCPClient)
	wantGroup := strings.TrimSpace(in.ExperimentGroup)
	wantMetric := strings.TrimSpace(in.Metric)
	wantCategory := strings.TrimSpace(in.Category)

	var samples []corrSample

	if src == "all" || src == "runs" {
		rs, err := st.runs(ctx, runFilter{
			Project:         in.Project,
			Benchmarks:      benches,
			Study:           in.Study,
			Completion:      in.Completion,
			Since:           sinceFilter,
			MCPClient:       wantMCP,
			ExperimentGroup: wantGroup,
		})
		if err != nil {
			o.s.Log.Error("research correlate runs failed", "org", org, "err", err)
			return nil, zip.Errorf(http.StatusInternalServerError, "research correlate failed")
		}
		for _, r := range rs {
			vis := r.Visibility
			if vis == "" {
				vis = "private"
			}
			if len(wantVisibilities) > 0 && !slices.Contains(wantVisibilities, vis) {
				continue
			}
			effModel, effHarness := resolveAgentAttribution(r.AgentModel, r.AgentHarness, r.By)
			matchModel := effModel
			if matchModel == "" {
				matchModel = "unattributed"
			}
			matchHarness := effHarness
			if matchHarness == "" {
				matchHarness = "unattributed"
			}
			if len(wantModels) > 0 && !matchesAnyFold(wantModels, matchModel) {
				continue
			}
			if len(wantHarnesses) > 0 && !matchesAnyFold(wantHarnesses, matchHarness) {
				continue
			}
			s := corrSample{
				id:              r.ID,
				benchmark:       r.Benchmark,
				agentModel:      effModel,
				agentHarness:    effHarness,
				mcpClient:       r.MCPClient,
				experimentGroup: r.ExperimentGroup,
				complete:        r.Completion == completionComplete,
				baseline:        r.Baseline,
				metrics:         map[string][]float64{},
			}
			s.confirmedImp, s.falsificationKind = classifyRunDiscovery(r)
			s.costUSD, s.hasCost = runCostUSD(r)
			s.durationMS, s.hasDuration = runDurationMS(r)

			// Prefer exact category match if requested, else "all" measures when present, else all measures.
			hasAllCat := false
			for _, m := range r.Measures {
				if m.Category == "all" {
					hasAllCat = true
					break
				}
			}
			for _, m := range r.Measures {
				if wantMetric != "" && m.Metric != wantMetric {
					continue
				}
				if wantCategory != "" {
					if m.Category != wantCategory && !strings.HasPrefix(m.Category, wantCategory+"/") {
						continue
					}
				} else if hasAllCat && m.Category != "all" && m.Category != "" {
					continue
				}
				if math.IsNaN(m.Value) || math.IsInf(m.Value, 0) {
					continue
				}
				s.metrics[m.Metric] = append(s.metrics[m.Metric], m.Value)
			}
			samples = append(samples, s)
		}
	}

	if (src == "all" || src == "experiments") && in.Study == "" {
		exps, err := st.listExperimentsFiltered(ctx, expFilter{
			Project:         in.Project,
			MCPClient:       wantMCP,
			ExperimentGroup: wantGroup,
		})
		if err != nil {
			o.s.Log.Error("research correlate experiments failed", "org", org, "err", err)
			return nil, zip.Errorf(http.StatusInternalServerError, "research correlate failed")
		}
		for _, e := range exps {
			if len(benches) > 0 && !slices.Contains(benches, e.Task) {
				continue
			}
			vis := e.Visibility
			if vis == "" {
				vis = "private"
			}
			if len(wantVisibilities) > 0 && !slices.Contains(wantVisibilities, vis) {
				continue
			}
			if hasSince {
				ts := e.TS
				if ts == 0 {
					ts = e.ReceivedAt
				}
				if ts <= 0 || time.Unix(ts, 0).UTC().Before(sinceCutoff) {
					continue
				}
			}
			effModel, effHarness := resolveAgentAttribution(e.AgentModel, e.AgentHarness, "")
			matchModel := effModel
			if matchModel == "" {
				matchModel = "unattributed"
			}
			matchHarness := effHarness
			if matchHarness == "" {
				matchHarness = "unattributed"
			}
			if len(wantModels) > 0 && !matchesAnyFold(wantModels, matchModel) {
				continue
			}
			if len(wantHarnesses) > 0 && !matchesAnyFold(wantHarnesses, matchHarness) {
				continue
			}
			comp := completionComplete
			if !answered(e.Status) {
				comp = completionPartial
			}
			if in.Completion != "" && comp != in.Completion {
				continue
			}
			s := corrSample{
				id:              e.ID,
				benchmark:       e.Task,
				agentModel:      effModel,
				agentHarness:    effHarness,
				mcpClient:       e.MCPClient,
				experimentGroup: e.ExperimentGroup,
				complete:        answered(e.Status),
				costUSD:         e.CostUSD,
				hasCost:         e.CostUSD > 0,
				durationMS:      e.DurationMS,
				hasDuration:     e.DurationMS > 0,
				metrics:         map[string][]float64{},
			}
			s.confirmedImp, s.falsificationKind = classifyExperimentDiscovery(e)
			metricName := e.Metric
			if metricName == "" {
				metricName = "value"
			}
			if (wantMetric == "" || metricName == wantMetric) && !math.IsNaN(e.Value) && !math.IsInf(e.Value, 0) {
				s.metrics[metricName] = append(s.metrics[metricName], e.Value)
			}
			samples = append(samples, s)
		}
	}

	// Infer primary metric when none was explicitly requested: pick the metric
	// observed across the most samples (excluding pure cost/token spend metrics
	// when a real quality/perf metric exists).
	primaryMetric := wantMetric
	if primaryMetric == "" {
		counts := map[string]int{}
		for _, s := range samples {
			for k := range s.metrics {
				counts[k]++
			}
		}
		bestCount := 0
		for k, c := range counts {
			if spend[k] && len(counts) > 1 {
				continue
			}
			if c > bestCount || (c == bestCount && (primaryMetric == "" || k < primaryMetric)) {
				bestCount = c
				primaryMetric = k
			}
		}
		if primaryMetric == "" {
			for k, c := range counts {
				if c > bestCount || (c == bestCount && (primaryMetric == "" || k < primaryMetric)) {
					bestCount = c
					primaryMetric = k
				}
			}
		}
	}

	type groupKey struct{ model, harness string }
	type accum struct {
		model, harness  string
		mcpClients      map[string]bool
		expGroups       map[string]bool
		benchmarks      map[string]bool
		runIDs          []string
		runCount        int
		completeCount   int
		confirmedImps   int
		falsifications  int
		falsifBreakdown map[string]int
		hasBaseline     bool
		totalCost       float64
		costCount       int
		totalDur        int64
		durCount        int
		metrics         map[string][]float64
	}
	accums := map[groupKey]*accum{}
	for _, s := range samples {
		m := s.agentModel
		if m == "" {
			m = "unattributed"
		}
		h := s.agentHarness
		if h == "" {
			h = "unattributed"
		}
		k := groupKey{model: m, harness: h}
		a := accums[k]
		if a == nil {
			a = &accum{
				model:           m,
				harness:         h,
				mcpClients:      map[string]bool{},
				expGroups:       map[string]bool{},
				benchmarks:      map[string]bool{},
				falsifBreakdown: map[string]int{},
				metrics:         map[string][]float64{},
			}
			accums[k] = a
		}
		a.runCount++
		if s.complete {
			a.completeCount++
		}
		if s.confirmedImp {
			a.confirmedImps++
		}
		if s.falsificationKind != "" {
			a.falsifications++
			a.falsifBreakdown[s.falsificationKind]++
		}
		if s.baseline {
			a.hasBaseline = true
		}
		if s.mcpClient != "" {
			a.mcpClients[s.mcpClient] = true
		}
		if s.experimentGroup != "" {
			a.expGroups[s.experimentGroup] = true
		}
		if s.benchmark != "" {
			a.benchmarks[s.benchmark] = true
		}
		a.runIDs = append(a.runIDs, s.id)
		if s.hasCost {
			a.totalCost += s.costUSD
			a.costCount++
		}
		if s.hasDuration {
			a.totalDur += s.durationMS
			a.durCount++
		}
		for mk, vals := range s.metrics {
			a.metrics[mk] = append(a.metrics[mk], vals...)
		}
	}

	groups := make([]AgentCorrelationGroup, 0, len(accums))
	baselineIdx := -1
	wantBaseModel := strings.TrimSpace(in.BaselineModel)
	wantBaseHarness := strings.TrimSpace(in.BaselineHarness)

	sortedKeys := func(m map[string]bool) []string {
		if len(m) == 0 {
			return nil
		}
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}

	for _, a := range accums {
		sort.Strings(a.runIDs)
		g := AgentCorrelationGroup{
			AgentModel:               a.model,
			AgentHarness:             a.harness,
			IsBaseline:               a.hasBaseline,
			MCPClients:               sortedKeys(a.mcpClients),
			ExperimentGroups:         sortedKeys(a.expGroups),
			Benchmarks:               sortedKeys(a.benchmarks),
			RunCount:                 a.runCount,
			CompleteCount:            a.completeCount,
			PassRate:                 float64(a.completeCount) / float64(a.runCount),
			ConfirmedImprovements:    a.confirmedImps,
			FalsificationDiscoveries: a.falsifications,
			ScientificCredit:         a.confirmedImps + a.falsifications,
			TotalCostUSD:             a.totalCost,
			TotalDurationMS:          a.totalDur,
			RunIDs:                   a.runIDs,
		}
		if len(a.falsifBreakdown) > 0 {
			g.FalsificationBreakdown = a.falsifBreakdown
		}
		if a.costCount > 0 {
			g.MeanCostUSD = a.totalCost / float64(a.costCount)
		}
		if a.durCount > 0 {
			g.MeanDurationMS = float64(a.totalDur) / float64(a.durCount)
		}
		if len(a.metrics) > 0 {
			g.Metrics = make(map[string]MetricStats, len(a.metrics))
			for mk, vals := range a.metrics {
				sum, lo, hi := 0.0, vals[0], vals[0]
				for _, v := range vals {
					sum += v
					if v < lo {
						lo = v
					}
					if v > hi {
						hi = v
					}
				}
				g.Metrics[mk] = MetricStats{
					Count: len(vals),
					Mean:  sum / float64(len(vals)),
					Min:   lo,
					Max:   hi,
				}
			}
			if primaryMetric != "" {
				if st, ok := g.Metrics[primaryMetric]; ok {
					mean, lo, hi := st.Mean, st.Min, st.Max
					g.MeanScore = &mean
					g.MinScore = &lo
					g.MaxScore = &hi
				}
			}
		}
		groups = append(groups, g)
	}

	// Deterministic ranking: MeanScore DESC (scored groups before unscored),
	// PassRate DESC, RunCount DESC, AgentModel ASC, AgentHarness ASC.
	sort.Slice(groups, func(i, j int) bool {
		gi, gj := groups[i], groups[j]
		if (gi.MeanScore != nil) != (gj.MeanScore != nil) {
			return gi.MeanScore != nil
		}
		if gi.MeanScore != nil && gj.MeanScore != nil && *gi.MeanScore != *gj.MeanScore {
			return *gi.MeanScore > *gj.MeanScore
		}
		if gi.PassRate != gj.PassRate {
			return gi.PassRate > gj.PassRate
		}
		if gi.RunCount != gj.RunCount {
			return gi.RunCount > gj.RunCount
		}
		if gi.AgentModel != gj.AgentModel {
			return gi.AgentModel < gj.AgentModel
		}
		return gi.AgentHarness < gj.AgentHarness
	})

	for i := range groups {
		groups[i].Rank = i + 1
	}

	// Select baseline group: explicit baseline_model(/baseline_harness) > baseline-flagged group > lowest-ranked scored group (if >= 2 groups).
	if wantBaseModel != "" {
		for i := range groups {
			groups[i].IsBaseline = false
			if strings.EqualFold(groups[i].AgentModel, wantBaseModel) &&
				(wantBaseHarness == "" || strings.EqualFold(groups[i].AgentHarness, wantBaseHarness)) {
				baselineIdx = i
				groups[i].IsBaseline = true
				break
			}
		}
	} else {
		for i := range groups {
			if groups[i].IsBaseline {
				baselineIdx = i
				break
			}
		}
		if baselineIdx == -1 && len(groups) >= 2 {
			for i := len(groups) - 1; i >= 0; i-- {
				if groups[i].MeanScore != nil {
					baselineIdx = i
					groups[i].IsBaseline = true
					break
				}
			}
		}
	}

	baselineLabel := ""
	if baselineIdx >= 0 {
		base := groups[baselineIdx]
		baselineLabel = base.AgentModel + "/" + base.AgentHarness
		for i := range groups {
			if groups[i].MeanScore != nil && base.MeanScore != nil {
				d := *groups[i].MeanScore - *base.MeanScore
				groups[i].DeltaVsBaseline = &d
				if *base.MeanScore != 0 {
					pct := (d / math.Abs(*base.MeanScore)) * 100.0
					groups[i].ImprovementPct = &pct
				}
			}
			for mk, ms := range groups[i].Metrics {
				if bm, ok := base.Metrics[mk]; ok {
					d := ms.Mean - bm.Mean
					ms.DeltaVsBaseline = &d
					if bm.Mean != 0 {
						pct := (d / math.Abs(bm.Mean)) * 100.0
						ms.ImprovementPct = &pct
					}
					groups[i].Metrics[mk] = ms
				}
			}
		}
	}

	totalConfirmed := 0
	totalFalsif := 0
	for _, g := range groups {
		totalConfirmed += g.ConfirmedImprovements
		totalFalsif += g.FalsificationDiscoveries
	}
	return &correlateOut{
		Project:                       in.Project,
		ExperimentGroup:               wantGroup,
		Benchmark:                     in.Benchmark,
		Study:                         in.Study,
		Metric:                        primaryMetric,
		Baseline:                      baselineLabel,
		TotalRuns:                     len(samples),
		TotalGroups:                   len(groups),
		TotalConfirmedImprovements:    totalConfirmed,
		TotalFalsificationDiscoveries: totalFalsif,
		Groups:                        groups,
	}, nil
}
