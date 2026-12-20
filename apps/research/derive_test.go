package research

// These tests hold the ledger to what it derives. holdout_blind, provenance_clean
// and was_replicated are never taken from a write: a run or a candidate that says
// them is ignored, and the value stored is the one research derived from what it
// holds, with the rule and the basis it rests on.

import (
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"zap-proto.io/zip"
)

// runRow is the listed run id.
func runRow(t *testing.T, app *zip.App, id string) map[string]any {
	t.Helper()
	code, out := asWith(t, app, "key", "GET", "/v1/research/runs?id="+id, nil, inProject)
	if code != http.StatusOK || len(rows(out)) != 1 {
		t.Fatalf("run %s: %d %v", id, code, out)
	}
	return rows(out)[0]
}

// derivation is the derivation of flag in a record's derived list.
func derivation(t *testing.T, rec map[string]any, flag string) map[string]any {
	t.Helper()
	ds, _ := rec["derived"].([]any)
	for _, d := range ds {
		if m := d.(map[string]any); m["flag"] == flag {
			return m
		}
	}
	t.Fatalf("no %s derivation in %v", flag, rec["derived"])
	return nil
}

// derivedFalse asserts that flag is derived false on rec, the stored boolean says
// the same, and the basis contains want.
func derivedFalse(t *testing.T, rec map[string]any, flag, want string) {
	t.Helper()
	d := derivation(t, rec, flag)
	if d["value"] != false || rec[flag] != false {
		t.Errorf("%s = %v / stored %v, want false: %v", flag, d["value"], rec[flag], d)
	}
	if b, _ := d["basis"].(string); !strings.Contains(b, want) {
		t.Errorf("%s basis = %q, want it to say %q", flag, b, want)
	}
}

// derivedTrue asserts that flag is derived true on rec by rule.
func derivedTrue(t *testing.T, rec map[string]any, flag, rule string) map[string]any {
	t.Helper()
	d := derivation(t, rec, flag)
	if d["value"] != true || rec[flag] != true || d["rule"] != rule || d["basis"] == "" || d["at"] == "" {
		t.Errorf("%s = %v / stored %v, want true by %s with a basis", flag, d["value"], rec[flag], rule)
	}
	return d
}

// A run that says it is blind and clean is believed by no one: research derives
// both from the hypothesis it holds and the decontamination record it holds.
func TestAClientsOwnBooleansAreNeverStored(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app)

		liar := runOf("liar", "art-liar", 78, 92)
		liar.Hypothesis, liar.ProvenanceAuditRef = "", ""
		liar.HoldoutBlind, liar.ProvenanceClean = boolPtr(true), boolPtr(true)
		fileRuns(t, app, liar)
		row := runRow(t, app, "liar")
		derivedFalse(t, row, "holdout_blind", "names no pre-registered hypothesis")
		derivedFalse(t, row, "provenance_clean", "names a decontamination record")

		// The same run, now naming what it rests on, derives true, by rule.
		honest := runOf("liar", "art-liar", 78, 92)
		honest.HoldoutBlind, honest.ProvenanceClean = boolPtr(false), boolPtr(false)
		fileRuns(t, app, honest)
		row = runRow(t, app, "liar")
		hid := fixtureHypothesisID(fixtureGate, fixtureDataset)
		d := derivedTrue(t, row, "holdout_blind", "registered_before_start")
		if refs, _ := d["refs"].([]any); len(refs) != 1 || refs[0] != hid {
			t.Errorf("holdout_blind refs = %v, want the hypothesis %s", d["refs"], hid)
		}
		if row["hypothesis"] != hid {
			t.Errorf("hypothesis = %v, want %s", row["hypothesis"], hid)
		}
		derivedTrue(t, row, "provenance_clean", "decontam_record_clean")

		// A candidate rests on the runs that name it: its one run derives both, and
		// a single run is not a replication. What a qualification says of it is not
		// an input, whatever the body carries.
		id := propose(t, app, "app", "art-liar")
		if code, m := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+id+"/qualify", map[string]any{
			"evidence_refs": []string{fixturePerQuestionURI}, "holdout_blind": false, "provenance_clean": false, "was_replicated": true,
			"product_fitness": map[string]any{"verified_success": 0.8, "robustness": 0.8, "safety": 1},
		}, inProject); code != http.StatusOK {
			t.Fatalf("qualify: %d %v", code, m)
		}
		cand := candidate(t, app, id)
		derivedTrue(t, cand, "holdout_blind", "every_run_holdout_blind")
		derivedTrue(t, cand, "provenance_clean", "every_run_provenance_clean")
		derivedFalse(t, cand, "was_replicated", "replication needs two")
	})
}

// holdout_blind is true only when a hypothesis the server registered fixes the
// run's gate and dataset and precedes it, by the server's clock and sequence.
func TestHoldoutBlindIsDerivedFromTheRegistration(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		for _, tc := range []struct {
			name, why string
			change    func(t *testing.T, app *zip.App, r *Run)
		}{
			{"names no hypothesis", "names no pre-registered hypothesis", func(_ *testing.T, _ *zip.App, r *Run) { r.Hypothesis = "" }},
			{"another gate", "fixes gate", func(t *testing.T, app *zip.App, r *Run) {
				registerFixture(t, app, "other-gate@1", fixtureDataset, "evidence://fixture/other-gate")
				r.Hypothesis = fixtureHypothesisID("other-gate@1", fixtureDataset)
			}},
			{"another dataset", "not among the hypothesis' dataset_refs", func(t *testing.T, app *zip.App, r *Run) {
				registerFixture(t, app, fixtureGate, "other-data", "evidence://fixture/other-data")
				r.Hypothesis = fixtureHypothesisID(fixtureGate, "other-data")
			}},
			{"no dataset digest", "no dataset digest", func(_ *testing.T, _ *zip.App, r *Run) { r.DatasetDigest = "" }},
			{"started before registering", "not before the run's reported start", func(_ *testing.T, _ *zip.App, r *Run) { r.When = "2000-01-01T00:00:00Z" }},
			{"confesses a leak", "holdout items influenced selection", func(_ *testing.T, _ *zip.App, r *Run) { r.HoldoutInfluencedSelection = true }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				app := mountThread(t)
				studyAndRuns(t, app)
				r := runOf("subject", "art-subject", 78, 92)
				tc.change(t, app, &r)
				fileRuns(t, app, r)
				derivedFalse(t, runRow(t, app, "subject"), "holdout_blind", tc.why)
			})
		}

		t.Run("registered after the run was filed", func(t *testing.T) {
			app := mountThread(t)
			s, base, _ := improvementFixture()
			if code, out := asWith(t, app, "harness", "POST", "/v1/research/studies", studyBatch{Studies: []Study{s}}, inProject); code != http.StatusOK {
				t.Fatalf("study: %d %v", code, out)
			}
			fileRuns(t, app, base)
			// The run is filed first, naming nothing, then the hypothesis is
			// registered, then the run is filed again naming it. The registration
			// follows the run's first filing, and no start time can undo that.
			r := runOf("late", "art-late", 78, 92)
			r.Hypothesis = ""
			fileRuns(t, app, r)
			registerFixture(t, app, fixtureGate, fixtureDataset, fixtureProvenanceURI)
			r.Hypothesis = fixtureHypothesisID(fixtureGate, fixtureDataset)
			fileRuns(t, app, r)
			derivedFalse(t, runRow(t, app, "late"), "holdout_blind", "after the run was first filed")
		})
	})
}

// provenance_clean is read from the decontamination record's own counts, bound to
// the dataset the run scored. The record's own verdict is not read.
func TestProvenanceCleanIsDerivedFromTheRecordsCounts(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app)
		variant := func(edit func(m map[string]any)) map[string]any {
			m := decontamination(fixtureDataset, 0)
			edit(m)
			return m
		}
		for _, tc := range []struct {
			name, why string
			record    map[string]any
		}{
			{"hits under a clean verdict", "overlaps", variant(func(m map[string]any) { m["lexical_hits"], m["clean"] = 3, true })},
			{"another dataset", "does not name the dataset digest", decontamination("other-data", 0)},
			{"a short window", "n-gram window", variant(func(m map[string]any) { m["ngram_size"] = 8 })},
			{"duplicates across splits", "duplicate ids", variant(func(m map[string]any) { m["duplicate_ids"] = []string{"q1"} })},
			{"a close neighbour", "semantic similarity", variant(func(m map[string]any) { m["max_observed_cosine"] = 0.9 })},
			{"nothing compared", "compares no documents", variant(func(m map[string]any) { m["dev_count"] = 0 })},
			{"not a report", "does not name the dataset digest", map[string]any{"clean": true}},
		} {
			uri := "evidence://fixture/" + strings.ReplaceAll(tc.name, " ", "-")
			if code, out := asWith(t, app, "harness", "POST", "/v1/research/evidence", map[string]any{"uri": uri, "kind": "document", "content": tc.record}, inProject); code != http.StatusOK {
				t.Fatalf("%s: %d %v", tc.name, code, out)
			}
			r := runOf("run-"+strings.ReplaceAll(tc.name, " ", "-"), "art-prov", 78, 92)
			r.Candidate, r.ProvenanceAuditRef = "", uri
			fileRuns(t, app, r)
			t.Run(tc.name, func(t *testing.T) { derivedFalse(t, runRow(t, app, r.ID), "provenance_clean", tc.why) })
		}

		missing := runOf("run-missing", "art-prov", 78, 92)
		missing.Candidate, missing.ProvenanceAuditRef = "", "evidence://fixture/never-filed"
		fileRuns(t, app, missing)
		derivedFalse(t, runRow(t, app, "run-missing"), "provenance_clean", "not in this project's store")

		clean := runOf("run-clean", "art-prov", 78, 92)
		clean.Candidate = ""
		fileRuns(t, app, clean)
		derivedTrue(t, runRow(t, app, "run-clean"), "provenance_clean", "decontam_record_clean")
	})
}

// was_replicated is true only when two runs of one design were filed by identities
// that share nothing: what a run says of its own agent or origin is not read.
func TestReplicationNeedsFilersWhoShareNothing(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app)
		id := idOf("app", "art-rep", "harness.policy")

		// Two runs by one filer, the second saying it replicates the first and
		// naming another agent, are one filer's runs.
		one := runOf("rep-1", "art-rep", 78, 92)
		two := runOf("rep-2", "art-rep", 79, 91)
		two.ReplicatedFrom, two.AgentModel, two.AgentHarness = "rep-1", "another-model", "another-harness"
		fileRuns(t, app, one, two)
		derivedFalse(t, candidate(t, app, id), "was_replicated", "has a partner")

		// The same design filed by an independent key replicates.
		three := runOf("rep-3", "art-rep", 78, 92)
		if code, out := asWith(t, app, "replicator", "POST", "/v1/research/runs", runBatch{Runs: prepared(t, app, []Run{three})}, inProject); code != http.StatusOK {
			t.Fatalf("replicator: %d %v", code, out)
		}
		d := derivedTrue(t, candidate(t, app, id), "was_replicated", "independent_filers")
		if refs, _ := d["refs"].([]any); len(refs) != 2 {
			t.Errorf("was_replicated refs = %v, want the two runs that replicate", d["refs"])
		}
	})
}

// A run names its candidate and its hypothesis by id, and an id the project does
// not hold is refused when the link is made, not found missing at the gate.
func TestARunNamesWhatTheProjectHolds(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app)

		ghost := runOf("ghost", "art-ghost", 78, 92)
		ghost.Candidate = "sha256:" + strings.Repeat("a", 64)
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/runs", runBatch{Runs: []Run{ghost}}, inProject); code != http.StatusUnprocessableEntity || !strings.Contains(out["detail"].(string), "which this project does not hold") {
			t.Errorf("a run naming a candidate nobody filed: %d %v, want 422", code, out)
		}
		lost := runOf("lost", "art-lost", 78, 92)
		lost.Candidate, lost.Hypothesis = "", "sha256:"+strings.Repeat("b", 64)
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/runs", runBatch{Runs: []Run{lost}}, inProject); code != http.StatusUnprocessableEntity || !strings.Contains(out["detail"].(string), "which this project does not hold") {
			t.Errorf("a run naming a hypothesis nobody registered: %d %v, want 422", code, out)
		}
		malformed := runOf("malformed", "art-malformed", 78, 92)
		malformed.Hypothesis = "not-a-digest"
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/runs", runBatch{Runs: []Run{malformed}}, inProject); code != http.StatusUnprocessableEntity {
			t.Errorf("a run naming a hypothesis that is no digest: %d %v, want 422", code, out)
		}
		if code, out := asWith(t, app, "key", "GET", "/v1/research/runs?id=ghost,lost,malformed", nil, inProject); code != http.StatusOK || out["total"].(float64) != 0 {
			t.Errorf("a refused run was recorded: %d %v", code, out)
		}

		// The runs of one candidate are the runs that name it.
		mine := runOf("mine-1", "art-link", 78, 92)
		other := runOf("other-1", "art-other", 78, 92)
		fileRuns(t, app, mine, other)
		id := idOf("app", "art-link", "harness.policy")
		code, out := asWith(t, app, "key", "GET", "/v1/research/runs?candidate="+id, nil, inProject)
		if code != http.StatusOK || len(rows(out)) != 1 || rows(out)[0]["id"] != "mine-1" || rows(out)[0]["candidate"] != id {
			t.Errorf("runs of candidate %s: %d %v, want only mine-1", id, code, out)
		}
	})
}

// A hypothesis' proposer is the authenticated caller, as a candidate's is: a
// verifier reads it as who registered the design.
func TestAHypothesisIsProposedByTheCaller(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountThread(t)
		h := HypothesisRecord{Statement: "s", NullHypothesis: "n", GateRef: "g", Proposer: "did:hanzo:someone-else"}
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/hypotheses", h, inProject); code != http.StatusUnprocessableEntity {
			t.Errorf("a hypothesis proposed as someone else: %d %v, want 422", code, out)
		}
		h.Proposer = canonicalDID(credentials["harness"].User)
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/hypotheses", h, inProject); code != http.StatusOK || out["proposer"] != h.Proposer {
			t.Errorf("a hypothesis proposed as the caller: %d %v, want 200", code, out)
		}
		h.Proposer = ""
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/hypotheses", h, inProject); code != http.StatusOK || out["proposer"] != canonicalDID(credentials["harness"].User) {
			t.Errorf("a hypothesis with no proposer: %d %v, want the caller", code, out)
		}
	})
}
