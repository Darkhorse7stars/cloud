// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package tenure

import (
	"context"
	"errors"
	"fmt"
	"time"

	"hanzo.ai/ha"
	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
	"hanzo.ai/vfs/replica"
)

// QuasarOrgKeyPrefix is the canonical Quasar consensus namespace for cloud
// per-org writer leases, unifying cloud onto the same Quasar consensus plane
// used by sql, kv, s3, and datastore (/hanzo/ha/<svc>/...).
const QuasarOrgKeyPrefix = "/hanzo/ha/cloud/org/"

const defaultQuasarLeaseTTL = 15 * time.Second

// ErrInvalidQuasarConfig is returned fail-closed when QuasarFencer is invoked
// without a valid QuasarLeaseStore, membership view, or org ID.
var ErrInvalidQuasarConfig = errors.New("org: invalid quasar fencer configuration")

// QuasarLeaseStore abstracts the linearizable Quasar/Kine CAS lease backend.
// Satisfied directly by *hanzo.ai/ha/kine.Store (with PQ TLS via kine.PQTLSConfig
// and fail-closed RequirePQ), *lease.QuorumStore, and *lease.MemoryStore.
type QuasarLeaseStore interface {
	Get(ctx context.Context, key string) (lease.Record, error)
	Create(ctx context.Context, key string, next lease.WriterLease) (bool, lease.Record, error)
	CompareAndSwap(ctx context.Context, key string, expectedModRev int64, next lease.WriterLease) (bool, lease.Record, error)
}

// NewQuasarKineStore constructs a Quasar/Kine lease store backed by
// hanzo.ai/ha/kine.Store. Whenever cfg.TLSConfig is non-nil, kine pins TLS 1.3
// + X25519MLKEM768 via kine.PQTLSConfig; when cfg.RequirePQ is true and
// cfg.TLSConfig is nil (without a custom Dial), operations fail closed with
// kine.ErrPQConfigRequired.
func NewQuasarKineStore(cfg kine.Config) *kine.Store {
	return kine.NewStore(cfg)
}

// QuasarOrgKey returns the canonical Quasar consensus key for orgID.
func QuasarOrgKey(orgID string) string {
	return QuasarOrgKeyPrefix + orgID
}

// QuasarFencerOption configures a QuasarFencer.
type QuasarFencerOption func(*QuasarFencer)

// WithQuasarLeaseTTL sets the TTL stamped onto acquired and renewed leases.
func WithQuasarLeaseTTL(ttl time.Duration) QuasarFencerOption {
	return func(f *QuasarFencer) {
		if ttl > 0 {
			f.ttl = ttl
		}
	}
}

// WithQuasarClock overrides the clock used for UpdatedAt/ExpiresAt timestamps.
func WithQuasarClock(now func() time.Time) QuasarFencerOption {
	return func(f *QuasarFencer) {
		if now != nil {
			f.now = now
		}
	}
}

// QuasarFencer implements ha.Leases over the unified Quasar consensus plane
// (/hanzo/ha/cloud/org/<orgID>), replacing the interim S3 CAS lease register
// with zero breaking changes at call sites.
//
// Invariants:
//   - Fails CLOSED when membership is empty (ErrNoMembership) or this replica
//     is not the HRW-elected owner (ErrNotOwner).
//   - Fails CLOSED on any Quasar/Kine read/CAS error (including quorum loss or
//     missing PQ TLS when RequirePQ=true) or corrupt lease record.
//   - Monotonic epoch: first claim starts at epoch 1; stable-owner renewal
//     preserves the epoch while refreshing ExpiresAt via ModRevision CAS;
//     ownership handoff strictly increments epoch to recorded+1.
type QuasarFencer struct {
	store QuasarLeaseStore
	view  ownerView
	ttl   time.Duration
	now   func() time.Time
}

// NewQuasarFencer constructs a QuasarFencer over store and the live membership view.
func NewQuasarFencer(store QuasarLeaseStore, view ownerView, opts ...QuasarFencerOption) *QuasarFencer {
	f := &QuasarFencer{
		store: store,
		view:  view,
		ttl:   defaultQuasarLeaseTTL,
		now:   time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	return f
}

// Self returns this replica's stable identifier from the membership view.
func (f *QuasarFencer) Self() string {
	if f.view == nil {
		return ""
	}
	return f.view.Self()
}

// ElectsSelf reports whether this replica is the HRW-elected writer for orgID
// under the current live membership, fail-closed on empty membership or nil view.
func (f *QuasarFencer) ElectsSelf(orgID string) bool {
	if f.view == nil || orgID == "" {
		return false
	}
	members := f.view.Members()
	return len(members) > 0 && IsOwner(orgID, f.view.Self(), members)
}

// Gone reports whether the live set held id and has dropped it.
func (f *QuasarFencer) Gone(id string) bool {
	if f.view == nil {
		return false
	}
	g, ok := f.view.(interface{ Gone(string) bool })
	return ok && g.Gone(id)
}

// Holder returns the replica and monotonic round currently recorded in Quasar for
// orgID, or ("", 0, nil) when no lease exists yet.
func (f *QuasarFencer) Holder(ctx context.Context, orgID string) (string, ha.Round, error) {
	if f.store == nil || orgID == "" {
		return "", 0, ErrInvalidQuasarConfig
	}
	rec, err := f.store.Get(ctx, QuasarOrgKey(orgID))
	if err != nil {
		return "", 0, fmt.Errorf("org: read quasar lease %s: %w", orgID, err)
	}
	if !rec.Exists {
		return "", 0, nil
	}
	if rec.Lease.Epoch == 0 || rec.Lease.Node == "" {
		return "", 0, fmt.Errorf("org: corrupt quasar lease record for %s", orgID)
	}
	return rec.Lease.Node, ha.Round(rec.Lease.Epoch), nil
}

// Acquire implements ha.Leases. It fails closed unless this replica is the
// HRW-elected owner over a non-empty membership, then acquires (strictly
// advancing the epoch on takeover) or renews (preserving the epoch) the org's
// Quasar lease under /hanzo/ha/cloud/org/<orgID>.
func (f *QuasarFencer) Acquire(ctx context.Context, orgID string) (ha.Lease, error) {
	if f.store == nil || f.view == nil || orgID == "" {
		return ha.Lease{}, fmt.Errorf("%w: org=%s", ErrInvalidQuasarConfig, orgID)
	}
	members := f.view.Members()
	if len(members) == 0 {
		return ha.Lease{}, fmt.Errorf("%w: org=%s", ErrNoMembership, orgID)
	}
	self := f.view.Self()
	if self == "" || !IsOwner(orgID, self, members) {
		owner, _ := Owner(orgID, members)
		return ha.Lease{}, fmt.Errorf("%w: org=%s owner=%s self=%s", ErrNotOwner, orgID, owner.ID, self)
	}
	selfAddr := memberAddr(self, members)
	return f.claim(ctx, orgID, self, selfAddr)
}

func memberAddr(id string, members []Member) string {
	for _, m := range members {
		if m.ID == id && m.Addr != "" {
			return m.Addr
		}
	}
	return id
}

func (f *QuasarFencer) claim(ctx context.Context, orgID, self, selfAddr string) (ha.Lease, error) {
	key := QuasarOrgKey(orgID)
	ttlSec := int(f.ttl.Seconds())
	if ttlSec <= 0 {
		ttlSec = 1
	}

	var lastErr error
	for range maxLeaseAttempts {
		rec, err := f.store.Get(ctx, key)
		if err != nil {
			return ha.Lease{}, fmt.Errorf("org: read quasar lease %s: %w", orgID, err)
		}
		now := f.now().UTC()
		if !rec.Exists {
			next := lease.WriterLease{
				Key:       key,
				Node:      self,
				Addr:      selfAddr,
				Epoch:     1,
				TTLSec:    ttlSec,
				UpdatedAt: now,
				ExpiresAt: now.Add(f.ttl),
			}
			ok, _, err := f.store.Create(ctx, key, next)
			if err != nil {
				return ha.Lease{}, fmt.Errorf("org: create quasar lease %s: %w", orgID, err)
			}
			if ok {
				return ha.Lease{
					Key:   orgID,
					Owner: Member{ID: self, Addr: selfAddr},
					Round: ha.Round(next.Epoch),
				}, nil
			}
			lastErr = replica.ErrConflict
			continue
		}

		if rec.Lease.Epoch == 0 || rec.Lease.Node == "" {
			return ha.Lease{}, fmt.Errorf("org: corrupt quasar lease record for %s", orgID)
		}

		nextEpoch := rec.Lease.Epoch
		if rec.Lease.Node != self {
			nextEpoch = rec.Lease.Epoch + 1
		}
		next := lease.WriterLease{
			Key:       key,
			Node:      self,
			Addr:      selfAddr,
			Epoch:     nextEpoch,
			TTLSec:    ttlSec,
			UpdatedAt: now,
			ExpiresAt: now.Add(f.ttl),
		}
		ok, _, err := f.store.CompareAndSwap(ctx, key, rec.ModRev, next)
		if err != nil {
			return ha.Lease{}, fmt.Errorf("org: cas quasar lease %s: %w", orgID, err)
		}
		if ok {
			return ha.Lease{
				Key:   orgID,
				Owner: Member{ID: self, Addr: selfAddr},
				Round: ha.Round(next.Epoch),
			}, nil
		}
		lastErr = replica.ErrConflict
	}
	if lastErr == nil {
		lastErr = replica.ErrConflict
	}
	return ha.Lease{}, fmt.Errorf("org: claim quasar lease %s exhausted %d attempts: %w", orgID, maxLeaseAttempts, lastErr)
}

var (
	_ QuasarLeaseStore = (*kine.Store)(nil)
	_ QuasarLeaseStore = (lease.Store)(nil)
	_ ha.Leases        = (*QuasarFencer)(nil)
	_ tenureFencer     = (*QuasarFencer)(nil)
	_ tenureFencer     = (*CASFencer)(nil)
)
