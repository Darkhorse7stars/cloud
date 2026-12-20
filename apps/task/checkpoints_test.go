package task

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
)

func mountTaskOnly(t *testing.T, dataDir string) *zip.App {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	app := zip.New(zip.Config{Logger: luxlog.New("taskdur"), DisableStartupMessage: true})
	app.Use(cloud.Bridge())
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("task.Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })
	return app
}

func doTaskReq(t *testing.T, app *zip.App, method, path, org, user, idemKey string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = strings.NewReader(string(raw))
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
	}
	if user != "" {
		req.Header.Set("X-User-Id", "u_"+user)
		req.Header.Set("X-User-Name", user)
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

// TestDurableStageCheckpointsSurviveRestartAndEnforceIdempotency proves:
//   - POST /v1/task/projects/:key/issues persists stage checkpoints durably before answering
//   - same Idempotency-Key + same payload returns exact original issue number (no duplicate)
//   - same Idempotency-Key + different payload returns 409 Conflict
//   - body org_id mismatch returns 403 fail-closed
//   - after simulated process restart (Shutdown + fresh Use over same DataDir),
//     GET /v1/task/projects/:key/issues?workflow_id=...&opportunity_id=... rebuilds
//     every stage checkpoint durably and preserves org isolation.
func TestDurableStageCheckpointsSurviveRestartAndEnforceIdempotency(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dataDir := t.TempDir()
		app := mountTaskOnly(t, dataDir)

		cp1 := map[string]any{
			"org_id":               "solar-acme",
			"title":                "Solar CRM stage: qualification",
			"stage":                "qualification",
			"workflow_id":          "wf-acme-1",
			"opportunity_id":       "opp-1",
			"flow_run_id":          "run-1",
			"idempotency_key":      "stage-qual-1",
			"task_idempotency_key": "task-qual-1",
			"payload_hash":         "hash-qual-1",
			"checkpoint_digest":    "digest-qual-1",
			"status":               "done",
		}

		// 1. First create succeeds and assigns issue number 1.
		code, raw1 := doTaskReq(t, app, http.MethodPost, "/v1/task/projects/SOLAR/issues", "solar-acme", "u-acme", "task-qual-1", cp1)
		if code != http.StatusCreated {
			t.Fatalf("first checkpoint create = %d %s, want 201", code, raw1)
		}
		var v1 issueView
		if err := json.Unmarshal(raw1, &v1); err != nil {
			t.Fatalf("decode v1: %v (%s)", err, raw1)
		}
		if v1.Number != 1 || v1.Num != 1 || v1.OrgID != "solar-acme" || v1.Stage != "qualification" || v1.CheckpointDigest != "digest-qual-1" {
			t.Fatalf("unexpected v1: %+v", v1)
		}

		// 2. Idempotent replay with same key + same payload returns exact issue 1.
		code, raw2 := doTaskReq(t, app, http.MethodPost, "/v1/task/projects/SOLAR/issues", "solar-acme", "u-acme", "task-qual-1", cp1)
		if code != http.StatusCreated {
			t.Fatalf("replay checkpoint = %d %s, want 201", code, raw2)
		}
		var v2 issueView
		_ = json.Unmarshal(raw2, &v2)
		if v2.Number != v1.Number || v2.ID != v1.ID {
			t.Fatalf("replay created duplicate issue: v1=%+v v2=%+v", v1, v2)
		}

		// 3. Same Idempotency-Key with different payload -> 409 Conflict.
		cpMismatch := map[string]any{
			"org_id":            "solar-acme",
			"title":             "Solar CRM stage: qualification",
			"stage":             "qualification",
			"workflow_id":       "wf-acme-1",
			"opportunity_id":    "opp-1",
			"payload_hash":      "hash-TAMPERED",
			"checkpoint_digest": "digest-TAMPERED",
			"status":            "done",
		}
		if code, body := doTaskReq(t, app, http.MethodPost, "/v1/task/projects/SOLAR/issues", "solar-acme", "u-acme", "task-qual-1", cpMismatch); code != http.StatusConflict {
			t.Fatalf("mismatched idempotency payload = %d %s, want 409", code, body)
		}

		// 4. Body org_id spoofing -> 403 fail-closed.
		if code, body := doTaskReq(t, app, http.MethodPost, "/v1/task/projects/SOLAR/issues", "solar-beta", "u-beta", "beta-spoof", cp1); code != http.StatusForbidden {
			t.Fatalf("spoofed org_id = %d %s, want 403", code, body)
		}

		// 5. Create second stage checkpoint (contract) with approval receipt.
		cp2 := map[string]any{
			"org_id":               "solar-acme",
			"title":                "Solar CRM stage: contract",
			"stage":                "contract",
			"workflow_id":          "wf-acme-1",
			"opportunity_id":       "opp-1",
			"flow_run_id":          "run-2",
			"idempotency_key":      "stage-ctr-1",
			"task_idempotency_key": "task-ctr-1",
			"payload_hash":         "hash-ctr-1",
			"checkpoint_digest":    "digest-ctr-1",
			"approval_id":          "appr-1",
			"approval_receipt_id":  "rcpt-1",
			"status":               "done",
		}
		code, rawCtr := doTaskReq(t, app, http.MethodPost, "/v1/task/projects/SOLAR/issues", "solar-acme", "u-acme", "task-ctr-1", cp2)
		if code != http.StatusCreated {
			t.Fatalf("second checkpoint = %d %s, want 201", code, rawCtr)
		}

		// 6. Simulate PROCESS RESTART over same DataDir.
		if err := Shutdown(); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		restarted := mountTaskOnly(t, dataDir)

		// Rebuild all checkpoints for (solar-acme, SOLAR, wf-acme-1, opp-1).
		code, listRaw := doTaskReq(t, restarted, http.MethodGet, "/v1/task/projects/SOLAR/issues?workflow_id=wf-acme-1&opportunity_id=opp-1", "solar-acme", "u-acme", "", nil)
		if code != http.StatusOK {
			t.Fatalf("list checkpoints after restart = %d %s", code, listRaw)
		}
		var list issueList
		if err := json.Unmarshal(listRaw, &list); err != nil {
			t.Fatalf("decode list: %v (%s)", err, listRaw)
		}
		if len(list) != 2 || list[0].Stage != "qualification" || list[1].Stage != "contract" || list[1].ApprovalReceiptID != "rcpt-1" {
			t.Fatalf("rebuilt checkpoints after restart = %+v, want [qualification, contract]", list)
		}

		// Single checkpoint lookup by issue number also survives restart.
		code, oneRaw := doTaskReq(t, restarted, http.MethodGet, "/v1/task/projects/SOLAR/issues/1", "solar-acme", "u-acme", "", nil)
		if code != http.StatusOK {
			t.Fatalf("get checkpoint #1 after restart = %d %s", code, oneRaw)
		}
		var gotOne issueView
		_ = json.Unmarshal(oneRaw, &gotOne)
		if gotOne.CheckpointDigest != "digest-qual-1" || gotOne.OrgID != "solar-acme" {
			t.Fatalf("get checkpoint #1 = %+v", gotOne)
		}

		// Idempotency replay AFTER restart returns original issue #1 without duplicating.
		code, replayAfter := doTaskReq(t, restarted, http.MethodPost, "/v1/task/projects/SOLAR/issues", "solar-acme", "u-acme", "task-qual-1", cp1)
		if code != http.StatusCreated {
			t.Fatalf("replay after restart = %d %s", code, replayAfter)
		}
		var vAfter issueView
		_ = json.Unmarshal(replayAfter, &vAfter)
		if vAfter.Number != 1 {
			t.Fatalf("replay after restart got number %d, want 1", vAfter.Number)
		}

		// Tenant B sees ZERO of Tenant A's checkpoints!
		code, betaListRaw := doTaskReq(t, restarted, http.MethodGet, "/v1/task/projects/SOLAR/issues?workflow_id=wf-acme-1&opportunity_id=opp-1", "solar-beta", "u-beta", "", nil)
		if code != http.StatusOK {
			t.Fatalf("beta list checkpoints = %d %s", code, betaListRaw)
		}
		var betaList issueList
		_ = json.Unmarshal(betaListRaw, &betaList)
		if len(betaList) != 0 {
			t.Fatalf("cross-tenant checkpoint leak: beta saw %+v", betaList)
		}
	})
}

// TestForgeCreateIssueIdempotency proves Idempotency-Key also protects normal
// forge-backed POST /v1/task/projects/:key/issues against duplicate writes.
func TestForgeCreateIssueIdempotency(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := newForge(t)
		f.visible["alice"] = []string{"hanzoai"}
		f.repo("hanzoai", "api")
		app := mountForge(t, f)

		body := map[string]any{"title": "idempotent forge issue", "description": "only once"}
		code, raw1 := doTaskReq(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", "forge-idem-1", body)
		if code != http.StatusCreated {
			t.Fatalf("first forge create = %d %s, want 201", code, raw1)
		}
		code, raw2 := doTaskReq(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", "forge-idem-1", body)
		if code != http.StatusCreated {
			t.Fatalf("replay forge create = %d %s, want 201", code, raw2)
		}
		if string(raw1) != string(raw2) {
			t.Fatalf("replay drifted:\n1: %s\n2: %s", raw1, raw2)
		}
		f.mu.Lock()
		writes := len(f.writes)
		f.mu.Unlock()
		if writes != 1 {
			t.Fatalf("forge saw %d writes, want 1", writes)
		}
		if code, body := doTaskReq(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", "forge-idem-1",
			map[string]any{"title": "different title"}); code != http.StatusConflict {
			t.Fatalf("mismatched payload under same forge idempotency key = %d %s, want 409", code, body)
		}
	})
}
