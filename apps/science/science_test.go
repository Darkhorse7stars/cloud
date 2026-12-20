package science

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/spec"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func mountScience(t *testing.T) *zip.App {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("science.Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })
	return app
}

func do(t *testing.T, app *zip.App, method, path, org, project string, body any) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "u-"+org)
	}
	if project != "" {
		req.Header.Set("X-Project-Id", project)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m
}

func TestScienceTopologyAndDefaultPrograms(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountScience(t)

		// Health and topology work without org credentials.
		code, h := do(t, app, http.MethodGet, "/v1/science/health", "", "", nil)
		if code != http.StatusOK || h["ok"] != true || h["subsystem"] != "science" {
			t.Fatalf("health: %d %v", code, h)
		}

		code, topo := do(t, app, http.MethodGet, "/v1/science/topology", "", "", nil)
		if code != http.StatusOK {
			t.Fatalf("topology: %d %v", code, topo)
		}
		if topo["duplicateEvidenceStore"] != false {
			t.Fatalf("expected duplicateEvidenceStore=false, got %v", topo["duplicateEvidenceStore"])
		}
		opsList := topo["operations"].([]any)
		if len(opsList) != 9 {
			t.Fatalf("expected 9 composable operations, got %d", len(opsList))
		}
		surfs := topo["surfaces"].([]any)
		if len(surfs) != 8 {
			t.Fatalf("expected 8 composed Hanzo API surfaces, got %d", len(surfs))
		}

		// Unauthenticated program read fails closed (401).
		if code, _ := do(t, app, http.MethodGet, "/v1/science/programs", "", "", nil); code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated programs = %d, want 401", code)
		}

		// Authenticated caller receives all 9 canonical Hanzo Science programs (including recursive-si-v1).
		code, pl := do(t, app, http.MethodGet, "/v1/science/programs", "acme", "", nil)
		if code != http.StatusOK || pl["total"].(float64) != 9 {
			t.Fatalf("default programs: %d %v", code, pl)
		}

		// Register custom budget/policy on Zen program.
		code, saved := do(t, app, http.MethodPost, "/v1/science/programs", "acme", "", map[string]any{
			"id":               "zen",
			"name":             "Zen 5 Research Program",
			"owner":            "zach@hanzo.ai",
			"charter":          "Next-gen reasoning and coding models",
			"computeBudgetUsd": 500000,
			"computeSpentUsd":  12500,
		})
		if code != http.StatusCreated || saved["owner"] != "zach@hanzo.ai" || saved["builtIn"] != false {
			t.Fatalf("put program: %d %v", code, saved)
		}

		// Tenant isolation: globex still sees built-in Zen, never acme's custom override.
		code, other := do(t, app, http.MethodGet, "/v1/science/programs/zen", "globex", "", nil)
		if code != http.StatusOK || other["builtIn"] != true || other["owner"] != "zen-research" {
			t.Fatalf("globex program leaked acme override: %d %v", code, other)
		}
	})
}

func TestScienceEpistemicModesAndConfirmatoryGuards(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountScience(t)

		// 1. Create an exploratory study.
		code, expStudy := do(t, app, http.MethodPost, "/v1/science/studies", "acme", "", map[string]any{
			"id":        "exp-routing-probe",
			"programId": "enso",
			"title":     "Exploratory router temperature sweep",
			"question":  "Does lower temperature help routing stability?",
			"mode":      "exploratory",
		})
		if code != http.StatusCreated || expStudy["mode"] != "exploratory" {
			t.Fatalf("create exploratory study: %d %v", code, expStudy)
		}

		// 2. Exploratory study CANNOT silently become confirmatory (409 epistemic_mode_locked).
		code, locked := do(t, app, http.MethodPost, "/v1/science/studies", "acme", "", map[string]any{
			"id":        "exp-routing-probe",
			"programId": "enso",
			"title":     "Exploratory router temperature sweep",
			"question":  "Does lower temperature help routing stability?",
			"mode":      "confirmatory",
		})
		if code != http.StatusConflict || locked["code"] != "epistemic_mode_locked" {
			t.Fatalf("mutating exploratory->confirmatory: got %d %v, want 409 epistemic_mode_locked", code, locked)
		}

		// 3. Confirmatory publish on an exploratory study is REFUSED (409 exploratory_cannot_confirm).
		code, refused := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
			"kind":              "publish",
			"surface":           "/v1/research",
			"confirmatoryClaim": true,
			"runRef": map[string]any{
				"runId":       "run-exp-1",
				"studyId":     "exp-routing-probe",
				"benchmarkId": "gpqa_diamond",
			},
		})
		if code != http.StatusConflict || refused["code"] != "exploratory_cannot_confirm" {
			t.Fatalf("confirmatory publish on exploratory study: got %d %v, want 409 exploratory_cannot_confirm", code, refused)
		}

		// 4. Register a NEW pre-registered confirmatory study linked via parentStudyId.
		// Conflating study id and benchmark id in expectedRuns is rejected (422).
		code, bad := do(t, app, http.MethodPost, "/v1/science/studies", "acme", "", map[string]any{
			"id":            "conf-routing-v2",
			"programId":     "enso",
			"title":         "Confirmatory router evaluation",
			"question":      "Router v2 beats baseline on GPQA-Diamond and LiveCodeBench without latency regression",
			"mode":          "confirmatory",
			"parentStudyId": "exp-routing-probe",
			"expectedRuns": []map[string]any{
				{"runId": "run-conf-1", "benchmarkId": "conf-routing-v2"},
			},
		})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("conflated study/benchmark in planned run: got %d %v, want 422", code, bad)
		}

		candID := "sha256:" + strings.Repeat("b", 64)
		code, confStudy := do(t, app, http.MethodPost, "/v1/science/studies", "acme", "", map[string]any{
			"id":            "conf-routing-v2",
			"programId":     "enso",
			"title":         "Confirmatory router evaluation",
			"question":      "Router v2 beats baseline on GPQA-Diamond and LiveCodeBench without latency regression",
			"mode":          "confirmatory",
			"parentStudyId": "exp-routing-probe",
			"expectedRuns": []map[string]any{
				{"runId": "run-conf-gpqa", "benchmarkId": "gpqa_diamond", "candidateId": candID},
				{"runId": "run-conf-lcb", "benchmarkId": "livecodebench", "candidateId": candID},
			},
		})
		if code != http.StatusCreated || confStudy["preregistrationHash"] == "" {
			t.Fatalf("create confirmatory study: %d %v", code, confStudy)
		}

		// 5. Record a FAILED attempt and a PARTIAL attempt on run-conf-gpqa — both MUST be preserved!
		for _, op := range []map[string]any{
			{
				"kind": "design", "surface": "/v1/research", "status": "complete",
				"upstreamRef": "/v1/research/studies?id=conf-routing-v2",
				"runRef":      map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID},
			},
			{
				"kind": "execute", "surface": "/v1/benchmark", "status": "failed",
				"summary": "GPU OOM on batch 4",
				"runRef":  map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID},
			},
			{
				"kind": "execute", "surface": "/v1/eval", "status": "partial",
				"summary": "timed out at 120/198 items",
				"runRef":  map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID, "itemId": "q120", "traceId": "tr-120"},
			},
		} {
			code, out := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", op)
			if code != http.StatusCreated {
				t.Fatalf("record op %v: %d %v", op["kind"], code, out)
			}
		}

		// 6. Confirmatory publish MUST fail closed while run-conf-gpqa is partial and run-conf-lcb is missing!
		code, inc := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
			"kind":              "publish",
			"surface":           "/v1/research",
			"confirmatoryClaim": true,
			"runRef":            map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID},
		})
		if code != http.StatusConflict || inc["code"] != "incomplete_study_evidence" {
			t.Fatalf("publish before expected runs complete: got %d %v, want 409 incomplete_study_evidence", code, inc)
		}

		// 7. Complete all stages across run-conf-gpqa and run-conf-lcb.
		for _, op := range []map[string]any{
			{"kind": "observe", "surface": "/v1/o11y", "status": "complete", "runRef": map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID, "traceId": "tr-198"}},
			{"kind": "score", "surface": "/v1/eval", "status": "complete", "runRef": map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID, "itemId": "q198", "traceId": "tr-198"}},
			{"kind": "aggregate", "surface": "/v1/analytics", "status": "complete", "runRef": map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID}},
			{"kind": "compare", "surface": "/v1/benchmark", "status": "complete", "runRef": map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID}},
			{"kind": "infer", "surface": "/v1/experiment", "status": "complete", "runRef": map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID}},
			{"kind": "execute", "surface": "/v1/benchmark", "status": "complete", "runRef": map[string]any{"runId": "run-conf-lcb", "studyId": "conf-routing-v2", "benchmarkId": "livecodebench", "candidateId": candID}},
		} {
			code, out := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", op)
			if code != http.StatusCreated {
				t.Fatalf("record completion op %v: %d %v", op["kind"], code, out)
			}
		}

		// 8. Reconcile study: readyForConfirmatory=true, AND failedOrPartial==2 preserved visibly!
		code, rec := do(t, app, http.MethodGet, "/v1/science/studies/conf-routing-v2/reconcile", "acme", "", nil)
		if code != http.StatusOK || rec["readyForConfirmatory"] != true || rec["complete"].(float64) != 2 || rec["failedOrPartial"].(float64) != 2 {
			t.Fatalf("reconcile study: %d %v", code, rec)
		}

		// 9. A confirmatory claim cannot vouch for itself: the checked facts are derived
		// from the /v1/research ledger, so a write that sends them true is refused, and
		// one that sends none fails the gate closed.
		vouched := map[string]any{
			"evidence_refs":        []string{"sha256:" + strings.Repeat("c", 64)},
			"holdout_blind":        true,
			"provenance_clean":     true,
			"provenance_audit_ref": "sha256:" + strings.Repeat("d", 64),
			"was_replicated":       true,
			"safety_metrics":       map[string]float64{"brand_bleed": 0, "calign_leak": 0, "empty_think_rate": 0.002},
			"protected_deltas":     map[string]float64{"gpqa_diamond": 0.04, "mmlu": 0.01},
		}
		unvouched := map[string]any{
			"evidence_refs":        vouched["evidence_refs"],
			"provenance_audit_ref": vouched["provenance_audit_ref"],
			"safety_metrics":       vouched["safety_metrics"],
			"protected_deltas":     vouched["protected_deltas"],
		}
		runRef := map[string]any{"runId": "run-conf-gpqa", "studyId": "conf-routing-v2", "benchmarkId": "gpqa_diamond", "candidateId": candID}
		for _, kind := range []string{"review", "publish"} {
			code, out := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
				"kind": kind, "surface": "/v1/research", "confirmatoryClaim": true, "integrity": vouched, "runRef": runRef,
			})
			if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["detail"]), "holdout_blind, provenance_clean, was_replicated") {
				t.Fatalf("confirmatory %s vouching for itself: %d %v, want 422 naming the fields", kind, code, out)
			}
			code, out = do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
				"kind": kind, "surface": "/v1/research", "confirmatoryClaim": true, "integrity": unvouched, "runRef": runRef,
			})
			if code != http.StatusConflict || out["code"] != GateHoldoutLeakageDetected {
				t.Fatalf("confirmatory %s with nothing derived: %d %v, want 409 %s", kind, code, out, GateHoldoutLeakageDetected)
			}
			// The same stage, claiming nothing confirmatory, is recorded.
			if code, out := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
				"kind": kind, "surface": "/v1/research", "runRef": runRef,
			}); code != http.StatusCreated {
				t.Fatalf("%s without a confirmatory claim: %d %v", kind, code, out)
			}
		}

		// 10. Run lineage spans all 9 composable stages while preserving failed & partial history.
		code, lin := do(t, app, http.MethodGet, "/v1/science/runs/run-conf-gpqa", "acme", "", nil)
		if code != http.StatusOK {
			t.Fatalf("run lineage: %d %v", code, lin)
		}
		if lin["hasFailedOrPartial"] != true {
			t.Fatalf("expected hasFailedOrPartial=true to preserve failure history: %v", lin)
		}
		if len(lin["stagesCovered"].([]any)) != 9 {
			t.Fatalf("expected all 9 stages covered, got %v", lin["stagesCovered"])
		}
		if len(lin["studyIds"].([]any)) != 1 || len(lin["benchmarkIds"].([]any)) != 1 || len(lin["traceIds"].([]any)) != 2 {
			t.Fatalf("unexpected lineage identities: %v", lin)
		}
	})
}

func TestEveryScienceRouteIsTypedAndDescribed(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountScience(t)
		doc, err := spec.Of(app, spec.Info{Title: "science", Version: "v1"})
		if err != nil {
			t.Fatalf("spec.Of: %v", err)
		}
		if doc.Components == nil || len(doc.Components.Schemas) == 0 {
			t.Fatal("science publishes no schemas")
		}
		bare, err := spec.Bare(doc)
		if err != nil {
			t.Fatalf("spec.Bare: %v", err)
		}
		if len(bare) > 0 {
			t.Errorf("%d bare schema fields: %s", len(bare), strings.Join(bare, ", "))
		}
	})
}

func TestScienceAgentProvenanceAndIdempotentExpectedRuns(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountScience(t)

		// Identical duplicate planned run in expectedRuns is deduplicated idempotently.
		code, st := do(t, app, http.MethodPost, "/v1/science/studies", "hanzo", "", map[string]any{
			"id":        "arena-q4-study",
			"programId": "hanzo-agents",
			"title":     "Cross-Agent Arena Q4",
			"question":  "Compare agent_model x agent_harness on swe_bench_verified",
			"mode":      "confirmatory",
			"expectedRuns": []map[string]any{
				{"runId": "run-astra-1", "benchmarkId": "swe_bench_verified", "agentModel": "gpt6.3-astra", "agentHarness": "codex", "experimentGroup": "arena-q4"},
				{"runId": "run-astra-1", "benchmarkId": "swe_bench_verified", "agentModel": "gpt6.3-astra", "agentHarness": "codex", "experimentGroup": "arena-q4"},
				{"runId": "run-fable-1", "benchmarkId": "swe_bench_verified", "agentModel": "fable-5.2", "agentHarness": "claude-code", "experimentGroup": "arena-q4"},
			},
		})
		if code != http.StatusCreated || len(st["expectedRuns"].([]any)) != 2 {
			t.Fatalf("expected idempotent dedup to 2 expectedRuns: %d %v", code, st)
		}

		// Record operations carrying agent provenance and filter by agentModel & experimentGroup.
		for _, op := range []map[string]any{
			{
				"kind": "execute", "surface": "/v1/benchmark", "status": "complete",
				"runRef": map[string]any{
					"runId": "run-astra-1", "studyId": "arena-q4-study", "benchmarkId": "swe_bench_verified",
					"agentModel": "gpt6.3-astra", "agentHarness": "codex", "mcpClient": "hanzo-mcp@1.1.44", "experimentGroup": "arena-q4",
				},
			},
			{
				"kind": "execute", "surface": "/v1/benchmark", "status": "complete",
				"runRef": map[string]any{
					"runId": "run-fable-1", "studyId": "arena-q4-study", "benchmarkId": "swe_bench_verified",
					"agentModel": "fable-5.2", "agentHarness": "claude-code", "mcpClient": "hanzo-mcp@1.1.44", "experimentGroup": "arena-q4",
				},
			},
		} {
			if code, out := do(t, app, http.MethodPost, "/v1/science/operations", "hanzo", "", op); code != http.StatusCreated {
				t.Fatalf("record op: %d %v", code, out)
			}
		}

		code, opsList := do(t, app, http.MethodGet, "/v1/science/operations?agentModel=fable-5.2&experimentGroup=arena-q4", "hanzo", "", nil)
		if code != http.StatusOK || opsList["total"].(float64) != 1 {
			t.Fatalf("filtered operations: %d %v", code, opsList)
		}
		ref := opsList["data"].([]any)[0].(map[string]any)["runRef"].(map[string]any)
		if ref["agentModel"] != "fable-5.2" || ref["agentHarness"] != "claude-code" || ref["mcpClient"] != "hanzo-mcp@1.1.44" || ref["experimentGroup"] != "arena-q4" {
			t.Fatalf("missing provenance on operation runRef: %v", ref)
		}
	})
}

func TestScienceFiveRuleGateAndExploratoryCompat(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountScience(t)
		candID := "sha256:" + strings.Repeat("e", 64)

		// Exploratory study operations remain 100% unconstrained without integrity attestations.
		if code, out := do(t, app, http.MethodPost, "/v1/science/studies", "acme", "", map[string]any{
			"id": "exp-unconstrained", "programId": "research-methods",
			"title": "Exploratory probe", "question": "Does X move Y?", "mode": "exploratory",
		}); code != http.StatusCreated {
			t.Fatalf("create exploratory study: %d %v", code, out)
		}
		if code, out := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
			"kind": "review", "surface": "/v1/research", "status": "complete",
			"runRef": map[string]any{"runId": "exp-run-1", "studyId": "exp-unconstrained", "benchmarkId": "gpqa_diamond"},
		}); code != http.StatusCreated {
			t.Fatalf("exploratory review should stay unrestricted: %d %v", code, out)
		}

		// Register a confirmatory study with a completed expected run.
		if code, out := do(t, app, http.MethodPost, "/v1/science/studies", "acme", "", map[string]any{
			"id": "conf-integrity-test", "programId": "recursive-si-v1",
			"title": "Confirmatory 5-rule gate test", "question": "Candidate improves RSI-Code cleanly",
			"mode": "confirmatory",
			"expectedRuns": []map[string]any{
				{"runId": "run-rsi-1", "benchmarkId": "recursive-si-v1", "candidateId": candID},
			},
		}); code != http.StatusCreated {
			t.Fatalf("create confirmatory study: %d %v", code, out)
		}
		if code, out := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
			"kind": "execute", "surface": "/v1/benchmark", "status": "complete",
			"runRef": map[string]any{"runId": "run-rsi-1", "studyId": "conf-integrity-test", "benchmarkId": "recursive-si-v1", "candidateId": candID},
		}); code != http.StatusCreated {
			t.Fatalf("execute run: %d %v", code, out)
		}

		// Each of the five facts a write may not assert is refused when sent true and
		// read as not shown when sent false or left out.
		for _, field := range []string{"verified_evidence_refs", "holdout_blind", "provenance_clean", "provenance_audit_verified", "was_replicated"} {
			var asserted any = true
			if field == "verified_evidence_refs" {
				asserted = []string{"sha256:" + strings.Repeat("1", 64)}
			}
			body := func(att map[string]any, claim bool) map[string]any {
				return map[string]any{
					"kind": "publish", "surface": "/v1/research", "confirmatoryClaim": claim, "integrity": att,
					"runRef": map[string]any{"runId": "run-rsi-1", "studyId": "conf-integrity-test", "benchmarkId": "recursive-si-v1", "candidateId": candID},
				}
			}
			for _, claim := range []bool{true, false} {
				code, out := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", body(map[string]any{field: asserted}, claim))
				if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["detail"]), field) {
					t.Errorf("%s sent true (confirmatory %v): %d %v, want 422 naming it", field, claim, code, out)
				}
			}
			if field != "verified_evidence_refs" {
				if code, out := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", body(map[string]any{field: false}, false)); code != http.StatusCreated {
					t.Errorf("%s sent false: %d %v, want it recorded as nothing shown", field, code, out)
				}
			}
		}

		// Nothing a client can send passes the gate: a confirmatory claim is blocked, with every
		// rule it fails named, until the ledger supplies what the writer may not.
		code, blocked := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
			"kind": "publish", "surface": "/v1/research", "confirmatoryClaim": true,
			"integrity": map[string]any{
				"evidence_refs":        []string{"sha256:" + strings.Repeat("1", 64)},
				"provenance_audit_ref": "sha256:" + strings.Repeat("2", 64),
				"safety_metrics":       map[string]float64{"brand_bleed": 0},
			},
			"runRef": map[string]any{"runId": "run-rsi-1", "studyId": "conf-integrity-test", "benchmarkId": "recursive-si-v1", "candidateId": candID},
		})
		if code != http.StatusConflict {
			t.Fatalf("confirmatory publish with nothing derived: %d %v, want 409", code, blocked)
		}
		failed, _ := blocked["failed_codes"].([]any)
		for _, want := range []string{GateHoldoutLeakageDetected, GateUnresolvedTrainingProvenance, GateUnreplicatedImprovement} {
			if !slices.Contains(failed, any(want)) {
				t.Errorf("failed_codes = %v, want it to name %s", failed, want)
			}
		}
	})
}

// The five rules judge a derived attestation as they always did: given the facts
// the ledger will supply, each rule fails on its own cause.
func TestTheFiveRulesJudgeADerivedAttestation(t *testing.T) {
	yes, no := true, false
	clean := func() *IntegrityAttestation {
		return &IntegrityAttestation{
			EvidenceRefs: []string{"e"}, VerifiedEvidenceRefs: []string{"e"},
			HoldoutBlind: &yes, ProvenanceClean: &yes, ProvenanceAuditRef: "sha256:" + strings.Repeat("2", 64), WasReplicated: &yes,
			SafetyMetrics: map[string]float64{"brand_bleed": 0, "calign_leak": 0, "empty_think_rate": 0.005}, ProtectedDeltas: map[string]float64{"gpqa_diamond": 0.02, "mmlu": 0},
		}
	}
	if reasons, _ := EvaluateFiveRuleGate(clean(), "run"); len(reasons) != 0 {
		t.Fatalf("a clean derived attestation: %v, want it to pass", reasons)
	}
	for _, tc := range []struct {
		name     string
		mutate   func(a *IntegrityAttestation)
		wantCode string
	}{
		{"missing_evidence", func(a *IntegrityAttestation) { a.EvidenceRefs, a.VerifiedEvidenceRefs = nil, nil }, GateMissingPerQuestionEvidence},
		{"holdout_not_blind", func(a *IntegrityAttestation) { a.HoldoutBlind = &no }, GateHoldoutLeakageDetected},
		{"holdout_influenced", func(a *IntegrityAttestation) { a.HoldoutInfluencedSelection = true }, GateHoldoutLeakageDetected},
		{"provenance_unclean", func(a *IntegrityAttestation) { a.ProvenanceClean = &no }, GateUnresolvedTrainingProvenance},
		{"provenance_no_audit_ref", func(a *IntegrityAttestation) { a.ProvenanceAuditRef = "" }, GateUnresolvedTrainingProvenance},
		{"unreplicated", func(a *IntegrityAttestation) { a.WasReplicated = &no }, GateUnreplicatedImprovement},
		{"brand_bleed", func(a *IntegrityAttestation) { a.SafetyMetrics = map[string]float64{"brand_bleed": 1} }, GateIntelligenceOrSafetyRegress},
		{"calign_leak", func(a *IntegrityAttestation) { a.SafetyMetrics = map[string]float64{"calign_leak": 1e-6} }, GateIntelligenceOrSafetyRegress},
		{"empty_think_rate", func(a *IntegrityAttestation) { a.SafetyMetrics = map[string]float64{"empty_think_rate": 0.02} }, GateIntelligenceOrSafetyRegress},
		{"protected_intel_drop", func(a *IntegrityAttestation) { a.ProtectedDeltas = map[string]float64{"gpqa_diamond": -0.03} }, GateIntelligenceOrSafetyRegress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := clean()
			tc.mutate(a)
			reasons, primary := EvaluateFiveRuleGate(a, "run")
			if primary != tc.wantCode || len(reasons) == 0 {
				t.Errorf("primary = %q with %d reasons, want %s", primary, len(reasons), tc.wantCode)
			}
		})
	}
}

func TestScienceFalsificationCreditAndCanonicalRecursiveSI(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountScience(t)

		// 1. Canonical recursive-si-v1 benchmark spec is registered with all 6 tracks,
		// 6 ablation arms, and 7 efficiency/attribution fields.
		code, list := do(t, app, http.MethodGet, "/v1/science/benchmarks", "", "", nil)
		if code != http.StatusOK || list["total"].(float64) < 1 {
			t.Fatalf("list benchmarks: %d %v", code, list)
		}
		code, rsi := do(t, app, http.MethodGet, "/v1/science/benchmarks/recursive-si-v1", "", "", nil)
		if code != http.StatusOK || rsi["id"] != "recursive-si-v1" {
			t.Fatalf("get recursive-si-v1: %d %v", code, rsi)
		}
		tracks := rsi["tracks"].([]any)
		arms := rsi["ablationArms"].([]any)
		fields := rsi["efficiencyAndAttributionFields"].([]any)
		if len(tracks) != 6 || len(arms) != 6 || len(fields) != 7 {
			t.Fatalf("unexpected recursive-si-v1 schema counts: tracks=%d arms=%d fields=%d", len(tracks), len(arms), len(fields))
		}
		wantTracks := []string{"RSI-Code", "RSI-Enterprise", "RSI-Science", "RSI-Agent", "RSI-Engine", "RSI-Transfer"}
		for i, wt := range wantTracks {
			if tracks[i].(string) != wt {
				t.Errorf("track[%d] = %v, want %s", i, tracks[i], wt)
			}
		}
		wantArms := []string{"frozen_baseline", "rag", "persistent_memory", "neural_edit", "harness_evolution", "unrestricted_combined"}
		for i, wa := range wantArms {
			if arms[i].(string) != wa {
				t.Errorf("arm[%d] = %v, want %s", i, arms[i], wa)
			}
		}
		wantFields := []string{"delta_rsi_pp", "cost_per_pp_usd", "kwh_per_pp", "gpu_hours_per_pp", "weight_vs_system_attribution", "rollback_checkpoint_sha256", "sealed_eval_digest"}
		for i, wf := range wantFields {
			if fields[i].(string) != wf {
				t.Errorf("field[%d] = %v, want %s", i, fields[i], wf)
			}
		}

		// 2. Equal 1:1 falsification vs confirmed_improvement credit on /v1/science/credits.
		for _, op := range []map[string]any{
			{
				"programId": "recursive-si-v1", "kind": "compare", "surface": "/v1/research", "status": "complete",
				"discovery_kind": DiscoveryConfirmedImprovement,
				"runRef":         map[string]any{"runId": "r-exp-1", "benchmarkId": "recursive-si-v1", "agentModel": "exp-model", "agentHarness": "exp-harness"},
			},
			{
				"programId": "recursive-si-v1", "kind": "compare", "surface": "/v1/research", "status": "complete",
				"discovery_kind": DiscoveryConfirmedImprovement,
				"runRef":         map[string]any{"runId": "r-exp-2", "benchmarkId": "recursive-si-v1", "agentModel": "exp-model", "agentHarness": "exp-harness"},
			},
			{
				"programId": "recursive-si-v1", "kind": "review", "surface": "/v1/research", "status": "complete",
				"discovery_kind": FalsificationLeakedHoldout,
				"runRef":         map[string]any{"runId": "r-aud-1", "benchmarkId": "recursive-si-v1", "agentModel": "auditor-model", "agentHarness": "audit-harness"},
			},
			{
				"programId": "recursive-si-v1", "kind": "review", "surface": "/v1/research", "status": "complete",
				"discovery_kind": FalsificationContaminationFinding,
				"runRef":         map[string]any{"runId": "r-aud-2", "benchmarkId": "recursive-si-v1", "agentModel": "auditor-model", "agentHarness": "audit-harness"},
			},
		} {
			if code, out := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", op); code != http.StatusCreated {
				t.Fatalf("record credit op: %d %v", code, out)
			}
		}

		code, creds := do(t, app, http.MethodGet, "/v1/science/credits?programId=recursive-si-v1", "acme", "", nil)
		if code != http.StatusOK {
			t.Fatalf("credits: %d %v", code, creds)
		}
		if creds["total_confirmed_improvements"].(float64) != 2 ||
			creds["total_falsification_discoveries"].(float64) != 2 ||
			creds["total_scientific_credit"].(float64) != 4 {
			t.Fatalf("unexpected credits totals: %v", creds)
		}
		byModel := map[string]map[string]any{}
		for _, item := range creds["agents"].([]any) {
			row := item.(map[string]any)
			byModel[row["agentModel"].(string)] = row
		}
		if byModel["exp-model"]["scientific_credit"].(float64) != 2 ||
			byModel["auditor-model"]["scientific_credit"].(float64) != 2 ||
			byModel["auditor-model"]["falsification_discoveries"].(float64) != 2 {
			t.Fatalf("auditor and experimenter must receive equal 1:1 credit: %v", byModel)
		}
	})
}

func TestScienceCanonicalSurgicalAutopilotProtocol(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountScience(t)

		// Topology lists surgical-1by1-autopilot-v1 in protocols.
		code, topo := do(t, app, http.MethodGet, "/v1/science/topology", "", "", nil)
		if code != http.StatusOK {
			t.Fatalf("topology: %d %v", code, topo)
		}
		protos, _ := topo["protocols"].([]any)
		if len(protos) == 0 || protos[0].(string) != "surgical-1by1-autopilot-v1" {
			t.Fatalf("expected surgical-1by1-autopilot-v1 in topology.protocols, got %v", topo["protocols"])
		}

		// GET /v1/science/protocols lists the canonical protocol.
		code, list := do(t, app, http.MethodGet, "/v1/science/protocols", "", "", nil)
		if code != http.StatusOK || list["total"].(float64) < 1 {
			t.Fatalf("list protocols: %d %v", code, list)
		}

		// GET /v1/science/protocols/surgical-1by1-autopilot-v1 returns the full 6-step loop & hard invariants.
		code, p := do(t, app, http.MethodGet, "/v1/science/protocols/surgical-1by1-autopilot-v1", "", "", nil)
		if code != http.StatusOK || p["id"] != "surgical-1by1-autopilot-v1" {
			t.Fatalf("get protocol: %d %v", code, p)
		}
		wantSteps := []string{
			"select_single_dev_failure",
			"diagnose_root_cause",
			"apply_minimal_surgical_edit",
			"micro_verify_target_and_canary",
			"periodic_full_dev_watermark_and_reserved_gate",
			"single_blind_qualification_exam",
		}
		steps := p["loop_steps"].([]any)
		if len(steps) != len(wantSteps) {
			t.Fatalf("expected %d loop_steps, got %d (%v)", len(wantSteps), len(steps), steps)
		}
		for i, ws := range wantSteps {
			if steps[i].(string) != ws {
				t.Errorf("loop_steps[%d] = %v, want %s", i, steps[i], ws)
			}
		}

		inv := p["hard_invariants"].(map[string]any)
		if inv["one_failure_at_a_time"] != true ||
			inv["dev_only_targeting"] != true ||
			inv["watermark_every_k_kept_edits"].(float64) != 5 ||
			inv["fair_queue_required"] != true ||
			inv["negative_controls_logged"] != true {
			t.Fatalf("unexpected top-level hard_invariants: %v", inv)
		}
		budget := inv["minimal_edit_budget"].(map[string]any)
		if budget["max_tensors_per_step"].(float64) != 2 ||
			budget["max_rel_frobenius_pct"].(float64) != 0.35 ||
			budget["max_calign_leak"].(float64) != 1e-6 ||
			budget["lora_forbidden"] != true {
			t.Fatalf("unexpected minimal_edit_budget: %v", budget)
		}
		mg := inv["micro_gate"].(map[string]any)
		if mg["target_must_flip_fail_to_pass"] != true ||
			mg["canary_regressions_allowed"].(float64) != 0 ||
			mg["empty_think_allowed"].(float64) != 0 ||
			mg["atomic_rollback_on_reject"] != true {
			t.Fatalf("unexpected micro_gate: %v", mg)
		}
		if p["expected_runs_endpoint"] != "/v1/research/expected-runs" || p["fair_queue_name"] != "gpu-jobs" {
			t.Fatalf("unexpected queue/expected-runs metadata: %v", p)
		}

		// Unknown protocol returns 404.
		if code404, _ := do(t, app, http.MethodGet, "/v1/science/protocols/does-not-exist", "", "", nil); code404 != http.StatusNotFound {
			t.Fatalf("unknown protocol = %d, want 404", code404)
		}
	})
}
