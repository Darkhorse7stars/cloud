package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
)

type stubExecutor struct {
	mu   sync.Mutex
	reqs []RunRequest
	err  error
}

func (e *stubExecutor) Dispatch(_ context.Context, req RunRequest) (RunDispatch, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reqs = append(e.reqs, req)
	if e.err != nil {
		return RunDispatch{}, e.err
	}
	return RunDispatch{
		JobID:   "job-" + req.Benchmark,
		RunID:   req.RunID,
		Status:  "queued",
		Harness: req.Harness,
		Target:  "factory://local",
	}, nil
}

func TestRunDispatchesNativeViaExecutorAndSkipsHeldUnlessForced(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, s := mount(t)
		exec := &stubExecutor{}
		s.State.executor = exec

		at := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		if err := s.State.store.Append(bg, attempt{
			Benchmark: "gpqa_diamond", ID: "q0", Model: "zen-1", Correct: true, Answer: "A", Run: "r1", At: at,
		}); err != nil {
			t.Fatal(err)
		}

		ask := map[string]any{
			"benchmarks":   []string{"gpqa_diamond", "humanitys_last_exam", "swe_bench_pro"},
			"model":        "zen-1",
			"run_id":       "sci-run-42",
			"study_id":     "study-zen-q4",
			"candidate_id": "sha256:" + strings.Repeat("a", 64),
		}
		code, raw := do(t, app, acme, "POST", "/v1/benchmark/runs", ask)
		var m measurements
		if err := json.Unmarshal(raw, &m); err != nil || code != 200 || len(m.Data) != 3 {
			t.Fatalf("run: %d %s", code, raw)
		}

		// gpqa_diamond is held -> served without dispatch.
		if m.Data[0].Latest == nil || m.Data[0].Dispatch != nil {
			t.Fatalf("held benchmark should not dispatch: %+v", m.Data[0])
		}
		// humanitys_last_exam is native and unmeasured -> dispatched!
		if m.Data[1].Dispatch == nil || m.Data[1].Dispatch.JobID != "job-humanitys_last_exam" || m.Data[1].Dispatch.RunID != "sci-run-42" {
			t.Fatalf("expected native dispatch, got %+v", m.Data[1])
		}
		// swe_bench_pro is non-native -> never dispatched even with executor wired.
		if m.Data[2].Dispatch != nil || !strings.Contains(m.Data[2].Note, "/v1/benchmark/attempts") {
			t.Fatalf("non-native benchmark should not dispatch: %+v", m.Data[2])
		}
		if len(exec.reqs) != 1 || exec.reqs[0].StudyID != "study-zen-q4" || exec.reqs[0].Benchmark != "humanitys_last_exam" {
			t.Fatalf("unexpected dispatch requests: %+v", exec.reqs)
		}

		// With force=true, held native benchmark IS dispatched.
		code, raw = do(t, app, acme, "POST", "/v1/benchmark/runs", map[string]any{
			"benchmarks": []string{"gpqa_diamond"},
			"model":      "zen-1",
			"force":      true,
		})
		if code != 200 {
			t.Fatalf("forced run: %d %s", code, raw)
		}
		if len(exec.reqs) != 2 || exec.reqs[1].Benchmark != "gpqa_diamond" {
			t.Fatalf("forced run did not dispatch gpqa_diamond: %+v", exec.reqs)
		}

		// Executor failure returns 502 Bad Gateway (never fake queued).
		exec.err = errors.New("factory unavailable")
		code, _ = do(t, app, acme, "POST", "/v1/benchmark/runs", map[string]any{
			"benchmarks": []string{"humanitys_last_exam"},
			"model":      "zen-1",
		})
		if code != http.StatusBadGateway {
			t.Fatalf("executor error: got %d, want 502", code)
		}
	})
}

func TestFactoryExecutorHTTPContract(t *testing.T) {
	var gotAuth string
	var gotReq RunRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/factory/benchmark-runs" {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(RunDispatch{
			JobID:  "fac-job-99",
			RunID:  gotReq.RunID,
			Status: "queued",
		})
	}))
	defer srv.Close()

	t.Setenv("CLOUD_BENCHMARK_FACTORY_URL", srv.URL)
	t.Setenv("CLOUD_BENCHMARK_FACTORY_TOKEN", "tok-secret")
	exec := newFactoryExecutorFromEnv()
	if exec == nil {
		t.Fatal("expected FactoryExecutor from env")
	}

	disp, err := exec.Dispatch(context.Background(), RunRequest{
		Org:       "acme",
		By:        "u-acme",
		Benchmark: "gpqa_diamond",
		Model:     "zen-1",
		Harness:   measurer,
		RunID:     "run-99",
		StudyID:   "study-99",
	})
	if err != nil {
		t.Fatalf("FactoryExecutor.Dispatch: %v", err)
	}
	if gotAuth != "Bearer tok-secret" {
		t.Fatalf("auth header = %q, want Bearer tok-secret", gotAuth)
	}
	if disp.JobID != "fac-job-99" || disp.RunID != "run-99" || disp.Harness != measurer {
		t.Fatalf("unexpected dispatch: %+v", disp)
	}
	if gotReq.StudyID != "study-99" || gotReq.Benchmark != "gpqa_diamond" {
		t.Fatalf("unexpected factory request payload: %+v", gotReq)
	}
}
