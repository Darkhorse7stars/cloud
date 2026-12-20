package eval

// benchmark.go — a run of a published benchmark, the only way a score is made.
//
// A number filed by the machine that computed it can be any number: a harness
// that scores locally and posts the result has nothing between its arithmetic and
// the ledger. So a scored run is not posted. The caller names a benchmark and a
// model, and the cloud does the rest: it picks the items from a registry the
// caller cannot read, has a worker answer them, grades the answers with a grader
// pinned by digest, and files verdicts the research ledger turns into numbers.
// The caller reads the result back; it never writes one.
//
// The registry, the grader and the worker dispatch are a deployment's own: a
// build without them answers 501. They arrive through UseBenchmarks, one
// implementation per process.

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	// maxBenchmarkArms bounds the arms one benchmark run measures: the model asked
	// for, a contrast and the ablations of a lineage.
	maxBenchmarkArms = 6
	// maxBenchmarkItems bounds how many items one run draws.
	maxBenchmarkItems = 5000
)

// benchmarkIDRE is the shape of a registry id.
var benchmarkIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// studyRE is a lineage's slug.
var studyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,62}$`)

// BenchmarkRequest is what a caller may say about a benchmark run: which
// benchmark, which models, how many items, and which candidate and hypothesis the
// result is for. Nothing in it is an item, a score, a grader or a time: those are
// the registry's and the cloud's, and a field for any of them would be a way to
// fake one.
type BenchmarkRequest struct {
	// Benchmark is the registry id of the benchmark to run.
	Benchmark string `json:"benchmark"`
	// Model is the model to measure, by the name the catalog gives it.
	Model string `json:"model"`
	// Arms are measured on the same items as Model, so the result is a paired
	// comparison: Model is the matched baseline, arm a; the first of Arms that is not
	// Model is the contrast, arm b, and the paired delta is b minus a; any others are
	// reported beside them. An entry equal to Model is ignored. Each is a catalog
	// model name.
	Arms []string `json:"arms,omitempty"`
	// N is how many items to draw. The cloud chooses which, in an order it fixes
	// for every arm of the run; zero draws the benchmark's whole set.
	N int `json:"n,omitempty"`
	// Candidate is the candidate_id (sha256:<hex>) the run evaluates, when the
	// project holds one.
	Candidate string `json:"candidate,omitempty"`
	// Hypothesis is the hypothesis_id (sha256:<hex>) the run tests, when the
	// project holds one.
	Hypothesis string `json:"hypothesis,omitempty"`
	// Study is the study every run of this one belongs to: a lineage's slug. Empty
	// names none.
	Study string `json:"study,omitempty"`
	// IdempotencyKey is the caller's key for starting this run once: the same key
	// from the same org answers the run it started.
	IdempotencyKey string `json:"-"`
	// Authorization is the caller's own bearer, passed to the implementation for the
	// calls it makes as the caller. It is never recorded.
	Authorization string `json:"-"`
}

// BenchmarkArm is one model's result on a benchmark run.
type BenchmarkArm struct {
	// Name is the arm's label in the run: a is the model asked for, then b, c, d.
	Name string `json:"name"`
	// Model is the catalog name the arm was asked for.
	Model string `json:"model"`
	// Kind is engine for a model served by our own engine, and provider for a
	// baseline a provider served.
	Kind string `json:"kind"`
	// Served is the SHA-256 (64 lowercase hex) over the canonical JSON of the
	// identity that answered, verified by the cloud. For an engine arm it names the
	// checkpoint.
	Served string `json:"served,omitempty"`
	// Answered is how many items came back with an answer the cloud accepted.
	Answered *int `json:"answered,omitempty"`
	// Correct is how many answers the pinned grader marked right.
	Correct *int `json:"correct,omitempty"`
	// Accuracy is Correct over the items drawn. An item with no answer is wrong.
	// Absent until the arm is graded.
	Accuracy *float64 `json:"accuracy,omitempty"`
	// Lo is the lower end of the 95% Wilson interval of Accuracy.
	Lo *float64 `json:"lo,omitempty"`
	// Hi is the upper end of the 95% Wilson interval of Accuracy.
	Hi *float64 `json:"hi,omitempty"`
	// Run is the research ledger's id for the arm's run.
	Run string `json:"run,omitempty"`
	// Receipt is the content address (sha256:<hex>) of the arm's run receipt.
	Receipt string `json:"receipt,omitempty"`
}

// BenchmarkPair is the paired comparison of the first two arms.
type BenchmarkPair struct {
	// AOnly is the items only arm a answered correctly.
	AOnly int `json:"a_only"`
	// BOnly is the items only arm b answered correctly.
	BOnly int `json:"b_only"`
	// Both is the items both arms answered correctly.
	Both int `json:"both"`
	// Neither is the items neither arm answered correctly.
	Neither int `json:"neither"`
	// P is the exact two-sided McNemar p-value over the discordant items.
	P float64 `json:"p"`
	// Delta is arm b's accuracy minus arm a's, in fractions of one, over the items
	// both were measured on.
	Delta float64 `json:"delta"`
	// Lo is the lower end of the 95% interval of Delta, matched pairs.
	Lo float64 `json:"lo"`
	// Hi is the upper end of the 95% interval of Delta, matched pairs.
	Hi float64 `json:"hi"`
}

// BenchmarkRun is a benchmark run as the cloud holds it.
type BenchmarkRun struct {
	// Eval is the run's id, `ev_` and 32 lowercase hex digits.
	Eval string `json:"id"`
	// Benchmark is the registry id the items were drawn from.
	Benchmark string `json:"benchmark"`
	// Status is queued, running, done, partial or failed. Partial is a run some of
	// whose items were never answered or never attested: it is scored with those
	// items wrong, and says so.
	Status string `json:"status"`
	// Items is how many items the run drew.
	Items int `json:"items"`
	// Created is when the cloud accepted the request, RFC 3339 UTC, on its own
	// clock.
	Created string `json:"created"`
	// Updated is when the run last changed, RFC 3339 UTC, on the cloud's clock.
	Updated string `json:"updated"`
	// Arms are the models measured, in the order asked.
	Arms []BenchmarkArm `json:"arms"`
	// Pair is the paired comparison of arms a and b, once both are graded.
	Pair *BenchmarkPair `json:"pair,omitempty"`
	// Reason is why a run failed, in words that name no internals.
	Reason string `json:"reason,omitempty"`
}

// BenchmarkRuns is the cloud's one producer of a scored run.
type BenchmarkRuns interface {
	// Start accepts a run for the validated caller of ctx, or refuses it.
	Start(ctx context.Context, in *BenchmarkRequest) (*BenchmarkRun, error)
	// Get answers a run of the caller's own org, and 404 for any other.
	Get(ctx context.Context, id string) (*BenchmarkRun, error)
}

// benchmarks is the installed implementation.
var benchmarks atomic.Pointer[BenchmarkRuns]

// UseBenchmarks installs the process's benchmark runs: the registry, the grader
// and the worker dispatch. A second call replaces the first.
func UseBenchmarks(b BenchmarkRuns) {
	if b == nil {
		benchmarks.Store(nil)
		return
	}
	benchmarks.Store(&b)
}

func benchmarkRuns() (BenchmarkRuns, error) {
	if b := benchmarks.Load(); b != nil {
		return *b, nil
	}
	return nil, zip.Errorf(http.StatusNotImplemented, "evals/runs: this deployment holds no benchmark registry")
}

// startBenchmark checks a benchmark run request and hands it to the cloud's
// benchmark runs. A benchmark run is graded by the registry's pinned grader and
// nothing the caller names: no dataset, no judge, no limit, no run label.
func (s *service) startBenchmark(ctx context.Context, in *runRequest) (*runSummary, error) {
	if _, err := principal.Acting(ctx); err != nil {
		return nil, err
	}
	if in.Dataset != "" || in.Judge != nil || in.Limit != 0 || strings.TrimSpace(in.RunName) != "" || in.Ref != nil {
		return nil, zip.ErrBadRequest("evals/runs: a benchmark run names a benchmark and a model, and no dataset, judge, limit, runName or runRef: its items and its grader are the registry's")
	}
	req := BenchmarkRequest{
		Benchmark: strings.TrimSpace(in.Benchmark), Model: strings.TrimSpace(in.Model), N: in.N,
		Candidate: strings.TrimSpace(in.Candidate), Hypothesis: strings.TrimSpace(in.Hypothesis),
		Study: strings.TrimSpace(in.Study), IdempotencyKey: strings.TrimSpace(in.IdempotencyKey),
		Authorization: strings.TrimSpace(in.Authorization),
	}
	switch {
	case !benchmarkIDRE.MatchString(req.Benchmark):
		return nil, zip.ErrBadRequest("evals/runs: benchmark is a registry id")
	case req.Model == "":
		return nil, zip.ErrBadRequest("evals/runs: model is required")
	case req.N < 0 || req.N > maxBenchmarkItems:
		return nil, zip.Errorf(http.StatusBadRequest, "evals/runs: n is 0 for the whole set, or 1 to %d", maxBenchmarkItems)
	case req.Study != "" && !studyRE.MatchString(req.Study):
		return nil, zip.ErrBadRequest("evals/runs: study is a lowercase slug of 3 to 63 characters")
	case len(req.IdempotencyKey) > 200:
		return nil, zip.ErrBadRequest("evals/runs: the idempotency key is at most 200 bytes")
	case req.Authorization == "":
		return nil, zip.ErrUnauthorized("evals/runs: missing Authorization bearer")
	}
	// Model is arm a. An arm named Model again is the same arm, ignored; any other arm
	// named twice, or blank, is an error.
	seen := map[string]bool{req.Model: true}
	for _, a := range in.Arms {
		a = strings.TrimSpace(a)
		switch {
		case a == "":
			return nil, zip.ErrBadRequest("evals/runs: each arm is a named model")
		case a == req.Model:
			continue
		case seen[a]:
			return nil, zip.ErrBadRequest("evals/runs: each arm is a different model")
		}
		seen[a] = true
		req.Arms = append(req.Arms, a)
	}
	if len(req.Arms)+1 > maxBenchmarkArms {
		return nil, zip.Errorf(http.StatusBadRequest, "evals/runs: a run measures at most %d arms", maxBenchmarkArms)
	}
	b, err := benchmarkRuns()
	if err != nil {
		return nil, err
	}
	run, err := b.Start(ctx, &req)
	if err != nil {
		return nil, err
	}
	return &runSummary{
		Dataset: run.Benchmark, Model: req.Model, JudgeModel: "", RunName: run.Eval, Items: run.Items,
		Eval: run.Eval, Status: run.Status,
	}, nil
}

// runRef addresses one benchmark run of the caller's org.
type benchmarkRef struct {
	// ID is the run's eval id, from the URL.
	ID string `json:"id"`
}

// getBenchmarkRun answers a benchmark run of the caller's org: its status, and
// once graded each arm's counts, share and Wilson interval, the pair's exact
// McNemar p, and the ledger ids and receipts. It never carries an item, a prompt,
// a gold answer or a completion; the items are sealed. Any run that is not the
// caller org's is 404, which is what another tenant's run looks like from here.
func (s *service) getBenchmarkRun(ctx context.Context, in *benchmarkRef) (*BenchmarkRun, error) {
	if _, err := principal.Acting(ctx); err != nil {
		return nil, err
	}
	b, err := benchmarkRuns()
	if err != nil {
		return nil, err
	}
	return b.Get(ctx, strings.TrimSpace(in.ID))
}
