package research

import (
	"context"
	"errors"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/tenure"
	luxlog "lux.network/log"
)

type fakeRollupSink struct {
	failNext  bool
	exps      int
	atts      int
	runs      int
	artifacts int
}

func (f *fakeRollupSink) rollUp(_ context.Context, _, _ string, exps []Experiment, atts []Attempt, _ time.Time) error {
	if f.failNext {
		return errors.New("simulated warehouse outage")
	}
	f.exps += len(exps)
	f.atts += len(atts)
	return nil
}

func (f *fakeRollupSink) rollUpRuns(_ context.Context, _, _ string, runs []Run, _ time.Time) error {
	if f.failNext {
		return errors.New("simulated warehouse outage")
	}
	f.runs += len(runs)
	return nil
}

func (f *fakeRollupSink) rollUpArtifact(_ context.Context, _, _ string, _ ResearchArtifact, _ time.Time) error {
	if f.failNext {
		return errors.New("simulated warehouse outage")
	}
	f.artifacts++
	return nil
}

func TestVerifyRecoveryAcrossFailoverAndDivergence(t *testing.T) {
	ctx := context.Background()
	cas := newMemCAS()
	const orgID = "acme"
	ns := principal.MustOrgNamespace(orgID, "")

	ownerDur := tenure.NewDurability(cas, soleMembership(t, "pod-owner"), nil, shipSeal())
	ownerStores := cloud.NewOrgStore(cloud.Base{DataDir: t.TempDir(), Durable: ownerDur}, "research", openStore)
	t.Cleanup(func() { _ = ownerStores.CloseAll() })

	src, err := ownerStores.For(ns)
	if err != nil {
		t.Fatalf("owner For: %v", err)
	}
	if _, _, err := src.ingest(ctx, "p1",
		[]Experiment{{ID: "exp-1", Kind: "benchmark", Subject: "zen-1", Task: "gpqa", Metric: "acc", Value: 0.91, N: 198}},
		[]Attempt{{Benchmark: "gpqa", Item: "q1", Model: "zen-1", Answer: "A", Correct: true}},
	); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if _, err := src.putRunsBy(ctx, "p1", []Run{{
		ID: "run-1", Benchmark: "gpqa", Study: "study-1", System: "zen-1",
		Questions: new(10), Answered: new(10), Ended: "2026-10-24T01:00:00Z",
	}}, "harness", []string{"acme/harness"}, false); err != nil {
		t.Fatalf("putRunsBy: %v", err)
	}
	if _, err := src.putExpectedRuns(ctx, "p1", []ExpectedRun{{
		RunID: "run-1", Study: "study-1", Benchmark: "gpqa", Candidate: "sha256:" + sha([]byte("c1")),
	}}, "harness", "2026-10-24T00:00:00Z"); err != nil {
		t.Fatalf("putExpectedRuns: %v", err)
	}
	if acked, err := ownerStores.Sync(ns); err != nil || !acked {
		t.Fatalf("Sync: acked=%v err=%v", acked, err)
	}

	// Hydrate onto a fresh successor pod and verify deterministic recovery.
	succDur := tenure.NewDurability(cas, soleMembership(t, "pod-succ"), nil, shipSeal())
	succStores := cloud.NewOrgStore(cloud.Base{DataDir: t.TempDir(), Durable: succDur, Log: luxlog.New("succ")}, "research", openStore)
	t.Cleanup(func() { _ = succStores.CloseAll() })

	rec, err := succStores.For(ns)
	if err != nil {
		t.Fatalf("successor For: %v", err)
	}
	report, err := VerifyRecovery(ctx, src, rec)
	if err != nil {
		t.Fatalf("VerifyRecovery: %v", err)
	}
	if !report.Verified {
		t.Fatalf("expected verified recovery, got mismatches: %v", report.Mismatches)
	}
	if report.Source.Digest != report.Recovered.Digest || report.Source.Counts[kindRun] != 1 || report.Source.Counts[kindExpectedRun] != 1 {
		t.Fatalf("unexpected recovery report: %+v", report)
	}

	// Append a record ONLY on source without shipping — VerifyRecovery must detect divergence.
	if _, err := src.putRunsBy(ctx, "p1", []Run{{
		ID: "run-2", Benchmark: "gpqa", Study: "study-1", System: "zen-2",
	}}, "harness", []string{"acme/harness"}, false); err != nil {
		t.Fatalf("putRunsBy unshipped: %v", err)
	}
	diverged, err := VerifyRecovery(ctx, src, rec)
	if err != nil {
		t.Fatalf("VerifyRecovery diverged: %v", err)
	}
	if diverged.Verified || len(diverged.Mismatches) == 0 {
		t.Fatalf("expected divergence mismatch, got %+v", diverged)
	}
}

func TestReconcileWarehouseOutageAndCheckpoint(t *testing.T) {
	ctx := context.Background()
	stores := cloud.NewOrgStore(cloud.Base{DataDir: t.TempDir()}, "research", openStore)
	t.Cleanup(func() { _ = stores.CloseAll() })

	st, err := stores.For(principal.MustOrgNamespace("acme", ""))
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	if _, _, err := st.ingest(ctx, "p1",
		[]Experiment{{ID: "exp-1", Kind: "benchmark", Subject: "zen-1", Task: "gpqa", Metric: "acc", Value: 0.9, N: 100}},
		[]Attempt{{Benchmark: "gpqa", Item: "q1", Model: "zen-1", Answer: "A", Correct: true}},
	); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if _, err := st.putRunsBy(ctx, "p1", []Run{{
		ID: "run-1", Benchmark: "gpqa", Study: "study-1", System: "zen-1",
	}}, "harness", []string{"acme/harness"}, false); err != nil {
		t.Fatalf("putRunsBy: %v", err)
	}

	// 1. Simulated warehouse outage: reconcile fails and does NOT advance checkpoint.
	sink := &fakeRollupSink{failNext: true}
	rep, err := ReconcileWarehouse(ctx, st, "acme", sink, time.Unix(1700000000, 0))
	if err == nil {
		t.Fatal("expected reconcile error during warehouse outage")
	}
	if rep.NewSeq != 0 {
		t.Fatalf("checkpoint must not advance on error: got %d", rep.NewSeq)
	}

	// 2. Warehouse recovers: reconcile replays all missed records and advances checkpoint.
	sink.failNext = false
	rep, err = ReconcileWarehouse(ctx, st, "acme", sink, time.Unix(1700000100, 0))
	if err != nil {
		t.Fatalf("reconcile after recovery: %v", err)
	}
	if rep.ExperimentsReplayed != 1 || rep.AttemptsReplayed != 1 || rep.RunsReplayed != 1 || rep.NewSeq <= 0 {
		t.Fatalf("unexpected reconcile report: %+v", rep)
	}

	// 3. Second pass with no new writes replays nothing (idempotent checkpoint).
	rep2, err := ReconcileWarehouse(ctx, st, "acme", sink, time.Unix(1700000200, 0))
	if err != nil {
		t.Fatalf("reconcile second pass: %v", err)
	}
	if rep2.ExperimentsReplayed != 0 || rep2.AttemptsReplayed != 0 || rep2.RunsReplayed != 0 || rep2.NewSeq != rep.NewSeq {
		t.Fatalf("expected no-op second pass, got %+v", rep2)
	}
}
