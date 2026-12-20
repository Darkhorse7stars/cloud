package research

// The second red review of promotion: what a rollback may restore, whose runs
// the gate may count, which project qualification reaches, what a legacy
// candidate's re-post records, and what an artifact_digest is.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"zap-proto.io/zip"
)

// rollback asks ada, an org admin, to roll id back at its current state.
func rollbackOf(t *testing.T, app *zip.App, id string) map[string]any {
	t.Helper()
	return must200(t, app, "person", "/v1/research/candidates/"+id+"/rollback", map[string]any{"hash": candidate(t, app, id)["content_hash"]})
}

// A rollback restores only what the server itself superseded, never a target a
// qualifier named, and a rolled-back candidate stays down.
func TestRollbackRestoresOnlyWhatItSuperseded(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app, runOf("a-run", "a", 75, 90), runOf("b-run", "b", 76, 90))
		a := propose(t, app, "app", "a")
		qualify(t, app, "agent", a)
		if code, m := promote(t, app, "person", a); code != http.StatusOK {
			t.Fatalf("promote a: %d %v", code, m)
		}
		rollbackOf(t, app, a)

		b := propose(t, app, "app", "b")
		if code, out := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+b+"/qualify", map[string]any{
			"evidence_refs": []string{fixturePerQuestionURI}, "rollback_target": a,
			"holdout_blind": true, "provenance_clean": true, "provenance_audit_ref": fixtureProvenanceURI, "was_replicated": true,
			"product_fitness": ProductFitness{VerifiedSuccess: 0.8, Robustness: 0.8, Safety: 1},
		}, inProject); code != http.StatusOK {
			t.Fatalf("qualify b: %d %v", code, out)
		}
		if code, m := promote(t, app, "person", b); code != http.StatusOK || m["rollback_target"] != nil {
			t.Fatalf("promote b: %d rollback_target %v, want none (nothing was live)", code, m["rollback_target"])
		}
		rollbackOf(t, app, b)
		if st := candidate(t, app, a)["status"]; st != "retired" {
			t.Errorf("a rolled-back candidate a qualifier named came back: %v, want retired", st)
		}

		// Even the candidate a promotion superseded stays down once its last
		// retirement is a rollback's.
		cRun, eRun := runOf("c-run", "c", 76, 90), runOf("e-run", "e", 77, 90)
		fileRuns(t, app, cRun, eRun)
		fileReplications(t, app, cRun, eRun)
		c := propose(t, app, "app", "c")
		qualify(t, app, "agent", c)
		promote(t, app, "person", c)
		e := propose(t, app, "app", "e")
		qualify(t, app, "agent", e)
		if code, m := promote(t, app, "person", e); code != http.StatusOK || m["rollback_target"] != c {
			t.Fatalf("promote e: %d %v", code, m)
		}
		st, err := storeFor(mountedStores, "acme")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		recs, err := latest[candidateRecord](ctx, st, kindCandidate)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.CandidateID == c {
				down := attest(r, ada, "rollback", "", now())
				if err := down.seal(); err != nil {
					t.Fatal(err)
				}
				if _, err := putAll(ctx, st, kindCandidate, []candidateRecord{down}, func(r *candidateRecord, seq int64) { r.Seq = seq }); err != nil {
					t.Fatal(err)
				}
			}
		}
		rollbackOf(t, app, e)
		if st := candidate(t, app, c)["status"]; st != "retired" {
			t.Errorf("a candidate last retired by a rollback came back: %v, want retired", st)
		}
	})
}

// A restore is a promotion: it passes the gate again, or nothing is restored.
func TestARestoreIsGatedAgain(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app, runOf("a-run", "a", 75, 90), runOf("b-run", "b", 76, 90))
		a := propose(t, app, "app", "a")
		qualify(t, app, "agent", a)
		promote(t, app, "person", a)
		b := propose(t, app, "app", "b")
		qualify(t, app, "agent", b)
		if code, m := promote(t, app, "person", b); code != http.StatusOK || m["rollback_target"] != a {
			t.Fatalf("promote b: %d %v", code, m)
		}
		// Since a was superseded, a run of it regressed.
		fileRuns(t, app, runOf("a-late", "a", 75, 200))
		rollbackOf(t, app, b)
		if st := candidate(t, app, a)["status"]; st != "retired" {
			t.Errorf("a candidate whose evidence now regresses was restored: %v", st)
		}
		r := receipts(t, app)[0]
		if r["restored"] != nil || !strings.Contains(r["unrestored"].(string), "regress") {
			t.Errorf("rollback receipt = %v, want nothing restored and the gate's reason", r)
		}
	})
}

// The gate refuses a run the candidate's own filer filed or corrected, and the
// receipt names who filed each run it counted.
func TestTheGateCountsOnlyIndependentRuns(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app, runOf("k-run", "k", 75, 90))
		// The application files a candidate and a run of it itself.
		own := runOf("self-run", "self", 75, 90)
		if code, out := asWith(t, app, "app", "POST", "/v1/research/runs", runBatch{Runs: prepared(t, app, []Run{own})}, inProject); code != http.StatusOK {
			t.Fatalf("runs: %d %v", code, out)
		}
		self := propose(t, app, "app", "self")
		qualify(t, app, "agent", self)
		if code, m := promote(t, app, "person", self); code != http.StatusConflict || m["code"] != "evidence_not_independent" {
			t.Errorf("promote on the filer's own run: %d %v, want 409 evidence_not_independent", code, m)
		}

		// A run the harness filed, then corrected by the candidate's filer.
		k := propose(t, app, "app", "k")
		qualify(t, app, "agent", k)
		corrected := runOf("k-run", "k", 76, 90)
		corrected.Revision = "corrected"
		if code, out := asWith(t, app, "app", "POST", "/v1/research/runs", runBatch{Runs: prepared(t, app, []Run{corrected})}, inProject); code != http.StatusOK {
			t.Fatalf("correct: %d %v", code, out)
		}
		if code, m := promote(t, app, "person", k); code != http.StatusConflict || m["code"] != "evidence_not_independent" {
			t.Errorf("promote on a run its filer corrected: %d %v, want 409 evidence_not_independent", code, m)
		}

		// Filed by the candidate's filer and corrected by the harness: the first
		// filing still counts against it.
		mine := runOf("m-run", "m", 75, 90)
		if code, out := asWith(t, app, "app", "POST", "/v1/research/runs", runBatch{Runs: prepared(t, app, []Run{mine})}, inProject); code != http.StatusOK {
			t.Fatalf("runs: %d %v", code, out)
		}
		mine.Revision, mine.Measures[0].Value = "corrected", 76
		fileRuns(t, app, mine)
		m := propose(t, app, "app", "m")
		qualify(t, app, "agent", m)
		if code, out := promote(t, app, "person", m); code != http.StatusConflict || out["code"] != "evidence_not_independent" {
			t.Errorf("promote on a run its filer first filed: %d %v, want 409 evidence_not_independent", code, out)
		}

		// The approver may not supply the evidence either: ada's key corrects the
		// harness's regressed run into an improved one, and ada may not promote on it.
		fileRuns(t, app, runOf("x-run", "x", 75, 200))
		x := propose(t, app, "app", "x")
		qualify(t, app, "agent", x)
		fixed := runOf("x-run", "x", 75, 90)
		fixed.Revision = "corrected"
		if code, out := asWith(t, app, "key", "POST", "/v1/research/runs", runBatch{Runs: prepared(t, app, []Run{fixed})}, inProject); code != http.StatusOK {
			t.Fatalf("correct: %d %v", code, out)
		}
		if code, out := promote(t, app, "person", x); code != http.StatusConflict || out["code"] != "evidence_not_independent" {
			t.Errorf("promote on a run the approver corrected: %d %v, want 409 evidence_not_independent", code, out)
		}

		// Independently filed, the receipt says by whom.
		studyAndRuns(t, app, runOf("i-run", "i", 75, 90))
		i := propose(t, app, "app", "i")
		qualify(t, app, "agent", i)
		if code, m := promote(t, app, "person", i); code != http.StatusOK {
			t.Fatalf("promote i: %d %v", code, m)
		}
		evs := receipts(t, app)[0]["evidence"].([]any)
		sawHarness := false
		for _, item := range evs {
			ev := item.(map[string]any)
			if ev["baseline_filed_by"] != harnessSubject {
				t.Errorf("receipt evidence = %v, want baseline filed by the harness %s", ev, harnessSubject)
			}
			if ev["run_filed_by"] == harnessSubject {
				sawHarness = true
			}
		}
		if !sawHarness {
			t.Errorf("receipt evidence = %v, want the harness's run attribution", evs)
		}
	})
}

// Qualification and retraction reach the caller's own project only; a
// retraction is its filer's or an org admin's, attributed to whoever made it.
func TestQualifyAndRetractStayInTheProject(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		id := propose(t, app, "app", "p")
		other := func(r *http.Request) { r.Header.Set("X-Project-Id", "other-project") }
		if code, m := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+id+"/qualify", qualifyCandidateIn{EvidenceRefs: []string{"sha256:" + strings.Repeat("a", 64)}, ProductFitness: &ProductFitness{Safety: 1}}, other); code != http.StatusNotFound {
			t.Errorf("qualify from another project: %d %v, want 404", code, m)
		}
		if code, m := asWith(t, app, "agent", "POST", "/v1/research/candidates/"+id+"/retract", map[string]any{"evidence_ref": "sha256:" + strings.Repeat("1", 64), "summary": "no"}, other); code != http.StatusNotFound {
			t.Errorf("retract from another project: %d %v, want 404", code, m)
		}
		// Only the filer or an org admin signed in as themselves retracts: not
		// another member, not an agent, not a member who is not an admin.
		body := map[string]any{"evidence_ref": "sha256:" + strings.Repeat("1", 64), "summary": "wrong"}
		for _, who := range []string{"mallory", "key2", "agent", "key"} {
			if code, m := asWith(t, app, who, "POST", "/v1/research/candidates/"+id+"/retract", body, orgAdmin); code != http.StatusForbidden {
				t.Errorf("%s retracts another member's pending candidate: %d %v, want 403", who, code, m)
			}
		}
		if code, m := asWith(t, app, "person", "POST", "/v1/research/candidates/"+id+"/retract", body, inProject); code != http.StatusForbidden {
			t.Errorf("a member who is not an org admin retracts: %d %v, want 403", code, m)
		}
		got := must200(t, app, "app", "/v1/research/candidates/"+id+"/retract", body)
		atts := got["attestations"].([]any)
		if last := atts[len(atts)-1].(map[string]any); got["status"] != "retracted" || last["role"] != "retraction" || last["verifier"] != "did:hanzo:app:acme/kai" {
			t.Errorf("retracted by its filer = %v, want a retraction attested by the filer", got)
		}
		other2 := propose(t, app, "app", "p2")
		if got := must200(t, app, "person", "/v1/research/candidates/"+other2+"/retract", body); got["status"] != "retracted" {
			t.Errorf("an org admin retracts = %v, want retracted", got)
		}
	})
}

// A candidate filed before research recorded filers never gets one: a re-post
// names the same candidate and records nothing, so no member can become its
// filer and clear its real filer to approve it. It is filed again as a new one.
func TestALegacyCandidateIsNeverPromoted(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		legacy := runOf("legacy-run", "legacy", 75, 90)
		legacy.Candidate = idOf("key", "legacy", "harness.policy")
		studyAndRuns(t, app, legacy)
		id := propose(t, app, "key", "legacy")
		qualify(t, app, "agent", id)
		st, err := storeFor(mountedStores, "acme")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		recs, err := latest[candidateRecord](ctx, st, kindCandidate)
		if err != nil || len(recs) != 1 {
			t.Fatalf("candidates: %v %v", recs, err)
		}
		old := recs[0]
		old.FiledBy, old.FiledAs = "", nil
		old.Attestations = append(old.Attestations, CandidateAttestation{Role: "legacy"})
		if err := old.seal(); err != nil {
			t.Fatal(err)
		}
		if _, err := putAll(ctx, st, kindCandidate, []candidateRecord{old}, func(r *candidateRecord, seq int64) { r.Seq = seq }); err != nil {
			t.Fatal(err)
		}
		// Another member cannot re-post it as ada's; ada's own re-post records nothing.
		if code, m := asWith(t, app, "harness", "POST", "/v1/research/candidates", EvolutionCandidate{
			ParentIDs: []string{"root"}, MutationSurface: "harness.policy", Proposer: "did:hanzo:acme/ada",
			ArtifactDigest: artifact("legacy"), DiffRef: artifact("diff legacy"), GateRef: "held-out@1",
		}, inProject); code != http.StatusUnprocessableEntity {
			t.Errorf("another member re-posts ada's candidate: %d %v, want 422", code, m)
		}
		if again := propose(t, app, "key", "legacy"); again != id {
			t.Fatalf("re-post = %s, want %s", again, id)
		}
		if got := candidate(t, app, id)["filed_by"]; got != nil {
			t.Errorf("a re-post recorded a filer on a legacy candidate: %v", got)
		}
		code, m := promote(t, app, "person", id)
		if code != http.StatusConflict || m["code"] != "candidate_filer_unknown" || !strings.Contains(m["detail"].(string), "new candidate") {
			t.Errorf("promote a legacy candidate: %d %v, want 409 candidate_filer_unknown saying to file a new candidate", code, m)
		}
	})
}

// An artifact_digest is sha256:<64 lowercase hex>.
func TestAnArtifactDigestIsExact(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountThread(t)
		for _, bad := range []string{"sha256:abcdef", "sha256:" + strings.ToUpper(sha([]byte("x"))), sha([]byte("x")), "sha256:" + sha([]byte("x")) + "00"} {
			if code, m := asWith(t, app, "app", "POST", "/v1/research/candidates", EvolutionCandidate{
				ParentIDs: []string{"root"}, MutationSurface: "harness.policy",
				ArtifactDigest: bad, DiffRef: artifact("diff"), GateRef: "g@1",
			}, inProject); code != http.StatusUnprocessableEntity {
				t.Errorf("artifact_digest %q: %d %v, want 422", bad, code, m)
			}
		}
	})
}

// A member can neither pre-file another member's candidate nor, by retracting
// a candidate of the same artifact, stop anyone else's.
func TestNoOnePreFilesOrKillsAnotherMembersCandidate(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		victim := idOf("app", "real", "harness.policy")
		code, out := asWith(t, app, "mallory", "POST", "/v1/research/candidates", EvolutionCandidate{
			ParentIDs: []string{"root"}, MutationSurface: "harness.policy", Proposer: "did:hanzo:app:acme/kai",
			ArtifactDigest: artifact("real"), DiffRef: artifact("diff real"), GateRef: "held-out@1",
		}, inProject)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("mallory pre-files the application's candidate: %d %v, want 422", code, out)
		}
		// Her own candidate of the same artifact has her own id, and she retracts it.
		squat := proposeOn(t, app, "mallory", "real", "harness.policy", "")
		if squat == victim {
			t.Fatalf("mallory's own filing took the application's id %s", victim)
		}
		must200(t, app, "mallory", "/v1/research/candidates/"+squat+"/retract", map[string]any{"evidence_ref": "sha256:" + strings.Repeat("1", 64), "summary": "kill"})

		// The application files, the harness measures it, and it is promoted.
		studyAndRuns(t, app, runOf("real-run", "real", 75, 90))
		id := propose(t, app, "app", "real")
		if id != victim || candidate(t, app, id)["filed_by"] != "app:acme/kai" {
			t.Fatalf("application's candidate = %s filed by %v, want %s by the application", id, candidate(t, app, id)["filed_by"], victim)
		}
		qualify(t, app, "agent", id)
		if code, m := promote(t, app, "person", id); code != http.StatusOK {
			t.Errorf("promote the application's candidate after mallory's retraction: %d %v, want 200", code, m)
		}
	})
}
