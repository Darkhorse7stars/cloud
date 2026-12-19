package research

import (
	"math"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestCrossAgentProvenanceAndDuplicateRunIDRetry(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		costAstra := 0.42
		durAstra := int64(18500)
		costFable := 0.51
		durFable := int64(22100)
		costZen := 0.08
		durZen := int64(9200)
		costAG := 0.35
		durAG := int64(14300)

		// 1. Agent 1 (gpt6.3-astra / codex) submits a partial checkpoint under shared task run id.
		r1Partial := Run{
			ID:              "head-to-head-swe-01",
			Benchmark:       "swe_bench_verified",
			Split:           "test",
			System:          "gpt6.3-astra",
			AgentModel:      "gpt6.3-astra",
			AgentHarness:    "codex",
			MCPClient:       "hanzo-mcp@1.1.43",
			ExperimentGroup: "arena-2026-q4",
			Questions:       new(100),
			Answered:        new(40),
			When:            "2026-12-18T10:00:00Z",
			Measures:        []Measure{{Category: "all", Metric: "pass@1", Value: 0.70}},
		}
		code, m := do(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science", runBatch{Runs: []Run{r1Partial}})
		if code != http.StatusOK || m["recorded"].(float64) != 1 {
			t.Fatalf("r1 partial post: %d %v", code, m)
		}

		// 2. Exact same-agent byte-identical retry is an idempotent no-op (recorded=0, 200 OK).
		code, m = do(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science", runBatch{Runs: []Run{r1Partial}})
		if code != http.StatusOK || m["recorded"].(float64) != 0 {
			t.Fatalf("r1 identical retry: %d %v, want 200 recorded=0", code, m)
		}

		// 3. Same agent completes the run (retry with updated counts/ended/score) — supersedes cleanly under same id.
		r1Complete := r1Partial
		r1Complete.Answered = new(100)
		r1Complete.Ended = "2026-12-18T10:00:18Z"
		r1Complete.CostUSD = &costAstra
		r1Complete.DurationMS = &durAstra
		r1Complete.Measures = []Measure{{Category: "all", Metric: "pass@1", Value: 0.82}}
		code, m = do(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science", runBatch{Runs: []Run{r1Complete}})
		if code != http.StatusOK || m["recorded"].(float64) != 1 || m["canonical"].(float64) != 1 {
			t.Fatalf("r1 complete retry: %d %v, want recorded=1 canonical=1", code, m)
		}

		// 4. Different agent (fable-5.2 / claude-code) submits using the EXACT SAME run id —
		// must NOT fail or clobber gpt6.3-astra; deterministically disambiguated and idempotent on retry!
		r2 := Run{
			ID:              "head-to-head-swe-01",
			Benchmark:       "swe_bench_verified",
			Split:           "test",
			System:          "fable-5.2",
			AgentModel:      "fable-5.2",
			AgentHarness:    "claude-code",
			MCPClient:       "hanzo-mcp@1.1.43",
			ExperimentGroup: "arena-2026-q4",
			Questions:       new(100),
			Answered:        new(100),
			When:            "2026-12-18T10:01:00Z",
			Ended:           "2026-12-18T10:01:22Z",
			CostUSD:         &costFable,
			DurationMS:      &durFable,
			Measures:        []Measure{{Category: "all", Metric: "pass@1", Value: 0.85}},
		}
		code, m = do(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science", runBatch{Runs: []Run{r2}})
		if code != http.StatusOK || m["recorded"].(float64) != 1 || m["canonical"].(float64) != 2 {
			t.Fatalf("r2 different-agent same-id: %d %v, want recorded=1 canonical=2", code, m)
		}
		resIDs, _ := m["resolved_ids"].(map[string]any)
		if resIDs["head-to-head-swe-01"] != "head-to-head-swe-01--fable-5.2--claude-code" {
			t.Fatalf("unexpected resolved_ids: %v", resIDs)
		}

		// 5. Re-sending r2 with the original colliding id resolves identically and stays idempotent (recorded=0).
		code, m = do(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science", runBatch{Runs: []Run{r2}})
		if code != http.StatusOK || m["recorded"].(float64) != 0 || m["canonical"].(float64) != 2 {
			t.Fatalf("r2 retry: %d %v, want recorded=0 canonical=2", code, m)
		}

		// 6. Add antigravity and zen7 (hanzo-dev) in one batch, both sharing the same task id.
		r3 := Run{
			ID:              "head-to-head-swe-01",
			Benchmark:       "swe_bench_verified",
			Split:           "test",
			System:          "antigravity",
			AgentModel:      "antigravity",
			AgentHarness:    "antigravity",
			MCPClient:       "hanzo-mcp@1.1.43",
			ExperimentGroup: "arena-2026-q4",
			Questions:       new(100),
			Answered:        new(100),
			When:            "2026-12-18T10:02:00Z",
			Ended:           "2026-12-18T10:02:14Z",
			CostUSD:         &costAG,
			DurationMS:      &durAG,
			Measures:        []Measure{{Category: "all", Metric: "pass@1", Value: 0.91}},
		}
		r4 := Run{
			ID:              "head-to-head-swe-01",
			Benchmark:       "swe_bench_verified",
			Split:           "test",
			System:          "zen7",
			Baseline:        true,
			AgentModel:      "zen7",
			AgentHarness:    "hanzo-dev",
			MCPClient:       "hanzo-mcp@1.1.43",
			ExperimentGroup: "arena-2026-q4",
			Questions:       new(100),
			Answered:        new(100),
			When:            "2026-12-18T10:03:00Z",
			Ended:           "2026-12-18T10:03:09Z",
			CostUSD:         &costZen,
			DurationMS:      &durZen,
			Measures:        []Measure{{Category: "all", Metric: "pass@1", Value: 0.78}},
		}
		code, m = do(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science", runBatch{Runs: []Run{r3, r4}})
		if code != http.StatusOK || m["recorded"].(float64) != 2 || m["canonical"].(float64) != 4 {
			t.Fatalf("r3+r4 batch: %d %v, want recorded=2 canonical=4", code, m)
		}

		// 7. Query filters on GET /v1/research/runs: agent_model, agent_harness, mcp_client, experiment_group.
		code, m = do(t, app, http.MethodGet, "/v1/research/runs?experiment_group=arena-2026-q4&agent_model=fable-5.2&agent_harness=claude-code", "hanzo", "science", nil)
		if code != http.StatusOK || m["total"].(float64) != 1 {
			t.Fatalf("filtered runs: %d %v", code, m)
		}
		row := m["data"].([]any)[0].(map[string]any)
		if row["agent_model"] != "fable-5.2" || row["agent_harness"] != "claude-code" || row["mcp_client"] != "hanzo-mcp@1.1.43" || row["experiment_group"] != "arena-2026-q4" {
			t.Fatalf("provenance fields missing on run: %v", row)
		}

		// 8. Correlate / rank all four head-to-head agents via GET /v1/research/correlate.
		code, corr := do(t, app, http.MethodGet, "/v1/research/correlate?experiment_group=arena-2026-q4&benchmark=swe_bench_verified", "hanzo", "science", nil)
		if code != http.StatusOK {
			t.Fatalf("correlate: %d %v", code, corr)
		}
		if corr["total_runs"].(float64) != 4 || corr["total_groups"].(float64) != 4 {
			t.Fatalf("unexpected totals: %v", corr)
		}
		if corr["metric"] != "pass@1" || corr["baseline"] != "zen7/hanzo-dev" {
			t.Fatalf("unexpected metric/baseline: metric=%v baseline=%v", corr["metric"], corr["baseline"])
		}
		groups := corr["groups"].([]any)
		wantOrder := [][2]string{
			{"antigravity", "antigravity"},
			{"fable-5.2", "claude-code"},
			{"gpt6.3-astra", "codex"},
			{"zen7", "hanzo-dev"},
		}
		for i, want := range wantOrder {
			g := groups[i].(map[string]any)
			if int(g["rank"].(float64)) != i+1 || g["agent_model"] != want[0] || g["agent_harness"] != want[1] {
				t.Fatalf("rank %d: got (%v, %v), want %v", i+1, g["agent_model"], g["agent_harness"], want)
			}
			if g["pass_rate"].(float64) != 1.0 {
				t.Fatalf("rank %d pass_rate=%v, want 1.0", i+1, g["pass_rate"])
			}
		}
		top := groups[0].(map[string]any)
		if math.Abs(top["delta_vs_baseline"].(float64)-0.13) > 1e-6 {
			t.Fatalf("top delta_vs_baseline = %v, want 0.13", top["delta_vs_baseline"])
		}
		if math.Abs(top["total_cost_usd"].(float64)-0.35) > 1e-6 {
			t.Fatalf("top total_cost_usd = %v, want 0.35", top["total_cost_usd"])
		}
		if top["total_duration_ms"].(float64) != 14300 {
			t.Fatalf("top total_duration_ms = %v, want 14300", top["total_duration_ms"])
		}
	})
}

func TestExperimentsProvenanceAndCorrelate(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		exps := []Experiment{
			{
				ID: "exp:zap:p50", Kind: "benchmark", Subject: "zap-pq", Task: "rpc_256b",
				Metric: "speedup_x", Value: 2.33, N: 10000, CostUSD: 0.12, DurationMS: 4200,
				AgentModel: "antigravity", AgentHarness: "antigravity", MCPClient: "hanzo-mcp@1.1.43",
				ExperimentGroup: "zap-pq-suite",
			},
			{
				ID: "exp:zap:p50", Kind: "benchmark", Subject: "zap-pq", Task: "rpc_256b",
				Metric: "speedup_x", Value: 2.10, N: 10000, CostUSD: 0.19, DurationMS: 5100,
				AgentModel: "gpt6.3-astra", AgentHarness: "codex", MCPClient: "hanzo-mcp@1.1.43",
				ExperimentGroup: "zap-pq-suite",
			},
		}
		code, m := do(t, app, http.MethodPost, "/v1/research/experiments", "hanzo", "infra", IngestRequest{Experiments: exps})
		if code != http.StatusOK || m["experiments_ingested"].(float64) != 2 || m["canonical_experiments"].(float64) != 2 {
			t.Fatalf("ingest experiments: %d %v", code, m)
		}

		// Filter GET /v1/research/experiments by agent_model & experiment_group.
		code, list := do(t, app, http.MethodGet, "/v1/research/experiments?experiment_group=zap-pq-suite&agent_model=antigravity", "hanzo", "infra", nil)
		if code != http.StatusOK || list["total"].(float64) != 1 {
			t.Fatalf("filtered experiments: %d %v", code, list)
		}

		// Correlate experiments with explicit baseline_model.
		code, corr := do(t, app, http.MethodGet, "/v1/research/correlate?experiment_group=zap-pq-suite&source=experiments&baseline_model=gpt6.3-astra", "hanzo", "infra", nil)
		if code != http.StatusOK || corr["total_groups"].(float64) != 2 || corr["baseline"] != "gpt6.3-astra/codex" {
			t.Fatalf("correlate experiments: %d %v", code, corr)
		}
		top := corr["groups"].([]any)[0].(map[string]any)
		if top["agent_model"] != "antigravity" || math.Abs(top["delta_vs_baseline"].(float64)-0.23) > 1e-6 {
			t.Fatalf("unexpected top experiment group: %v", top)
		}
	})
}

func TestResolveAgentAttribution(t *testing.T) {
	tests := []struct {
		name        string
		model       string
		harness     string
		by          string
		wantModel   string
		wantHarness string
	}{
		{
			name:        "scientist/v1 antigravity gemini-neon-high",
			by:          `{"schema":"scientist/v1","agent_id":"antigravity","model":"gemini-neon-high","harness":"antigravity","host":"dgx"}`,
			wantModel:   "gemini-neon-high",
			wantHarness: "antigravity",
		},
		{
			name:        "scientist/v1 codex gpt6.3-astra",
			by:          `{"schema":"scientist/v1","agent_id":"codex","model":"gpt6.3-astra","harness":"codex"}`,
			wantModel:   "gpt6.3-astra",
			wantHarness: "codex",
		},
		{
			name:        "scientist/v1 claude-code claude-sonnet-5-5",
			by:          `{"schema":"scientist/v1","agent_id":"claude-code","model":"claude-sonnet-5-5","harness":"claude-code"}`,
			wantModel:   "claude-sonnet-5-5",
			wantHarness: "claude-code",
		},
		{
			name:        "scientist/v1 model_revision and agent_id fallback when model/harness unknown",
			model:       "unknown",
			harness:     "UNKNOWN",
			by:          `{"schema":"scientist/v1","agent_id":"antigravity","model":"unknown","model_revision":"gemini-neon-high-202612"}`,
			wantModel:   "gemini-neon-high-202612",
			wantHarness: "antigravity",
		},
		{
			name:        "explicit model and harness take precedence over by JSON",
			model:       "fable-5.2",
			harness:     "claude-code",
			by:          `{"schema":"scientist/v1","agent_id":"antigravity","model":"gemini-neon-high","harness":"antigravity"}`,
			wantModel:   "fable-5.2",
			wantHarness: "claude-code",
		},
		{
			name:        "partial explicit model with fallback harness from by JSON",
			model:       "zen7",
			harness:     "unknown",
			by:          `{"schema":"scientist/v1","agent_id":"hanzo-dev","model":"ignored","harness":"hanzo_dev"}`,
			wantModel:   "zen7",
			wantHarness: "hanzo-dev",
		},
		{
			name:        "partial explicit harness with fallback model from by JSON",
			model:       "",
			harness:     "codex",
			by:          `{"schema":"scientist/v1","agent_id":"other","model":"gpt6.3-astra","harness":"other"}`,
			wantModel:   "gpt6.3-astra",
			wantHarness: "codex",
		},
		{
			name:        "plain-string antigravity",
			by:          "Antigravity",
			wantModel:   "",
			wantHarness: "antigravity",
		},
		{
			name:        "plain-string codex alias",
			by:          "codex-cli",
			wantModel:   "",
			wantHarness: "codex",
		},
		{
			name:        "plain-string claude_code with version",
			by:          "claude_code@2.1.0",
			wantModel:   "",
			wantHarness: "claude-code",
		},
		{
			name:        "plain-string harness/model pair",
			by:          "codex/gpt6.3-astra",
			wantModel:   "gpt6.3-astra",
			wantHarness: "codex",
		},
		{
			name:        "plain-string model/harness pair",
			by:          "claude-sonnet-5-5/claude-code",
			wantModel:   "claude-sonnet-5-5",
			wantHarness: "claude-code",
		},
		{
			name:        "malformed JSON stays unattributed",
			by:          `{"schema":"scientist/v1","model":"gemini-neon-high"`,
			wantModel:   "",
			wantHarness: "",
		},
		{
			name:        "empty JSON object stays unattributed",
			by:          `{}`,
			wantModel:   "",
			wantHarness: "",
		},
		{
			name:        "empty and whitespace stay unattributed",
			by:          "   ",
			wantModel:   "",
			wantHarness: "",
		},
		{
			name:        "system cron job stays unattributed",
			by:          "cron",
			wantModel:   "",
			wantHarness: "",
		},
		{
			name:        "human email stays unattributed",
			by:          "alice@hanzo.ai",
			wantModel:   "",
			wantHarness: "",
		},
		{
			name:        "non-agent slash path stays unattributed",
			by:          "ci/github-actions",
			wantModel:   "",
			wantHarness: "",
		},
		{
			name:        "explicit unknown with empty by stays unattributed",
			model:       "unknown",
			harness:     "unknown",
			by:          "",
			wantModel:   "",
			wantHarness: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotModel, gotHarness := resolveAgentAttribution(tc.model, tc.harness, tc.by)
			if gotModel != tc.wantModel || gotHarness != tc.wantHarness {
				t.Fatalf("resolveAgentAttribution(%q, %q, %q) = (%q, %q), want (%q, %q)",
					tc.model, tc.harness, tc.by, gotModel, gotHarness, tc.wantModel, tc.wantHarness)
			}
		})
	}
}

func TestCorrelateScientistV1ByFallbackAndFilters(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		now := time.Now().UTC().Truncate(time.Second)
		recent1 := now.Add(-1 * time.Hour).Format(time.RFC3339)
		recent2 := now.Add(-30 * time.Minute).Format(time.RFC3339)
		oldTime := now.Add(-72 * time.Hour).Format(time.RFC3339)

		runs := []Run{
			// 1-2. scientist/v1 JSON in `by`: antigravity / gemini-neon-high (mean 0.90)
			{
				ID:        "sci-ag-1",
				Benchmark: "hle",
				Split:     "test",
				System:    "gemini-neon-high",
				Study:     "scientist-arena-v1",
				By:        `{"schema":"scientist/v1","agent_id":"antigravity","model":"gemini-neon-high","harness":"antigravity"}`,
				Questions: new(100),
				Answered:  new(100),
				When:      recent1,
				Ended:     now.Add(-55 * time.Minute).Format(time.RFC3339),
				Measures:  []Measure{{Category: "all", Metric: "accuracy", Value: 0.88}},
			},
			{
				ID:        "sci-ag-2",
				Benchmark: "hle",
				Split:     "test",
				System:    "gemini-neon-high",
				Study:     "scientist-arena-v1",
				By:        `{"schema":"scientist/v1","agent_id":"antigravity","model":"gemini-neon-high","harness":"antigravity"}`,
				Questions: new(100),
				Answered:  new(100),
				When:      recent2,
				Ended:     now.Add(-25 * time.Minute).Format(time.RFC3339),
				Measures:  []Measure{{Category: "all", Metric: "accuracy", Value: 0.92}},
			},
			// 3. scientist/v1 JSON in `by`: claude-code / claude-sonnet-5-5 (0.85)
			{
				ID:        "sci-claude-1",
				Benchmark: "hle",
				Split:     "test",
				System:    "claude-sonnet-5-5",
				Study:     "scientist-arena-v1",
				By:        `{"schema":"scientist/v1","agent_id":"claude-code","model":"claude-sonnet-5-5","harness":"claude-code"}`,
				Questions: new(100),
				Answered:  new(100),
				When:      recent1,
				Ended:     now.Add(-50 * time.Minute).Format(time.RFC3339),
				Measures:  []Measure{{Category: "all", Metric: "accuracy", Value: 0.85}},
			},
			// 4. scientist/v1 JSON in `by` with explicit "unknown": codex / gpt6.3-astra (0.80, baseline)
			{
				ID:           "sci-codex-1",
				Benchmark:    "hle",
				Split:        "test",
				System:       "gpt6.3-astra",
				Study:        "scientist-arena-v1",
				Baseline:     true,
				AgentModel:   "unknown",
				AgentHarness: "unknown",
				By:           `{"schema":"scientist/v1","agent_id":"codex","model":"gpt6.3-astra","harness":"codex"}`,
				Questions:    new(100),
				Answered:     new(100),
				When:         recent1,
				Ended:        now.Add(-48 * time.Minute).Format(time.RFC3339),
				Measures:     []Measure{{Category: "all", Metric: "accuracy", Value: 0.80}},
			},
			// 5. Explicit agent_model/agent_harness takes precedence over conflicting `by` JSON (0.83)
			{
				ID:           "sci-explicit-1",
				Benchmark:    "hle",
				Split:        "test",
				System:       "zen7",
				Study:        "scientist-arena-v1",
				AgentModel:   "zen7",
				AgentHarness: "hanzo-dev",
				By:           `{"schema":"scientist/v1","agent_id":"codex","model":"gpt6.3-astra","harness":"codex"}`,
				Questions:    new(100),
				Answered:     new(100),
				When:         recent2,
				Ended:        now.Add(-20 * time.Minute).Format(time.RFC3339),
				Measures:     []Measure{{Category: "all", Metric: "accuracy", Value: 0.83}},
			},
			// 6. Plain-string `by`: "codex" -> (unattributed, codex) (0.75)
			{
				ID:        "sci-plain-codex",
				Benchmark: "hle",
				Split:     "test",
				System:    "unknown-model",
				Study:     "scientist-arena-v1",
				By:        "codex",
				Questions: new(100),
				Answered:  new(100),
				When:      recent2,
				Ended:     now.Add(-15 * time.Minute).Format(time.RFC3339),
				Measures:  []Measure{{Category: "all", Metric: "accuracy", Value: 0.75}},
			},
			// 7-8. Malformed JSON and empty/system `by` collapse into (unattributed, unattributed) (mean 0.50)
			{
				ID:        "sci-malformed-1",
				Benchmark: "hle",
				Split:     "test",
				System:    "legacy",
				Study:     "scientist-arena-v1",
				By:        `{"schema":"scientist/v1", broken`,
				Questions: new(100),
				Answered:  new(100),
				When:      recent1,
				Ended:     now.Add(-45 * time.Minute).Format(time.RFC3339),
				Measures:  []Measure{{Category: "all", Metric: "accuracy", Value: 0.40}},
			},
			{
				ID:        "sci-system-1",
				Benchmark: "hle",
				Split:     "test",
				System:    "legacy",
				Study:     "scientist-arena-v1",
				By:        "cron",
				Questions: new(100),
				Answered:  new(100),
				When:      recent1,
				Ended:     now.Add(-44 * time.Minute).Format(time.RFC3339),
				Measures:  []Measure{{Category: "all", Metric: "accuracy", Value: 0.60}},
			},
			// 9. Older run (72h ago) in another study to verify ?study= and ?since_hours= / ?since=
			{
				ID:        "sci-old-study",
				Benchmark: "hle",
				Split:     "test",
				System:    "gemini-neon-high",
				Study:     "scientist-arena-old",
				By:        `{"schema":"scientist/v1","agent_id":"antigravity","model":"gemini-neon-high","harness":"antigravity"}`,
				Questions: new(100),
				Answered:  new(100),
				When:      oldTime,
				Ended:     now.Add(-71 * time.Hour).Format(time.RFC3339),
				Measures:  []Measure{{Category: "all", Metric: "accuracy", Value: 0.99}},
			},
		}

		code, m := do(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science", runBatch{Runs: runs})
		if code != http.StatusOK || m["recorded"].(float64) != float64(len(runs)) {
			t.Fatalf("post runs: %d %v", code, m)
		}

		// 1. Multi-group ranking & delta vs baseline across scientist-arena-v1 study.
		code, corr := do(t, app, http.MethodGet, "/v1/research/correlate?study=scientist-arena-v1", "hanzo", "science", nil)
		if code != http.StatusOK {
			t.Fatalf("correlate study: %d %v", code, corr)
		}
		if corr["total_runs"].(float64) != 8 || corr["total_groups"].(float64) != 6 {
			t.Fatalf("unexpected totals: total_runs=%v total_groups=%v", corr["total_runs"], corr["total_groups"])
		}
		if corr["metric"] != "accuracy" || corr["baseline"] != "gpt6.3-astra/codex" {
			t.Fatalf("unexpected metric/baseline: metric=%v baseline=%v", corr["metric"], corr["baseline"])
		}

		groups := corr["groups"].([]any)
		wantOrder := []struct {
			model    string
			harness  string
			runCount int
			mean     float64
			delta    float64
		}{
			{"gemini-neon-high", "antigravity", 2, 0.90, 0.10},
			{"claude-sonnet-5-5", "claude-code", 1, 0.85, 0.05},
			{"zen7", "hanzo-dev", 1, 0.83, 0.03},
			{"gpt6.3-astra", "codex", 1, 0.80, 0.00},
			{"unattributed", "codex", 1, 0.75, -0.05},
			{"unattributed", "unattributed", 2, 0.50, -0.30},
		}
		for i, w := range wantOrder {
			g := groups[i].(map[string]any)
			if int(g["rank"].(float64)) != i+1 || g["agent_model"] != w.model || g["agent_harness"] != w.harness {
				t.Fatalf("rank %d: got (%v, %v), want (%s, %s)", i+1, g["agent_model"], g["agent_harness"], w.model, w.harness)
			}
			if int(g["run_count"].(float64)) != w.runCount {
				t.Fatalf("rank %d (%s/%s) run_count=%v, want %d", i+1, w.model, w.harness, g["run_count"], w.runCount)
			}
			if math.Abs(g["mean_score"].(float64)-w.mean) > 1e-6 {
				t.Fatalf("rank %d (%s/%s) mean_score=%v, want %v", i+1, w.model, w.harness, g["mean_score"], w.mean)
			}
			if math.Abs(g["delta_vs_baseline"].(float64)-w.delta) > 1e-6 {
				t.Fatalf("rank %d (%s/%s) delta_vs_baseline=%v, want %v", i+1, w.model, w.harness, g["delta_vs_baseline"], w.delta)
			}
		}

		// 2. Filtering by ?agent_model= and ?agent_harness= matches runs attributed via `by`.
		code, corr = do(t, app, http.MethodGet, "/v1/research/correlate?study=scientist-arena-v1&agent_model=gemini-neon-high&agent_harness=antigravity", "hanzo", "science", nil)
		if code != http.StatusOK || corr["total_runs"].(float64) != 2 || corr["total_groups"].(float64) != 1 {
			t.Fatalf("filter by parsed attribution: %d %v", code, corr)
		}

		// 3. Filtering by ?since_hours=24 excludes the 72h-old run while keeping all 8 recent runs.
		code, corr = do(t, app, http.MethodGet, "/v1/research/correlate?since_hours=24", "hanzo", "science", nil)
		if code != http.StatusOK || corr["total_runs"].(float64) != 8 {
			t.Fatalf("since_hours=24: %d total_runs=%v, want 8", code, corr["total_runs"])
		}

		// 4. Filtering by ?since= RFC3339 narrows to the latest 30m window (sci-ag-2, sci-explicit-1, sci-plain-codex).
		since40m := now.Add(-40 * time.Minute).Format(time.RFC3339)
		code, corr = do(t, app, http.MethodGet, "/v1/research/correlate?since="+since40m, "hanzo", "science", nil)
		if code != http.StatusOK || corr["total_runs"].(float64) != 3 {
			t.Fatalf("since=%s: %d total_runs=%v, want 3", since40m, code, corr["total_runs"])
		}

		// 5. Filtering by ?visibility=public vs private after granting one run public.
		code, gm := do(t, app, http.MethodPost, "/v1/research/grants", "hanzo", "science", map[string]any{
			"kind":       "run",
			"id":         "sci-ag-1",
			"visibility": "public",
		})
		if code != http.StatusOK || gm["updated"].(float64) < 1 {
			t.Fatalf("grant public: %d %v", code, gm)
		}
		code, corr = do(t, app, http.MethodGet, "/v1/research/correlate?study=scientist-arena-v1&visibility=public", "hanzo", "science", nil)
		if code != http.StatusOK || corr["total_runs"].(float64) != 1 || corr["total_groups"].(float64) != 1 {
			t.Fatalf("visibility=public: %d %v", code, corr)
		}
		code, corr = do(t, app, http.MethodGet, "/v1/research/correlate?study=scientist-arena-v1&visibility=private", "hanzo", "science", nil)
		if code != http.StatusOK || corr["total_runs"].(float64) != 7 {
			t.Fatalf("visibility=private: %d total_runs=%v, want 7", code, corr["total_runs"])
		}

		// 6. Validation errors return 422.
		for _, badURL := range []string{
			"/v1/research/correlate?since=not-a-date",
			"/v1/research/correlate?since_hours=-5",
			"/v1/research/correlate?visibility=secret",
		} {
			code, errBody := do(t, app, http.MethodGet, badURL, "hanzo", "science", nil)
			if code != http.StatusUnprocessableEntity {
				t.Fatalf("GET %s: got %d %v, want 422", badURL, code, errBody)
			}
		}
	})
}
