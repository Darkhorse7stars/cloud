package research

// These tests drive promotion the way a person does: a harness files the runs a
// study's ImprovementPolicy reviews, each run naming the artifact it evaluated,
// an application proposes the candidate, an independent principal qualifies it,
// and an org admin signed in as themselves promotes the exact state they read,
// or rolls it back. The adversarial cases come from the red review of the first
// cut (self-promotion, forged and hidden reviews, cherry-picked and retracted
// evidence, cross-surface rollback, unaudited demotion, project scope).

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// orgAdmin is the boundary's mint of an admin of the caller's own org.
func orgAdmin(r *http.Request) {
	r.Header.Set("X-Project-Id", proj)
	r.Header.Set("X-User-IsOrgAdmin", "true")
}

// inProject is the caller's project scope and nothing else.
func inProject(r *http.Request) { r.Header.Set("X-Project-Id", proj) }

// quietDelivery lets a review file without an automation plane to deliver to.
func quietDelivery(t *testing.T) {
	original := sendImprovementEvent
	t.Cleanup(func() { sendImprovementEvent = original })
	sendImprovementEvent = func(context.Context, *client.ProductEvent) error { return nil }
}

// artifact is the artifact_digest of a named candidate bundle.
func artifact(name string) string { return "sha256:" + sha([]byte(name)) }

// idOf is the candidate_id who's default post of the named artifact on surface
// files: the id a run names to evaluate that candidate.
func idOf(who, art, surface string) string {
	id, err := hashCandidateID(candidateRecord{
		ParentIDs: []string{"root"}, SpecVersion: parsedStandardManifest.SpecVersion, MutationSurface: surface,
		ArtifactDigest: artifact(art), DiffRef: artifact("diff " + art), GateRef: "held-out@1",
		Proposer: canonicalDID(credentials[who].User),
	})
	if err != nil {
		panic(err)
	}
	fixtureCandidates[id] = namedCandidate{who: who, art: art, surface: surface}
	return id
}

// namedCandidate is the candidate an id the fixtures computed stands for, so that
// filing a run that names it files the candidate first: a run's link to a candidate
// is checked when it is made.
type namedCandidate struct{ who, art, surface string }

var fixtureCandidates = map[string]namedCandidate{}

const (
	fixturePerQuestionURI = "evidence://fixture/per-question-log"
	fixtureProvenanceURI  = "evidence://fixture/decontamination-audit"
	fixtureDirtyURI       = "evidence://fixture/dirty-decontamination-audit"
	fixtureGate           = "held-out@1"
	fixtureDataset        = "frozen-data"
)

// fixtureTraining is the digest of the training data every fixture candidate names
// and every fixture decontamination record compares against the scored dataset.
var fixtureTraining = artifact("training data")

func boolPtr(v bool) *bool { return &v }

// fixtureHypothesis is the pre-registration of one gate over one dataset, as the
// harness files it.
func fixtureHypothesis(gate, dataset string) hypothesisRecord {
	return hypothesisRecord{Project: proj, Statement: "the candidate beats the baseline on " + gate, NullHypothesis: "it does not", GateRef: gate, DatasetRefs: []string{dataset}, Proposer: canonicalDID(credentials["harness"].User)}
}

// fixtureHypothesisID is the id the fixture hypothesis of gate over dataset has.
func fixtureHypothesisID(gate, dataset string) string {
	id, err := hashHypothesis(fixtureHypothesis(gate, dataset))
	if err != nil {
		panic(err)
	}
	return id
}

// decontamination is a decontamination report of dataset: clean unless hits is
// above zero. It is what gen writes, without its own verdict.
func decontamination(dataset string, hits int) map[string]any {
	return map[string]any{
		"dataset_digest": dataset, "dev_digests": []string{fixtureTraining}, "ngram_size": 13, "dev_count": 100, "reserved_count": 100,
		"max_tfidf_cosine_threshold": 0.55, "max_observed_cosine": 0.2,
		"lexical_hits": hits, "semantic_hits": 0, "duplicate_ids": []string{}, "hits": []any{},
	}
}

// registerFixture files the hypothesis a run of gate over dataset names, and the
// decontamination record of dataset under uri.
func registerFixture(t *testing.T, app *zip.App, gate, dataset, uri string) {
	t.Helper()
	h := fixtureHypothesis(gate, dataset)
	if code, out := asWith(t, app, "harness", "POST", "/v1/research/hypotheses", HypothesisRecord{Statement: h.Statement, NullHypothesis: h.NullHypothesis, GateRef: h.GateRef, DatasetRefs: h.DatasetRefs}, inProject); code != http.StatusOK {
		t.Fatalf("hypothesis: %d %v", code, out)
	}
	if code, out := asWith(t, app, "harness", "POST", "/v1/research/evidence", map[string]any{"uri": uri, "kind": "document", "content": decontamination(dataset, 0)}, inProject); code != http.StatusOK {
		t.Fatalf("decontamination %v: %d %v", uri, code, out)
	}
}

// started is a start time after the registration of hypothesis id: a second on.
func started(t *testing.T, app *zip.App, id string) string {
	t.Helper()
	code, out := asWith(t, app, "key", "GET", "/v1/research/hypotheses?id="+id, nil, inProject)
	if code != http.StatusOK || len(rows(out)) != 1 {
		t.Fatalf("hypothesis %s: %d %v", id, code, out)
	}
	at, err := time.Parse(time.RFC3339, rows(out)[0]["registered_at"].(string))
	if err != nil {
		t.Fatalf("registered_at: %v", err)
	}
	return at.Add(time.Second).Format(time.RFC3339)
}

// prepared fills in what a run needs filed: the candidate it names exists, and it
// began after the hypothesis it names was registered.
func prepared(t *testing.T, app *zip.App, runs []Run) []Run {
	t.Helper()
	out := make([]Run, len(runs))
	for i, r := range runs {
		if c, ok := fixtureCandidates[r.Candidate]; ok && r.Candidate != "" {
			if code, o := asWith(t, app, "key", "GET", "/v1/research/candidates?id="+r.Candidate, nil, inProject); code != http.StatusOK || len(rows(o)) == 0 {
				proposeOn(t, app, c.who, c.art, c.surface, "")
			}
		}
		if r.Hypothesis != "" && r.When == "" {
			r.When = started(t, app, r.Hypothesis)
		}
		out[i] = r
	}
	return out
}

// seedFixtureEvidence files real per-question evidence and decontamination
// audit artifacts in the research evidence store so fixture promotions pass
// the fail-closed 5-rule scientific integrity gate.
func seedFixtureEvidence(t *testing.T, app *zip.App) {
	t.Helper()
	for _, ev := range []map[string]any{
		{"uri": fixturePerQuestionURI, "kind": "document", "content": map[string]any{"items": 100, "type": "per_question_scores"}},
		{"uri": fixtureDirtyURI, "kind": "document", "content": decontamination(fixtureDataset, 3)},
	} {
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/evidence", ev, inProject); code != http.StatusOK {
			t.Fatalf("seed evidence %v: %d %v", ev["uri"], code, out)
		}
	}
	registerFixture(t, app, fixtureGate, fixtureDataset, fixtureProvenanceURI)
}

// runOf is a run of the fixture study evaluating the application's
// harness.policy candidate of the named artifact, measuring accuracy (higher is
// better, min gain 1 over 70) and latency (lower is better, at most 5 worse
// than 100).
func runOf(id, art string, accuracy, latency float64) Run {
	_, _, r := improvementFixture()
	r.ID, r.Version, r.Commit, r.Candidate = id, "v-"+id, "rev-"+id, idOf("app", art, "harness.policy")
	r.Measures = []Measure{{Category: "all", Metric: "accuracy", Value: accuracy}, {Category: "all", Metric: "latency_ms", Value: latency}}
	r.EvidenceRefs = []string{fixturePerQuestionURI}
	r.Hypothesis = fixtureHypothesisID(fixtureGate, fixtureDataset)
	r.ProvenanceAuditRef = fixtureProvenanceURI
	return r
}

// The harness files runs as a person of its own: neither a candidate's filer nor
// its approver in these tests. The replicator is another person, independent of it,
// and only a person signed in as themselves replicates. Mallory's key, a second key
// and a second application stand for what does not count as a replicator.
func init() {
	credentials["harness"] = principal.Principal{Org: "acme", User: harnessSubject, Subject: harnessSubject, Stable: true, Kind: principal.Person, Holder: "acme/harness", Client: "hanzo-app"}
	credentials["mallory"] = principal.Principal{Org: "acme", User: "acme/mallory", Subject: "acme/mallory", Stable: true, Kind: principal.Key, Key: "k3"}
	credentials["replicator"] = principal.Principal{Org: "acme", User: replicatorSubject, Subject: replicatorSubject, Stable: true, Kind: principal.Person, Holder: "acme/replicator", Client: "hanzo-app"}
	credentials["key2"] = principal.Principal{Org: "acme", User: "acme/ops", Subject: "acme/ops", Stable: true, Kind: principal.Key, Key: "k5"}
	credentials["app2"] = principal.Principal{Org: "acme", User: "app:acme/kai-two", Subject: "acme/kai-two", Stable: true, Kind: principal.App, Holder: "acme-kai-two", Client: "acme-kai-two"}
}

// The two people who file runs in these tests, by IAM subject.
const (
	harnessSubject    = "4f1c0e8a-0000-4000-8000-0000000000b1"
	replicatorSubject = "4f1c0e8a-0000-4000-8000-0000000000b2"
)

// studyAndRuns files the fixture study, its baseline, runs, and an independent
// replication run for each candidate run so fixture promotions satisfy the
// 5-rule fail-closed scientific integrity gate.
func studyAndRuns(t *testing.T, app *zip.App, runs ...Run) {
	t.Helper()
	seedFixtureEvidence(t, app)
	s, a, _ := improvementFixture()
	if code, out := asWith(t, app, "harness", "POST", "/v1/research/studies", studyBatch{Studies: []Study{s}}, inProject); code != http.StatusOK {
		t.Fatalf("study: %d %v", code, out)
	}
	fileRuns(t, app, append([]Run{a}, runs...)...)
	fileReplications(t, app, runs...)
}

// fileReplications files an independent replication run as "replicator" for each run.
func fileReplications(t *testing.T, app *zip.App, runs ...Run) {
	t.Helper()
	if len(runs) == 0 {
		return
	}
	repls := make([]Run, 0, len(runs))
	for _, r := range runs {
		cp := r
		cp.ID = r.ID + "-repl"
		cp.Version = "v-" + cp.ID
		cp.Commit = "rev-" + cp.ID
		cp.ReplicatedFrom = r.ID
		repls = append(repls, cp)
	}
	if code, out := asWith(t, app, "replicator", "POST", "/v1/research/runs", runBatch{Runs: prepared(t, app, repls)}, inProject); code != http.StatusOK {
		t.Fatalf("replication runs: %d %v", code, out)
	}
}

// fileRuns records runs as the harness's key.
func fileRuns(t *testing.T, app *zip.App, runs ...Run) {
	t.Helper()
	if code, out := asWith(t, app, "harness", "POST", "/v1/research/runs", runBatch{Runs: prepared(t, app, runs)}, inProject); code != http.StatusOK {
		t.Fatalf("runs: %d %v", code, out)
	}
}

// reviewOf answers the verdict and run hash of the study's review of run id.
func reviewOf(t *testing.T, app *zip.App, run string) (verdict, runHash string) {
	t.Helper()
	code, out := asWith(t, app, "key", "GET", "/v1/research/actions", nil, inProject)
	if code != http.StatusOK {
		t.Fatalf("actions: %d %v", code, out)
	}
	for _, a := range rows(out) {
		act, _ := a["action"].(map[string]any)
		rv, _ := act["review"].(map[string]any)
		if rv != nil && rv["candidate"] == run {
			verdict, runHash = rv["status"].(string), rv["candidate_hash"].(string)
		}
	}
	if verdict == "" {
		t.Fatalf("no review of %s in %v", run, out)
	}
	return verdict, runHash
}

// proposeOn files a candidate of the named artifact on surface as who,
// asserting proposer when it is not empty, and answers its id.
func proposeOn(t *testing.T, app *zip.App, who, art, surface, proposer string) string {
	t.Helper()
	code, out := asWith(t, app, who, "POST", "/v1/research/candidates", EvolutionCandidate{
		ParentIDs: []string{"root"}, MutationSurface: surface, Proposer: proposer,
		ArtifactDigest: artifact(art), DiffRef: artifact("diff " + art), GateRef: "held-out@1",
		ProductFitness:   &ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1},
		TrainingDataRefs: []string{fixtureTraining},
	}, inProject)
	if code != http.StatusOK {
		t.Fatalf("propose: %d %v", code, out)
	}
	return out["candidate_id"].(string)
}

// propose files a harness.policy candidate of the named artifact as who.
func propose(t *testing.T, app *zip.App, who, art string) string {
	t.Helper()
	return proposeOn(t, app, who, art, "harness.policy", "")
}

// qualify qualifies id as who, a principal independent of its filer.
func qualify(t *testing.T, app *zip.App, who, id string) {
	t.Helper()
	code, out := asWith(t, app, who, "POST", "/v1/research/candidates/"+id+"/qualify", qualifyCandidateIn{
		EvidenceRefs:       []string{fixturePerQuestionURI},
		ProvenanceAuditRef: fixtureProvenanceURI,
		ProductFitness:     &ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1},
	}, inProject)
	if code != http.StatusOK {
		t.Fatalf("qualify: %d %v", code, out)
	}
}

// candidate reads one candidate's current state.
func candidate(t *testing.T, app *zip.App, id string) map[string]any {
	t.Helper()
	code, out := asWith(t, app, "key", "GET", "/v1/research/candidates?id="+id, nil, inProject)
	if code != http.StatusOK || len(rows(out)) != 1 {
		t.Fatalf("candidate %s: %d %v", id, code, out)
	}
	return rows(out)[0]
}

// promote asks who, an org admin in the fixture project, to promote id at its
// current state, and answers the status and body.
func promote(t *testing.T, app *zip.App, who, id string) (int, map[string]any) {
	t.Helper()
	return asWith(t, app, who, "POST", "/v1/research/candidates/"+id+"/promote", map[string]any{"hash": candidate(t, app, id)["content_hash"]}, orgAdmin)
}

func TestPromotionIsAnOrgAdminsActBoundToWhatTheyRead(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app, runOf("good", "a1", 75, 90))
		verdict, runHash := reviewOf(t, app, "good")
		if verdict != "improved" {
			t.Fatalf("fixture review = %s, want improved", verdict)
		}
		id := propose(t, app, "app", "a1")

		if code, m := promote(t, app, "person", id); code != http.StatusConflict || m["code"] != "candidate_not_qualified" {
			t.Errorf("promoting an unqualified candidate: %d %v, want 409 candidate_not_qualified", code, m)
		}
		if code, m := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+id+"/qualify", map[string]any{"evidence_refs": []string{"sha256:" + runHash}, "promote": true}, inProject); code != http.StatusUnprocessableEntity {
			t.Errorf("qualify with promote: %d %v, want 422 (promotion is a person's act)", code, m)
		}
		qualify(t, app, "agent", id)
		read := candidate(t, app, id)
		hash, _ := read["content_hash"].(string)
		if !isDigest(hash) || read["status"] != "qualified" || read["filed_by"] != "app:acme/kai" {
			t.Fatalf("qualified candidate = %v, want a 64-hex content_hash, filed by the application", read)
		}

		// An API key, an application and an agent acting for a person are not a
		// person; a person who is not an org admin is not an approver.
		for _, who := range []string{"key", "app", "agent"} {
			if code, m := asWith(t, app, who, "POST", "/v1/research/candidates/"+id+"/promote", map[string]any{"hash": hash}, orgAdmin); code != http.StatusForbidden {
				t.Errorf("promote as %s: %d %v, want 403", who, code, m)
			}
		}
		if code, m := asWith(t, app, "person", "POST", "/v1/research/candidates/"+id+"/promote", map[string]any{"hash": hash}, inProject); code != http.StatusForbidden {
			t.Errorf("promote as a member who is not an org admin: %d %v, want 403", code, m)
		}
		if code, m := asWith(t, app, "person", "POST", "/v1/research/candidates/"+id+"/promote", map[string]any{}, orgAdmin); code != http.StatusUnprocessableEntity {
			t.Errorf("promote naming no hash: %d %v, want 422", code, m)
		}
		stale := strings.Repeat("0", 64)
		if code, m := asWith(t, app, "person", "POST", "/v1/research/candidates/"+id+"/promote", map[string]any{"hash": stale}, orgAdmin); code != http.StatusConflict || m["code"] != "candidate_changed" {
			t.Errorf("promote a state not read: %d %v, want 409 candidate_changed", code, m)
		}
		// A caller scoped to another project does not reach this project's candidate.
		other := func(r *http.Request) {
			r.Header.Set("X-Project-Id", "other-project")
			r.Header.Set("X-User-IsOrgAdmin", "true")
		}
		if code, m := asWith(t, app, "person", "POST", "/v1/research/candidates/"+id+"/promote", map[string]any{"hash": hash}, other); code != http.StatusNotFound {
			t.Errorf("promote from another project: %d %v, want 404", code, m)
		}

		got := must200(t, app, "person", "/v1/research/candidates/"+id+"/promote", map[string]any{"hash": hash})
		if got["status"] != "promoted" {
			t.Fatalf("promoted = %v", got)
		}
		if code, m := asWith(t, app, "person", "POST", "/v1/research/candidates/"+id+"/promote", map[string]any{"hash": got["content_hash"]}, orgAdmin); code != http.StatusConflict {
			t.Errorf("promoting twice: %d %v, want 409", code, m)
		}

		// The receipt names what was read, the review evidence it rested on and the
		// person, and its digest is the canonical hash of the rest of it.
		rs := receipts(t, app)
		if len(rs) != 1 {
			t.Fatalf("receipts = %v, want 1", rs)
		}
		r := rs[0]
		if r["act"] != "promote" || r["candidate_id"] != id || r["content_hash"] != hash || r["approver"] != ada || r["at"] == "" {
			t.Errorf("receipt = %v", r)
		}
		ev, _ := r["evidence"].([]any)
		foundPrimary := false
		for _, item := range ev {
			em := item.(map[string]any)
			if em["verdict"] != "improved" || !isDigest(em["review_hash"].(string)) {
				t.Errorf("receipt evidence entry invalid = %v", em)
			}
			if em["run_hash"] == runHash {
				foundPrimary = true
			}
		}
		if len(ev) != 2 || !foundPrimary {
			t.Errorf("receipt evidence = %v, want primary run_hash %s plus independent replication", ev, runHash)
		}
		if r["signature"] != nil {
			t.Errorf("receipt claims a signature this deployment cannot make: %v", r["signature"])
		}
		if !verifyReceipt(t, r) {
			t.Errorf("receipt digest %v does not hash its content", r["digest"])
		}

		// A promoted candidate is changed only by its rollback: qualifying it again
		// or retracting it would take it off its surface with no receipt.
		if code, m := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+id+"/qualify", qualifyCandidateIn{EvidenceRefs: []string{"sha256:" + strings.Repeat("e", 64)}}, inProject); code != http.StatusConflict || m["code"] != "candidate_promoted" {
			t.Errorf("qualify a promoted candidate: %d %v, want 409 candidate_promoted", code, m)
		}
		if code, m := asWith(t, app, "app", "POST", "/v1/research/candidates/"+id+"/retract", map[string]any{"evidence_ref": "sha256:" + strings.Repeat("1", 64), "summary": "no"}, inProject); code != http.StatusConflict || m["code"] != "candidate_promoted" {
			t.Errorf("retract a promoted candidate: %d %v, want 409 candidate_promoted", code, m)
		}
		if st := candidate(t, app, id)["status"]; st != "promoted" {
			t.Errorf("after refused demotions the candidate is %v, want promoted", st)
		}
	})
}

// Whoever filed a candidate cannot promote it, whatever proposer says and
// whichever of their credentials they filed it with.
func TestNoOnePromotesWhatTheyFiled(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app, runOf("by-app", "by-app", 75, 90))
		for _, tc := range []struct{ name, who, art, proposer string }{
			{"as themselves", "person", "own", ""},
			{"with their own API key", "key", "by-key", ""},
			{"through an agent acting for them", "agent", "by-agent", ""},
			{"through an agent naming her as proposer", "agent", "as-ada", "did:hanzo:" + ada},
			{"naming her own account row as proposer", "person", "as-row", "did:hanzo:acme/ada"},
		} {
			id := proposeOn(t, app, tc.who, tc.art, "harness.policy", tc.proposer)
			qualify(t, app, "app", id)
			if code, m := promote(t, app, "person", id); code != http.StatusForbidden {
				t.Errorf("ada promotes what she filed %s: %d %v, want 403", tc.name, code, m)
			}
		}
		// Nobody names another as proposer: the proposer is one of the caller's
		// own validated identities, or the post is refused.
		code, out := asWith(t, app, "person", "POST", "/v1/research/candidates", EvolutionCandidate{
			ParentIDs: []string{"root"}, MutationSurface: "harness.policy", Proposer: "did:hanzo:someone-else",
			ArtifactDigest: artifact("forged"), DiffRef: artifact("diff forged"), GateRef: "held-out@1",
		}, inProject)
		if code != http.StatusUnprocessableEntity {
			t.Errorf("naming someone else as proposer: %d %v, want 422", code, out)
		}
		// A proposer is spelled exactly as the caller's identity is: another
		// spelling of the same identity would hash to another candidate_id.
		for _, spelling := range []string{"DID:HANZO:ACME/ADA", "did:hanzo:ACME/ADA", "Acme/Ada", " did:hanzo:acme/ada"} {
			code, out := asWith(t, app, "person", "POST", "/v1/research/candidates", EvolutionCandidate{
				ParentIDs: []string{"root"}, MutationSurface: "harness.policy", Proposer: spelling,
				ArtifactDigest: artifact("spelled"), DiffRef: artifact("diff spelled"), GateRef: "held-out@1",
			}, inProject)
			if code != http.StatusUnprocessableEntity {
				t.Errorf("proposer %q: %d %v, want 422", spelling, code, out)
			}
		}
		// The application's candidate is hers to approve.
		id := propose(t, app, "app", "by-app")
		qualify(t, app, "agent", id)
		if code, m := promote(t, app, "person", id); code != http.StatusOK {
			t.Errorf("ada promotes the application's candidate: %d %v, want 200", code, m)
		}
	})
}

func TestTheGateReadsEveryRunOfTheCandidate(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		// Two runs of artifact m: one improved, one whose latency regressed past
		// the guardrail. The candidate cites only the good one.
		studyAndRuns(t, app, runOf("m-good", "m", 75, 90), runOf("m-bad", "m", 75, 200), runOf("other", "other", 75, 90))
		if v, _ := reviewOf(t, app, "m-bad"); v != "regressed" {
			t.Fatalf("fixture review = %s, want regressed", v)
		}
		_, goodHash := reviewOf(t, app, "m-good")
		code, out := asWith(t, app, "app", "POST", "/v1/research/candidates", EvolutionCandidate{
			ParentIDs: []string{"root"}, MutationSurface: "harness.policy",
			ArtifactDigest: artifact("m"), DiffRef: artifact("diff m"), GateRef: "held-out@1",
			EvidenceRefs:   []string{"sha256:" + goodHash},
			ProductFitness: &ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1},
		}, inProject)
		if code != http.StatusOK {
			t.Fatalf("propose: %d %v", code, out)
		}
		id := out["candidate_id"].(string)
		qualify(t, app, "agent", id)
		if code, m := promote(t, app, "person", id); code != http.StatusConflict || m["code"] != "regression_gate" {
			t.Errorf("promote with an uncited regressed run: %d %v, want 409 regression_gate", code, m)
		}

		// A candidate no reviewed run names is not promoted on another candidate's run,
		// even when it cites that run.
		code, out = asWith(t, app, "app", "POST", "/v1/research/candidates", EvolutionCandidate{
			ParentIDs: []string{"root"}, MutationSurface: "harness.policy",
			ArtifactDigest: artifact("unmeasured"), DiffRef: artifact("diff unmeasured"), GateRef: "held-out@1",
			EvidenceRefs:   []string{"sha256:" + goodHash},
			ProductFitness: &ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1},
		}, inProject)
		if code != http.StatusOK {
			t.Fatalf("propose: %d %v", code, out)
		}
		none := out["candidate_id"].(string)
		qualify(t, app, "agent", none)
		if code, m := promote(t, app, "person", none); code != http.StatusConflict || m["code"] != "no_improvement_review" {
			t.Errorf("promote on another candidate's run: %d %v, want 409 no_improvement_review", code, m)
		}
		if rs := receipts(t, app); len(rs) != 0 {
			t.Errorf("a refused promotion left receipts: %v", rs)
		}
		if code, m := asWith(t, app, "key", "POST", "/v1/research/runs", runBatch{Runs: []Run{{ID: "x", Benchmark: "b", Candidate: "not-a-candidate-id"}}}, inProject); code != http.StatusUnprocessableEntity {
			t.Errorf("a run naming a malformed candidate: %d %v, want 422", code, m)
		}
	})
}

func TestNoOneForgesOrHidesAReview(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app, runOf("h-bad", "h", 75, 200))
		id := propose(t, app, "app", "h")
		qualify(t, app, "agent", id)
		if code, m := promote(t, app, "person", id); code != http.StatusConflict || m["code"] != "regression_gate" {
			t.Fatalf("premise: %d %v", code, m)
		}
		var rid string
		_, out := asWith(t, app, "key", "GET", "/v1/research/actions", nil, inProject)
		for _, a := range rows(out) {
			if act, _ := a["action"].(map[string]any); strings.HasPrefix(act["id"].(string), reviewPrefix) {
				rid = act["id"].(string)
			}
		}
		for _, who := range []string{"key", "app", "person"} {
			if code, m := asWith(t, app, who, "POST", "/v1/research/actions", map[string]any{"action": map[string]any{"id": rid, "status": "DRAFT", "description": "nothing to see"}}, inProject); code != http.StatusForbidden {
				t.Errorf("%s writes over the review %s: %d %v, want 403", who, rid, code, m)
			}
		}

		// A version under a review's id that the reviewer did not file — one
		// written before writes there were refused — fails the gate closed.
		st, err := storeFor(mountedStores, "acme")
		if err != nil {
			t.Fatal(err)
		}
		forged := actionRecord{ActionID: rid, Action: mustJSON(t, map[string]any{"id": rid, "status": draft}), Status: draft, Time: now(), By: "acme/ada"}
		if err := forged.sealed(); err != nil {
			t.Fatal(err)
		}
		if _, err := putAll(context.Background(), st, kindAction, []actionRecord{forged}, func(r *actionRecord, seq int64) { r.Seq = seq }); err != nil {
			t.Fatal(err)
		}
		if code, m := promote(t, app, "person", id); code != http.StatusConflict || m["code"] != "review_unverified" {
			t.Errorf("promote over a shadowed review: %d %v, want 409 review_unverified", code, m)
		}

		// A run that reached the store without research reviewing it has no review,
		// and a review-shaped body someone else wrote under its id is not one.
		ctx := context.Background()
		unreviewed := runOf("z-run", "z", 75, 90)
		if _, err := st.putRuns(ctx, proj, []Run{unreviewed}); err != nil {
			t.Fatal(err)
		}
		z := propose(t, app, "app", "z")
		qualify(t, app, "agent", z)
		if code, m := promote(t, app, "person", z); code != http.StatusConflict || m["code"] != "review_unverified" {
			t.Errorf("promote with no review filed: %d %v, want 409 review_unverified", code, m)
		}
		studies, err := st.studies(ctx, proj, "harness")
		if err != nil || len(studies) != 1 {
			t.Fatalf("studies: %v %v", studies, err)
		}
		runs, err := st.runs(ctx, runFilter{Project: proj})
		if err != nil {
			t.Fatal(err)
		}
		var base, zr Run
		for _, r := range runs {
			switch r.ID {
			case "base":
				base = r
			case "z-run":
				zr = r
			}
		}
		review := reviewImprovement(studies[0], base, zr)
		zid := reviewID(studies[0], review)
		lookalike := actionRecord{ActionID: zid, Action: mustJSON(t, map[string]any{"id": zid, "status": draft, "review": review}), Status: draft, Time: now(), By: "acme/ada"}
		if err := lookalike.sealed(); err != nil {
			t.Fatal(err)
		}
		if _, err := putAll(ctx, st, kindAction, []actionRecord{lookalike}, func(r *actionRecord, seq int64) { r.Seq = seq }); err != nil {
			t.Fatal(err)
		}
		if review.Status != "improved" {
			t.Fatalf("premise: the lookalike says %s", review.Status)
		}
		if code, m := promote(t, app, "person", z); code != http.StatusConflict || m["code"] != "review_unverified" {
			t.Errorf("promote on a review the reviewer did not file: %d %v, want 409 review_unverified", code, m)
		}
	})
}

// The gate reads the runs as they stand: a retracted run carries nothing, and a
// revised one is judged at its revision.
func TestTheGateReadsTheCanonicalRuns(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		good := runOf("c-run", "c", 75, 90)
		studyAndRuns(t, app, good)
		id := propose(t, app, "app", "c")
		qualify(t, app, "agent", id)

		revised := good
		revised.Revision, revised.Measures = "corrected", []Measure{{Category: "all", Metric: "accuracy", Value: 75}, {Category: "all", Metric: "latency_ms", Value: 200}}
		fileRuns(t, app, revised)
		if code, m := promote(t, app, "person", id); code != http.StatusConflict || m["code"] != "regression_gate" {
			t.Errorf("promote on a run revised to regress: %d %v, want 409 regression_gate", code, m)
		}
		retracted := good
		retracted.Revision = "retracted"
		fileRuns(t, app, retracted)
		retractedRepl := good
		retractedRepl.ID = good.ID + "-repl"
		retractedRepl.Revision = "retracted"
		if code, out := asWith(t, app, "replicator", "POST", "/v1/research/runs", runBatch{Runs: prepared(t, app, []Run{retractedRepl})}, inProject); code != http.StatusOK {
			t.Fatalf("retract repl: %d %v", code, out)
		}
		if code, m := promote(t, app, "person", id); code != http.StatusConflict || m["code"] != "no_improvement_review" {
			t.Errorf("promote on a retracted run: %d %v, want 409 no_improvement_review", code, m)
		}
	})
}

func TestRollbackRestoresThePreviousPromotion(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		dRun := runOf("d-run", "d", 76, 92)
		dRun.Candidate = idOf("app", "d", "engine.strategy")
		studyAndRuns(t, app, runOf("f1-run", "f1", 75, 90), runOf("f2-run", "f2", 80, 95), dRun)

		first := propose(t, app, "app", "f1")
		qualify(t, app, "agent", first)
		if code, m := promote(t, app, "person", first); code != http.StatusOK {
			t.Fatalf("promote first: %d %v", code, m)
		}
		second := propose(t, app, "app", "f2")
		qualify(t, app, "agent", second)
		code, p := promote(t, app, "person", second)
		if code != http.StatusOK || p["rollback_target"] != first {
			t.Errorf("second promotion: %d rollback_target = %v, want %s", code, p["rollback_target"], first)
		}
		if got := candidate(t, app, first)["status"]; got != "retired" {
			t.Errorf("the superseded promotion is %v, want retired", got)
		}

		for _, who := range []string{"key", "app", "agent"} {
			if code, m := asWith(t, app, who, "POST", "/v1/research/candidates/"+second+"/rollback", map[string]any{"hash": p["content_hash"]}, orgAdmin); code != http.StatusForbidden {
				t.Errorf("rollback as %s: %d %v, want 403", who, code, m)
			}
		}
		if code, m := asWith(t, app, "person", "POST", "/v1/research/candidates/"+first+"/rollback", map[string]any{"hash": candidate(t, app, first)["content_hash"]}, orgAdmin); code != http.StatusConflict {
			t.Errorf("rollback of a candidate that is not promoted: %d %v, want 409", code, m)
		}
		rolled := must200(t, app, "person", "/v1/research/candidates/"+second+"/rollback", map[string]any{"hash": p["content_hash"]})
		if rolled["status"] != "retired" {
			t.Errorf("rolled back = %v, want retired", rolled)
		}
		restored := candidate(t, app, first)
		if restored["status"] != "promoted" {
			t.Errorf("after rollback the previous promotion is %v, want promoted again", restored["status"])
		}
		rs := receipts(t, app)
		if len(rs) != 3 || rs[0]["act"] != "rollback" || rs[0]["candidate_id"] != second || rs[0]["restored"] != first || rs[0]["restored_hash"] != restored["content_hash"] {
			t.Fatalf("receipts = %v, want rollback of %s restoring %s at %v, newest first", rs, second, first, restored["content_hash"])
		}

		// A rollback target on another surface is never restored beside that
		// surface's live candidate.
		d := proposeOn(t, app, "app", "d", "engine.strategy", "")
		// A qualifier's rollback_target is not read: the target is the server's own
		// supersession record.
		if code, out := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+d+"/qualify", map[string]any{
			"evidence_refs": []string{fixturePerQuestionURI}, "rollback_target": second,
			"holdout_blind": true, "provenance_clean": true, "provenance_audit_ref": fixtureProvenanceURI, "was_replicated": true,
			"product_fitness": ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1},
		}, inProject); code != http.StatusOK {
			t.Fatalf("qualify d: %d %v", code, out)
		}
		_, pd := promote(t, app, "person", d)
		must200(t, app, "person", "/v1/research/candidates/"+d+"/rollback", map[string]any{"hash": pd["content_hash"]})
		if s1, s2 := candidate(t, app, first)["status"], candidate(t, app, second)["status"]; s1 != "promoted" || s2 != "retired" {
			t.Errorf("harness.policy after rolling back engine.strategy: first=%v second=%v, want promoted and retired", s1, s2)
		}
		rs = receipts(t, app)
		if rs[0]["restored"] != nil || rs[0]["unrestored"] == nil {
			t.Errorf("cross-surface rollback receipt = %v, want nothing restored and the reason", rs[0])
		}
		for _, r := range rs {
			if !verifyReceipt(t, r) {
				t.Errorf("receipt %v does not verify", r["digest"])
			}
		}
		// Once it is rolled back, a candidate may be retracted.
		if code, m := asWith(t, app, "app", "POST", "/v1/research/candidates/"+second+"/retract", map[string]any{"evidence_ref": "sha256:" + strings.Repeat("1", 64), "summary": "superseded and wrong"}, inProject); code != http.StatusOK {
			t.Errorf("retract a rolled-back candidate: %d %v, want 200", code, m)
		}
	})
}

// must200 posts as who, an org admin in the fixture project, refusing any answer but 200.
func must200(t *testing.T, app *zip.App, who, path string, body any) map[string]any {
	t.Helper()
	code, m := asWith(t, app, who, "POST", path, body, orgAdmin)
	if code != http.StatusOK {
		t.Fatalf("POST %s as %s: %d %v", path, who, code, m)
	}
	return m
}

// receipts reads the promotion receipts, newest first.
func receipts(t *testing.T, app *zip.App) []map[string]any {
	t.Helper()
	code, out := asWith(t, app, "key", "GET", "/v1/research/promotions", nil, inProject)
	if code != http.StatusOK {
		t.Fatalf("promotions: %d %v", code, out)
	}
	return rows(out)
}

// verifyReceipt recomputes a served receipt's digest from what it serves.
func verifyReceipt(t *testing.T, r map[string]any) bool {
	t.Helper()
	body := map[string]any{}
	for k, v := range r {
		if k != "digest" {
			body[k] = v
		}
	}
	c, err := canon(mustJSON(t, body))
	if err != nil {
		t.Fatalf("canon: %v", err)
	}
	return r["digest"] == "sha256:"+sha(c)
}
