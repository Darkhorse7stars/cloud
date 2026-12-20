package host_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/apps/auto"
	"hanzo.ai/cloud/apps/flow"
	"hanzo.ai/cloud/apps/task"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
)

// aiGateway stands in for the deployment's AI gateway: the graph's agent step
// calls it once per run, so it counts executions exactly — a refused run, a
// replay or a recovered claim each reach it zero times.
type aiGateway struct {
	runs atomic.Int32
}

func (g *aiGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	n := g.runs.Add(1)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":    fmt.Sprintf("chatcmpl-%d", n),
		"model": "enso-auto",
		"choices": []any{map[string]any{
			"index":         0,
			"finish_reason": "stop",
			"message":       map[string]any{"role": "assistant", "content": fmt.Sprintf("run %d", n)},
		}},
	})
}

// solarGraph is a hanzo.flow/v1 document — trigger → agent → output — carrying
// the approval policy a Solar lead-to-PTO workflow declares.
func solarGraph(policy map[string]any) map[string]any {
	g := map[string]any{
		"schema": "hanzo.flow/v1",
		"nodes": []any{
			map[string]any{"id": "n_trigger", "type": "trigger"},
			map[string]any{"id": "n_agent", "type": "agent", "data": map[string]any{
				"kind": "agent", "prompt": "Advance the lead: {{input}}",
			}},
			map[string]any{"id": "n_output", "type": "output", "data": map[string]any{
				"kind": "output", "template": "{{n_agent.text}}",
			}},
		},
		"edges": []any{
			map[string]any{"source": "n_trigger", "target": "n_agent"},
			map[string]any{"source": "n_agent", "target": "n_output"},
		},
	}
	for k, v := range policy {
		g[k] = v
	}
	return g
}

func doHostJSON(t *testing.T, app *zip.App, method, path, org, user, idemKey string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = strings.NewReader(string(b))
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
	}
	if user != "" {
		req.Header.Set("X-User-Id", user)
		// The bearer the boundary admitted the user on; the agent step carries it.
		req.Header.Set("Authorization", "Bearer hdr."+user+".sig")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// TestSolarCloudDurableContractEndToEnd mounts the REAL apps/auto, apps/flow,
// and apps/task subsystems together with a real auto peer-plane socket and
// verifies every durability, idempotency, stage-uniqueness, tenant-isolation,
// and atomic HIP-1452 approval-consumption invariant across a full simulated
// process restart.
func TestSolarCloudDurableContractEndToEnd(t *testing.T) {
	cloud.ResetPlane()
	t.Cleanup(cloud.ResetPlane)

	up := &aiGateway{}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	t.Setenv("HANZO_AI_URL", srv.URL)

	dataDir := t.TempDir()
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	// Short runtime dir so macOS Unix socket path stays well below 104 bytes.
	runDir, err := os.MkdirTemp("/tmp", "hzd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	t.Setenv("ZIP_RUNTIME_DIR", runDir)
	plane.Unbind()

	var (
		app      *zip.App
		stopAuto func() error
	)
	mountAll := func() {
		t.Helper()
		app = zip.New(zip.Config{ReadBufferSize: 16 << 10, Logger: luxlog.New("solar-e2e"), DisableStartupMessage: true})
		app.Use(cloud.Bridge())
		if err := auto.Use(app, cloud.Deps{MasterKey: []byte("solar-contract-test-signing-key!")}); err != nil {
			t.Fatalf("auto.Use: %v", err)
		}
		if err := flow.Use(app, cloud.Deps{}); err != nil {
			t.Fatalf("flow.Use: %v", err)
		}
		if err := task.Use(app, cloud.Deps{}); err != nil {
			t.Fatalf("task.Use: %v", err)
		}
		stop, err := cloud.ServePlane("auto", luxlog.New("solar-e2e"))
		if err != nil {
			t.Fatalf("ServePlane(auto): %v", err)
		}
		stopAuto = stop
	}
	shutdownAll := func() {
		if stopAuto != nil {
			_ = stopAuto()
			stopAuto = nil
		}
		_ = auto.Shutdown(context.Background())
		_ = flow.Shutdown(context.Background())
		_ = task.Shutdown()
		cloud.ResetPlane()
	}
	mountAll()
	t.Cleanup(shutdownAll)

	// Helper to seed an approved HIP-1452 approval directly in apps/auto's store.
	// Shut down and remount around OpenStore so cek's sealed envelope flushes and
	// apps/auto reopens the persisted approval cleanly (also proving restart durability).
	canonDigest := func(org, action, requester, target, params string) string {
		b, _ := json.Marshal(struct {
			Org       string          `json:"org"`
			Operation string          `json:"operation"`
			Actor     string          `json:"actor"`
			Target    string          `json:"target"`
			Params    json.RawMessage `json:"params"`
		}{org, action, requester, target, json.RawMessage(params)})
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	seedApproval := func(org, wfID, stage, oppID, action, requester, approver, digest string, expiresAt time.Time) string {
		t.Helper()
		shutdownAll()
		st, err := auto.OpenStore(dataDir)
		if err != nil {
			t.Fatalf("auto.OpenStore: %v", err)
		}
		ctx := context.Background()
		target := "flows/" + wfID + "/stages/" + stage + "/objects/opportunities/" + oppID
		params := "{}"
		if digest == "" {
			digest = canonDigest(org, action, requester, target, params)
		}
		a, err := st.RequestApproval(ctx, auto.Approval{
			Org:           org,
			RunID:         wfID,
			Step:          stage,
			Operation:     action,
			Actor:         requester,
			Target:        target,
			ParamsDigest:  digest,
			Params:        params,
			PolicyVersion: 1,
			Created:       time.Now().UnixMilli(),
			ExpiresAt:     expiresAt.UnixMilli(),
		})
		if err != nil {
			_ = st.Close()
			t.Fatalf("RequestApproval: %v", err)
		}
		ok, err := st.DecideApproval(ctx, a, "approved", approver, "", time.Now().UnixMilli(), 1, digest)
		if err != nil || !ok {
			_ = st.Close()
			t.Fatalf("DecideApproval: ok=%v err=%v", ok, err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("st.Close: %v", err)
		}
		mountAll()
		return a.ID
	}

	// 1. Provision gated Solar workflows for solar-acme and solar-beta.
	wfSpec := map[string]any{
		"name": "solar-lead-to-pto",
		"data": solarGraph(map[string]any{
			"gated_stages": []string{"customer_approval", "contract", "utility_approval", "pto"},
			"stage_actions": map[string]string{
				"contract": "solar.lead_to_pto.contract",
				"pto":      "solar.lead_to_pto.pto",
			},
		}),
	}
	code, rawAcmeWF := doHostJSON(t, app, http.MethodPost, "/v1/flows", "solar-acme", "u-acme", "", wfSpec)
	if code != http.StatusOK {
		t.Fatalf("create acme wf = %d %s", code, rawAcmeWF)
	}
	var wfAcme struct{ ID string }
	_ = json.Unmarshal(rawAcmeWF, &wfAcme)

	code, rawBetaWF := doHostJSON(t, app, http.MethodPost, "/v1/flows", "solar-beta", "u-beta", "", wfSpec)
	if code != http.StatusOK {
		t.Fatalf("create beta wf = %d %s", code, rawBetaWF)
	}
	var wfBeta struct{ ID string }
	_ = json.Unmarshal(rawBetaWF, &wfBeta)

	soon := time.Now().Add(time.Hour)

	// 2. Solar #2 path: POST /v1/flow/runs atomically consumes approval via REAL
	//    apps/auto peer plane socket, bound to server ComputeExecutionDigest.
	ctrExecDigest := flow.ComputeExecutionDigest(
		wfAcme.ID, rawAcmeWF, "", "", nil,
		"contract", "opp-1", "", "solar.lead_to_pto.contract", "opportunities", "opp-1",
	)
	aprContract := seedApproval("solar-acme", wfAcme.ID, "contract", "opp-1", "solar.lead_to_pto.contract", "rep@acme.test", "owner@acme.test", ctrExecDigest, soon)

	// Cross-tenant theft by solar-beta MUST fail with 403 and leave approval unconsumed.
	if code, body := doHostJSON(t, app, http.MethodPost, "/v1/flows/runs", "solar-beta", "u-beta", "beta-theft", map[string]any{
		"workflow":       wfBeta.ID,
		"stage":          "contract",
		"opportunity_id": "opp-1",
		"action":         "solar.lead_to_pto.contract",
		"object":         map[string]string{"type": "opportunities", "id": "opp-1"},
		"approval_id":    aprContract,
	}); code != http.StatusForbidden {
		t.Fatalf("cross-tenant approval theft via flow = %d %s, want 403", code, body)
	}

	// Omitting stage on a workflow declaring gated_stages MUST fail closed (403).
	if code, body := doHostJSON(t, app, http.MethodPost, "/v1/flows/runs", "solar-acme", "u-acme", "omit-stage", map[string]any{
		"workflow":       wfAcme.ID,
		"opportunity_id": "opp-1",
	}); code != http.StatusForbidden {
		t.Fatalf("omitted stage on gated workflow = %d %s, want 403", code, body)
	}

	// Parameter tampering (changed input) MUST fail closed (409) and leave approval unconsumed.
	if code, body := doHostJSON(t, app, http.MethodPost, "/v1/flows/runs", "solar-acme", "u-acme", "tamper-input", map[string]any{
		"workflow":       wfAcme.ID,
		"stage":          "contract",
		"opportunity_id": "opp-1",
		"input":          "tampered-parameters",
		"action":         "solar.lead_to_pto.contract",
		"object":         map[string]string{"type": "opportunities", "id": "opp-1"},
		"approval_id":    aprContract,
	}); code != http.StatusConflict {
		t.Fatalf("parameter tampering with valid approval = %d %s, want 409", code, body)
	}

	// Legitimate run by solar-acme consumes approval atomically over auto's plane socket.
	ctrReq := map[string]any{
		"workflow":             wfAcme.ID,
		"stage":                "contract",
		"opportunity_id":       "opp-1",
		"action":               "solar.lead_to_pto.contract",
		"object":               map[string]string{"type": "opportunities", "id": "opp-1"},
		"approval_id":          aprContract,
		"idempotency_key":      "stage-ctr-1",
		"flow_idempotency_key": "flow-ctr-1",
	}
	code, ctrRun1 := doHostJSON(t, app, http.MethodPost, "/v1/flows/runs", "solar-acme", "u-acme", "flow-ctr-1", ctrReq)
	if code != http.StatusOK || up.runs.Load() != 1 {
		t.Fatalf("legitimate gated contract run = %d %s runs=%d", code, ctrRun1, up.runs.Load())
	}

	// Attempting to re-consume the SAME approval via canonical POST /v1/auto/inbox/:id/consume
	// MUST return 409 Conflict!
	if code, body := doHostJSON(t, app, http.MethodPost, "/v1/auto/inbox/"+aprContract+"/consume", "solar-acme", "u-acme", "reuse-attempt", map[string]any{
		"orgId":         "solar-acme",
		"scope":         "solar.lead_to_pto.contract",
		"paramsDigest":  ctrExecDigest,
		"policyVersion": 1,
	}); code != http.StatusConflict {
		t.Fatalf("consumed approval reuse via HTTP = %d %s, want 409", code, body)
	}

	// 3a. Canonical direct HTTP consume path: POST /v1/auto/inbox/:id/consume returns
	//     signed single-use receipt, AND smuggling that receipt into POST /v1/flow/runs
	//     without an unconsumed approval MUST be refused (403, zero effect).
	utilTarget := "flows/" + wfAcme.ID + "/stages/utility_approval/objects/opportunities/opp-1"
	directDigest := canonDigest("solar-acme", "solar.lead_to_pto.utility_approval", "rep@acme.test", utilTarget, "{}")
	aprDirect := seedApproval("solar-acme", wfAcme.ID, "utility_approval", "opp-1", "solar.lead_to_pto.utility_approval", "rep@acme.test", "owner@acme.test", directDigest, soon)
	code, directRcptRaw := doHostJSON(t, app, http.MethodPost, "/v1/auto/inbox/"+aprDirect+"/consume", "solar-acme", "u-acme", "consume-direct-1", map[string]any{
		"orgId":         "solar-acme",
		"scope":         "solar.lead_to_pto.utility_approval",
		"paramsDigest":  directDigest,
		"policyVersion": 1,
	})
	if code != http.StatusOK {
		t.Fatalf("direct approval consume = %d %s, want 200", code, directRcptRaw)
	}
	var directRcpt struct {
		Status           string `json:"status"`
		ReceiptHash      string `json:"receiptHash"`
		ReceiptSignature string `json:"receiptSignature"`
	}
	_ = json.Unmarshal(directRcptRaw, &directRcpt)
	if directRcpt.Status != "consumed" || directRcpt.ReceiptHash == "" || directRcpt.ReceiptSignature == "" {
		t.Fatalf("invalid signed receipt: %+v (%s)", directRcpt, directRcptRaw)
	}
	if code, body := doHostJSON(t, app, http.MethodPost, "/v1/flows/runs", "solar-acme", "u-acme", "flow-pto-smuggle", map[string]any{
		"workflow":            wfAcme.ID,
		"stage":               "pto",
		"opportunity_id":      "opp-1",
		"action":              "solar.lead_to_pto.pto",
		"approval_receipt_id": directRcpt.ReceiptHash,
	}); code != http.StatusForbidden {
		t.Fatalf("client-supplied approval_receipt_id smuggling = %d %s, want 403", code, body)
	}

	// 3b. Authoritative PTO execution: POST /v1/flow/runs consumes aprPTO via real
	//     apps/auto peer plane, mints server approval_receipt_id, and records
	//     durable POST /v1/task/projects/SOLAR/issues checkpoint with that receipt.
	ptoDigest := flow.ComputeExecutionDigest(
		wfAcme.ID, rawAcmeWF, "", "", nil,
		"pto", "opp-1", "", "solar.lead_to_pto.pto", "", "",
	)
	aprPTO := seedApproval("solar-acme", wfAcme.ID, "pto", "opp-1", "solar.lead_to_pto.pto", "rep@acme.test", "owner@acme.test", ptoDigest, soon)
	code, ptoRunRaw := doHostJSON(t, app, http.MethodPost, "/v1/flows/runs", "solar-acme", "u-acme", "flow-pto-1", map[string]any{
		"workflow":             wfAcme.ID,
		"stage":                "pto",
		"opportunity_id":       "opp-1",
		"action":               "solar.lead_to_pto.pto",
		"approval_id":          aprPTO,
		"idempotency_key":      "stage-pto-1",
		"flow_idempotency_key": "flow-pto-1",
	})
	if code != http.StatusOK || up.runs.Load() != 2 {
		t.Fatalf("pto flow run = %d %s runs=%d", code, ptoRunRaw, up.runs.Load())
	}
	var rcpt struct {
		ReceiptID string `json:"approval_receipt_id"`
	}
	_ = json.Unmarshal(ptoRunRaw, &rcpt)
	if rcpt.ReceiptID == "" {
		t.Fatalf("pto flow run missing server-minted approval_receipt_id: %s", ptoRunRaw)
	}

	code, chkRaw := doHostJSON(t, app, http.MethodPost, "/v1/task/projects/SOLAR/issues", "solar-acme", "u-acme", "task-pto-1", map[string]any{
		"org_id":              "solar-acme",
		"title":               "Solar CRM stage: pto",
		"stage":               "pto",
		"workflow_id":         wfAcme.ID,
		"opportunity_id":      "opp-1",
		"flow_run_id":         "run-pto",
		"payload_hash":        "hash-pto-1",
		"checkpoint_digest":   "digest-pto-1",
		"approval_id":         aprPTO,
		"approval_receipt_id": rcpt.ReceiptID,
		"status":              "done",
	})
	if code != http.StatusCreated {
		t.Fatalf("create task checkpoint = %d %s, want 201", code, chkRaw)
	}

	// 4. FULL PROCESS RESTART: shut down auto, flow, task, and plane socket,
	//    then mount fresh instances against the exact same CLOUD_DATA_DIR!
	shutdownAll()
	mountAll()

	// Replay contract flow run after restart -> exact original response, zero new run.
	code, ctrReplay := doHostJSON(t, app, http.MethodPost, "/v1/flows/runs", "solar-acme", "u-acme", "flow-ctr-1", ctrReq)
	if code != http.StatusOK || string(ctrReplay) != string(ctrRun1) || up.runs.Load() != 2 {
		t.Fatalf("contract replay after restart = %d %s runs=%d", code, ctrReplay, up.runs.Load())
	}
	// GET /v1/flow/runs exact reconciliation after restart.
	code, runsList := doHostJSON(t, app, http.MethodGet,
		"/v1/flows/runs?workflow="+wfAcme.ID+"&opportunity_id=opp-1&idempotency_key=flow-pto-1",
		"solar-acme", "u-acme", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/flow/runs after restart = %d %s", code, runsList)
	}
	var flowOut struct {
		Runs []map[string]any `json:"runs"`
	}
	_ = json.Unmarshal(runsList, &flowOut)
	if len(flowOut.Runs) != 1 || flowOut.Runs[0]["stage"] != "pto" {
		t.Fatalf("GET /v1/flow/runs reconciliation after restart = %+v", flowOut.Runs)
	}

	// GET /v1/task/projects/SOLAR/issues?workflow_id=...&opportunity_id=... rebuilds durable checkpoint after restart!
	code, cpListRaw := doHostJSON(t, app, http.MethodGet,
		"/v1/task/projects/SOLAR/issues?workflow_id="+wfAcme.ID+"&opportunity_id=opp-1",
		"solar-acme", "u-acme", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET task checkpoints after restart = %d %s", code, cpListRaw)
	}
	var cpList []map[string]any
	_ = json.Unmarshal(cpListRaw, &cpList)
	if len(cpList) != 1 || cpList[0]["stage"] != "pto" || cpList[0]["approval_receipt_id"] != rcpt.ReceiptID {
		t.Fatalf("rebuilt task checkpoints after restart = %+v", cpList)
	}

	// Consumed PTO approval remains consumed across restart -> 409 on new key.
	if code, body := doHostJSON(t, app, http.MethodPost, "/v1/auto/inbox/"+aprPTO+"/consume", "solar-acme", "u-acme", "post-restart-reuse", map[string]any{
		"orgId":         "solar-acme",
		"scope":         "solar.lead_to_pto.pto",
		"paramsDigest":  ptoDigest,
		"policyVersion": 1,
	}); code != http.StatusConflict {
		t.Fatalf("post-restart consumed approval reuse = %d %s, want 409", code, body)
	}
}
