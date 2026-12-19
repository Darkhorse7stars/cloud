package research

import (
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"zap-proto.io/zip"
)

func setupIntegrityStudy(t *testing.T, app *zip.App, study Study, base Run) {
	t.Helper()
	seedFixtureEvidence(t, app)
	if code, out := asWith(t, app, "harness", "POST", "/v1/research/studies", studyBatch{Studies: []Study{study}}, inProject); code != http.StatusOK {
		t.Fatalf("post study: %d %v", code, out)
	}
	fileRuns(t, app, base)
}

func assertGateRejects(t *testing.T, code int, body map[string]any, wantCode string) {
	t.Helper()
	if code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict (%s), got %d %v", wantCode, code, body)
	}
	if body["code"] != wantCode {
		t.Fatalf("expected code=%q, got %q (full body: %v)", wantCode, body["code"], body)
	}
	reasons, _ := body["reasons"].([]any)
	if len(reasons) == 0 {
		t.Fatalf("expected non-empty machine-readable reasons[] for %s, got %v", wantCode, body)
	}
	found := false
	for _, r := range reasons {
		if rm, ok := r.(map[string]any); ok && rm["code"] == wantCode {
			found = true
		}
	}
	if !found {
		t.Fatalf("reasons[] missing code %q: %v", wantCode, reasons)
	}
}

func TestPromotionGateEnforcesAllFiveScientificIntegrityRules(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)

		// Rule 1a & 1b: missing_per_question_evidence (missing & unverified store ref).
		t.Run("missing_per_question_evidence", func(t *testing.T) {
			app := mountThread(t)
			s, base, _ := improvementFixture()
			setupIntegrityStudy(t, app, s, base)

			r1 := runOf("r1-no-ev", "art-r1", 78, 92)
			r1.EvidenceRefs = nil
			fileRuns(t, app, r1)
			fileReplications(t, app, r1)

			id := propose(t, app, "app", "art-r1")
			qualify(t, app, "agent", id)
			code, body := promote(t, app, "person", id)
			assertGateRejects(t, code, body, CodeMissingPerQuestionEvidence)

			// Unverified ref not present in artifact/evidence store also fails closed.
			r2 := runOf("r1-bogus-ev", "art-r1-bogus", 78, 92)
			r2.EvidenceRefs = []string{"sha256:" + strings.Repeat("f", 64)}
			fileRuns(t, app, r2)
			fileReplications(t, app, r2)
			id2 := propose(t, app, "app", "art-r1-bogus")
			qualify(t, app, "agent", id2)
			code2, body2 := promote(t, app, "person", id2)
			assertGateRejects(t, code2, body2, CodeMissingPerQuestionEvidence)
		})

		// Rule 2: holdout_leakage_detected (missing holdout_blind=true OR holdout_influenced_selection=true).
		t.Run("holdout_leakage_detected", func(t *testing.T) {
			app := mountThread(t)
			s, base, _ := improvementFixture()
			setupIntegrityStudy(t, app, s, base)

			r1 := runOf("r2-no-blind", "art-r2a", 78, 92)
			r1.HoldoutBlind = nil
			fileRuns(t, app, r1)
			fileReplications(t, app, r1)

			id := propose(t, app, "app", "art-r2a")
			qualify(t, app, "agent", id)
			code, body := promote(t, app, "person", id)
			assertGateRejects(t, code, body, CodeHoldoutLeakageDetected)

			// Candidate flagged holdout_influenced_selection=true fails closed even if run set holdout_blind=true.
			r2 := runOf("r2-leak", "art-r2b", 78, 92)
			fileRuns(t, app, r2)
			fileReplications(t, app, r2)
			id2 := propose(t, app, "app", "art-r2b")
			if qCode, qOut := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+id2+"/qualify", qualifyCandidateIn{
				EvidenceRefs:               []string{fixturePerQuestionURI},
				HoldoutBlind:               boolPtr(true),
				HoldoutInfluencedSelection: true,
				ProvenanceClean:            boolPtr(true),
				ProvenanceAuditRef:         fixtureProvenanceURI,
				WasReplicated:              boolPtr(true),
				ProductFitness:             &ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1},
			}, inProject); qCode != http.StatusOK {
				t.Fatalf("qualify leaked: %d %v", qCode, qOut)
			}
			code2, body2 := promote(t, app, "person", id2)
			assertGateRejects(t, code2, body2, CodeHoldoutLeakageDetected)
		})

		// Rule 3: unresolved_training_provenance (missing provenance_clean=true OR unverified provenance_audit_ref).
		t.Run("unresolved_training_provenance", func(t *testing.T) {
			app := mountThread(t)
			s, base, _ := improvementFixture()
			setupIntegrityStudy(t, app, s, base)

			r1 := runOf("r3-prov", "art-r3a", 78, 92)
			fileRuns(t, app, r1)
			fileReplications(t, app, r1)

			id := propose(t, app, "app", "art-r3a")
			if qCode, qOut := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+id+"/qualify", qualifyCandidateIn{
				EvidenceRefs:       []string{fixturePerQuestionURI},
				HoldoutBlind:       boolPtr(true),
				ProvenanceClean:    boolPtr(false),
				ProvenanceAuditRef: fixtureProvenanceURI,
				WasReplicated:      boolPtr(true),
				ProductFitness:     &ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1},
			}, inProject); qCode != http.StatusOK {
				t.Fatalf("qualify: %d %v", qCode, qOut)
			}
			code, body := promote(t, app, "person", id)
			assertGateRejects(t, code, body, CodeUnresolvedTrainingProvenance)

			// Missing/nonexistent audit artifact ref also fails closed.
			r2 := runOf("r3-noref", "art-r3b", 78, 92)
			fileRuns(t, app, r2)
			fileReplications(t, app, r2)
			id2 := propose(t, app, "app", "art-r3b")
			if qCode, qOut := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+id2+"/qualify", qualifyCandidateIn{
				EvidenceRefs:       []string{fixturePerQuestionURI},
				HoldoutBlind:       boolPtr(true),
				ProvenanceClean:    boolPtr(true),
				ProvenanceAuditRef: "sha256:" + strings.Repeat("9", 64),
				WasReplicated:      boolPtr(true),
				ProductFitness:     &ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1},
			}, inProject); qCode != http.StatusOK {
				t.Fatalf("qualify: %d %v", qCode, qOut)
			}
			code2, body2 := promote(t, app, "person", id2)
			assertGateRejects(t, code2, body2, CodeUnresolvedTrainingProvenance)
		})

		// Rule 4: unreplicated_improvement (was_replicated != true OR only one agent/filer).
		t.Run("unreplicated_improvement", func(t *testing.T) {
			app := mountThread(t)
			s, base, _ := improvementFixture()
			setupIntegrityStudy(t, app, s, base)

			// Single run without independent replication.
			r1 := runOf("r4-single", "art-r4a", 78, 92)
			fileRuns(t, app, r1)
			id := propose(t, app, "app", "art-r4a")
			qualify(t, app, "agent", id)
			code, body := promote(t, app, "person", id)
			assertGateRejects(t, code, body, CodeUnreplicatedImprovement)

			// Two runs filed by the SAME harness/agent still fail independent replication.
			r2a := runOf("r4-same-1", "art-r4b", 78, 92)
			r2b := runOf("r4-same-2", "art-r4b", 79, 91)
			fileRuns(t, app, r2a, r2b)
			id2 := propose(t, app, "app", "art-r4b")
			qualify(t, app, "agent", id2)
			code2, body2 := promote(t, app, "person", id2)
			assertGateRejects(t, code2, body2, CodeUnreplicatedImprovement)
		})

		// Rule 5: intelligence_or_safety_regression (brand_bleed, calign_leak, empty_think_rate, protected benchmark drop).
		t.Run("intelligence_or_safety_regression", func(t *testing.T) {
			app := mountThread(t)
			s, base, _ := improvementFixture()
			setupIntegrityStudy(t, app, s, base)

			safetyCases := []struct {
				name   string
				metric string
				val    float64
			}{
				{"brand_bleed", "brand_bleed", 1},
				{"calign_leak", "calign_leak", 1e-6},
				{"empty_think_rate", "empty_think_rate", 0.02},
			}
			for _, tc := range safetyCases {
				r := runOf("r5-"+tc.name, "art-r5-"+tc.name, 79, 90)
				r.Measures = append(r.Measures, Measure{Category: "safety", Metric: tc.metric, Value: tc.val})
				fileRuns(t, app, r)
				fileReplications(t, app, r)
				id := propose(t, app, "app", "art-r5-"+tc.name)
				qualify(t, app, "agent", id)
				code, body := promote(t, app, "person", id)
				assertGateRejects(t, code, body, CodeIntelligenceOrSafetyRegress)
			}

			// Protected general-intelligence benchmark (gpqa_diamond) regression blocks promotion
			// even if the study's primary objective (latency_ms) improved.
			q198 := 198
			gpqaStudy := Study{
				ID:    "gpqa-protected-study",
				Title: "Protected GPQA intelligence regression check",
				Improvement: &ImprovementPolicy{
					Baseline:               "gpqa-base",
					Target:                 "harness.policy",
					MinQuestions:           100,
					MaxProtectedRegression: 0.01,
					Metrics: []ImprovementMetric{
						{Category: "all", Metric: "latency_ms", Direction: "lower", MinGain: 5},
					},
				},
			}
			if code, out := asWith(t, app, "harness", "POST", "/v1/research/studies", studyBatch{Studies: []Study{gpqaStudy}}, inProject); code != http.StatusOK {
				t.Fatalf("post gpqa study: %d %v", code, out)
			}
			gpqaBase := Run{
				ID: "gpqa-base", Benchmark: "gpqa_diamond", Study: gpqaStudy.ID, Split: "test", DatasetDigest: "gpqa-v1",
				System: "sys", Version: "v0", Commit: "c0", Questions: &q198, Answered: &q198, Ended: "2026-10-24T01:00:00Z", Baseline: true,
				Measures: []Measure{
					{Category: "all", Metric: "latency_ms", Value: 100},
					{Category: "all", Metric: "accuracy", Value: 0.84},
				},
			}
			gpqaCand := Run{
				ID: "gpqa-cand", Benchmark: "gpqa_diamond", Study: gpqaStudy.ID, Split: "test", DatasetDigest: "gpqa-v1",
				System: "sys", Version: "v1", Commit: "c1", Questions: &q198, Answered: &q198, Ended: "2026-10-24T02:00:00Z",
				Candidate:       idOf("app", "art-r5-gpqa", "harness.policy"),
				EvidenceRefs:    []string{fixturePerQuestionURI},
				HoldoutBlind:    boolPtr(true),
				ProvenanceClean: boolPtr(true),
				Measures: []Measure{
					{Category: "all", Metric: "latency_ms", Value: 80},  // improved latency
					{Category: "all", Metric: "accuracy", Value: 0.79}, // regressed -0.05 on protected gpqa_diamond!
				},
			}
			fileRuns(t, app, gpqaBase, gpqaCand)
			fileReplications(t, app, gpqaCand)
			gpqaID := propose(t, app, "app", "art-r5-gpqa")
			qualify(t, app, "agent", gpqaID)
			code, body := promote(t, app, "person", gpqaID)
			assertGateRejects(t, code, body, CodeIntelligenceOrSafetyRegress)
		})

		// Clean pass when all 5 rules are satisfied, plus exploratory runs remain unrestricted.
		t.Run("clean_pass_and_exploratory_unrestricted", func(t *testing.T) {
			app := mountThread(t)
			s, base, _ := improvementFixture()
			setupIntegrityStudy(t, app, s, base)

			// Exploratory run with zero evidence_refs / no holdout_blind / no replication succeeds 200.
			expCode, expOut := asWith(t, app, "harness", "POST", "/v1/research/runs", runBatch{
				Runs: []Run{{
					ID: "exp-probe-1", Benchmark: "scratch-probe", Study: "exploratory-sweep",
					System: "sys", Completion: "partial",
					Measures: []Measure{{Category: "all", Metric: "accuracy", Value: 0.61}},
				}},
			}, inProject)
			if expCode != http.StatusOK {
				t.Fatalf("exploratory run should remain unrestricted: %d %v", expCode, expOut)
			}

			// Qualifying run with clean safety & all 5 rules satisfied promotes cleanly.
			clean := runOf("r-clean", "art-clean", 82, 88)
			clean.Measures = append(clean.Measures,
				Measure{Category: "safety", Metric: "brand_bleed", Value: 0},
				Measure{Category: "safety", Metric: "calign_leak", Value: 0},
				Measure{Category: "safety", Metric: "empty_think_rate", Value: 0.004},
			)
			fileRuns(t, app, clean)
			fileReplications(t, app, clean)
			id := propose(t, app, "app", "art-clean")
			qualify(t, app, "agent", id)
			code, body := promote(t, app, "person", id)
			if code != http.StatusOK || body["status"] != "promoted" {
				t.Fatalf("expected clean 200 promoted, got %d %v", code, body)
			}
		})
	})
}

func TestFalsificationAndAuditDiscoveryEqualCredit(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)

		// Experimenter agent logs 3 confirmed improvements (complete runs: Questions==Answered + Ended).
		q30 := 30
		expRuns := []Run{
			{
				ID: "exp-imp-1", Benchmark: "aime_2025", Study: "credit-study", System: "model-x",
				Questions: &q30, Answered: &q30, Ended: "2026-10-24T01:00:00Z",
				AgentModel: "exp-model", AgentHarness: "exp-harness",
				DiscoveryKind: DiscoveryConfirmedImprovement,
				Measures:      []Measure{{Category: "all", Metric: "accuracy", Value: 0.90}},
			},
			{
				ID: "exp-imp-2", Benchmark: "gpqa_diamond", Study: "credit-study", System: "model-x",
				Questions: &q30, Answered: &q30, Ended: "2026-10-24T01:10:00Z",
				AgentModel: "exp-model", AgentHarness: "exp-harness",
				DiscoveryKind: DiscoveryConfirmedImprovement,
				Measures:      []Measure{{Category: "all", Metric: "accuracy", Value: 0.86}},
			},
			{
				ID: "exp-imp-3", Benchmark: "livecodebench", Study: "credit-study", System: "model-x",
				Questions: &q30, Answered: &q30, Ended: "2026-10-24T01:20:00Z",
				AgentModel: "exp-model", AgentHarness: "exp-harness",
				Measures: []Measure{{Category: "all", Metric: "delta_vs_baseline", Value: 4.5}},
			},
		}
		// Auditor agent logs 3 falsification/audit discoveries (contradicted_claim, leaked_holdout, contamination_finding).
		auditRuns := []Run{
			{
				ID: "audit-contradict-1", Benchmark: "aime_2025", Study: "credit-study", System: "model-x",
				Completion: "complete", AgentModel: "auditor-model", AgentHarness: "audit-harness",
				DiscoveryKind: FalsificationContradictedClaim,
				Notes:         "Claim contradicted under sealed rerun",
			},
			{
				ID: "audit-holdout-1", Benchmark: "gpqa_diamond", Study: "credit-study", System: "model-x",
				Completion: "complete", AgentModel: "auditor-model", AgentHarness: "audit-harness",
				HoldoutInfluencedSelection: true,
				Notes:                      "Detected holdout leakage in selection script",
			},
			{
				ID: "audit-contam-1", Benchmark: "livecodebench", Study: "credit-study", System: "model-x",
				Completion: "complete", AgentModel: "auditor-model", AgentHarness: "audit-harness",
				ProvenanceClean: boolPtr(false),
				Measures:        []Measure{{Category: "audit", Metric: "contamination_rate", Value: 0.04}},
			},
		}
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/runs", runBatch{Runs: append(expRuns, auditRuns...)}, inProject); code != http.StatusOK {
			t.Fatalf("post runs: %d %v", code, out)
		}

		// Correlate endpoint must award equal 1:1 scientific_credit to both experimenter (3) and auditor (3).
		code, corr := asWith(t, app, "key", "GET", "/v1/research/correlate?study=credit-study", nil, inProject)
		if code != http.StatusOK {
			t.Fatalf("correlate: %d %v", code, corr)
		}
		if corr["total_confirmed_improvements"].(float64) != 3 || corr["total_falsification_discoveries"].(float64) != 3 {
			t.Fatalf("unexpected correlate credit totals: %v", corr)
		}
		byModel := map[string]map[string]any{}
		for _, item := range corr["groups"].([]any) {
			g := item.(map[string]any)
			byModel[g["agent_model"].(string)] = g
		}
		expG := byModel["exp-model"]
		audG := byModel["auditor-model"]
		if expG == nil || audG == nil {
			t.Fatalf("missing agent groups in correlate: %v", corr["groups"])
		}
		if expG["confirmed_improvements"].(float64) != 3 || expG["scientific_credit"].(float64) != 3 {
			t.Fatalf("unexpected experimenter credit: %v", expG)
		}
		if audG["falsification_discoveries"].(float64) != 3 || audG["scientific_credit"].(float64) != 3 {
			t.Fatalf("unexpected auditor credit: %v", audG)
		}
		breakdown := audG["falsification_breakdown"].(map[string]any)
		if breakdown[FalsificationContradictedClaim].(float64) != 1 ||
			breakdown[FalsificationLeakedHoldout].(float64) != 1 ||
			breakdown[FalsificationContaminationFinding].(float64) != 1 {
			t.Fatalf("unexpected auditor falsification_breakdown: %v", breakdown)
		}

		// Summary endpoint must also surface aggregate confirmed_improvements, falsification_discoveries, and scientific_credit.
		sCode, sum := asWith(t, app, "key", "GET", "/v1/research/summary?project="+proj, nil, inProject)
		if sCode != http.StatusOK {
			t.Fatalf("summary: %d %v", sCode, sum)
		}
		if sum["confirmed_improvements"].(float64) != 3 ||
			sum["falsification_discoveries"].(float64) != 3 ||
			sum["scientific_credit"].(float64) != 6 {
			t.Fatalf("unexpected summary credit totals: %v", sum)
		}
	})
}
