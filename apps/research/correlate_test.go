package research

import (
	"math"
	"net/http"
	"testing"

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
