// Copyright 2025 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package research

// durable_record_test.go is the H1 regression proof: the in-process Record() client
// (experiments A/B evidence) must ship its write fenced before returning, exactly
// like the HTTP ingest path, so a takeover keeps it and a non-owner fails closed.
// It runs a durable research OrgStore over an in-process CAS (no live S3) and
// opens through cek, so it also exercises the cross-pod restore: the successor's
// file is keyed from the SAME process master and the SAME namespace, so it opens
// with nothing carried beside it.

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/tenure"
	sqlitedrv "hanzo.ai/sqlite"
	"hanzo.ai/vfs/replica"
	luxlog "lux.network/log"
)

// shipSeal mirrors what the composition root wires (build.go: NewDurability with
// WithSeal(sqlitedrv.Checkpoint)). Without it the ship reads the real path on a
// backend that has not written it yet: the pure-Go envelope keeps the plaintext on
// tmpfs and only re-encrypts to the real file on Checkpoint or Close, so a snapshot
// taken without this ships stale ciphertext — or, on a store that has never been
// closed, no file at all. sqlitedrv.Checkpoint is a no-op on the write-time-
// encrypting backends, so this is correct on every build.
func shipSeal() tenure.DurabilityOption {
	return tenure.WithSeal(sqlitedrv.Checkpoint)
}

// memCAS is an in-process replica.ConditionalStore: one atomic (data, generation)
// slot per key, a single mutex making PutIfVersion's compare-and-set indivisible —
// the server-side CAS a real S3 gateway provides. Two "pods" share ONE.
type memCAS struct {
	mu   sync.Mutex
	objs map[string]memObj
}

type memObj struct {
	data []byte
	ver  int
}

func newMemCAS() *memCAS { return &memCAS{objs: map[string]memObj{}} }

func (m *memCAS) Get(_ context.Context, key string) ([]byte, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objs[key]
	if !ok {
		return nil, "", replica.ErrNotFound
	}
	return append([]byte(nil), o.data...), strconv.Itoa(o.ver), nil
}

func (m *memCAS) PutIfVersion(_ context.Context, key string, data []byte, expect string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objs[key]
	cur := ""
	if ok {
		cur = strconv.Itoa(o.ver)
	}
	if cur != expect {
		return "", fmt.Errorf("%w: have %q want %q", replica.ErrConflict, cur, expect)
	}
	m.objs[key] = memObj{data: append([]byte(nil), data...), ver: o.ver + 1}
	return strconv.Itoa(o.ver + 1), nil
}

// soleMembership names id as the only writer-eligible member, so id is the HRW owner
// of every org — a pod that believes it is the sole replica (the rolling-handoff model
// handoff_test.go uses).
func soleMembership(t *testing.T, id string) *tenure.Membership {
	t.Helper()
	m := tenure.NewMembership(id, tenure.StaticSource(tenure.Member{ID: id, Addr: id}), time.Second)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("membership start: %v", err)
	}
	t.Cleanup(m.Stop)
	return m
}

// TestRecordShipsSoTakeoverKeepsIt: Record() on the owner ingests AND ships; a fresh
// successor that takes over hydrates the shipped snapshot and SEES the row. Before the
// fix (ingest with no Sync) the row was never shipped, so the successor saw zero rows
// — the lost acked write H1 names.
func TestRecordShipsSoTakeoverKeepsIt(t *testing.T) {
	ctx := context.Background()
	cas := newMemCAS()
	const orgID = "acme"

	ownerDur := tenure.NewDurability(cas, soleMembership(t, "pod-owner"), nil, shipSeal())
	ownerStore := cloud.NewOrgStore(cloud.Base{DataDir: t.TempDir(), Durable: ownerDur}, "research", openStore)
	t.Cleanup(func() { _ = ownerStore.CloseAll() })
	mountedStores = ownerStore
	t.Cleanup(func() { mountedStores = nil })

	rows := []Experiment{{ID: "exp-1:A", Kind: "ab", Subject: "variant-a", Value: 0.42, N: 100}}
	if err := Record(ctx, orgID, "p1", rows); err != nil {
		t.Fatalf("Record on the owner must ship and succeed: %v", err)
	}

	// Successor pod (fresh data dir) takes over: For() hydrates the shipped snapshot
	// into a nested orgs/<slug>/ dir that did not exist, then opens it under the key
	// cek derives from the SAME master and the SAME namespace, and reads the evidence
	// back. A logger surfaces a degraded hydrate as a test failure rather than a
	// silent empty store.
	succDur := tenure.NewDurability(cas, soleMembership(t, "pod-successor"), nil, shipSeal())
	succStore := cloud.NewOrgStore(cloud.Base{DataDir: t.TempDir(), Durable: succDur, Log: luxlog.New("succ")}, "research", openStore)
	t.Cleanup(func() { _ = succStore.CloseAll() })
	st, err := succStore.For(principal.MustOrgNamespace(orgID, ""))
	if err != nil {
		t.Fatalf("successor For: %v", err)
	}
	got, err := st.listExperiments(ctx, "p1", "ab")
	if err != nil {
		t.Fatalf("successor list: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("takeover LOST the Record write — Record must ship (Sync) before returning")
	}
}

// TestDurableForDedupsConcurrentOpens (M1): concurrent For() for the SAME org resolve
// to ONE opened store — the in-flight dedup runs the object-store hydrate + cek open
// exactly once and with the store-wide lock released, never double-opening a file cek
// cannot open twice.
func TestDurableForDedupsConcurrentOpens(t *testing.T) {
	cas := newMemCAS()
	dur := tenure.NewDurability(cas, soleMembership(t, "pod-a"), nil, shipSeal())
	stores := cloud.NewOrgStore(cloud.Base{DataDir: t.TempDir(), Durable: dur}, "research", openStore)
	t.Cleanup(func() { _ = stores.CloseAll() })

	const n = 8
	got := make([]*store, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(i int) { defer wg.Done(); got[i], errs[i] = stores.For(principal.MustOrgNamespace("acme", "")) }(i)
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("concurrent For[%d]: %v", i, errs[i])
		}
		if got[i] != got[0] {
			t.Fatal("concurrent For opened the org store more than once — in-flight dedup failed")
		}
	}
}

// TestRecordOnNonOwnerFailsClosed: on a pod that is NOT the org's elected writer,
// Record must ERROR (not-acked), never silently persist a stale divergent local copy.
func TestRecordOnNonOwnerFailsClosed(t *testing.T) {
	ctx := context.Background()
	cas := newMemCAS()
	const orgID = "acme"

	set := []tenure.Member{{ID: "pod-a"}, {ID: "pod-b"}}
	owner, _ := tenure.Owner(orgID, set)
	self := "pod-a"
	if self == owner.ID {
		self = "pod-b"
	}
	m := tenure.NewMembership(self, tenure.StaticSource(set...), time.Second)
	if err := m.Start(ctx); err != nil {
		t.Fatalf("membership start: %v", err)
	}
	t.Cleanup(m.Stop)

	store := cloud.NewOrgStore(cloud.Base{DataDir: t.TempDir(), Durable: tenure.NewDurability(cas, m, nil)}, "research", openStore)
	t.Cleanup(func() { _ = store.CloseAll() })
	mountedStores = store
	t.Cleanup(func() { mountedStores = nil })

	rows := []Experiment{{ID: "exp-x:A", Kind: "ab", Subject: "v"}}
	if err := Record(ctx, orgID, "p1", rows); err == nil {
		t.Fatal("Record on a non-owner must fail closed (not-acked), not silently persist a stale local write")
	}
}
