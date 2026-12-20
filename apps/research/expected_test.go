package research

import (
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestRunRejectsConflatedBenchmarkAndStudy(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)

		code, out := asWith(t, app, "harness", "POST", "/v1/research/runs", runBatch{
			Runs: []Run{{
				ID:        "bad-conflated-run",
				Benchmark: "study-alpha",
				Study:     "study-alpha",
				System:    "zen-1",
			}},
		}, inProject)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("conflated benchmark==study: got %d %v, want 422", code, out)
		}

		// Distinct identities are accepted.
		code, out = asWith(t, app, "harness", "POST", "/v1/research/runs", runBatch{
			Runs: []Run{{
				ID:        "good-distinct-run",
				Benchmark: "gpqa-diamond",
				Study:     "study-alpha",
				System:    "zen-1",
			}},
		}, inProject)
		if code != http.StatusOK {
			t.Fatalf("distinct benchmark/study: got %d %v, want 200", code, out)
		}
	})
}

func TestPromotionGateReconcilesExpectedRuns(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)

		seedFixtureEvidence(t, app)
		s, base, _ := improvementFixture()
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/studies", studyBatch{Studies: []Study{s}}, inProject); code != http.StatusOK {
			t.Fatalf("study: %d %v", code, out)
		}
		fileRuns(t, app, base)

		id := propose(t, app, "app", "a-exp")
		qualify(t, app, "agent", id)

		// Pre-register two expected runs BEFORE execution starts.
		code, out := asWith(t, app, "harness", "POST", "/v1/research/expected-runs", expectedRunBatch{
			ExpectedRuns: []ExpectedRun{
				{RunID: "exp-run-1", Study: s.ID, Benchmark: "held-out", Candidate: id},
				{RunID: "exp-run-2", Study: s.ID, Benchmark: "held-out", Candidate: id},
			},
		}, inProject)
		if code != http.StatusOK {
			t.Fatalf("register expected runs: %d %v", code, out)
		}

		// File ONLY exp-run-1 (improved); omit exp-run-2.
		fileRuns(t, app, runOf("exp-run-1", "a-exp", 78, 92))

		// Listing expected runs surfaces exp-run-1 complete and exp-run-2 missing.
		code, listed := asWith(t, app, "key", "GET", "/v1/research/expected-runs?candidate="+id, nil, inProject)
		if code != http.StatusOK {
			t.Fatalf("list expected runs: %d %v", code, listed)
		}
		if listed["complete"].(float64) != 1 || listed["missing"].(float64) != 1 || listed["unresolved"].(float64) != 1 {
			t.Fatalf("expected reconciliation counts (1 complete, 1 missing, 1 unresolved), got %v", listed)
		}

		// Promotion MUST fail closed with 409 missing_expected_run.
		code, prom := promote(t, app, "person", id)
		if code != http.StatusConflict || prom["code"] != "missing_expected_run" {
			t.Fatalf("promote with missing expected run: got %d %v, want 409 missing_expected_run", code, prom)
		}

		// Adversarial attempt: file exp-run-2 with candidate left EMPTY to try hiding it.
		untagged := runOf("exp-run-2", "a-exp", 50, 150)
		untagged.Candidate = ""
		fileRuns(t, app, untagged)

		// Gate STILL refuses because exp-run-2 is reconciled as untagged!
		code, prom = promote(t, app, "person", id)
		if code != http.StatusConflict || prom["code"] != "missing_expected_run" {
			t.Fatalf("promote with untagged expected run: got %d %v, want 409 missing_expected_run", code, prom)
		}

		// Now file exp-run-2 properly tagged and improved as an independent replicator.
		exp2 := runOf("exp-run-2", "a-exp", 76, 94)
		exp2.ReplicatedFrom = "exp-run-1"
		if code, out := asWith(t, app, "replicator", "POST", "/v1/research/runs", runBatch{Runs: prepared(t, app, []Run{exp2})}, inProject); code != http.StatusOK {
			t.Fatalf("replicator exp-run-2: %d %v", code, out)
		}

		// Reconciliation now shows 2 complete, 0 missing, 0 unresolved.
		code, listed = asWith(t, app, "key", "GET", "/v1/research/expected-runs?candidate="+id, nil, inProject)
		if code != http.StatusOK {
			t.Fatalf("list expected runs after completion: %d %v", code, listed)
		}
		if listed["complete"].(float64) != 2 || listed["unresolved"].(float64) != 0 {
			t.Fatalf("expected 2 complete / 0 unresolved, got %v", listed)
		}

		// Promotion now succeeds.
		code, prom = promote(t, app, "person", id)
		if code != http.StatusOK || prom["status"] != "promoted" {
			t.Fatalf("promote after full expected-run reconciliation: got %d %v, want 200 promoted", code, prom)
		}
	})
}
