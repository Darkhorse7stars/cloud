package eval

import (
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestEvalRunRefTelemetryAndFiltering(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)

		// Create dataset + item.
		code, _ := do(t, app, http.MethodPost, "/v1/eval/datasets", "acme", map[string]any{"name": "ds-sci"})
		if code != http.StatusCreated {
			t.Fatalf("create dataset: %d", code)
		}
		code, itemResp := do(t, app, http.MethodPost, "/v1/eval/datasets/ds-sci/items", "acme", map[string]any{
			"input": "2+2", "expectedOutput": "4",
		})
		if code != http.StatusCreated {
			t.Fatalf("create item: %d %s", code, itemResp)
		}
		var itemObj struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(itemResp, &itemObj)

		// Run eval with shared RunRef (distinct studyId and benchmarkId).
		code, raw := doAuth(t, app, http.MethodPost, "/v1/eval/runs", "acme", "Bearer k1", map[string]any{
			"dataset": "ds-sci",
			"model":   "zen-1",
			"runName": "eval-run-1",
			"runRef": map[string]any{
				"runId":       "sci-run-100",
				"studyId":     "study-zen-math",
				"benchmarkId": "gsm8k",
				"candidateId": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
		})
		if code != http.StatusOK {
			t.Fatalf("run eval: %d %s", code, raw)
		}

		// List traces filtered by studyId + benchmarkId + runId.
		code, raw = do(t, app, http.MethodGet, "/v1/eval/traces?runId=sci-run-100&studyId=study-zen-math&benchmarkId=gsm8k", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("list traces: %d %s", code, raw)
		}
		var tl traceList
		if err := json.Unmarshal(raw, &tl); err != nil || len(tl.Data) != 1 {
			t.Fatalf("expected 1 trace, got %d (%s)", len(tl.Data), raw)
		}
		tr := tl.Data[0]
		if tr.Ref == nil || tr.Ref.RunID != "sci-run-100" || tr.Ref.StudyID != "study-zen-math" ||
			tr.Ref.BenchmarkID != "gsm8k" || tr.Ref.ItemID != itemObj.ID || tr.Ref.TraceID != tr.ID {
			t.Fatalf("unexpected trace RunRef: %+v (trace id %s, item id %s)", tr.Ref, tr.ID, itemObj.ID)
		}

		// List scores filtered by candidateId.
		code, raw = do(t, app, http.MethodGet, "/v1/eval/scores?candidateId=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("list scores: %d %s", code, raw)
		}
		var sl scoreList
		if err := json.Unmarshal(raw, &sl); err != nil || len(sl.Data) != 1 {
			t.Fatalf("expected 1 score, got %d (%s)", len(sl.Data), raw)
		}
		sc := sl.Data[0]
		if sc.Ref == nil || sc.Ref.RunID != "sci-run-100" || sc.Ref.StudyID != "study-zen-math" ||
			sc.Ref.BenchmarkID != "gsm8k" || sc.Ref.TraceID != tr.ID {
			t.Fatalf("unexpected score RunRef: %+v", sc.Ref)
		}

		// Direct score submission with RunRef persists and filters cleanly.
		code, raw = do(t, app, http.MethodPost, "/v1/eval/scores", "acme", map[string]any{
			"name":    "human-check",
			"value":   1.0,
			"traceId": tr.ID,
			"runRef": map[string]any{
				"runId":       "sci-run-101",
				"studyId":     "study-zen-math",
				"benchmarkId": "gpqa_diamond",
				"itemId":      "item-9",
			},
		})
		if code != http.StatusCreated {
			t.Fatalf("create score with RunRef: %d %s", code, raw)
		}
		code, raw = do(t, app, http.MethodGet, "/v1/eval/scores?benchmarkId=gpqa_diamond", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("filter scores by benchmarkId: %d %s", code, raw)
		}
		var sl2 scoreList
		if err := json.Unmarshal(raw, &sl2); err != nil || len(sl2.Data) != 1 || sl2.Data[0].Ref.RunID != "sci-run-101" {
			t.Fatalf("unexpected filtered scores: %+v", sl2)
		}

		// Tenant isolation holds on RunRef filters.
		code, raw = do(t, app, http.MethodGet, "/v1/eval/traces?runId=sci-run-100", "globex", nil)
		if code != http.StatusOK {
			t.Fatalf("cross-tenant traces: %d %s", code, raw)
		}
		var tlOther traceList
		_ = json.Unmarshal(raw, &tlOther)
		if len(tlOther.Data) != 0 {
			t.Fatalf("cross-tenant leak: %+v", tlOther.Data)
		}
	})
}
