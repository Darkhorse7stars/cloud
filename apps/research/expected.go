package research

// expected.go — pre-execution expected-run registration and reconciliation for
// the promotion gate (gate.go).
//
// A promotion gate that only reads runs which happened to name the candidate
// has a structural blind spot: if a suite plans three runs and drops or
// fails one (or files a regressed run with candidate left blank), the gate
// never sees the omission. Registering expected runs BEFORE execution closes
// that gap: every planned (candidate, study, benchmark, run_id) tuple is
// recorded in this append-only store, and the promotion gate reconciles every
// expected run against the canonical runs in the transaction, failing closed
// whenever an expected run is missing, retracted, incomplete, mismatched, or
// untagged.

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

const kindExpectedRun = "research-expected-run"

func init() { orm.Register[expectedRunRecord](kindExpectedRun) }

// ExpectedRun declares a planned execution for a candidate before it runs, so
// the promotion gate reconciles missing, retracted, or untagged results rather
// than silently ignoring them.
type ExpectedRun struct {
	// Project is the server-stamped project within the org.
	Project string `json:"project"`
	// RunID is the stable run id that execution is expected to file under.
	RunID string `json:"run_id"`
	// Study is the study id this planned run belongs to (distinct from benchmark).
	Study string `json:"study"`
	// Benchmark is the benchmark task id this planned run measures (distinct from study).
	Benchmark string `json:"benchmark"`
	// Candidate is the candidate_id (sha256:<hex>) this planned run evaluates.
	Candidate string `json:"candidate"`
	// Revision is original, corrected, or retracted. Retracting withdraws the expectation.
	Revision string `json:"revision"`
	// PlannedBy is the validated identity that registered this expectation.
	PlannedBy string `json:"planned_by,omitempty"`
	// PlannedAt is when the expectation was registered, RFC3339 UTC.
	PlannedAt string `json:"planned_at,omitempty"`
	// Status is the derived reconciliation status on read: complete, missing,
	// partial, inconsistent, unknown, mismatched, or untagged.
	Status string `json:"status,omitempty"`
	// Detail explains any mismatch or missing state when Status is not complete.
	Detail string `json:"detail,omitempty"`
}

type expectedRunRecord struct {
	Project     string `json:"project"`
	RunID       string `json:"run_id"`
	Study       string `json:"study"`
	Benchmark   string `json:"benchmark"`
	Candidate   string `json:"candidate"`
	ContentHash string `json:"content_hash"`
	Revision    string `json:"revision"`
	PlannedBy   string `json:"planned_by,omitempty"`
	PlannedAt   string `json:"planned_at,omitempty"`
	Seq         int64  `json:"seq"`
}

func (r expectedRunRecord) stable() string {
	return r.Project + "\x00" + r.Candidate + "\x00" + r.RunID
}
func (r expectedRunRecord) key() string  { return "er:" + r.ContentHash }
func (r expectedRunRecord) clock() int64 { return r.Seq }
func (r expectedRunRecord) gone() bool   { return r.Revision == "retracted" }

func hashExpectedRun(e ExpectedRun) string {
	return hashJoin(e.Project, e.Candidate, e.RunID, e.Study, e.Benchmark, revisionOf(e.Revision))
}

// ExpectedRunIssue is one discrepancy found while reconciling registered
// expected runs against canonical runs.
type ExpectedRunIssue struct {
	// RunID is the expected run id that failed reconciliation.
	RunID string `json:"run_id"`
	// Study is the study the expected run belongs to.
	Study string `json:"study"`
	// Benchmark is the benchmark the expected run was registered to measure.
	Benchmark string `json:"benchmark"`
	// Status classifies the gap: missing, partial, inconsistent, unknown, mismatched, or untagged.
	Status string `json:"status"`
	// Detail states why this expected run blocked promotion.
	Detail string `json:"detail"`
}

// validateRunIdentitySeparation enforces that a run's benchmark (the task) and
// study (the inquiry) remain distinct identities and are never conflated.
func validateRunIdentitySeparation(benchmark, study string) error {
	b := strings.TrimSpace(benchmark)
	s := strings.TrimSpace(study)
	if b != "" && s != "" && strings.EqualFold(b, s) {
		return zip.Errorf(http.StatusUnprocessableEntity,
			"benchmark %q and study %q must name distinct identities (task vs inquiry); do not derive benchmark from study",
			b, s)
	}
	return nil
}

// expectedRunBatch is one registration of planned runs before execution.
type expectedRunBatch struct {
	// ExpectedRuns are the runs planned for a candidate before execution starts.
	// Each requires run_id, study, benchmark (distinct from study), and candidate.
	ExpectedRuns []ExpectedRun `json:"expected_runs"`
}

// expectedRunsIn narrows a listing of registered expected runs.
type expectedRunsIn struct {
	// Project narrows to one project within the org. Empty reads all projects.
	Project string `json:"project"`
	// Candidate narrows to expected runs for one candidate_id (sha256:<hex>).
	Candidate string `json:"candidate"`
	// Study narrows to expected runs belonging to one study id.
	Study string `json:"study"`
	// RunID narrows to one expected run id.
	RunID string `json:"run_id"`
}

// expectedRunsOut returns registered expected runs with live reconciliation status.
type expectedRunsOut struct {
	// Data are the canonical expected runs with derived reconciliation status.
	Data []ExpectedRun `json:"data"`
	// Total is the count of matching expected runs.
	Total int `json:"total"`
	// Complete is how many expected runs have a matching, complete canonical run.
	Complete int `json:"complete"`
	// Missing is how many expected runs have no canonical run recorded yet (or were retracted).
	Missing int `json:"missing"`
	// Unresolved is how many expected runs are missing, partial, inconsistent, unknown, mismatched, or untagged.
	Unresolved int `json:"unresolved"`
}

func (s *store) putExpectedRuns(ctx context.Context, project string, in []ExpectedRun, plannedBy, plannedAt string) (int, error) {
	recs := make([]expectedRunRecord, len(in))
	for i, e := range in {
		e.Project = project
		rev := revisionOf(e.Revision)
		recs[i] = expectedRunRecord{
			Project:     project,
			RunID:       strings.TrimSpace(e.RunID),
			Study:       strings.TrimSpace(e.Study),
			Benchmark:   strings.TrimSpace(e.Benchmark),
			Candidate:   strings.TrimSpace(e.Candidate),
			ContentHash: hashExpectedRun(e),
			Revision:    rev,
			PlannedBy:   plannedBy,
			PlannedAt:   plannedAt,
		}
	}
	return tally(putAll(ctx, s, kindExpectedRun, recs, func(r *expectedRunRecord, seq int64) { r.Seq = seq }))
}

// reconcileExpected checks one expected run against the canonical run map.
func reconcileExpected(exp expectedRunRecord, runs map[string]runRecord) (status, detail string) {
	r, ok := runs[exp.Project+"\x00"+exp.RunID]
	if !ok {
		return "missing", "expected run " + strconv.Quote(exp.RunID) + " for study " + strconv.Quote(exp.Study) + " was not recorded (or was retracted)"
	}
	if r.Study != exp.Study {
		return "mismatched", "expected run " + strconv.Quote(exp.RunID) + " was recorded under study " + strconv.Quote(r.Study) + ", want " + strconv.Quote(exp.Study)
	}
	if r.Benchmark != exp.Benchmark {
		return "mismatched", "expected run " + strconv.Quote(exp.RunID) + " was recorded against benchmark " + strconv.Quote(r.Benchmark) + ", want " + strconv.Quote(exp.Benchmark)
	}
	if r.Candidate == "" {
		return "untagged", "expected run " + strconv.Quote(exp.RunID) + " was recorded with empty candidate; expected " + strconv.Quote(exp.Candidate)
	}
	if r.Candidate != exp.Candidate {
		return "mismatched", "expected run " + strconv.Quote(exp.RunID) + " names candidate " + strconv.Quote(r.Candidate) + ", want " + strconv.Quote(exp.Candidate)
	}
	comp := completionOf(r.Questions, r.Answered, r.Ended)
	if comp != completionComplete {
		return comp, "expected run " + strconv.Quote(exp.RunID) + " has completion " + strconv.Quote(comp) + ", not complete"
	}
	return completionComplete, ""
}

// reconcileExpectedInTx loads every canonical expected run for cur in tx and
// returns any missing, retracted, incomplete, untagged, or mismatched issues
// along with the set of expected run ids.
func reconcileExpectedInTx(ctx context.Context, tx orm.DB, cur candidateRecord, runs map[string]runRecord) ([]expectedRunRecord, []ExpectedRunIssue, error) {
	var expRecs []expectedRunRecord
	if _, err := tx.Query(kindExpectedRun).GetAll(ctx, &expRecs); err != nil {
		return nil, nil, err
	}
	var expected []expectedRunRecord
	for _, e := range canonical(expRecs) {
		if e.Project == cur.Project && e.Candidate == cur.CandidateID {
			expected = append(expected, e)
		}
	}
	sort.Slice(expected, func(i, j int) bool {
		if expected[i].Study != expected[j].Study {
			return expected[i].Study < expected[j].Study
		}
		return expected[i].RunID < expected[j].RunID
	})
	var issues []ExpectedRunIssue
	for _, e := range expected {
		status, detail := reconcileExpected(e, runs)
		if status != completionComplete {
			issues = append(issues, ExpectedRunIssue{
				RunID:     e.RunID,
				Study:     e.Study,
				Benchmark: e.Benchmark,
				Status:    status,
				Detail:    detail,
			})
		}
	}
	return expected, issues, nil
}

// RegisterExpectedRuns pre-registers the runs expected to evaluate a candidate
// before execution begins. The promotion gate reconciles every registered
// expected run inside the promotion transaction and fails closed whenever any
// expected run is missing, retracted, incomplete, untagged, or mismatched.
//
// Example: {"expected_runs": [{"run_id": "run-cand-1", "study": "study-1", "benchmark": "held-out", "candidate": "sha256:0000000000000000000000000000000000000000000000000000000000000000"}]}
func (o ops) postExpectedRuns(ctx context.Context, in *expectedRunBatch) (*recordBatch, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	proj := project(ctx)
	if err := bounded(len(in.ExpectedRuns), in.ExpectedRuns); err != nil {
		return nil, err
	}
	for _, e := range in.ExpectedRuns {
		if strings.TrimSpace(e.RunID) == "" || strings.TrimSpace(e.Study) == "" || strings.TrimSpace(e.Benchmark) == "" {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "expected run needs run_id, study, and benchmark")
		}
		if err := validateRunIdentitySeparation(e.Benchmark, e.Study); err != nil {
			return nil, err
		}
		if !isArtifact(strings.TrimSpace(e.Candidate)) {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "expected run candidate must be a candidate_id, sha256:<64 lowercase hex>")
		}
	}
	added, err := st.putExpectedRuns(ctx, proj, in.ExpectedRuns, by(ctx), now())
	if err != nil {
		o.s.Log.Error("research expected run write failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "research expected run write failed")
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	recs, err := loadAll[expectedRunRecord](ctx, st, kindExpectedRun)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research expected run count failed")
	}
	return &recordBatch{Project: proj, Recorded: added, Canonical: len(canonical(recs))}, nil
}

// ListExpectedRuns returns registered expected runs reconciled against the
// org's canonical runs, reporting which expected runs are complete, missing,
// partial, inconsistent, unknown, mismatched, or untagged.
func (o ops) listExpectedRuns(ctx context.Context, in *expectedRunsIn) (*expectedRunsOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	expRecs, err := loadAll[expectedRunRecord](ctx, st, kindExpectedRun)
	if err != nil {
		o.s.Log.Error("research expected run list failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "research expected run list failed")
	}
	runRecs, err := loadAll[runRecord](ctx, st, kindRun)
	if err != nil {
		o.s.Log.Error("research run list failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "research run list failed")
	}
	runs := canonical(runRecs)
	out := &expectedRunsOut{Data: []ExpectedRun{}}
	for _, e := range canonical(expRecs) {
		switch {
		case in.Project != "" && e.Project != in.Project:
			continue
		case in.Candidate != "" && e.Candidate != in.Candidate:
			continue
		case in.Study != "" && e.Study != in.Study:
			continue
		case in.RunID != "" && e.RunID != in.RunID:
			continue
		}
		status, detail := reconcileExpected(e, runs)
		if status == completionComplete {
			out.Complete++
		} else {
			out.Unresolved++
			if status == "missing" {
				out.Missing++
			}
		}
		out.Data = append(out.Data, ExpectedRun{
			Project:   e.Project,
			RunID:     e.RunID,
			Study:     e.Study,
			Benchmark: e.Benchmark,
			Candidate: e.Candidate,
			Revision:  e.Revision,
			PlannedBy: e.PlannedBy,
			PlannedAt: e.PlannedAt,
			Status:    status,
			Detail:    detail,
		})
	}
	sort.Slice(out.Data, func(i, j int) bool {
		if out.Data[i].Project != out.Data[j].Project {
			return out.Data[i].Project < out.Data[j].Project
		}
		if out.Data[i].Candidate != out.Data[j].Candidate {
			return out.Data[i].Candidate < out.Data[j].Candidate
		}
		return out.Data[i].RunID < out.Data[j].RunID
	})
	out.Total = len(out.Data)
	return out, nil
}
