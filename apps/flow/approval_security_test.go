package flow

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

func TestFlowApprovalSecurityAndCrashRecovery(t *testing.T) {
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	var (
		upstreamRuns atomic.Int32
		failNextRun  atomic.Bool
		lastRunMu    sync.Mutex
		lastRunBody  []byte
		lastIfMatch  string
	)
	f := &fakeFlow{projects: map[string]string{}, flows: map[string]map[string]any{}}
	inner := f.handler()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/run/") {
			if failNextRun.Swap(false) {
				http.Error(w, `{"error":"injected upstream failure"}`, http.StatusBadGateway)
				return
			}
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			lastRunMu.Lock()
			lastRunBody = body
			lastIfMatch = r.Header.Get("If-Match")
			lastRunMu.Unlock()
			upstreamRuns.Add(1)
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("FLOW_UPSTREAM", upstream.URL)
	t.Setenv("FLOW_UPSTREAM_ENFORCES_REVISION", "true")

	type recAppr struct {
		org, action, target, digest string
		used, revoked, nilReceipt   bool
	}
	var apprMu sync.Mutex
	apprs := map[string]*recAppr{}
	origConsume := consumeFlowApproval
	consumeFlowApproval = func(_ context.Context, org string, in *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
		apprMu.Lock()
		defer apprMu.Unlock()
		a, ok := apprs[in.Approval]
		if !ok || a.org != org {
			return nil, zip.ErrForbidden("approval_unknown")
		}
		if a.revoked {
			return nil, zip.ErrForbidden("approval_revoked")
		}
		if a.used {
			return nil, zip.ErrConflict("approval_already_consumed")
		}
		if a.action != in.Operation || a.target != in.Target || a.digest != in.Digest {
			return nil, zip.ErrConflict("approval_binding_mismatch")
		}
		if a.nilReceipt {
			return nil, nil
		}
		a.used = true
		return &client.ApprovalConsumeOut{ApprovalID: in.Approval, ReceiptID: "rcpt-" + in.Approval, Status: "consumed"}, nil
	}
	t.Cleanup(func() { consumeFlowApproval = origConsume })

	dataDir := t.TempDir()
	app := mountFlowApp(t, dataDir)

	// Provision reusable gated workflow template (gated_stages + server-declared stage_actions).
	tplBody, _ := json.Marshal(map[string]any{
		"name": "solar-template",
		"data": map[string]any{
			"nodes":        []any{},
			"edges":        []any{},
			"gated_stages": []string{"contract", "pto"},
			"stage_actions": map[string]string{
				"contract": "solar.contract",
				"pto":      "solar.pto",
			},
		},
	})
	st, tplRaw := doFlowReq(t, app, http.MethodPost, "/v1/flow/workflows", "u-acme", "solar-acme", "", string(tplBody))
	if st != http.StatusOK && st != http.StatusCreated {
		t.Fatalf("create template wf = %d %s", st, tplRaw)
	}
	var tpl struct{ ID string }
	_ = json.Unmarshal([]byte(tplRaw), &tpl)

	// Provision stage-less workflow with requires_approval: true + server action.
	reqAllBody, _ := json.Marshal(map[string]any{
		"name": "always-gated",
		"data": map[string]any{
			"nodes":             []any{},
			"edges":             []any{},
			"requires_approval": true,
			"action":            "solar.global_run",
		},
	})
	st, reqAllRaw := doFlowReq(t, app, http.MethodPost, "/v1/flow/workflows", "u-acme", "solar-acme", "", string(reqAllBody))
	if st != http.StatusOK && st != http.StatusCreated {
		t.Fatalf("create requires_approval wf = %d %s", st, reqAllRaw)
	}
	var reqAll struct{ ID string }
	_ = json.Unmarshal([]byte(reqAllRaw), &reqAll)

	// 1. Omitting stage OR passing an ungated/invented stage on a workflow declaring
	//    gated_stages MUST ALL fail closed (403) because execution runs the whole graph.
	for name, stageVal := range map[string]string{
		"omitted":  "",
		"ungated":  "qualification",
		"invented": "nonexistent_stage",
	} {
		reqBody, _ := json.Marshal(map[string]any{
			"workflow":       tpl.ID,
			"stage":          stageVal,
			"opportunity_id": "opp-1",
		})
		if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "bypass-"+name, string(reqBody)); st != http.StatusForbidden {
			t.Fatalf("%s stage bypass on gated workflow = %d %s, want 403", name, st, body)
		}
	}

	// 2. Caller-supplied action contradicting server-declared stage_actions MUST fail closed (403).
	wrongAction, _ := json.Marshal(map[string]any{
		"workflow": tpl.ID, "stage": "pto", "opportunity_id": "opp-1",
		"action": "caller.weaker.action", "approval_id": "apr-any",
	})
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "wrong-action", string(wrongAction)); st != http.StatusForbidden {
		t.Fatalf("caller action mismatch = %d %s, want 403", st, body)
	}

	// 3. Exact 64-bit integer canonicalization (NO float64 rounding!) & normalized session.
	twExact1 := json.RawMessage(`{"b":9007199254740993,"a":1}`)
	twExact1Reordered := json.RawMessage(`{"a":1,"b":9007199254740993}`)
	twExact2 := json.RawMessage(`{"a":1,"b":9007199254740992}`)
	dExact1 := ComputeExecutionDigest(tpl.ID, json.RawMessage(tplRaw), "go", "  sess-1  ", twExact1, "pto", "opp-1", "", "solar.pto", "opportunities", "opp-1")
	dExact1Reordered := ComputeExecutionDigest(tpl.ID, json.RawMessage(tplRaw), "go", "sess-1", twExact1Reordered, "pto", "opp-1", "", "solar.pto", "opportunities", "opp-1")
	dExact2 := ComputeExecutionDigest(tpl.ID, json.RawMessage(tplRaw), "go", "sess-1", twExact2, "pto", "opp-1", "", "solar.pto", "opportunities", "opp-1")
	if dExact1 != dExact1Reordered {
		t.Fatalf("canonical tweaks digest mismatch: %s vs %s", dExact1, dExact1Reordered)
	}
	if dExact1 == dExact2 {
		t.Fatalf("64-bit integer precision lost in canonical digest: %s == %s", dExact1, dExact2)
	}

	tOpp1 := "flows/" + tpl.ID + "/stages/pto/objects/opportunities/opp-1"
	apprMu.Lock()
	apprs["apr-revoked"] = &recAppr{org: "solar-acme", action: "solar.pto", target: tOpp1, digest: dExact1, revoked: true}
	apprs["apr-opp1"] = &recAppr{org: "solar-acme", action: "solar.pto", target: tOpp1, digest: dExact1}
	apprMu.Unlock()

	// Revoked approval -> 403, zero runs.
	revReq, _ := json.Marshal(map[string]any{
		"workflow": tpl.ID, "stage": "pto", "opportunity_id": "opp-1", "input": "go", "session": "  sess-1  ",
		"tweaks": json.RawMessage(twExact1Reordered), "action": "solar.pto",
		"object": map[string]string{"type": "opportunities", "id": "opp-1"}, "approval_id": "apr-revoked",
	})
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "rev-1", string(revReq)); st != http.StatusForbidden {
		t.Fatalf("revoked approval = %d %s, want 403", st, body)
	}

	// Tampered 64-bit integer tweaks (9007199254740992 vs 9007199254740993) -> 409, zero runs.
	tamperInt, _ := json.Marshal(map[string]any{
		"workflow": tpl.ID, "stage": "pto", "opportunity_id": "opp-1", "input": "go", "session": "sess-1",
		"tweaks": json.RawMessage(twExact2), "action": "solar.pto",
		"object": map[string]string{"type": "opportunities", "id": "opp-1"}, "approval_id": "apr-opp1",
	})
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "tamper-i64", string(tamperInt)); st != http.StatusConflict {
		t.Fatalf("64-bit int tampered tweaks = %d %s, want 409", st, body)
	}

	// Mutated workflow version MUST invalidate existing approval (409), zero runs.
	f.mu.Lock()
	f.flows[tpl.ID]["version"] = "v2-mutated"
	f.mu.Unlock()
	validOpp1Req, _ := json.Marshal(map[string]any{
		"workflow": tpl.ID, "stage": "pto", "opportunity_id": "opp-1", "input": "go", "session": "  sess-1  ",
		"tweaks": json.RawMessage(twExact1Reordered), "action": "solar.pto",
		"object": map[string]string{"type": "opportunities", "id": "opp-1"}, "approval_id": "apr-opp1",
	})
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "ver-mismatch", string(validOpp1Req)); st != http.StatusConflict {
		t.Fatalf("mutated workflow version = %d %s, want 409", st, body)
	}
	if upstreamRuns.Load() != 0 {
		t.Fatalf("upstream runs after all negative checks = %d, want 0", upstreamRuns.Load())
	}

	// Restore original record -> legitimate opp-1 PTO run succeeds; verify exact
	// normalized session ("sess-1"), exact 64-bit int token, and If-Match header!
	f.mu.Lock()
	delete(f.flows[tpl.ID], "version")
	f.mu.Unlock()
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "opp1-pto-ok", string(validOpp1Req)); st != http.StatusOK {
		t.Fatalf("valid opp-1 PTO run = %d %s, want 200", st, body)
	}
	if upstreamRuns.Load() != 1 {
		t.Fatalf("upstream runs = %d, want 1", upstreamRuns.Load())
	}
	lastRunMu.Lock()
	gotBody := string(lastRunBody)
	gotIfMatch := lastIfMatch
	lastRunMu.Unlock()
	if !strings.Contains(gotBody, `"session_id":"sess-1"`) || !strings.Contains(gotBody, `9007199254740993`) {
		t.Fatalf("dispatched body did not carry normalized session and exact int64 tweaks: %s", gotBody)
	}
	if gotIfMatch == "" {
		t.Fatalf("expected If-Match workflow revision header on protected run")
	}

	// 4. Caller-bound idempotent replay: a DIFFERENT authenticated user in the SAME
	//    org MUST NOT replay u-acme's settled response (403).
	// Another subject never reaches the claim: their own bearer scopes them to
	// their own project, so the workflow itself is not theirs (404); a subject
	// who could see it is refused at the claim (403). Both execute nothing.
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-other", "solar-acme", "opp1-pto-ok", string(validOpp1Req)); st != http.StatusForbidden && st != http.StatusNotFound {
		t.Fatalf("cross-caller idempotency replay = %d %s, want 403/404", st, body)
	}

	// 5. Stage-less requires_approval: true workflow:
	//    (a) nil receipt from consumer MUST fail closed (502, zero upstream execution).
	//    (b) valid receipt reserves durable flow_runs row and persists approval_receipt_id BEFORE effect.
	dReqAll := ComputeExecutionDigest(reqAll.ID, json.RawMessage(reqAllRaw), "run-global", "", nil, "", "", "", "solar.global_run", "", "")
	tReqAll := "flows/" + reqAll.ID + "/run"
	apprMu.Lock()
	apprs["apr-nil"] = &recAppr{org: "solar-acme", action: "solar.global_run", target: tReqAll, digest: dReqAll, nilReceipt: true}
	apprs["apr-global"] = &recAppr{org: "solar-acme", action: "solar.global_run", target: tReqAll, digest: dReqAll}
	apprMu.Unlock()

	nilRcptReq, _ := json.Marshal(map[string]any{
		"workflow": reqAll.ID, "input": "run-global", "approval_id": "apr-nil",
	})
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "nil-rcpt-1", string(nilRcptReq)); st != http.StatusBadGateway {
		t.Fatalf("nil receipt from consumer = %d %s, want 502", st, body)
	}
	if upstreamRuns.Load() != 1 {
		t.Fatalf("nil receipt executed upstream: runs=%d, want 1", upstreamRuns.Load())
	}

	globalReq, _ := json.Marshal(map[string]any{
		"workflow": reqAll.ID, "input": "run-global", "approval_id": "apr-global",
	})
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "global-ok-1", string(globalReq)); st != http.StatusOK {
		t.Fatalf("stage-less requires_approval run = %d %s, want 200", st, body)
	}
	if upstreamRuns.Load() != 2 {
		t.Fatalf("upstream runs = %d, want 2", upstreamRuns.Load())
	}

	// 6. Reusable workflow template isolation + exact claim-to-run crash recovery:
	dOpp2 := ComputeExecutionDigest(tpl.ID, json.RawMessage(tplRaw), "go", "", twExact1, "pto", "opp-2", "", "solar.pto", "opportunities", "opp-2")
	tOpp2 := "flows/" + tpl.ID + "/stages/pto/objects/opportunities/opp-2"
	apprMu.Lock()
	apprs["apr-opp2"] = &recAppr{org: "solar-acme", action: "solar.pto", target: tOpp2, digest: dOpp2}
	apprMu.Unlock()
	opp2Req, _ := json.Marshal(map[string]any{
		"workflow": tpl.ID, "stage": "pto", "opportunity_id": "opp-2", "input": "go",
		"tweaks": json.RawMessage(twExact1), "action": "solar.pto",
		"object": map[string]string{"type": "opportunities", "id": "opp-2"}, "approval_id": "apr-opp2",
	})
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "opp2-pto-ok", string(opp2Req)); st != http.StatusOK {
		t.Fatalf("reusable template opp-2 PTO run = %d %s, want 200", st, body)
	}
	if upstreamRuns.Load() != 3 {
		t.Fatalf("upstream runs = %d, want 3", upstreamRuns.Load())
	}

	mountedMu.Lock()
	stores := mountedStores
	mountedMu.Unlock()
	ns, err := principal.OrgNamespace("solar-acme", principal.DefaultProject)
	if err != nil {
		t.Fatalf("OrgNamespace: %v", err)
	}
	fs, err := stores.For(ns)
	if err != nil {
		t.Fatalf("stores.For: %v", err)
	}
	// Verify stage-less protected run persisted approval_receipt_id durably.
	globalRuns, err := fs.ListRuns(context.Background(), "solar-acme", reqAll.ID, "", "global-ok-1", "")
	if err != nil || len(globalRuns) != 1 || globalRuns[0].ApprovalReceiptID != "rcpt-apr-global" {
		t.Fatalf("stage-less protected run ledger = %+v err=%v, want rcpt-apr-global", globalRuns, err)
	}

	// Simulate crash between CompleteStageRun and SettleIdempotency on opp2-pto-ok.
	if _, err := fs.db.ExecContext(context.Background(),
		`UPDATE flow_idempotency SET state=$1, response_json='' WHERE org=$2 AND idem_key=$3`,
		idemStateInFlight, "solar-acme", "opp2-pto-ok"); err != nil {
		t.Fatalf("simulate crash before SettleIdempotency: %v", err)
	}
	// Different caller cannot hijack in-flight crash recovery (403).
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-other", "solar-acme", "opp2-pto-ok", string(opp2Req)); st != http.StatusForbidden && st != http.StatusNotFound {
		t.Fatalf("cross-caller crash recovery hijack = %d %s, want 403/404", st, body)
	}
	// At the claim itself: the same key, workflow, stage and digest from another
	// subject is another claim, and conflicts.
	if claim, err := fs.ClaimIdempotency(context.Background(), "solar-acme", "u-other", "opp2-pto-ok", tpl.ID, "pto", dOpp2, "run_other"); err != nil || !claim.conflictPrincipal {
		t.Fatalf("same key from another subject = %+v err=%v, want conflictPrincipal", claim, err)
	}
	// Same caller recovers exact claimed run response & receipt with ZERO duplicate execution.
	st, recovered := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "opp2-pto-ok", string(opp2Req))
	if st != http.StatusOK || upstreamRuns.Load() != 3 {
		t.Fatalf("crash recovery retry = %d %s runs=%d (want 200, runs=3)", st, recovered, upstreamRuns.Load())
	}
	var recObj map[string]any
	_ = json.Unmarshal([]byte(recovered), &recObj)
	if recObj["approval_receipt_id"] != "rcpt-apr-opp2" {
		t.Fatalf("crash recovery lost approval_receipt_id: %s", recovered)
	}

	// 7. Protected legacy mutable-ID workflow MUST fail closed (409) when upstream
	//    does NOT advertise atomic revision enforcement.
	t.Setenv("FLOW_UPSTREAM_ENFORCES_REVISION", "false")
	dOpp3 := ComputeExecutionDigest(tpl.ID, json.RawMessage(tplRaw), "go", "", nil, "contract", "opp-3", "", "solar.contract", "opportunities", "opp-3")
	tOpp3 := "flows/" + tpl.ID + "/stages/contract/objects/opportunities/opp-3"
	apprMu.Lock()
	apprs["apr-opp3"] = &recAppr{org: "solar-acme", action: "solar.contract", target: tOpp3, digest: dOpp3}
	apprMu.Unlock()
	opp3Req, _ := json.Marshal(map[string]any{
		"workflow": tpl.ID, "stage": "contract", "opportunity_id": "opp-3", "input": "go",
		"action": "solar.contract", "object": map[string]string{"type": "opportunities", "id": "opp-3"},
		"approval_id": "apr-opp3",
	})
	if st, body := doFlowReq(t, app, http.MethodPost, "/v1/flow/runs", "u-acme", "solar-acme", "opp3-no-rev-enforce", string(opp3Req)); st != http.StatusConflict {
		t.Fatalf("legacy mutable protected run without revision enforcement = %d %s, want 409", st, body)
	}
	if upstreamRuns.Load() != 3 {
		t.Fatalf("mutable legacy protected run dispatched upstream: runs=%d, want 3", upstreamRuns.Load())
	}
}
