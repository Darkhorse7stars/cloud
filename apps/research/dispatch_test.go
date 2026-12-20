package research

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func doDispatch(t *testing.T, app *zip.App, method, path, org, user string, body any, headers ...string) (int, map[string]any) {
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
		req.Header.Set("X-User-Id", user)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m
}

func mountResearchAt(t *testing.T, dataDir string) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	mountServerRuns(app)
	return app
}

// TestDispatchEnforcesBudgetMonthlyTimeoutAndConcurrencyServerSide proves Acceptance #3
// on POST /v1/research/dispatch: $0.50/task, $5.00/month, 900s timeout, and 1 concurrent run.
func TestDispatchEnforcesBudgetMonthlyTimeoutAndConcurrencyServerSide(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		// Invalid kind, negative values, > $0.50 budget, > 900s timeout all refused server-side.
		for _, tc := range []struct {
			name string
			req  DispatchRequest
			want int
		}{
			{"invalid kind", DispatchRequest{Kind: "deploy", Repo: "hanzoai/zen7", Command: "make"}, http.StatusUnprocessableEntity},
			{"missing repo", DispatchRequest{Kind: "test", Command: "pytest"}, http.StatusBadRequest},
			{"missing command", DispatchRequest{Kind: "test", Repo: "hanzoai/zen7"}, http.StatusBadRequest},
			{"negative budget", DispatchRequest{Kind: "test", Repo: "hanzoai/zen7", Command: "pytest", BudgetMicroUSD: -1}, http.StatusBadRequest},
			{"over $0.50 task cap", DispatchRequest{Kind: "train", Repo: "hanzoai/zen7", Command: "python train.py", BudgetMicroUSD: 500_001}, http.StatusUnprocessableEntity},
			{"over 900s timeout cap", DispatchRequest{Kind: "bench", Repo: "hanzoai/zen7", Command: "python bench.py", TimeoutSeconds: 901}, http.StatusUnprocessableEntity},
		} {
			code, body := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-1", tc.req)
			if code != tc.want {
				t.Fatalf("%s: status=%d body=%v, want %d", tc.name, code, body, tc.want)
			}
		}

		// 1st valid dispatch succeeds with defaults applied (500_000 micro-USD, 900s timeout).
		code, d1 := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-1", DispatchRequest{
			Kind:    "train",
			Repo:    "hanzoai/zen7",
			Ref:     "main",
			Command: "python train.py --steps 10",
		})
		if code != http.StatusOK {
			t.Fatalf("first dispatch failed: status=%d body=%v", code, d1)
		}
		if int64(d1["budget_micro_usd"].(float64)) != 500_000 || int(d1["timeout_seconds"].(float64)) != 900 {
			t.Fatalf("defaults not applied: %v", d1)
		}

		// 2nd concurrent active dispatch for the same principal MUST be refused with 429.
		code, body := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-1", DispatchRequest{
			Kind:    "bench",
			Repo:    "hanzoai/zen7",
			Command: "python bench.py",
		})
		if code != http.StatusTooManyRequests {
			t.Fatalf("2nd concurrent dispatch: status=%d body=%v, want 429", code, body)
		}

		// Complete job 1, then run jobs 2..10 ($5.00 total) and prove job 11 ($5.50) is refused 402!
		st, err := mountedStores.For(principal.MustOrgNamespace("hanzo", ""))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.completeDispatch(context.Background(), d1["id"].(string), 500_000, true); err != nil {
			t.Fatal(err)
		}
		for i := 2; i <= 10; i++ {
			code, d := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-1", DispatchRequest{
				Kind:           "test",
				Repo:           "hanzoai/zen7",
				Command:        fmt.Sprintf("pytest -k case_%d", i),
				BudgetMicroUSD: 500_000,
				TimeoutSeconds: 600,
			})
			if code != http.StatusOK {
				t.Fatalf("monthly job %d/10 failed: status=%d body=%v", i, code, d)
			}
			if _, err := st.completeDispatch(context.Background(), d["id"].(string), 500_000, true); err != nil {
				t.Fatal(err)
			}
		}

		code, body = doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-1", DispatchRequest{
			Kind:           "bench",
			Repo:           "hanzoai/zen7",
			Command:        "python bench.py",
			BudgetMicroUSD: 500_000,
		})
		if code != http.StatusPaymentRequired {
			t.Fatalf("11th monthly dispatch ($5.50 > $5.00): status=%d body=%v, want 402", code, body)
		}
	})
}

// TestDispatchIdempotentDuplicateProtection proves Acceptance #4: duplicate
// submissions with the same idempotency_key cannot bypass budgets or launch
// duplicate jobs, and mismatched payload reuse is rejected 422.
func TestDispatchIdempotentDuplicateProtection(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		var scheduled atomic.Int64
		origSched := mountedDisp.scheduler
		mountedDisp.scheduler = countingScheduler{inner: origSched, scheduled: &scheduled}

		req := DispatchRequest{
			Kind:           "train",
			Repo:           "hanzoai/zen7",
			Ref:            "main",
			Command:        "python train.py --seed 42",
			StudyID:        "study-zen7",
			ExperimentID:   "exp-zen7-01",
			BudgetMicroUSD: 500_000,
			TimeoutSeconds: 900,
			IdempotencyKey: "dup-key-zen7-1",
		}
		code1, r1 := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-dup", req)
		if code1 != http.StatusOK || r1["deduplicated"].(bool) {
			t.Fatalf("first dispatch = %d %v, want 200 deduplicated=false", code1, r1)
		}

		// Duplicate via body idempotency_key while job is still active: returns exact same
		// job with deduplicated=true, does NOT trip 1-concurrent-run cap, schedules once!
		code2, r2 := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-dup", req)
		if code2 != http.StatusOK || !r2["deduplicated"].(bool) {
			t.Fatalf("duplicate body dispatch = %d %v, want 200 deduplicated=true", code2, r2)
		}
		for _, field := range []string{"id", "scheduler_id", "ledger_receipt_id", "ledger_receipt_sha256"} {
			if r2[field] != r1[field] {
				t.Fatalf("duplicate %s = %v, want %v", field, r2[field], r1[field])
			}
		}

		// Duplicate via Idempotency-Key HTTP header also deduplicates cleanly.
		hdrReq := req
		hdrReq.IdempotencyKey = ""
		code3, r3 := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-dup", hdrReq, "Idempotency-Key", "dup-key-zen7-1")
		if code3 != http.StatusOK || !r3["deduplicated"].(bool) || r3["id"] != r1["id"] {
			t.Fatalf("duplicate header dispatch = %d %v, want 200 deduplicated=true id=%v", code3, r3, r1["id"])
		}

		if got := scheduled.Load(); got != 1 {
			t.Fatalf("scheduler called %d times for duplicate submissions, want 1", got)
		}

		// Reusing the same idempotency_key with a different command/budget must fail 422.
		mutated := req
		mutated.Command = "python train.py --seed 99"
		code4, body4 := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-dup", mutated)
		if code4 != http.StatusUnprocessableEntity {
			t.Fatalf("mutated idempotency_key = %d %v, want 422", code4, body4)
		}
	})
}

// TestAcceptance5_EveryBuildTestTrainBenchJobHasSchedulerIDAndLedgerReceipt proves
// that every dispatched build, test, train, and bench job receives a durable
// scheduler_id and atomically records an attributable Science Ledger receipt.
func TestAcceptance5_EveryBuildTestTrainBenchJobHasSchedulerIDAndLedgerReceipt(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)
		st, err := mountedStores.For(principal.MustOrgNamespace("hanzo", ""))
		if err != nil {
			t.Fatal(err)
		}

		for _, kind := range []string{"build", "test", "train", "bench"} {
			expID := "exp-zen7-" + kind
			code, out := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-receipts", DispatchRequest{
				Kind:           kind,
				Repo:           "hanzoai/zen7",
				Ref:            "main",
				Command:        "make " + kind,
				StudyID:        "study-zen7-p0",
				ExperimentID:   expID,
				BudgetMicroUSD: 250_000,
				TimeoutSeconds: 600,
				IdempotencyKey: "rcpt-" + kind,
			})
			if code != http.StatusOK {
				t.Fatalf("kind %s dispatch failed: %d %v", kind, code, out)
			}
			id := out["id"].(string)
			schedID := out["scheduler_id"].(string)
			rcptID := out["ledger_receipt_id"].(string)
			rcptSHA := out["ledger_receipt_sha256"].(string)
			if !strings.HasPrefix(id, "dsp_") || !strings.HasPrefix(schedID, "sched_") || !strings.HasPrefix(rcptID, "rcpt_") || len(rcptSHA) != 64 {
				t.Fatalf("kind %s missing durable IDs/SHA: %v", kind, out)
			}

			// GET /v1/research/dispatch/{id} returns the exact persisted state.
			gcode, got := doDispatch(t, app, http.MethodGet, "/v1/research/dispatch/"+id, "hanzo", "sci-receipts", nil)
			if gcode != http.StatusOK || got["scheduler_id"] != schedID || got["ledger_receipt_id"] != rcptID || got["ledger_receipt_sha256"] != rcptSHA {
				t.Fatalf("GET dispatch %s = %d %v", id, gcode, got)
			}

			// Verify durable attributable Science Ledger receipt in SQLite and its SHA-256.
			rcpt, ok, err := st.getDispatchReceipt(context.Background(), rcptID)
			if err != nil || !ok {
				t.Fatalf("receipt %s missing from durable store: ok=%v err=%v", rcptID, ok, err)
			}
			if rcpt.DispatchID != id || rcpt.SchedulerID != schedID || rcpt.Org != "hanzo" || rcpt.Principal != "sci-receipts" ||
				rcpt.Repo != "hanzoai/zen7" || rcpt.Kind != kind || rcpt.BudgetMicroUSD != 250_000 || rcpt.ExperimentID != expID {
				t.Fatalf("receipt attribution mismatch: %+v", rcpt)
			}
			wantSHA, err := computeDispatchReceiptSHA(rcpt)
			if err != nil || wantSHA != rcptSHA || rcpt.SHA256 != rcptSHA {
				t.Fatalf("receipt sha mismatch: stored=%q computed=%q wire=%q err=%v", rcpt.SHA256, wantSHA, rcptSHA, err)
			}

			if _, err := st.completeDispatch(context.Background(), id, 250_000, true); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// TestAcceptance6_DispatchCancellationTerminatesChildProcessesAndReleasesResources
// proves that POST /v1/research/dispatch/{id}/cancel terminates real child processes
// in the job's process group AND immediately releases the concurrency slot and
// unspent monthly budget reservation.
func TestAcceptance6_DispatchCancellationTerminatesChildProcessesAndReleasesResources(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		code, d1 := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-cancel", DispatchRequest{
			Kind:           "train",
			Repo:           "hanzoai/zen7",
			Command:        "sleep 60",
			BudgetMicroUSD: 500_000,
			TimeoutSeconds: 900,
		})
		if code != http.StatusOK {
			t.Fatalf("dispatch failed: %d %v", code, d1)
		}
		id := d1["id"].(string)

		// Spawn a real child process in its own process group and attach it to the dispatch.
		cmd := exec.Command("sh", "-c", "sleep 60")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatalf("spawn child process: %v", err)
		}
		childDone := make(chan error, 1)
		go func() { childDone <- cmd.Wait() }()
		t.Cleanup(func() {
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		})

		var hookCalled atomic.Bool
		mountedDisp.local.RegisterProcessGroup(id, cmd.Process.Pid)
		mountedDisp.local.RegisterCancel(id, func() { hookCalled.Store(true) })

		// Cancel via POST /v1/research/dispatch/{id}/cancel.
		ccode, cancelled := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch/"+id+"/cancel", "hanzo", "sci-cancel", nil)
		if ccode != http.StatusOK || cancelled["status"] != "cancelled" {
			t.Fatalf("cancel dispatch = %d %v, want 200 cancelled", ccode, cancelled)
		}
		if !hookCalled.Load() {
			t.Fatal("cancel callback was not invoked")
		}

		// Real child process MUST terminate promptly.
		select {
		case err := <-childDone:
			if err == nil {
				t.Fatal("child process exited 0 instead of being terminated by signal")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("child process was NOT terminated by dispatch cancellation")
		}

		// Both concurrency slot AND unspent $0.50 monthly reservation are released:
		// 10 subsequent $0.50 jobs fit inside the $5.00/month cap!
		st, err := mountedStores.For(principal.MustOrgNamespace("hanzo", ""))
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 10; i++ {
			ncode, nd := doDispatch(t, app, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-cancel", DispatchRequest{
				Kind:           "test",
				Repo:           "hanzoai/zen7",
				Command:        fmt.Sprintf("pytest %d", i),
				BudgetMicroUSD: 500_000,
			})
			if ncode != http.StatusOK {
				t.Fatalf("post-cancel job %d/10 rejected (%d %v): cancelled job leaked slot or monthly budget", i, ncode, nd)
			}
			if _, err := st.completeDispatch(context.Background(), nd["id"].(string), 500_000, true); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// TestAcceptance7_AutonomousResearchResumesAfterWorkerFailureWithoutDuplicating
// proves that after a worker crash / service restart, autonomous research resumes
// interrupted jobs from durable SQLite state in place without duplicating already-
// completed or already-dispatched experiments.
func TestAcceptance7_AutonomousResearchResumesAfterWorkerFailureWithoutDuplicating(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dataDir := t.TempDir()
		app1 := mountResearchAt(t, dataDir)

		// 1. Dispatch Experiment A and complete it before worker crash.
		codeA, expA := doDispatch(t, app1, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-rec", DispatchRequest{
			Kind:           "bench",
			Repo:           "hanzoai/zen7",
			Command:        "python bench.py --exp A",
			StudyID:        "study-zen7-rec",
			ExperimentID:   "exp-A",
			BudgetMicroUSD: 500_000,
			IdempotencyKey: "key-exp-A",
		})
		if codeA != http.StatusOK {
			t.Fatalf("dispatch A: %d %v", codeA, expA)
		}
		st1, err := mountedStores.For(principal.MustOrgNamespace("hanzo", ""))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st1.completeDispatch(context.Background(), expA["id"].(string), 500_000, true); err != nil {
			t.Fatal(err)
		}

		// 2. Dispatch Experiment B (in-flight when worker-1 crashes!).
		codeB, expB := doDispatch(t, app1, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-rec", DispatchRequest{
			Kind:           "train",
			Repo:           "hanzoai/zen7",
			Command:        "python train.py --exp B",
			StudyID:        "study-zen7-rec",
			ExperimentID:   "exp-B",
			BudgetMicroUSD: 500_000,
			IdempotencyKey: "key-exp-B",
		})
		if codeB != http.StatusOK {
			t.Fatalf("dispatch B: %d %v", codeB, expB)
		}

		// Simulate abrupt worker crash + pod restart: close stores and mount a fresh service on the same dataDir.
		if err := Shutdown(); err != nil {
			t.Fatalf("shutdown worker-1: %v", err)
		}
		app2 := mountResearchAt(t, dataDir)
		st2, err := mountedStores.For(principal.MustOrgNamespace("hanzo", ""))
		if err != nil {
			t.Fatal(err)
		}

		// 3. Recover autonomous dispatches on successor worker-2.
		rep, err := RecoverAutonomousDispatches(context.Background(), st2, "hanzo", "worker-2", mountedDisp.scheduler)
		if err != nil {
			t.Fatalf("RecoverAutonomousDispatches: %v", err)
		}
		if len(rep.SkippedCompletedIDs) != 1 || rep.SkippedCompletedIDs[0] != expA["id"] {
			t.Fatalf("expected completed exp-A to be skipped, got %+v", rep)
		}
		if len(rep.ResumedIDs) != 1 || rep.ResumedIDs[0] != expB["id"] {
			t.Fatalf("expected in-flight exp-B to be resumed, got %+v", rep)
		}

		// 4. Calling POST /v1/research/dispatch/{id}/resume on already-completed exp-A returns deduplicated=true.
		rcA, resA := doDispatch(t, app2, http.MethodPost, "/v1/research/dispatch/"+expA["id"].(string)+"/resume", "hanzo", "sci-rec", map[string]string{"worker_id": "worker-2"})
		if rcA != http.StatusOK || !resA["deduplicated"].(bool) || resA["status"] != "completed" {
			t.Fatalf("resume completed exp-A = %d %v, want 200 deduplicated=true completed", rcA, resA)
		}

		// 5. Re-submitting exp-B with its idempotency_key after restart returns deduplicated=true (no duplicate!).
		codeB2, expB2 := doDispatch(t, app2, http.MethodPost, "/v1/research/dispatch", "hanzo", "sci-rec", DispatchRequest{
			Kind:           "train",
			Repo:           "hanzoai/zen7",
			Command:        "python train.py --exp B",
			StudyID:        "study-zen7-rec",
			ExperimentID:   "exp-B",
			BudgetMicroUSD: 500_000,
			IdempotencyKey: "key-exp-B",
		})
		if codeB2 != http.StatusOK || !expB2["deduplicated"].(bool) || expB2["id"] != expB["id"] || expB2["ledger_receipt_id"] != expB["ledger_receipt_id"] {
			t.Fatalf("post-recovery resubmit exp-B = %d %v, want deduplicated original %v", codeB2, expB2, expB)
		}

		// 6. Verify durable store holds EXACTLY 2 dispatches (A completed, B running on worker-2 attempt 2).
		all, err := loadAll[dispatchRecord](context.Background(), st2, kindDispatch)
		if err != nil {
			t.Fatal(err)
		}
		if len(all) != 2 {
			t.Fatalf("durable dispatch count = %d, want 2 (no duplicates after worker recovery)", len(all))
		}
		recB, ok, err := st2.getDispatch(context.Background(), expB["id"].(string))
		if err != nil || !ok {
			t.Fatalf("lookup resumed exp-B: ok=%v err=%v", ok, err)
		}
		if recB.Status != "running" || recB.WorkerID != "worker-2" || recB.Attempt != 2 {
			t.Fatalf("resumed exp-B state = %+v, want status=running worker=worker-2 attempt=2", recB)
		}
	})
}

type countingScheduler struct {
	inner     DispatchScheduler
	scheduled *atomic.Int64
}

func (c countingScheduler) Schedule(ctx context.Context, org string, job *dispatchRecord) (string, error) {
	c.scheduled.Add(1)
	return c.inner.Schedule(ctx, org, job)
}

func (c countingScheduler) Cancel(ctx context.Context, org string, job *dispatchRecord) error {
	return c.inner.Cancel(ctx, org, job)
}

func (c countingScheduler) Resume(ctx context.Context, org string, job *dispatchRecord) (string, error) {
	return c.inner.Resume(ctx, org, job)
}
