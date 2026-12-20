package eval

// These tests hold the benchmark door to one property: a caller names a benchmark
// and a model and reads the result back. It has no field to send an item, a score,
// a grader or a time, and nothing it sends reaches the implementation but the six
// things BenchmarkRequest carries.

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// fakeRuns is a benchmark implementation that records what it was asked and holds
// runs by the org that started them.
type fakeRuns struct {
	mu   sync.Mutex
	got  []BenchmarkRequest
	runs map[string]string // eval id -> org
}

func (f *fakeRuns) Start(ctx context.Context, in *BenchmarkRequest) (*BenchmarkRun, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, *in)
	id := "ev_0123456789abcdef0123456789abcdef"
	if f.runs == nil {
		f.runs = map[string]string{}
	}
	f.runs[id] = org
	return &BenchmarkRun{Eval: id, Benchmark: in.Benchmark, Status: "queued", Items: 198}, nil
}

func (f *fakeRuns) Get(ctx context.Context, id string) (*BenchmarkRun, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runs[id] != org {
		return nil, zip.ErrNotFound("run not found")
	}
	return &BenchmarkRun{Eval: id, Benchmark: "gpqa-diamond", Status: "running", Items: 198, Arms: []BenchmarkArm{{Name: "a", Model: "zen7", Kind: "engine"}}}, nil
}

func installRuns(t *testing.T) *fakeRuns {
	t.Helper()
	f := &fakeRuns{}
	UseBenchmarks(f)
	t.Cleanup(func() { UseBenchmarks(nil) })
	return f
}

// The request the implementation receives has seven fields and none of them is an
// item, a score, a grader or a time. A field added to it fails here until someone
// decides it is not a way to fake one.
func TestABenchmarkRequestCarriesNoItemScoreGraderOrTime(t *testing.T) {
	var got []string
	rt := reflect.TypeOf(BenchmarkRequest{})
	for i := range rt.NumField() {
		name, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			got = append(got, name)
		}
	}
	sort.Strings(got)
	want := []string{"arms", "benchmark", "candidate", "hypothesis", "model", "n", "study"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BenchmarkRequest fields = %v, want %v", got, want)
	}
}

func TestABenchmarkRunIsStartedAndReadBackByItsOrgAlone(t *testing.T) {
	app, _ := mountApp(t)
	f := installRuns(t)

	// What a caller tries to send besides the six: an item list, scores, a grader,
	// a timestamp, a receipt. None of it has a field, so none of it arrives.
	body := map[string]any{
		"benchmark": "gpqa-diamond", "model": "zen7", "arms": []string{"zen7", "baseline-a"}, "n": 50, "study": "lineage-one",
		"hypothesis": "lineage-hyp-v1",
		"items":      []any{map[string]any{"id": "q1", "gold": "B"}},
		"score":      0.99,
		"scores":     []any{1, 1, 1},
		"grader":     "always-right",
		"created_at": "2020-01-01T00:00:00Z",
		"created":    "2020-01-01T00:00:00Z",
		"when":       "2020-01-01T00:00:00Z",
		"verdicts":   []any{map[string]any{"item": "q1", "correct": true}},
		"receipt":    "sha256:" + strings.Repeat("a", 64),
		"served":     "0000",
		"status":     "done",
	}
	code, out := doAuth(t, app, http.MethodPost, "/v1/eval/runs", "acme", "Bearer tok", body)
	if code != http.StatusAccepted {
		t.Fatalf("start: %d %s, want 202", code, out)
	}
	var sum map[string]any
	if err := json.Unmarshal(out, &sum); err != nil {
		t.Fatal(err)
	}
	if sum["id"] != "ev_0123456789abcdef0123456789abcdef" || sum["status"] != "queued" {
		t.Fatalf("answer = %v, want the cloud's own eval id and status", sum)
	}
	if len(f.got) != 1 {
		t.Fatalf("implementation saw %d requests", len(f.got))
	}
	if g := f.got[0]; g.Benchmark != "gpqa-diamond" || g.Model != "zen7" || g.N != 50 || !reflect.DeepEqual(g.Arms, []string{"baseline-a"}) || g.Study != "lineage-one" || g.Hypothesis != "lineage-hyp-v1" || g.Authorization != "Bearer tok" {
		t.Fatalf("implementation saw %+v", g)
	}

	// The run reads back for the org that started it, and as nothing for another.
	code, out = do(t, app, http.MethodGet, "/v1/eval/runs/"+sum["id"].(string), "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("read: %d %s", code, out)
	}
	for _, leak := range []string{"items", "gold", "prompt", "completion", "question"} {
		if strings.Contains(string(out), `"`+leak+`":[`) || (leak != "items" && strings.Contains(string(out), `"`+leak+`"`)) {
			t.Errorf("a run read back names %q: %s", leak, out)
		}
	}
	if code, out = do(t, app, http.MethodGet, "/v1/eval/runs/"+sum["id"].(string), "rival", nil); code != http.StatusNotFound {
		t.Fatalf("another org's read: %d %s, want 404", code, out)
	}
	if code, _ = do(t, app, http.MethodGet, "/v1/eval/runs/"+sum["id"].(string), "", nil); code != http.StatusUnauthorized {
		t.Fatalf("nobody's read: %d, want 401", code)
	}
}

// A benchmark run is graded by the registry's grader over the registry's items: it
// takes no dataset, judge, limit, run name or run ref, and each of those is a
// refusal and not a quiet ignore.
func TestABenchmarkRunTakesNoDatasetJudgeOrLimit(t *testing.T) {
	app, _ := mountApp(t)
	f := installRuns(t)
	base := func() map[string]any { return map[string]any{"benchmark": "gpqa-diamond", "model": "zen7"} }
	for name, add := range map[string]map[string]any{
		"a dataset":  {"dataset": "mine"},
		"a judge":    {"judge": map[string]any{"model": "zen7"}},
		"a limit":    {"limit": 5},
		"a run name": {"runName": "my-run"},
		"a run ref":  {"runRef": map[string]any{"run_id": "x"}},
	} {
		body := base()
		for k, v := range add {
			body[k] = v
		}
		if code, out := doAuth(t, app, http.MethodPost, "/v1/eval/runs", "acme", "Bearer tok", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, out)
		}
	}
	for name, body := range map[string]map[string]any{
		"a malformed id":       {"benchmark": "GPQA Diamond!", "model": "zen7"},
		"no model":             {"benchmark": "gpqa-diamond"},
		"a negative n":         {"benchmark": "gpqa-diamond", "model": "zen7", "n": -1},
		"too large an n":       {"benchmark": "gpqa-diamond", "model": "zen7", "n": 1 << 20},
		"too many arms":        {"benchmark": "gpqa-diamond", "model": "zen7", "arms": []string{"a", "b", "c", "d", "e", "f"}},
		"an arm repeated":      {"benchmark": "gpqa-diamond", "model": "zen7", "arms": []string{"x", "x"}},
		"a malformed study":    {"benchmark": "gpqa-diamond", "model": "zen7", "study": "Not A Slug"},
		"study with a dataset": {"dataset": "mine", "model": "zen7", "study": "lineage-one"},
		"a blank arm":          {"benchmark": "gpqa-diamond", "model": "zen7", "arms": []string{" "}},
		"arms with a dataset":  {"dataset": "mine", "model": "zen7", "arms": []string{"x"}},
	} {
		if code, out := doAuth(t, app, http.MethodPost, "/v1/eval/runs", "acme", "Bearer tok", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, out)
		}
	}
	if code, out := do(t, app, http.MethodPost, "/v1/eval/runs", "acme", base()); code != http.StatusUnauthorized {
		t.Errorf("no bearer: %d %s, want 401", code, out)
	}
	if len(f.got) != 0 {
		t.Errorf("a refused request reached the implementation: %+v", f.got)
	}
}

// A deployment with no registry says so, and starts nothing.
func TestABuildWithNoRegistryAnswersNotImplemented(t *testing.T) {
	app, _ := mountApp(t)
	UseBenchmarks(nil)
	if code, out := doAuth(t, app, http.MethodPost, "/v1/eval/runs", "acme", "Bearer tok", map[string]any{"benchmark": "gpqa-diamond", "model": "zen7"}); code != http.StatusNotImplemented {
		t.Errorf("start: %d %s, want 501", code, out)
	}
	if code, out := do(t, app, http.MethodGet, "/v1/eval/runs/ev_0123456789abcdef0123456789abcdef", "acme", nil); code != http.StatusNotImplemented {
		t.Errorf("read: %d %s, want 501", code, out)
	}
}
