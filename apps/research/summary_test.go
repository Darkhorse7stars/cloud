package research

import (
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestSummaryRouteContractAndOrgIsolation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		// Unauthenticated / missing org is refused, never 404.
		code, _ := do(t, app, http.MethodGet, "/v1/research/summary", "", "", nil)
		if code != http.StatusUnauthorized && code != http.StatusForbidden {
			t.Fatalf("unauthenticated GET /v1/research/summary = %d, want 401 or 403", code)
		}

		// Empty org returns 200 with zero counts and non-null recent_verdicts.
		code, empty := do(t, app, http.MethodGet, "/v1/research/summary", "acme", "", nil)
		if code != http.StatusOK {
			t.Fatalf("empty GET /v1/research/summary = %d %v, want 200", code, empty)
		}
		if rv, ok := empty["recent_verdicts"].([]any); !ok || len(rv) != 0 {
			t.Fatalf("empty recent_verdicts = %#v, want empty JSON array []", empty["recent_verdicts"])
		}

		// Seed experiments across two projects with distinct verdict classes, statuses, and a retraction.
		code, m := do(t, app, http.MethodPost, "/v1/research/experiments", "acme", "proj-a", IngestRequest{
			Experiments: []Experiment{
				{
					ID: "benchmark:zen-1:gpqa", Kind: "benchmark", Subject: "zen-1", Task: "gpqa",
					Metric: "accuracy", Value: 0.91, N: 198, CostUSD: 12.5, Status: "complete", TS: 1000,
					Meta: json.RawMessage(`{"verdict":"proven"}`),
				},
				{
					ID: "benchmark:zen-1:screen", Kind: "benchmark", Subject: "zen-1", Task: "screen",
					Metric: "accuracy", Value: 0.85, N: 50, CostUSD: 2.0, Status: "complete", TS: 2000,
					Meta: json.RawMessage(`{"verdict":"win","stage":"screening"}`),
				},
				{
					ID: "ab:arm-b:checkout", Kind: "ab", Subject: "arm-b", Task: "checkout",
					Metric: "conversion", Value: 0.11, N: 500, CostUSD: 1.5, Status: "complete", TS: 3000,
					Meta: json.RawMessage(`{"verdict":"refuted"}`),
				},
				{
					ID: "training:zen-2:pretrain", Kind: "training", Subject: "zen-2", Task: "pretrain",
					Metric: "loss", Value: 1.42, N: 100, CostUSD: 5.0, Status: "running", TS: 4000,
				},
				{
					ID: "benchmark:retracted:old", Kind: "benchmark", Subject: "old", Task: "old",
					Metric: "accuracy", Value: 0.5, N: 10, CostUSD: 99.0, Revision: "retracted", TS: 500,
				},
			},
		})
		if code != http.StatusOK {
			t.Fatalf("ingest proj-a = %d %v", code, m)
		}

		code, m = do(t, app, http.MethodPost, "/v1/research/experiments", "acme", "proj-b", IngestRequest{
			Experiments: []Experiment{
				{
					ID: "ab:arm-c:search", Kind: "ab", Subject: "arm-c", Task: "search",
					Metric: "ndcg", Value: 0.77, N: 300, CostUSD: 3.0, Status: "complete", TS: 5000,
					Meta: json.RawMessage(`{"delta":0.04}`),
				},
			},
		})
		if code != http.StatusOK {
			t.Fatalf("ingest proj-b = %d %v", code, m)
		}

		// Seed evidence (2 versions on uri-1, 1 version on uri-2).
		for _, body := range []map[string]any{
			{"uri": "doc://acme/ev-1", "kind": "document", "content": map[string]any{"v": 1}},
			{"uri": "doc://acme/ev-1", "kind": "document", "content": map[string]any{"v": 2}},
			{"uri": "doc://acme/ev-2", "kind": "document", "content": map[string]any{"v": 1}},
		} {
			code, m = do(t, app, http.MethodPost, "/v1/research/evidence", "acme", "proj-a", body)
			if code != http.StatusOK && code != http.StatusCreated {
				t.Fatalf("post evidence = %d %v", code, m)
			}
		}

		// Seed benchmark, study, and two runs (one complete, one partial).
		code, m = do(t, app, http.MethodPost, "/v1/research/benchmarks", "acme", "proj-a", map[string]any{
			"benchmarks": []map[string]any{
				{"id": "gpqa-diamond", "name": "GPQA Diamond", "items": 198},
			},
		})
		if code != http.StatusOK {
			t.Fatalf("post benchmarks = %d %v", code, m)
		}
		code, m = do(t, app, http.MethodPost, "/v1/research/studies", "acme", "proj-a", map[string]any{
			"studies": []map[string]any{
				{"id": "study-1", "title": "Zen-1 Reasoning"},
			},
		})
		if code != http.StatusOK {
			t.Fatalf("post studies = %d %v", code, m)
		}
		code, m = do(t, app, http.MethodPost, serverRuns, "acme", "proj-a", map[string]any{
			"runs": []map[string]any{
				{"id": "run-complete", "benchmark": "gpqa-diamond", "system": "zen-1", "study": "study-1", "questions": 198, "answered": 198, "ended_at": 1700000000},
				{"id": "run-partial", "benchmark": "gpqa-diamond", "system": "zen-2", "study": "study-1", "questions": 198, "answered": 40},
			},
		})
		if code != http.StatusOK {
			t.Fatalf("post runs = %d %v", code, m)
		}

		// Whole-org summary for acme.
		code, sum := do(t, app, http.MethodGet, "/v1/research/summary", "acme", "", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/research/summary = %d %v", code, sum)
		}
		wantInt := func(obj map[string]any, k string, want int) {
			t.Helper()
			got, ok := obj[k].(float64)
			if !ok || int(got) != want {
				t.Errorf("%s = %#v, want %d (payload=%v)", k, obj[k], want, obj)
			}
		}
		wantInt(sum, "projects", 2)
		wantInt(sum, "experiments", 5)
		wantInt(sum, "total_experiments", 5)
		wantInt(sum, "experiments_retained", 6)
		wantInt(sum, "evidence", 2)
		wantInt(sum, "evidence_versions", 3)
		wantInt(sum, "studies", 1)
		wantInt(sum, "runs", 2)
		wantInt(sum, "active_runs", 2) // 1 running experiment + 1 partial run
		wantInt(sum, "benchmarks", 1)
		if got, ok := sum["cost_usd"].(float64); !ok || got != 24.0 {
			t.Errorf("cost_usd = %#v, want 24.0", sum["cost_usd"])
		}

		verdicts, ok := sum["verdicts"].(map[string]any)
		if !ok {
			t.Fatalf("verdicts missing: %#v", sum)
		}
		wantInt(verdicts, "proven", 1)
		wantInt(verdicts, "promising_inconclusive", 2) // screening win + positive delta
		wantInt(verdicts, "refuted", 1)
		wantInt(verdicts, "inconclusive", 1)

		recent, ok := sum["recent_verdicts"].([]any)
		if !ok || len(recent) != 5 {
			t.Fatalf("recent_verdicts len = %d (%#v), want 5", len(recent), sum["recent_verdicts"])
		}
		first := recent[0].(map[string]any)
		if first["id"] != "ab:arm-c:search" || first["verdict"] != "promising_inconclusive" {
			t.Errorf("most recent verdict = %#v, want ab:arm-c:search promising_inconclusive", first)
		}

		// Project-narrowed summary (?project=proj-a).
		code, projA := do(t, app, http.MethodGet, "/v1/research/summary?project=proj-a", "acme", "", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/research/summary?project=proj-a = %d %v", code, projA)
		}
		if projA["project"] != "proj-a" {
			t.Errorf("project echo = %#v, want proj-a", projA["project"])
		}
		wantInt(projA, "total_experiments", 4)
		wantInt(projA, "studies", 1)
		wantInt(projA, "runs", 2)

		// Tenant isolation: another org sees zero records from acme.
		code, other := do(t, app, http.MethodGet, "/v1/research/summary", "beta", "", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/research/summary (beta) = %d %v", code, other)
		}
		wantInt(other, "total_experiments", 0)
		wantInt(other, "evidence", 0)
		wantInt(other, "studies", 0)
		wantInt(other, "runs", 0)
		wantInt(other, "active_runs", 0)
	})
}
