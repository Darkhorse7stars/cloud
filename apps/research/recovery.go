package research

// recovery.go — durable warehouse reconciliation and verified recovery helpers
// for the research persistence plane (HIP-0512).
//
// Two durability problems live on the critical path of the two-plane architecture
// (per-org SQLite as local source of truth + hanzoai/datastore OLAP roll-up):
//
//  1. Verified recovery: after a failover, backup restore, or CAS hydration onto
//     a successor pod, VerifyStore and VerifyRecovery prove that every retained
//     and canonical record (experiments, attempts, runs, studies, benchmarks,
//     papers, expected runs, artifacts, and promotion receipts) survived intact
//     with matching deterministic digests and valid content-addressed receipts.
//
//  2. Warehouse roll-up reconciliation: because inline roll-ups are fail-soft
//     (a datastore outage never fails an SQLite commit), missed roll-ups must be
//     reconciled later. ReconcileWarehouse replays every record appended past
//     the durable "rollup_seq" checkpoint into the warehouse sink and advances
//     the checkpoint only once every replayed batch succeeds.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	ormdb "hanzo.ai/orm/db"
)

const rollupSeqID = "rollup_seq"

// StoreDigest summarizes the exact record counts and deterministic content
// digest of one org's research store for verified backup/failover recovery.
type StoreDigest struct {
	// Digest is sha256:<hex> over the sorted content hashes of every retained record.
	Digest string `json:"digest"`
	// MaxSeq is the highest append clock observed in the store.
	MaxSeq int64 `json:"max_seq"`
	// Counts holds retained record counts per kind.
	Counts map[string]int `json:"counts"`
	// InvalidReceipts lists any promotion receipt whose sealed digest failed verification.
	InvalidReceipts []string `json:"invalid_receipts,omitempty"`
}

// RecoveryReport is the result of comparing a primary store against a recovered
// or hydrated successor store.
type RecoveryReport struct {
	// Verified is true only when digests match, all counts match, and zero receipts failed verification.
	Verified bool `json:"verified"`
	// Source is the primary store's digest and counts.
	Source StoreDigest `json:"source"`
	// Recovered is the hydrated/restored store's digest and counts.
	Recovered StoreDigest `json:"recovered"`
	// Mismatches lists every divergence detected between Source and Recovered.
	Mismatches []string `json:"mismatches,omitempty"`
}

// RollupSink is the warehouse projection target used by ReconcileWarehouse.
// *warehouse implements this interface in production; tests inject a fake.
type RollupSink interface {
	rollUp(ctx context.Context, org, project string, exps []Experiment, atts []Attempt, now time.Time) error
	rollUpRuns(ctx context.Context, org, project string, runs []Run, now time.Time) error
	rollUpArtifact(ctx context.Context, org, project string, a ResearchArtifact, now time.Time) error
}

// ReconcileReport summarizes one durable warehouse roll-up reconciliation pass.
type ReconcileReport struct {
	// Org is the tenant reconciled.
	Org string `json:"org"`
	// PreviousSeq is the durable checkpoint before this pass ran.
	PreviousSeq int64 `json:"previous_seq"`
	// NewSeq is the durable checkpoint after this pass succeeded (unchanged on error).
	NewSeq int64 `json:"new_seq"`
	// ExperimentsReplayed is how many experiment versions were replayed to the warehouse.
	ExperimentsReplayed int `json:"experiments_replayed"`
	// AttemptsReplayed is how many attempt versions were replayed to the warehouse.
	AttemptsReplayed int `json:"attempts_replayed"`
	// RunsReplayed is how many run versions were replayed to the warehouse.
	RunsReplayed int `json:"runs_replayed"`
	// ArtifactsReplayed is how many artifacts were replayed to the warehouse.
	ArtifactsReplayed int `json:"artifacts_replayed"`
}

// VerifyStore reads every retained record in st, verifies every promotion
// receipt's canonical digest, and computes a deterministic StoreDigest.
func VerifyStore(ctx context.Context, st *store) (StoreDigest, error) {
	if st == nil {
		return StoreDigest{}, fmt.Errorf("research verify: nil store")
	}
	d := StoreDigest{Counts: map[string]int{}}
	var tokens []string
	bump := func(seq int64) {
		if seq > d.MaxSeq {
			d.MaxSeq = seq
		}
	}

	exps, err := st.allExp(ctx)
	if err != nil {
		return StoreDigest{}, err
	}
	d.Counts[kindExp] = len(exps)
	for _, r := range exps {
		bump(r.Seq)
		tokens = append(tokens, kindExp+"\x00"+r.Project+"\x00"+r.ID+"\x00"+r.ContentHash)
	}

	atts, err := st.allAtt(ctx)
	if err != nil {
		return StoreDigest{}, err
	}
	d.Counts[kindAtt] = len(atts)
	for _, r := range atts {
		bump(r.Seq)
		tokens = append(tokens, kindAtt+"\x00"+r.Project+"\x00"+r.Benchmark+"\x00"+r.Item+"\x00"+r.Model+"\x00"+r.ContentHash)
	}

	arts, err := loadAll[artRecord](ctx, st, kindArt)
	if err != nil {
		return StoreDigest{}, err
	}
	d.Counts[kindArt] = len(arts)
	for _, r := range arts {
		tokens = append(tokens, kindArt+"\x00"+r.Project+"\x00"+r.SHA256)
	}

	benches, err := loadAll[benchRecord](ctx, st, kindBench)
	if err != nil {
		return StoreDigest{}, err
	}
	d.Counts[kindBench] = len(benches)
	for _, r := range benches {
		bump(r.Seq)
		tokens = append(tokens, kindBench+"\x00"+r.Project+"\x00"+r.ID+"\x00"+r.ContentHash)
	}

	runs, err := loadAll[runRecord](ctx, st, kindRun)
	if err != nil {
		return StoreDigest{}, err
	}
	d.Counts[kindRun] = len(runs)
	for _, r := range runs {
		bump(r.Seq)
		tokens = append(tokens, kindRun+"\x00"+r.Project+"\x00"+r.ID+"\x00"+r.ContentHash)
	}

	studies, err := loadAll[studyRecord](ctx, st, kindStudy)
	if err != nil {
		return StoreDigest{}, err
	}
	d.Counts[kindStudy] = len(studies)
	for _, r := range studies {
		bump(r.Seq)
		tokens = append(tokens, kindStudy+"\x00"+r.Project+"\x00"+r.ID+"\x00"+r.ContentHash)
	}

	papers, err := loadAll[paperRecord](ctx, st, kindPaper)
	if err != nil {
		return StoreDigest{}, err
	}
	d.Counts[kindPaper] = len(papers)
	for _, r := range papers {
		bump(r.Seq)
		tokens = append(tokens, kindPaper+"\x00"+r.Project+"\x00"+r.ID+"\x00"+r.ContentHash)
	}

	expectedRuns, err := loadAll[expectedRunRecord](ctx, st, kindExpectedRun)
	if err != nil {
		return StoreDigest{}, err
	}
	d.Counts[kindExpectedRun] = len(expectedRuns)
	for _, r := range expectedRuns {
		bump(r.Seq)
		tokens = append(tokens, kindExpectedRun+"\x00"+r.Project+"\x00"+r.Candidate+"\x00"+r.RunID+"\x00"+r.ContentHash)
	}

	promotions, err := loadAll[promotionRecord](ctx, st, kindPromotion)
	if err != nil {
		return StoreDigest{}, err
	}
	d.Counts[kindPromotion] = len(promotions)
	for _, r := range promotions {
		bump(r.Seq)
		check := r.PromotionReceipt
		want := check.Digest
		if err := sealReceipt(&check); err != nil || check.Digest != want {
			d.InvalidReceipts = append(d.InvalidReceipts, want)
		}
		tokens = append(tokens, kindPromotion+"\x00"+r.Project+"\x00"+r.CandidateID+"\x00"+r.Digest)
	}

	sort.Strings(tokens)
	sort.Strings(d.InvalidReceipts)
	h := sha256.New()
	for _, tok := range tokens {
		_, _ = h.Write([]byte(tok))
		_, _ = h.Write([]byte{'\n'})
	}
	d.Digest = "sha256:" + hex.EncodeToString(h.Sum(nil))
	return d, nil
}

// VerifyRecovery proves that recovered holds the exact durable state of source
// (same deterministic digest, identical per-kind counts, and valid promotion
// receipt digests).
func VerifyRecovery(ctx context.Context, source, recovered *store) (RecoveryReport, error) {
	src, err := VerifyStore(ctx, source)
	if err != nil {
		return RecoveryReport{}, fmt.Errorf("verify source: %w", err)
	}
	rec, err := VerifyStore(ctx, recovered)
	if err != nil {
		return RecoveryReport{}, fmt.Errorf("verify recovered: %w", err)
	}
	rep := RecoveryReport{
		Source:    src,
		Recovered: rec,
	}
	if len(src.InvalidReceipts) > 0 {
		rep.Mismatches = append(rep.Mismatches, fmt.Sprintf("source has %d invalid promotion receipts", len(src.InvalidReceipts)))
	}
	if len(rec.InvalidReceipts) > 0 {
		rep.Mismatches = append(rep.Mismatches, fmt.Sprintf("recovered has %d invalid promotion receipts", len(rec.InvalidReceipts)))
	}
	kinds := map[string]bool{}
	for k := range src.Counts {
		kinds[k] = true
	}
	for k := range rec.Counts {
		kinds[k] = true
	}
	var sortedKinds []string
	for k := range kinds {
		sortedKinds = append(sortedKinds, k)
	}
	sort.Strings(sortedKinds)
	for _, k := range sortedKinds {
		if src.Counts[k] != rec.Counts[k] {
			rep.Mismatches = append(rep.Mismatches, fmt.Sprintf("kind %s count mismatch: source=%d recovered=%d", k, src.Counts[k], rec.Counts[k]))
		}
	}
	if src.Digest != rec.Digest {
		rep.Mismatches = append(rep.Mismatches, fmt.Sprintf("digest mismatch: source=%s recovered=%s", src.Digest, rec.Digest))
	}
	rep.Verified = len(rep.Mismatches) == 0
	return rep, nil
}

// ReconcileWarehouse replays every retained experiment, attempt, run, and
// artifact appended after the store's durable rollup checkpoint ("rollup_seq")
// into sink, advancing the checkpoint only when every replay succeeds.
func ReconcileWarehouse(ctx context.Context, st *store, org string, sink RollupSink, now time.Time) (ReconcileReport, error) {
	if st == nil {
		return ReconcileReport{}, fmt.Errorf("research reconcile: nil store")
	}
	if org == "" {
		return ReconcileReport{}, fmt.Errorf("research reconcile: blank org")
	}
	if sink == nil {
		return ReconcileReport{}, fmt.Errorf("research reconcile: nil sink")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var prev metaRecord
	metaKey := st.db.NewKey(kindMeta, rollupSeqID, 0, nil)
	if err := st.db.Get(ctx, metaKey, &prev); err != nil && !errors.Is(err, ormdb.ErrNoSuchEntity) {
		return ReconcileReport{}, fmt.Errorf("research reconcile read checkpoint: %w", err)
	}
	rep := ReconcileReport{
		Org:         org,
		PreviousSeq: prev.Seq,
		NewSeq:      prev.Seq,
	}
	maxSeq := prev.Seq

	// Group experiments and attempts by project so org/project server stamping stays exact.
	expsByProj := map[string][]Experiment{}
	attsByProj := map[string][]Attempt{}
	exps, err := st.allExp(ctx)
	if err != nil {
		return rep, err
	}
	for _, r := range exps {
		if r.Seq <= prev.Seq {
			continue
		}
		if r.Seq > maxSeq {
			maxSeq = r.Seq
		}
		expsByProj[r.Project] = append(expsByProj[r.Project], r.toExperiment(true))
	}
	atts, err := st.allAtt(ctx)
	if err != nil {
		return rep, err
	}
	for _, r := range atts {
		if r.Seq <= prev.Seq {
			continue
		}
		if r.Seq > maxSeq {
			maxSeq = r.Seq
		}
		attsByProj[r.Project] = append(attsByProj[r.Project], Attempt{
			Benchmark: r.Benchmark, Item: r.Item, Model: r.Model,
			Revision: r.Revision, Status: r.Status, Gold: r.Gold, Answer: r.Answer,
			Correct: r.Correct, Response: r.Response, Source: r.Source, TS: r.TS,
		})
	}
	projects := map[string]bool{}
	for p := range expsByProj {
		projects[p] = true
	}
	for p := range attsByProj {
		projects[p] = true
	}
	var sortedProjects []string
	for p := range projects {
		sortedProjects = append(sortedProjects, p)
	}
	sort.Strings(sortedProjects)
	for _, p := range sortedProjects {
		if err := sink.rollUp(ctx, org, p, expsByProj[p], attsByProj[p], now); err != nil {
			return rep, fmt.Errorf("reconcile project %s: %w", strconv.Quote(p), err)
		}
		rep.ExperimentsReplayed += len(expsByProj[p])
		rep.AttemptsReplayed += len(attsByProj[p])
	}

	runsByProj := map[string][]Run{}
	runRecs, err := loadAll[runRecord](ctx, st, kindRun)
	if err != nil {
		return rep, err
	}
	for _, r := range runRecs {
		if r.Seq <= prev.Seq {
			continue
		}
		if r.Seq > maxSeq {
			maxSeq = r.Seq
		}
		runsByProj[r.Project] = append(runsByProj[r.Project], r.toRun())
	}
	var runProjects []string
	for p := range runsByProj {
		runProjects = append(runProjects, p)
	}
	sort.Strings(runProjects)
	for _, p := range runProjects {
		if err := sink.rollUpRuns(ctx, org, p, runsByProj[p], now); err != nil {
			return rep, fmt.Errorf("reconcile runs project %s: %w", strconv.Quote(p), err)
		}
		rep.RunsReplayed += len(runsByProj[p])
	}

	// Artifacts carry ReceivedAt rather than Seq; replay on initial pass (prev.Seq == 0)
	// or whenever new records arrived, since ReplacingMergeTree(ts) keyed by (org, sha256)
	// deduplicates idempotently.
	if prev.Seq == 0 || maxSeq > prev.Seq {
		arts, err := loadAll[artRecord](ctx, st, kindArt)
		if err != nil {
			return rep, err
		}
		for _, a := range arts {
			wire := ResearchArtifact{
				SHA256: a.SHA256, Kind: a.Kind, Ref: a.Ref, RunID: a.RunID,
				Project: a.Project, Visibility: a.Visibility, RetentionClass: a.RetentionClass,
				GitSHA: a.GitSHA, GitBranch: a.GitBranch, GitDirty: a.GitDirty,
				LibVersions: a.LibVersions, TS: a.TS,
			}
			if err := sink.rollUpArtifact(ctx, org, a.Project, wire, now); err != nil {
				return rep, fmt.Errorf("reconcile artifact %s: %w", a.SHA256, err)
			}
			rep.ArtifactsReplayed++
		}
	}

	if maxSeq > prev.Seq {
		if _, err := st.db.Put(ctx, metaKey, &metaRecord{Seq: maxSeq}); err != nil {
			return rep, fmt.Errorf("research reconcile save checkpoint: %w", err)
		}
		rep.NewSeq = maxSeq
	}
	return rep, nil
}
