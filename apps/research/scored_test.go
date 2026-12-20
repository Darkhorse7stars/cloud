package research

// These tests hold the ledger to one property: a scored run has one producer. The
// client door files a registration with no number in it, the artifact door files no
// receipt, and the scored-run op derives every number from verdicts, stamps its own
// clock and marks what it makes as the server's.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/stat"
	"zap-proto.io/zip"
)

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

const evalOne = "ev_0123456789abcdef0123456789abcdef"

// The client door files what is about to be measured and nothing that was. Each
// field below is a number, a count, a time or an origin only the server may write.
func TestTheClientDoorFilesNoNumberAndNoTime(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		for name, extra := range map[string]map[string]any{
			"a measure":    {"measures": []any{map[string]any{"category": "all", "metric": "accuracy", "value": 0.99}}},
			"a count":      {"questions": 198},
			"an answered":  {"answered": 198},
			"a start time": {"when": "2026-01-01T00:00:00Z"},
			"an end time":  {"ended": "2026-01-01T01:00:00Z"},
			"an origin":    {"by": "someone-else"},
			"a cost":       {"cost_usd": 1.5},
			"a duration":   {"duration_ms": 5},
			"evidence":     {"evidence_refs": []string{"evidence://made-up"}},
			"a kind":       {"kind": "eval"},
			"a hypothesis": {"hypothesis_id": "lineage-hyp-v1"},
			"a checkpoint": {"checkpoint_sha256": strings.Repeat("a", 64)},
			"a sample set": {"total_samples": 198},
			"a loss count": {"infra_errors": 0},
			"a receipt":    {"receipt_sha256": strings.Repeat("b", 64)},
		} {
			t.Run(name, func(t *testing.T) {
				run := map[string]any{"id": "r-" + strings.ReplaceAll(name, " ", "-"), "benchmark": "held-out", "split": "test", "system": "zen7"}
				for k, v := range extra {
					run[k] = v
				}
				code, out := asWith(t, app, "harness", http.MethodPost, "/v1/research/runs", map[string]any{"runs": []any{run}}, inProject)
				if code != http.StatusUnprocessableEntity {
					t.Fatalf("a run carrying %s: %d %v, want 422", name, code, out)
				}
				if c, o := asWith(t, app, "key", http.MethodGet, "/v1/research/runs?id="+run["id"].(string), nil, inProject); c != http.StatusOK || countOf(o) != 0 {
					t.Errorf("a refused run was stored: %d %v", c, o)
				}
			})
		}

		t.Run("a registration", func(t *testing.T) {
			before := time.Now().UTC().Add(-time.Second)
			run := map[string]any{"id": "r-ok", "benchmark": "held-out", "split": "test", "system": "zen7", "version": "v1"}
			if code, out := asWith(t, app, "harness", http.MethodPost, "/v1/research/runs", map[string]any{"runs": []any{run}}, inProject); code != http.StatusOK {
				t.Fatalf("a registration: %d %v", code, out)
			}
			row := runRow(t, app, "r-ok")
			when, err := time.Parse(time.RFC3339, row["when"].(string))
			if err != nil || when.Before(before) || when.After(time.Now().UTC().Add(time.Second)) {
				t.Errorf("when = %v, want the server's clock", row["when"])
			}
			if row["by"] != harnessSubject {
				t.Errorf("by = %v, want the validated caller %s", row["by"], harnessSubject)
			}
			if ms, _ := row["measures"].([]any); len(ms) != 0 {
				t.Errorf("a registration holds measures: %v", ms)
			}
		})

		t.Run("an id of an eval", func(t *testing.T) {
			run := map[string]any{"id": evalOne + "-a", "benchmark": "held-out", "split": "test", "system": "zen7"}
			if code, out := asWith(t, app, "harness", http.MethodPost, "/v1/research/runs", map[string]any{"runs": []any{run}}, inProject); code != http.StatusUnprocessableEntity {
				t.Fatalf("a run named like an eval's: %d %v, want 422", code, out)
			}
		})
	})
}

// Every field a run has is classified: a caller may set it, or only the server may,
// or the server forces it. A field added to Run changes this list, and the test
// fails until someone decides which it is.
func TestEveryRunFieldIsClassified(t *testing.T) {
	var r Run
	fill(reflect.ValueOf(&r).Elem())
	got := serverOwned(r)
	sort.Strings(got)
	want := []string{"answered", "by", "checkpoint_sha256", "cost_usd", "duration_ms", "ended", "evidence_refs", "hypothesis_id", "infra_errors", "kind", "measures", "questions", "receipt_sha256", "total_samples", "when"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("server-owned run fields = %v, want %v", got, want)
	}
}

func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		fill(p.Elem())
		v.Set(p)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		fill(s.Index(0))
		v.Set(s)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Field(i).CanSet() {
				fill(v.Field(i))
			}
		}
	}
}

// A receipt is the server's. No caller files one, and bytes the server made are
// never the caller's, in either order.
func TestOnlyTheServerFilesAReceipt(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		file := func(body string) (int, map[string]any) {
			return asWith(t, app, "harness", http.MethodPost, "/v1/research/artifacts", ResearchArtifact{
				Kind: "result", ArtifactID: "receipt-x", MediaType: "application/json", Content: base64.StdEncoding.EncodeToString([]byte(body)),
			}, inProject)
		}
		for _, schema := range []string{"hanzo-run-receipt/v1", "hanzo-run-receipt/eval-v1"} {
			if code, out := file(`{"schema":"` + schema + `","run_id":"x"}`); code != http.StatusUnprocessableEntity {
				t.Errorf("a caller's %s receipt: %d %v, want 422", schema, code, out)
			}
		}
		if code, out := file(`{"schema":"somebody-elses/v1"}`); code != http.StatusOK {
			t.Errorf("another schema: %d %v, want 200", code, out)
		}

		st, err := storeFor(mountedStores, "acme")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		// The bytes a caller stored first cannot be claimed by the server, and the
		// bytes the server made cannot be taken over by a caller.
		callers := `{"note":"stored by a caller first"}`
		if code, out := file(callers); code != http.StatusOK {
			t.Fatalf("caller's bytes: %d %v", code, out)
		}
		if _, err := mountedOps.fileMadeByEval(ctx, st, proj, harnessSubject, ResearchArtifact{Kind: "evidence"}, []byte(callers), nil); err == nil || !strings.Contains(err.Error(), "stored first by a caller") {
			t.Errorf("the server took bytes a caller stored first: %v", err)
		}
		servers := `{"note":"made by the server first"}`
		if _, err := mountedOps.fileMadeByEval(ctx, st, proj, harnessSubject, ResearchArtifact{Kind: "evidence"}, []byte(servers), nil); err != nil {
			t.Fatal(err)
		}
		if code, out := file(servers); code != http.StatusConflict {
			t.Errorf("a caller re-filing the server's bytes: %d %v, want 409", code, out)
		}
	})
}

// evalFixture is a finished eval over 100 items in two categories, as the eval
// service files it.
type evalFixture struct {
	in      client.ResearchScoredIn
	dataset string
}

const evalItems = 100

func evalArm(name, kind string, correct, answered func(i int) bool) client.ResearchScoredArm {
	vs := make([]client.ResearchVerdict, evalItems)
	for i := range vs {
		cat := "bio"
		if i >= evalItems/2 {
			cat = "chem"
		}
		a := answered(i)
		vs[i] = client.ResearchVerdict{Item: fmt.Sprintf("q%03d", i), Category: cat, Answered: a, Correct: a && correct(i), Attested: a}
	}
	return client.ResearchScoredArm{
		Name: name, System: "sku-" + name, Version: pinFor(name, kind), Kind: kind, Baseline: name == "b",
		ServedDigest: digestOf("served " + name), AttestDigest: digestOf("attest " + name), Verdicts: vs,
	}
}

func always(int) bool { return true }

// pinFor is an engine arm's pinned checkpoint digest, and a provider arm's served digest.
func pinFor(name, kind string) string {
	if kind == "engine" {
		return digestOf("checkpoint " + name)
	}
	return "v-" + name
}

func newEval(eval string) evalFixture {
	items := digestOf("items")
	return evalFixture{dataset: "sha256:" + items, in: client.ResearchScoredIn{
		Project: proj, Eval: eval, Benchmark: "held-out", Split: "test", ItemsSHA256: items,
		GraderID: "gpqa-letter", GraderSHA256: digestOf("grader"), GraderCommit: "c0ffee1",
		Items: evalItems, Temperature: 0, MaxTokens: 1024,
		Filer:     client.ResearchFiler{By: harnessSubject, As: []string{harnessSubject}, Person: true},
		StartedAt: time.Now().Add(-time.Minute).Unix(),
		Arms: []client.ResearchScoredArm{
			evalArm("a", "engine", func(i int) bool { return i < 60 }, always),
			evalArm("b", "provider", func(i int) bool { return i >= 20 && i < 70 }, func(i int) bool { return i < 90 }),
		},
	}}
}

// mustGet reads path as a member of the org and answers the body.
func mustGet(t *testing.T, app *zip.App, path string) map[string]any {
	t.Helper()
	code, out := asWith(t, app, "key", http.MethodGet, path, nil, inProject)
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %v", path, code, out)
	}
	return out
}

// The ledger derives the numbers from the verdicts: the share, its Wilson interval,
// the counts, and the pair's exact p. The clock and the sequence are the server's.
func TestAScoredRunIsDerivedFromItsVerdicts(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		ev := newEval(evalOne)
		hid := fixtureHypothesisID(fixtureGate, ev.dataset)
		registerHypothesis(t, app, fixtureGate, ev.dataset)
		cand := proposeOn(t, app, "app", "art-eval", "harness.policy", "")
		reg, err := time.Parse(time.RFC3339, rows(mustGet(t, app, "/v1/research/hypotheses?id="+hid))[0]["registered_at"].(string))
		if err != nil {
			t.Fatal(err)
		}
		now := reg.Add(time.Hour)
		old := scoredClock
		scoredClock = func() time.Time { return now }
		t.Cleanup(func() { scoredClock = old })

		ev.in.StartedAt = reg.Add(5 * time.Second).Unix()
		ev.in.Candidate, ev.in.Hypothesis = cand, hid
		ev.in.Study, ev.in.HypothesisID = "lineage-one", "lineage-hyp-v1"
		ev.in.Decontam = mustJSON(t, decontamination(ev.dataset, 0))

		code, out := asWith(t, app, "harness", http.MethodPost, serverScored, ev.in, inProject)
		if code != http.StatusOK {
			t.Fatalf("scored: %d %v", code, out)
		}
		ids := []string{evalOne + "-a", evalOne + "-b"}
		if got, _ := out["runs"].([]any); len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
			t.Fatalf("runs = %v, want %v", out["runs"], ids)
		}

		a := runRow(t, app, ids[0])
		lo, hi := stat.Wilson(60, evalItems)
		m := measureOf(t, a, "all")
		if m["value"] != 0.6 || m["n"] != float64(evalItems) || !near(m["lo"], lo) || !near(m["hi"], hi) {
			t.Errorf("arm a all = %v, want 0.6 over %d with Wilson (%v, %v)", m, evalItems, lo, hi)
		}
		if bio := measureOf(t, a, "bio"); bio["value"] != 1.0 || bio["n"] != float64(50) {
			t.Errorf("arm a bio = %v, want 1 over 50", bio)
		}
		if chem := measureOf(t, a, "chem"); chem["value"] != 0.2 {
			t.Errorf("arm a chem = %v, want 0.2", chem)
		}
		// Arm b answered 90 of 100 and got 50 right: the 10 it did not answer are wrong.
		b := runRow(t, app, ids[1])
		if m := measureOf(t, b, "all"); m["value"] != 0.5 || m["n"] != float64(evalItems) {
			t.Errorf("arm b all = %v, want 0.5 over %d", m, evalItems)
		}
		if b["questions"] != float64(evalItems) || b["answered"] != float64(90) {
			t.Errorf("arm b questions/answered = %v/%v, want 100/90", b["questions"], b["answered"])
		}

		// The times are the eval service's acceptance and the ledger's own clock.
		if a["when"] != time.Unix(ev.in.StartedAt, 0).UTC().Format(time.RFC3339) || a["ended"] != now.Format(time.RFC3339) {
			t.Errorf("when/ended = %v/%v, want %v/%v", a["when"], a["ended"], time.Unix(ev.in.StartedAt, 0).UTC().Format(time.RFC3339), now.Format(time.RFC3339))
		}
		if a["by"] != harnessSubject || a["agent_harness"] != "eval" {
			t.Errorf("by/agent_harness = %v/%v", a["by"], a["agent_harness"])
		}

		// The labels a lineage reads, and what the science layer needs to qualify the run.
		if a["study"] != "lineage-one" || a["hypothesis_id"] != "lineage-hyp-v1" || a["kind"] != "eval" ||
			a["checkpoint_sha256"] != digestOf("checkpoint a") || a["total_samples"] != float64(evalItems) || a["infra_errors"] != float64(0) ||
			b["study"] != "lineage-one" || b["hypothesis_id"] != "lineage-hyp-v1" || b["infra_errors"] != float64(10) {
			t.Errorf("labels: a %v / b %v", a, b)
		}
		if _, has := b["checkpoint_sha256"]; has {
			t.Errorf("a provider arm names a checkpoint: %v", b["checkpoint_sha256"])
		}
		if rs, _ := out["receipts"].([]any); len(rs) != 2 || rs[0] != "sha256:"+a["receipt_sha256"].(string) || rs[1] != "sha256:"+b["receipt_sha256"].(string) {
			t.Errorf("each run names the receipt made for it: %v vs %v / %v", out["receipts"], a["receipt_sha256"], b["receipt_sha256"])
		}
		// The paired delta, arm b minus arm a over the same items, is on both runs: a only 20,
		// b only 10, both 40, neither 30.
		wantD, wantLo, wantHi := stat.PairedDiff(10, 20, 40, 30)
		for _, rec := range []map[string]any{a, b} {
			d := metricOf(t, rec, "held-out", "delta")
			if !near(d["value"], wantD) || !near(d["lo"], wantLo) || !near(d["hi"], wantHi) || d["n"] != float64(evalItems) || wantD != -0.1 {
				t.Errorf("delta = %v, want %v [%v, %v] over %d", d, wantD, wantLo, wantHi, evalItems)
			}
		}

		// Both flags are derived: the hypothesis came first, and the record that
		// covers the candidate's training data is one the server made.
		derivedTrue(t, a, "holdout_blind", "registered_before_start")
		derivedTrue(t, a, "provenance_clean", "decontam_record_clean")

		// One receipt per run, made by the server, naming the pair.
		if rs, _ := out["receipts"].([]any); len(rs) != 2 {
			t.Fatalf("receipts = %v, want two", out["receipts"])
		}
		for i, id := range ids {
			rows := rows(mustGet(t, app, "/v1/research/receipts?run="+id))
			if len(rows) != 1 || rows[0]["schema"] != receiptSchemaEval || rows[0]["ref"] != out["receipts"].([]any)[i] {
				t.Fatalf("receipts of %s = %v", id, rows)
			}
			st, err := storeFor(mountedStores, "acme")
			if err != nil {
				t.Fatal(err)
			}
			raw, meta, ok := st.artifactBlob(context.Background(), proj, rows[0]["sha256"].(string))
			if !ok || meta.Producer != producerEval {
				t.Fatalf("receipt of %s: held %v, producer %q, want the server's", id, ok, meta.Producer)
			}
			var rc scoredReceipt
			if err := json.Unmarshal(raw, &rc); err != nil {
				t.Fatal(err)
			}
			p := rc.Paired
			if p == nil || p.BothRight != 40 || p.AOnly != 20 || p.BOnly != 0+10 || p.Neither != 30 || !near(p.McNemarP, stat.McNemarExact(20, 10)) {
				t.Errorf("pair = %+v, want 40/20/10/30 and the exact p of (20, 10)", p)
			}
			if rc.Signed || rc.RunID != id || len(rc.Arms) != 2 || rc.Arms[1].ServedDigest != digestOf("served b") {
				t.Errorf("receipt = %+v", rc)
			}
		}

		// The same eval filed again is the same eval: nothing is appended.
		first := countOf(mustGet(t, app, "/v1/research/runs"))
		if code, out := asWith(t, app, "harness", http.MethodPost, serverScored, ev.in, inProject); code != http.StatusOK {
			t.Fatalf("refiled: %d %v", code, out)
		}
		if again := countOf(mustGet(t, app, "/v1/research/runs")); again != first {
			t.Errorf("a refiled eval changed the ledger: %d runs, then %d", first, again)
		}
	})
}

// A decontamination record counts only when the server made it: one a caller
// files, whatever it says, is a claim.
func TestAProvenanceRecordTheCallerFiledNeverCounts(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		ev := newEval("ev_fedcba9876543210fedcba9876543210")
		hid := fixtureHypothesisID(fixtureGate, ev.dataset)
		registerHypothesis(t, app, fixtureGate, ev.dataset)
		cand := proposeOn(t, app, "app", "art-claim", "harness.policy", "")
		ev.in.Candidate, ev.in.Hypothesis = cand, hid
		// The caller files the clean report itself, as an artifact of its own.
		raw := mustJSON(t, decontamination(ev.dataset, 0))
		code, out := asWith(t, app, "harness", http.MethodPost, "/v1/research/artifacts", ResearchArtifact{
			Kind: "evidence", MediaType: "application/json", Content: base64.StdEncoding.EncodeToString(raw),
		}, inProject)
		if code != http.StatusOK {
			t.Fatalf("caller's report: %d %v", code, out)
		}
		// The eval carries no record of its own, so no run of it names one: the
		// caller's copy is nobody's evidence.
		in := ev.in
		in.Arms = in.Arms[:1]
		if code, out := asWith(t, app, "harness", http.MethodPost, serverScored, in, inProject); code != http.StatusOK {
			t.Fatalf("scored: %d %v", code, out)
		}
		r := runRow(t, app, in.Eval+"-a")
		derivedFalse(t, r, "provenance_clean", "neither the run nor its candidate names a decontamination record")

		// And the record the server made over the same bytes is refused, so the
		// caller's copy can never be upgraded.
		in2 := ev.in
		in2.Eval = "ev_00000000000000000000000000000001"
		in2.Arms = in2.Arms[:1]
		in2.Decontam = raw
		if code, out := asWith(t, app, "harness", http.MethodPost, serverScored, in2, inProject); code != http.StatusConflict {
			t.Fatalf("the server upgrading a caller's bytes: %d %v, want 409", code, out)
		}
	})
}

// The op takes a finished eval or nothing: each shape below is refused before
// anything is written.
func TestLatencyCountsIntervalsAndRejectsPartialSeries(t *testing.T) {
	vs := []client.ResearchVerdict{
		{Item: "first", Timing: &client.ResearchTiming{FirstTokenUS: 1000, TokenSpanUS: 20000, WallUS: 30000, OutputTokens: 3}},
		{Item: "second", Timing: &client.ResearchTiming{FirstTokenUS: 3000, WallUS: 5000, OutputTokens: 1}},
	}
	ms := latency(vs)
	if len(ms) != 3 || ms[0].Value != 2 || ms[1].Value != 0.035 || ms[2].Value != 100 {
		t.Fatalf("generation timing = %+v", ms)
	}
	if len(latency(vs[1:])) != 2 {
		t.Fatal("single tokens have no decode rate")
	}
	hash := verdictsDigest(vs)
	vs[0].Timing = nil
	if hash == verdictsDigest(vs) || latency(vs) != nil {
		t.Fatal("incomplete timing accepted")
	}
}

func TestAScoredRunThatDoesNotAddUpIsRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		for name, edit := range map[string]func(in *client.ResearchScoredIn){
			"an eval id of its own choosing":       func(in *client.ResearchScoredIn) { in.Eval = "mine" },
			"no grader commit":                     func(in *client.ResearchScoredIn) { in.GraderCommit = "" },
			"no filer":                             func(in *client.ResearchScoredIn) { in.Filer = client.ResearchFiler{} },
			"a start time in the future":           func(in *client.ResearchScoredIn) { in.StartedAt = time.Now().Add(time.Hour).Unix() },
			"no start time":                        func(in *client.ResearchScoredIn) { in.StartedAt = 0 },
			"no arms":                              func(in *client.ResearchScoredIn) { in.Arms = nil },
			"a count that is not the verdicts":     func(in *client.ResearchScoredIn) { in.Items = evalItems + 1 },
			"a correct item that was not answered": func(in *client.ResearchScoredIn) { in.Arms[1].Verdicts[95].Correct = true },
			"first token after worker return": func(in *client.ResearchScoredIn) {
				in.Arms[0].Verdicts[0].Timing = &client.ResearchTiming{FirstTokenUS: 42, WallUS: 41, OutputTokens: 1}
			},
			"no decode interval": func(in *client.ResearchScoredIn) {
				in.Arms[0].Verdicts[0].Timing = &client.ResearchTiming{FirstTokenUS: 1, WallUS: 41, OutputTokens: 2}
			},
			"an engine answer nobody attested":  func(in *client.ResearchScoredIn) { in.Arms[0].Verdicts[3].Attested = false },
			"an item twice":                     func(in *client.ResearchScoredIn) { in.Arms[0].Verdicts[4].Item = in.Arms[0].Verdicts[5].Item },
			"two arms over different items":     func(in *client.ResearchScoredIn) { in.Arms[1].Verdicts[7].Item = "q-elsewhere" },
			"an arm with no served identity":    func(in *client.ResearchScoredIn) { in.Arms[0].ServedDigest = "" },
			"a study that is not a slug":        func(in *client.ResearchScoredIn) { in.Study = "Not A Slug" },
			"a hypothesis id that is not an id": func(in *client.ResearchScoredIn) { in.HypothesisID = "has space" },
			"an engine arm with no checkpoint":  func(in *client.ResearchScoredIn) { in.Arms[0].Version = "v-a" },
			"a record for other items": func(in *client.ResearchScoredIn) {
				in.Decontam = mustJSON(t, decontamination("sha256:"+digestOf("other"), 0))
			},
			"a record that is not a report": func(in *client.ResearchScoredIn) { in.Decontam = mustJSON(t, map[string]any{"clean": true}) },
		} {
			t.Run(name, func(t *testing.T) {
				in := newEval(evalOne).in
				edit(&in)
				if code, out := asWith(t, app, "harness", http.MethodPost, serverScored, in, inProject); code != http.StatusUnprocessableEntity {
					t.Fatalf("%s: %d %v, want 422", name, code, out)
				}
				if got := countOf(mustGet(t, app, "/v1/research/runs")); got != 0 {
					t.Errorf("a refused eval left %d runs behind", got)
				}
			})
		}
	})
}

// The training data a candidate named is read for the server's decontamination
// only from this project's store, and bounded.
func TestTheEvalServiceReadsACandidatesTrainingData(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		data := []byte("training row one\ntraining row two\n")
		code, out := asWith(t, app, "harness", http.MethodPost, "/v1/research/artifacts", ResearchArtifact{
			Kind: "artifact", MediaType: "text/plain", Content: base64.StdEncoding.EncodeToString(data),
		}, inProject)
		if code != http.StatusOK {
			t.Fatalf("training data: %d %v", code, out)
		}
		held := "sha256:" + out["sha256"].(string)
		unheld := artifact("never uploaded")
		code, out = asWith(t, app, "app", http.MethodPost, "/v1/research/candidates", EvolutionCandidate{
			ParentIDs: []string{"root"}, MutationSurface: "harness.policy", ArtifactDigest: artifact("data-cand"), DiffRef: artifact("diff data-cand"), GateRef: "held-out@1",
			ProductFitness: &ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1}, TrainingDataRefs: []string{held, unheld},
		}, inProject)
		if code != http.StatusOK {
			t.Fatalf("candidate: %d %v", code, out)
		}
		cand := out["candidate_id"].(string)

		code, out = asWith(t, app, "harness", http.MethodPost, serverData, client.ResearchCandidateDataIn{Project: proj, Candidate: cand}, inProject)
		if code != http.StatusOK {
			t.Fatalf("data: %d %v", code, out)
		}
		refs, _ := out["refs"].([]any)
		if len(refs) != 2 {
			t.Fatalf("refs = %v, want the two the candidate named", out["refs"])
		}
		byDigest := map[string]map[string]any{}
		for _, r := range refs {
			m := r.(map[string]any)
			byDigest[m["digest"].(string)] = m
		}
		if h := byDigest[held]; h["held"] != true || h["content"] != base64.StdEncoding.EncodeToString(data) {
			t.Errorf("the ref the store holds = %v", h)
		}
		if u := byDigest[unheld]; u["held"] != false || u["content"] != nil {
			t.Errorf("the ref the store does not hold = %v", u)
		}
		for name, in := range map[string]client.ResearchCandidateDataIn{
			"a candidate the project does not hold":  {Project: proj, Candidate: artifact("no such candidate")},
			"a hypothesis the project does not hold": {Project: proj, Hypothesis: artifact("no such hypothesis")},
			"another project's candidate":            {Project: "elsewhere", Candidate: cand},
		} {
			if code, out := asWith(t, app, "harness", http.MethodPost, serverData, in, inProject); code != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d %v, want 422", name, code, out)
			}
		}
	})
}

// countOf is how many rows a listing holds: none is a null list, not an empty one.
func countOf(m map[string]any) int {
	d, _ := m["data"].([]any)
	return len(d)
}

func near(v any, want float64) bool {
	f, ok := v.(float64)
	return ok && math.Abs(f-want) < 1e-9
}

// measureOf is the measure of rec in category, for accuracy.
func measureOf(t *testing.T, rec map[string]any, category string) map[string]any {
	t.Helper()
	return metricOf(t, rec, category, "accuracy")
}

// metricOf is the measure of rec in category with the metric.
func metricOf(t *testing.T, rec map[string]any, category, metric string) map[string]any {
	t.Helper()
	ms, _ := rec["measures"].([]any)
	for _, m := range ms {
		if mm := m.(map[string]any); mm["category"] == category && mm["metric"] == metric {
			return mm
		}
	}
	t.Fatalf("no %s measure for %s in %v", metric, category, rec["measures"])
	return nil
}
