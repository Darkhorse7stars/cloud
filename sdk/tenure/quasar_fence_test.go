// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package tenure

import (
	"context"
	"crypto/tls"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"hanzo.ai/ha"
	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
	"hanzo.ai/vfs/replica"
)

func TestQuasarFencerFailsClosedOnEmptyMembership(t *testing.T) {
	st := lease.NewMemoryStore("quasar-1")
	f := NewQuasarFencer(st, stubView{id: "pod-a", set: nil})
	if _, err := f.Acquire(context.Background(), "acme"); !errors.Is(err, ErrNoMembership) {
		t.Fatalf("empty membership: err=%v, want ErrNoMembership", err)
	}
	if f.ElectsSelf("acme") {
		t.Fatal("ElectsSelf must be false on empty membership")
	}
	rec, err := st.Get(context.Background(), QuasarOrgKey("acme"))
	if err != nil || rec.Exists {
		t.Fatalf("empty membership must not write to Quasar store: rec=%+v err=%v", rec, err)
	}
}

func TestQuasarFencerElectedOwnerClaims_NonOwnerRefused(t *testing.T) {
	st := lease.NewMemoryStore("quasar-1")
	set := []Member{
		{ID: "pod-a", Addr: "10.0.0.1:9000"},
		{ID: "pod-b", Addr: "10.0.0.2:9000"},
		{ID: "pod-c", Addr: "10.0.0.3:9000"},
	}
	owner := electedOwnerID("acme", set)
	nonOwner := "pod-a"
	if nonOwner == owner {
		nonOwner = "pod-b"
	}

	ownerF := NewQuasarFencer(st, stubView{id: owner, set: set})
	l, err := ownerF.Acquire(context.Background(), "acme")
	if err != nil {
		t.Fatalf("elected owner Acquire: %v", err)
	}
	if l.Key != "acme" || l.Owner.ID != owner || l.Round != 1 {
		t.Fatalf("owner lease = %+v, want key=acme owner=%s round=1", l, owner)
	}

	// Verify canonical unified Quasar consensus key namespace.
	rec, err := st.Get(context.Background(), "/hanzo/ha/cloud/org/acme")
	if err != nil || !rec.Exists || rec.Lease.Node != owner || rec.Lease.Epoch != 1 {
		t.Fatalf("unexpected Quasar key record: rec=%+v err=%v", rec, err)
	}

	// Non-owner must fail closed with ErrNotOwner without mutating the Quasar key.
	nonF := NewQuasarFencer(st, stubView{id: nonOwner, set: set})
	if _, err := nonF.Acquire(context.Background(), "acme"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner Acquire: err=%v, want ErrNotOwner", err)
	}
	recAfter, err := st.Get(context.Background(), QuasarOrgKey("acme"))
	if err != nil || recAfter.ModRev != rec.ModRev || recAfter.Lease.Node != owner {
		t.Fatalf("non-owner mutated Quasar lease: before=%+v after=%+v err=%v", rec, recAfter, err)
	}
}

func TestQuasarFencerRenewKeepsEpochAndRefreshesTTL(t *testing.T) {
	st := lease.NewMemoryStore("quasar-1")
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	f := NewQuasarFencer(st, stubView{id: "solo", set: []Member{{ID: "solo", Addr: "10.0.0.1:9000"}}},
		WithQuasarLeaseTTL(15*time.Second),
		WithQuasarClock(clock),
	)

	first, err := f.Acquire(context.Background(), "acme")
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	rec1, _ := st.Get(context.Background(), QuasarOrgKey("acme"))

	now = now.Add(5 * time.Second)
	second, err := f.Acquire(context.Background(), "acme")
	if err != nil {
		t.Fatalf("renew Acquire: %v", err)
	}
	rec2, _ := st.Get(context.Background(), QuasarOrgKey("acme"))

	if first.Round != 1 || second.Round != 1 {
		t.Fatalf("renew changed epoch: %d then %d, want 1 then 1", first.Round, second.Round)
	}
	if !rec2.Lease.ExpiresAt.After(rec1.Lease.ExpiresAt) || rec2.ModRev <= rec1.ModRev {
		t.Fatalf("renew did not refresh lease TTL/ModRev: rec1=%+v rec2=%+v", rec1, rec2)
	}
}

func TestQuasarFencerMonotoneEpochOnHandoffAndStaleWriterRejection(t *testing.T) {
	qs := lease.NewMemoryStore("quasar-1")
	cs := newFakeCondStore()
	fenced := replica.NewFencedStore(cs)
	ctx := context.Background()

	// Pod A acquires epoch 1 and ships data fenced at round 1.
	a := NewQuasarFencer(qs, stubView{id: "pod-a", set: []Member{{ID: "pod-a"}}})
	la, err := a.Acquire(ctx, "acme")
	if err != nil {
		t.Fatalf("A Acquire: %v", err)
	}
	if la.Round != 1 {
		t.Fatalf("A round = %d, want 1", la.Round)
	}
	if err := fenced.Put(ctx, "orgs/acme/base.db", []byte("v1-from-a"), uint64(la.Round)); err != nil {
		t.Fatalf("A fenced Put at round 1: %v", err)
	}

	// Ownership moves to Pod B: epoch strictly advances to 2 and seals FencedStore.
	b := NewQuasarFencer(qs, stubView{id: "pod-b", set: []Member{{ID: "pod-b"}}})
	lb, err := b.Acquire(ctx, "acme")
	if err != nil {
		t.Fatalf("B Acquire: %v", err)
	}
	if lb.Round <= la.Round || lb.Owner.ID != "pod-b" {
		t.Fatalf("handoff not monotonic: A=%+v B=%+v", la, lb)
	}
	if err := fenced.CarryForward(ctx, "orgs/acme/base.db", uint64(lb.Round), func(payload []byte) error {
		if string(payload) != "v1-from-a" {
			t.Fatalf("CarryForward payload = %q, want v1-from-a", string(payload))
		}
		return nil
	}); err != nil {
		t.Fatalf("B CarryForward at round 2: %v", err)
	}

	// Stale writer Pod A attempts to ship at round 1 -> rejected with ErrStaleRound.
	if err := fenced.Put(ctx, "orgs/acme/base.db", []byte("stale-from-a"), uint64(la.Round)); !errors.Is(err, replica.ErrStaleRound) {
		t.Fatalf("stale writer Put: err=%v, want replica.ErrStaleRound", err)
	}

	// Stale writer attempting a regressive epoch directly on Quasar store -> rejected with ErrStaleEpoch.
	recB, err := qs.Get(ctx, QuasarOrgKey("acme"))
	if err != nil {
		t.Fatalf("Get after handoff: %v", err)
	}
	ok, _, err := qs.CompareAndSwap(ctx, QuasarOrgKey("acme"), recB.ModRev, lease.WriterLease{
		Key:   QuasarOrgKey("acme"),
		Node:  "pod-a",
		Epoch: uint64(la.Round),
	})
	if ok || !errors.Is(err, lease.ErrStaleEpoch) {
		t.Fatalf("stale writer regressive CAS: ok=%t err=%v, want (false, lease.ErrStaleEpoch)", ok, err)
	}

	// Holder reports pod-b at round 2, so deposed pod-a observes it was replaced.
	holder, round, err := a.Holder(ctx, "acme")
	if err != nil || holder != "pod-b" || round != lb.Round {
		t.Fatalf("Holder = (%q, %d, %v), want (pod-b, %d, nil)", holder, round, err, lb.Round)
	}
}

func TestQuasarFencerConcurrentClaimsUniqueEpochPerOwner(t *testing.T) {
	qs := lease.NewMemoryStore("quasar-1")
	a := NewQuasarFencer(qs, stubView{id: "pod-a", set: []Member{{ID: "pod-a"}}})
	b := NewQuasarFencer(qs, stubView{id: "pod-b", set: []Member{{ID: "pod-b"}}})

	var wg sync.WaitGroup
	var la, lb ha.Lease
	var ea, eb error
	wg.Add(2)
	go func() { defer wg.Done(); la, ea = a.Acquire(context.Background(), "acme") }()
	go func() { defer wg.Done(); lb, eb = b.Acquire(context.Background(), "acme") }()
	wg.Wait()

	if ea != nil || eb != nil {
		t.Fatalf("concurrent claims failed: A=%v B=%v", ea, eb)
	}
	if la.Round == lb.Round {
		t.Fatalf("split-brain: two owners acquired same round %d", la.Round)
	}
}

func TestQuasarFencerFailsClosedOnQuorumLoss(t *testing.T) {
	qs := lease.NewMemoryStore("quasar-1")
	qs.SetAvailable(false)
	f := NewQuasarFencer(qs, stubView{id: "pod-a", set: []Member{{ID: "pod-a"}}})
	if _, err := f.Acquire(context.Background(), "acme"); !errors.Is(err, lease.ErrQuorumLost) {
		t.Fatalf("quorum loss Acquire: err=%v, want lease.ErrQuorumLost", err)
	}
}

func TestQuasarKineStoreRequirePQFailsClosedWithoutTLSConfig(t *testing.T) {
	// RequirePQ=true with nil TLSConfig must fail closed with kine.ErrPQConfigRequired.
	st := NewQuasarKineStore(kine.Config{
		Endpoints: []string{"127.0.0.1:2379"},
		RequirePQ: true,
	})
	defer st.Close()

	f := NewQuasarFencer(st, stubView{id: "pod-a", set: []Member{{ID: "pod-a"}}})
	if _, err := f.Acquire(context.Background(), "acme"); !errors.Is(err, kine.ErrPQConfigRequired) {
		t.Fatalf("Acquire with RequirePQ=true and nil TLSConfig: err=%v, want kine.ErrPQConfigRequired", err)
	}
	if _, _, err := f.Holder(context.Background(), "acme"); !errors.Is(err, kine.ErrPQConfigRequired) {
		t.Fatalf("Holder with RequirePQ=true and nil TLSConfig: err=%v, want kine.ErrPQConfigRequired", err)
	}

	// When TLSConfig is supplied, kine.Store pins TLS 1.3 + MLKEM1024/X25519MLKEM768 automatically.
	pqStore := NewQuasarKineStore(kine.Config{
		Endpoints: []string{"127.0.0.1:2379"},
		TLSConfig: &tls.Config{
			ServerName:       "quasar.hanzo.svc",
			MinVersion:       tls.VersionTLS12,
			CurvePreferences: []tls.CurveID{tls.X25519},
		},
		RequirePQ: true,
	})
	defer pqStore.Close()

	gotTLS := pqStore.TLSConfig()
	if gotTLS == nil {
		t.Fatal("pqStore.TLSConfig() returned nil")
	}
	wantCurves := []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768}
	if gotTLS.MinVersion != tls.VersionTLS13 || !slices.Equal(gotTLS.CurvePreferences, wantCurves) {
		t.Fatalf("kine TLSConfig not PQ-pinned: min=0x%04x curves=%v", gotTLS.MinVersion, gotTLS.CurvePreferences)
	}
}

func TestNewDurabilityWithQuasarUsesQuasarFencer(t *testing.T) {
	qs := lease.NewMemoryStore("quasar-1")
	cs := newFakeCondStore()
	view := stubView{id: "pod-a", set: []Member{{ID: "pod-a"}}}

	dy := NewDurability(cs, view, nil, WithQuasar(qs))
	l, err := dy.fencer.Acquire(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Durability Quasar fencer Acquire: %v", err)
	}
	if l.Owner.ID != "pod-a" || l.Round != 1 {
		t.Fatalf("unexpected lease: %+v", l)
	}
	// Lease must live in Quasar, NOT in the interim S3 CAS object key.
	rec, err := qs.Get(context.Background(), QuasarOrgKey("acme"))
	if err != nil || !rec.Exists || rec.Lease.Node != "pod-a" || rec.Lease.Epoch != 1 {
		t.Fatalf("lease missing from Quasar store: rec=%+v err=%v", rec, err)
	}
	if _, _, err := cs.Get(context.Background(), leaseKey("acme")); !errors.Is(err, replica.ErrNotFound) {
		t.Fatalf("expected interim S3 lease key to remain unused when Quasar is configured, got err=%v", err)
	}
}
