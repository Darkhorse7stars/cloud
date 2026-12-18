package benchmark

// executor.go — the pluggable Factory dispatch hook for POST /v1/benchmark/runs.
//
// When no executor is configured (CLOUD_BENCHMARK_FACTORY_URL unset), the arena
// stays read-only on /v1/benchmark/runs and reports honestly that nothing was
// queued. When a RunExecutor (such as FactoryExecutor) is wired, unmeasured
// native benchmarks (or explicit force re-runs) are dispatched to the Factory
// runner with a deterministic RunRequest carrying org, caller, benchmark,
// model, study_id, candidate_id, and run_id.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/env"
)

// RunRequest is the typed Factory dispatch payload emitted when a native
// benchmark needs execution.
type RunRequest struct {
	// Org is the caller's verified org.
	Org string `json:"org"`
	// By is the verified caller identity.
	By string `json:"by"`
	// Benchmark is the catalog benchmark id to execute.
	Benchmark string `json:"benchmark"`
	// Model is the model id under test.
	Model string `json:"model"`
	// Harness names the standardized runner repository (e.g. hanzoai/enso-bench).
	Harness string `json:"harness"`
	// RunID is the shared execution identifier linking benchmark, eval, o11y, and research.
	RunID string `json:"run_id"`
	// StudyID optionally binds the dispatched run to a research/science study id
	// (always distinct from Benchmark).
	StudyID string `json:"study_id,omitempty"`
	// CandidateID optionally binds the dispatched run to an evolution candidate digest.
	CandidateID string `json:"candidate_id,omitempty"`
}

// RunDispatch is the executor's acknowledgement that a benchmark run was
// accepted for execution.
type RunDispatch struct {
	// JobID is the Factory or runner job identifier assigned to this dispatch.
	JobID string `json:"job_id"`
	// RunID is the shared execution identifier echoed back by the runner.
	RunID string `json:"run_id"`
	// Status is the initial execution state returned by the runner (e.g. queued, running).
	Status string `json:"status"`
	// Harness names the runner repository handling the execution.
	Harness string `json:"harness"`
	// Target names the Factory endpoint or queue that accepted the dispatch.
	Target string `json:"target,omitempty"`
}

// RunExecutor dispatches unmeasured native benchmarks to an execution backend
// such as Hanzo Factory.
type RunExecutor interface {
	Dispatch(ctx context.Context, req RunRequest) (RunDispatch, error)
}

// FactoryExecutor dispatches benchmark runs over HTTP JSON to a Hanzo Factory
// endpoint (configured via CLOUD_BENCHMARK_FACTORY_URL and optional
// CLOUD_BENCHMARK_FACTORY_TOKEN).
type FactoryExecutor struct {
	Endpoint string
	Token    string
	Client   *http.Client
}

// newFactoryExecutorFromEnv builds a FactoryExecutor when
// CLOUD_BENCHMARK_FACTORY_URL is configured, or returns nil otherwise.
func newFactoryExecutorFromEnv() RunExecutor {
	base := strings.TrimSpace(env.Or("CLOUD_BENCHMARK_FACTORY_URL", ""))
	if base == "" {
		return nil
	}
	return &FactoryExecutor{
		Endpoint: strings.TrimRight(base, "/") + "/v1/factory/benchmark-runs",
		Token:    strings.TrimSpace(env.Or("CLOUD_BENCHMARK_FACTORY_TOKEN", "")),
		Client:   &http.Client{Timeout: 15 * time.Second},
	}
}

// Dispatch posts req to the Factory endpoint and decodes the RunDispatch
// acknowledgement, failing closed on any non-2xx status or missing job_id.
func (f *FactoryExecutor) Dispatch(ctx context.Context, req RunRequest) (RunDispatch, error) {
	if f == nil || strings.TrimSpace(f.Endpoint) == "" {
		return RunDispatch{}, fmt.Errorf("factory executor: endpoint not configured")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return RunDispatch{}, fmt.Errorf("factory executor: marshal: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, f.Endpoint, bytes.NewReader(body))
	if err != nil {
		return RunDispatch{}, fmt.Errorf("factory executor: request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if f.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+f.Token)
	}
	hc := f.Client
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := hc.Do(httpReq)
	if err != nil {
		return RunDispatch{}, fmt.Errorf("factory executor: dispatch failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return RunDispatch{}, fmt.Errorf("factory executor: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out RunDispatch
	if err := json.Unmarshal(raw, &out); err != nil {
		return RunDispatch{}, fmt.Errorf("factory executor: decode response: %w", err)
	}
	if strings.TrimSpace(out.JobID) == "" {
		return RunDispatch{}, fmt.Errorf("factory executor: response missing job_id")
	}
	if out.RunID == "" {
		out.RunID = req.RunID
	}
	if out.Status == "" {
		out.Status = "queued"
	}
	if out.Harness == "" {
		out.Harness = req.Harness
	}
	if out.Target == "" {
		out.Target = f.Endpoint
	}
	return out, nil
}

// mintBenchmarkRunID derives a clean execution identifier for a dispatched
// benchmark run when the caller did not specify one.
func mintBenchmarkRunID(org, benchmarkID, model string, at time.Time) string {
	h := sha256.Sum256([]byte(org + "\x00" + benchmarkID + "\x00" + model + "\x00" + at.UTC().Format(time.RFC3339Nano)))
	return "bench-" + benchmarkID + "-" + hex.EncodeToString(h[:6])
}
