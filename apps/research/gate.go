package research

// gate.go — the regression gate a promotion passes (promotion.go).
//
// WHICH RUNS COUNT. A run binds itself to a candidate by recording its
// candidate_id (Run.Candidate). A candidate_id hashes its proposer, who is
// always the filer's own validated identity (candidate.go), so no member can
// file another member's id. The gate reads every canonical run of the
// candidate's project that names the candidate and sits in a study with an
// ImprovementPolicy, and it never reads the candidate's evidence_refs. So a run
// that names the candidate counts whether or not the candidate cites it, and a
// run of another candidate never counts. A run that names NO candidate is
// invisible to the gate, whatever it measured: nothing can make a filer name
// it, so a harness that leaves candidate empty on a regressed run keeps that
// run out of the gate. That limit is stated in doc.go.
//
// WHO FILED THEM. Every counted run, the study's baseline included, must have a
// recorded filer (evidence_filer_unknown otherwise), and no version of it —
// its first filing or any correction — may have been recorded by an identity of
// the candidate's filer or of the person approving (evidence_not_independent). The receipt names who
// recorded the run and baseline versions it read. A correction by anyone else
// is still a correction: the gate reads the run as it now stands and the
// receipt says who stood it there.
//
// THE VERDICT IS RECOMPUTED, NOT TRUSTED. For each counted run the gate
// recomputes the review from the canonical study, the canonical baseline run
// and the canonical run, inside the promotion's transaction. A retracted run is
// not canonical and is not read; a revised run is read at its revision, and so
// are its hashes. The review research filed for exactly that evidence must
// exist under its deterministic id (reviewID), must have been filed by the
// reviewer, and must say what the recomputation says; otherwise the gate fails
// closed with review_unverified.
//
// EVERY REVIEW MUST BE IMPROVED. One regressed review refuses the promotion
// (regression_gate); a blocked or inconclusive one refuses it too
// (improvement_not_shown); no counted run at all is no_improvement_review.

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strconv"

	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

// gate answers the review evidence for cur, or the refusal that stops it.
func gate(ctx context.Context, tx orm.DB, cur candidateRecord, approver []string) ([]ReceiptEvidence, []Derivation, error) {
	interested := append(slices.Clone(cur.FiledAs), approver...)
	var runRecs []runRecord
	if _, err := tx.Query(kindRun).GetAll(ctx, &runRecs); err != nil {
		return nil, nil, err
	}
	runs := canonical(runRecs)
	// Reconcile any expected runs pre-registered for this candidate before execution.
	// Missing, retracted, incomplete, untagged, or mismatched expected runs fail the
	// promotion gate closed rather than being silently ignored.
	expectedRuns, missingIssues, err := reconcileExpectedInTx(ctx, tx, cur, runs)
	if err != nil {
		return nil, nil, err
	}
	if len(missingIssues) > 0 {
		return nil, nil, refusal("missing_expected_run",
			"promotion blocked: "+strconv.Itoa(len(missingIssues))+" expected run(s) failed reconciliation ("+missingIssues[0].Detail+")").(*zip.HTTPError).With(map[string]any{"reconciliation": missingIssues})
	}
	versions := map[string][]runRecord{} // every version of each run, by stable id
	for _, r := range runRecs {
		versions[r.stable()] = append(versions[r.stable()], r)
	}
	var studyRecs []studyRecord
	if _, err := tx.Query(kindStudy).GetAll(ctx, &studyRecs); err != nil {
		return nil, nil, err
	}
	// Verify every registered expected run belongs to a canonical study with an
	// ImprovementPolicy so expected runs cannot be routed to an ungated study.
	studiesByID := map[string]studyRecord{}
	for _, s := range canonical(studyRecs) {
		if s.Project == cur.Project {
			studiesByID[s.ID] = s
		}
	}
	for _, exp := range expectedRuns {
		s, ok := studiesByID[exp.Study]
		if !ok || s.Improvement == nil {
			return nil, nil, refusal("missing_expected_run",
				"expected run "+strconv.Quote(exp.RunID)+" names study "+strconv.Quote(exp.Study)+" which has no canonical ImprovementPolicy")
		}
	}
	var actionRecs []actionRecord
	if _, err := tx.Query(kindAction).GetAll(ctx, &actionRecs); err != nil {
		return nil, nil, err
	}
	filed := map[string]bool{} // review ids the reviewer filed, any version
	for _, a := range actionRecs {
		if a.By == reviewer {
			filed[a.ActionID] = true
		}
	}
	actions := map[string]actionRecord{}
	for _, a := range canonical(actionRecs) {
		actions[a.ActionID] = a
	}

	var out []ReceiptEvidence
	var pairs []countedRunPair
	for _, s := range canonical(studyRecs) {
		if s.Project != cur.Project || s.Improvement == nil {
			continue
		}
		study := Study{Project: s.Project, ID: s.ID, Improvement: s.Improvement}
		for _, r := range runs {
			if r.Project != cur.Project || r.Study != s.ID || r.Candidate != cur.CandidateID || r.ID == s.Improvement.Baseline {
				continue
			}
			base, ok := runs[s.Project+"\x00"+s.Improvement.Baseline]
			if !ok || base.Study != s.ID {
				return nil, nil, refusal("review_unverified", "run "+strconv.Quote(r.ID)+" names this candidate in study "+strconv.Quote(s.ID)+", whose baseline run "+strconv.Quote(s.Improvement.Baseline)+" is not filed, so it has no review")
			}
			want := reviewImprovement(study, base.toRun(), r.toRun())
			id := reviewID(study, want)
			got, ok := actions[id]
			var stored struct {
				Review *ImprovementReview `json:"review"`
			}
			if !ok || !filed[id] || json.Unmarshal(got.Action, &stored) != nil || stored.Review == nil ||
				stored.Review.Status != want.Status || stored.Review.CandidateHash != want.CandidateHash || stored.Review.BaselineHash != want.BaselineHash {
				return nil, nil, refusal("review_unverified", "the review of run "+strconv.Quote(r.ID)+" in study "+strconv.Quote(s.ID)+" is missing or is not the one research filed for this evidence; record the runs again so it is filed")
			}
			for _, run := range []runRecord{base, r} {
				if err := filedApart(run, versions[run.stable()], interested); err != nil {
					return nil, nil, err
				}
			}
			out = append(out, ReceiptEvidence{Run: r.ID, Review: id, ReviewHash: got.ContentHash, Study: s.ID, BaselineHash: want.BaselineHash, RunHash: want.CandidateHash, Verdict: want.Status, RunFiledBy: r.FiledBy, BaselineFiledBy: base.FiledBy})
			pairs = append(pairs, countedRunPair{study: s, baseline: base, run: r})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Review < out[j].Review })
	if len(out) == 0 {
		return nil, nil, refusal("no_improvement_review", "no run naming this candidate is reviewed by a study's ImprovementPolicy; record runs with candidate set to its candidate_id under such a study first")
	}
	// Fail-closed 5-rule scientific integrity promotion gate: check all five
	// invariants (per-question evidence, holdout blindness, training provenance,
	// independent replication, and safety/protected-intelligence regression).
	verdict, err := evaluatePromotionIntegrityInTx(ctx, tx, cur, pairs, versions)
	if err != nil {
		return nil, nil, err
	}
	for i := range out {
		out[i].Derived = verdict.runs[out[i].Run]
	}
	if len(verdict.reasons) > 0 {
		return nil, nil, refusal(verdict.primary,
			"promotion blocked by scientific integrity gate ("+verdict.primary+"): "+verdict.reasons[0].Detail).(*zip.HTTPError).With(map[string]any{
			"reasons":      verdict.reasons,
			"failed_codes": failedCodesOf(verdict.reasons),
			"evidence":     out,
			"derived":      verdict.candidate,
		})
	}
	for _, e := range out {
		switch e.Verdict {
		case "improved":
		case "regressed":
			return nil, nil, refusal("regression_gate", "review "+e.Review+" of study "+strconv.Quote(e.Study)+" regressed past its policy's guardrail").(*zip.HTTPError).With(map[string]any{"evidence": out})
		default:
			return nil, nil, refusal("improvement_not_shown", "review "+e.Review+" of study "+strconv.Quote(e.Study)+" is "+e.Verdict+", not improved").(*zip.HTTPError).With(map[string]any{"evidence": out})
		}
	}
	return out, verdict.candidate, nil
}

// filedApart refuses a counted run whose current version has no recorded filer,
// or any version of which — the first filing or a correction — was recorded by
// an interested identity: the candidate's filer's or the approver's.
func filedApart(run runRecord, versions []runRecord, interested []string) error {
	if len(run.FiledAs) == 0 {
		return refusal("evidence_filer_unknown", "run "+strconv.Quote(run.ID)+" was recorded before research recorded who files a run; record it again")
	}
	for _, v := range versions {
		if shares(v.FiledAs, interested) {
			return refusal("evidence_not_independent", "run "+strconv.Quote(run.ID)+" was filed or corrected by this candidate's filer or by its approver; neither supplies the evidence it is approved on")
		}
	}
	return nil
}
