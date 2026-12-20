package compute

// reservations.go — atomic, timeboxed, multi-node exclusive fleet machine leases
// (/v1/compute/fleet/reservations, aliased flat at /v1/fleet/reservations).
//
// A reservation holds a device, by the id the device registry issued it and by nothing
// its owner typed: a name is display, two machines may carry one, and a lease that went
// by a name would hold every machine that does. Only the device's owner, or an org admin
// for the org's own fleet, may hold it.
//
// Invalid states are unrepresentable at construction: TargetSet is a canonically
// sorted, unique, non-empty slice of device ids (1..16); LeaseDuration
// is bounded to [60s, 3600s]; LeaseStatus is a closed enum (active|released|expired).
// Multi-node acquisition runs inside a single serialized SQL transaction
// (dialect.BeginWrite: SQLite single-writer or PostgreSQL pg_advisory_xact_lock),
// making deadlock across nodes and across replicas impossible.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	// DefaultLeaseDuration is the default reservation window (15 minutes).
	DefaultLeaseDuration = 15 * time.Minute
	// MinLeaseDuration is the shortest allowed reservation window (60 seconds).
	MinLeaseDuration = 60 * time.Second
	// MaxLeaseDuration is the hard upper cap on any reservation window (1 hour).
	MaxLeaseDuration = time.Hour
	// MaxReservationTargets bounds how many machines one reservation may lock.
	MaxReservationTargets = 16
	maxReservationReason  = 256
)

// LeaseStatus is the closed lifecycle state of a fleet machine reservation.
type LeaseStatus string

const (
	LeaseActive   LeaseStatus = "active"
	LeaseReleased LeaseStatus = "released"
	LeaseExpired  LeaseStatus = "expired"
)

// TargetSet is a validated, deduplicated, canonically sorted non-empty set of
// device ids (1..16). Canonical ordering eliminates lock-order
// inversion and makes multi-node deadlocks impossible by construction.
type TargetSet struct {
	nodes []string
}

func parseTargetSet(raw []string) (TargetSet, error) {
	if len(raw) == 0 {
		return TargetSet{}, zip.ErrBadRequest("targets must contain at least 1 machine")
	}
	seen := make(map[string]struct{}, len(raw))
	nodes := make([]string, 0, len(raw))
	for _, entry := range raw {
		norm, err := jobTarget(entry)
		if err != nil || norm == "" {
			return TargetSet{}, zip.ErrBadRequest(fmt.Sprintf("invalid reservation target %q: a machine is reserved by its device id (dev_…)", entry))
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		nodes = append(nodes, norm)
	}
	if len(nodes) == 0 {
		return TargetSet{}, zip.ErrBadRequest("targets must contain at least 1 valid machine")
	}
	if len(nodes) > MaxReservationTargets {
		return TargetSet{}, zip.ErrBadRequest(fmt.Sprintf("targets exceeds maximum of %d machines", MaxReservationTargets))
	}
	slices.Sort(nodes)
	return TargetSet{nodes: nodes}, nil
}

// Nodes returns a defensive copy of the canonically sorted node names.
func (t TargetSet) Nodes() []string { return slices.Clone(t.nodes) }

// Contains reports whether device id node is in t.
func (t TargetSet) Contains(node string) bool {
	_, ok := slices.BinarySearch(t.nodes, node)
	return ok
}

// Overlaps returns the sorted intersection of t and other.
func (t TargetSet) Overlaps(other TargetSet) []string {
	var hit []string
	for _, n := range t.nodes {
		if other.Contains(n) {
			hit = append(hit, n)
		}
	}
	return hit
}

// LeaseDuration is a validated reservation duration bounded to [60s, 3600s].
type LeaseDuration struct {
	d time.Duration
}

func parseLeaseDuration(seconds int) (LeaseDuration, error) {
	if seconds == 0 {
		return LeaseDuration{d: DefaultLeaseDuration}, nil
	}
	d := time.Duration(seconds) * time.Second
	if d < MinLeaseDuration || d > MaxLeaseDuration {
		return LeaseDuration{}, zip.ErrBadRequest(
			fmt.Sprintf("duration_seconds must be between %d and %d", int(MinLeaseDuration.Seconds()), int(MaxLeaseDuration.Seconds())),
		)
	}
	return LeaseDuration{d: d}, nil
}

// ReservationConflictError is the typed refusal returned when one or more requested
// targets are already held by an active exclusive reservation.
type ReservationConflictError struct {
	Blocking          []string
	Targets           []string
	EarliestAvailable time.Time
	RetryAfterSeconds int
}

func (e *ReservationConflictError) Error() string {
	return fmt.Sprintf("targets %s reserved by %s until %s",
		strings.Join(e.Targets, ", "),
		strings.Join(e.Blocking, ", "),
		e.EarliestAvailable.UTC().Format(time.RFC3339))
}

// HTTPError renders e as an RFC 9457 409 Conflict problem document carrying the
// blocking reservation IDs, conflicting targets, and next free slot.
func (e *ReservationConflictError) HTTPError() *zip.HTTPError {
	return (&zip.HTTPError{
		Status: http.StatusConflict,
		Code:   "target_reserved",
		Msg:    e.Error(),
	}).With(map[string]any{
		"blocking_reservation_ids": e.Blocking,
		"conflicting_targets":      e.Targets,
		"earliest_available_at":    e.EarliestAvailable.UTC().Format(time.RFC3339),
		"retry_after_seconds":      e.RetryAfterSeconds,
	})
}

// ── Wire types (every field described for zipdoc / OpenAPI / MCP) ─────────────

// createReservationIn is the request body for acquiring a multi-node fleet lease.
type createReservationIn struct {
	// Targets lists 1 to 16 device ids to lock atomically (sorted canonically): the ids the device registry issued, never what the machines are called. The caller owns each, or is an admin of the org whose fleet it is.
	Targets []string `json:"targets" validate:"required"`
	// DurationSeconds bounds the lease window in seconds (default 900, min 60, max 3600).
	DurationSeconds int `json:"duration_seconds,omitempty"`
	// Exclusive requests exclusive machine access when true (default true).
	Exclusive *bool `json:"exclusive,omitempty"`
	// Reason is an optional human-readable note explaining why the machines are reserved.
	Reason string `json:"reason,omitempty"`
	// IdempotencyKey makes duplicate acquire requests by the same caller return the existing active lease instead of 409.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// FleetReservation is one timeboxed reservation lease over 1 to 16 fleet machines.
type FleetReservation struct {
	// ID is the unique reservation identifier (res-...).
	ID string `json:"id"`
	// Org is the owning IAM organization slug.
	Org string `json:"org"`
	// Holder is the authenticated IAM caller (email or user id) holding this lease.
	Holder string `json:"holder"`
	// Targets is the canonically sorted unique list of reserved device ids.
	Targets []string `json:"targets"`
	// Exclusive is true when this lease blocks contending exclusive leases and unheld jobs on these targets.
	Exclusive bool `json:"exclusive"`
	// Reason is the optional caller-supplied purpose for the reservation.
	Reason string `json:"reason,omitempty"`
	// CreatedAt is the RFC3339 UTC timestamp when the lease was created.
	CreatedAt string `json:"created_at"`
	// ExpiresAt is the RFC3339 UTC timestamp when the lease automatically expires.
	ExpiresAt string `json:"expires_at"`
	// ReleasedAt is the RFC3339 UTC timestamp when the lease was released early, omitted otherwise.
	ReleasedAt string `json:"released_at,omitempty"`
	// Status is the current lifecycle state of the lease: active, released, or expired.
	Status LeaseStatus `json:"status"`
}

// listReservationsIn filters the org's fleet machine reservations.
type listReservationsIn struct {
	// IncludeExpired includes released and expired reservations alongside active ones when true.
	IncludeExpired bool `json:"include_expired,omitempty"`
	// Target narrows results and availability to one device id.
	Target string `json:"target,omitempty"`
}

// TargetAvailability summarizes whether one fleet machine is free now or when its
// current exclusive reservation expires.
type TargetAvailability struct {
	// Target is the device id.
	Target string `json:"target"`
	// AvailableNow is true when no active exclusive reservation currently holds this machine.
	AvailableNow bool `json:"available_now"`
	// NextFreeAt is the RFC3339 UTC timestamp when the active exclusive lease expires; omitted when available now.
	NextFreeAt string `json:"next_free_at,omitempty"`
	// BlockingReservationID is the active exclusive reservation holding this machine; omitted when available now.
	BlockingReservationID string `json:"blocking_reservation_id,omitempty"`
}

// reservationList is the response returned when listing fleet machine reservations.
type reservationList struct {
	// Reservations lists matching fleet leases ordered newest-first.
	Reservations []FleetReservation `json:"reservations"`
	// Availability reports per-target availability computed from active exclusive leases.
	Availability []TargetAvailability `json:"availability"`
	// Total is the number of reservations returned.
	Total int `json:"total"`
}

// reservationRef addresses one fleet machine reservation by its path id.
type reservationRef struct {
	// ID is the reservation identifier bound from the URL path.
	ID string `json:"id"`
}

// ── SQLite + PostgreSQL reservation store (shared dialect via cloud.OrgStore) ─

type reservationRow struct {
	id             string
	org            string
	holderUser     string
	holderLabel    string
	targets        TargetSet
	exclusive      bool
	reason         string
	idempotencyKey string
	status         LeaseStatus
	createdAt      time.Time
	expiresAt      time.Time
	releasedAt     time.Time
}

func (r reservationRow) effectiveStatus(now time.Time) LeaseStatus {
	if r.status == LeaseActive && !now.Before(r.expiresAt) {
		return LeaseExpired
	}
	return r.status
}

func (r reservationRow) wire(now time.Time) FleetReservation {
	out := FleetReservation{
		ID:        r.id,
		Org:       r.org,
		Holder:    r.holderLabel,
		Targets:   r.targets.Nodes(),
		Exclusive: r.exclusive,
		Reason:    r.reason,
		CreatedAt: r.createdAt.UTC().Format(time.RFC3339),
		ExpiresAt: r.expiresAt.UTC().Format(time.RFC3339),
		Status:    r.effectiveStatus(now),
	}
	if !r.releasedAt.IsZero() {
		out.ReleasedAt = r.releasedAt.UTC().Format(time.RFC3339)
	}
	return out
}

type reservationStore struct {
	db *sql.DB
}

func openReservationStore(db *sql.DB) (*reservationStore, error) {
	s := &reservationStore{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *reservationStore) Close() error { return s.db.Close() }

func (s *reservationStore) migrate() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS fleet_reservation (
  id              TEXT PRIMARY KEY,
  org             TEXT NOT NULL,
  holder_user     TEXT NOT NULL,
  holder_label    TEXT NOT NULL,
  targets_json    TEXT NOT NULL,
  exclusive       INTEGER NOT NULL DEFAULT 1,
  reason          TEXT NOT NULL DEFAULT '',
  idempotency_key TEXT NOT NULL DEFAULT '',
  status          TEXT NOT NULL DEFAULT 'active',
  created_at      BIGINT NOT NULL,
  expires_at      BIGINT NOT NULL,
  released_at     BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS ix_fleet_reservation_active
  ON fleet_reservation (status, expires_at);
CREATE INDEX IF NOT EXISTS ix_fleet_reservation_idem
  ON fleet_reservation (holder_user, idempotency_key);`
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return dialect.Of(s.db).Migrate(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ddl)
		return err
	})
}

type acquireReq struct {
	org            string
	holderUser     string
	holderLabel    string
	targets        TargetSet
	duration       LeaseDuration
	exclusive      bool
	reason         string
	idempotencyKey string
	now            time.Time
}

func (s *reservationStore) acquire(ctx context.Context, req acquireReq) (FleetReservation, error) {
	if err := dialect.Text(req.org, req.holderUser, req.holderLabel, req.reason, req.idempotencyKey); err != nil {
		return FleetReservation{}, zip.ErrBadRequest(err.Error())
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return FleetReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	nowNS := req.now.UTC().UnixNano()
	if _, err := tx.ExecContext(ctx,
		`UPDATE fleet_reservation SET status=$1 WHERE status=$2 AND expires_at<=$3`,
		string(LeaseExpired), string(LeaseActive), nowNS); err != nil {
		return FleetReservation{}, err
	}

	active, err := scanReservations(ctx, tx,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at
		 FROM fleet_reservation WHERE status=$1 AND expires_at>$2 ORDER BY created_at DESC`,
		string(LeaseActive), nowNS)
	if err != nil {
		return FleetReservation{}, err
	}

	if req.idempotencyKey != "" {
		for _, r := range active {
			if r.holderUser == req.holderUser && r.idempotencyKey == req.idempotencyKey {
				if slices.Equal(r.targets.nodes, req.targets.nodes) && r.exclusive == req.exclusive {
					if err := tx.Commit(); err != nil {
						return FleetReservation{}, err
					}
					return r.wire(req.now), nil
				}
				return FleetReservation{}, zip.ErrConflict("idempotency_key already bound to a different active reservation")
			}
		}
	}

	if conflict := findConflict(active, req.targets, req.exclusive, req.now); conflict != nil {
		return FleetReservation{}, conflict
	}

	id := mintReservationID()
	targetsJSON, err := json.Marshal(req.targets.Nodes())
	if err != nil {
		return FleetReservation{}, err
	}
	expiresAt := req.now.UTC().Add(req.duration.d)
	excl := 0
	if req.exclusive {
		excl = 1
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO fleet_reservation (id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,0)`,
		id, req.org, req.holderUser, req.holderLabel, string(targetsJSON), excl,
		req.reason, req.idempotencyKey, string(LeaseActive), nowNS, expiresAt.UnixNano()); err != nil {
		return FleetReservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetReservation{}, err
	}
	return reservationRow{
		id:          id,
		org:         req.org,
		holderUser:  req.holderUser,
		holderLabel: req.holderLabel,
		targets:     req.targets,
		exclusive:   req.exclusive,
		reason:      req.reason,
		status:      LeaseActive,
		createdAt:   req.now.UTC(),
		expiresAt:   expiresAt,
	}.wire(req.now), nil
}

func (s *reservationStore) list(ctx context.Context, now time.Time, target string, includeExpired bool) (reservationList, error) {
	rows, err := scanReservations(ctx, s.db,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at
		 FROM fleet_reservation ORDER BY created_at DESC`)
	if err != nil {
		return reservationList{}, err
	}

	out := make([]FleetReservation, 0, len(rows))
	blockingByTarget := map[string]reservationRow{}
	for _, r := range rows {
		st := r.effectiveStatus(now)
		if st == LeaseActive && r.exclusive {
			for _, n := range r.targets.nodes {
				if prev, ok := blockingByTarget[n]; !ok || r.expiresAt.After(prev.expiresAt) {
					blockingByTarget[n] = r
				}
			}
		}
		if target != "" && !r.targets.Contains(target) {
			continue
		}
		if !includeExpired && st != LeaseActive {
			continue
		}
		out = append(out, r.wire(now))
	}

	avail := computeAvailability(blockingByTarget, target)
	return reservationList{
		Reservations: out,
		Availability: avail,
		Total:        len(out),
	}, nil
}

func (s *reservationStore) release(ctx context.Context, id, callerUser string, isSuper bool, now time.Time) (FleetReservation, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return FleetReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := scanReservations(ctx, tx,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at
		 FROM fleet_reservation WHERE id=$1`, id)
	if err != nil {
		return FleetReservation{}, err
	}
	if len(rows) == 0 {
		return FleetReservation{}, zip.ErrNotFound("reservation not found")
	}
	r := rows[0]
	if r.holderUser != callerUser && !isSuper {
		return FleetReservation{}, zip.ErrForbidden("only the reservation holder or a SuperAdmin may release this reservation")
	}

	switch r.effectiveStatus(now) {
	case LeaseReleased:
		if err := tx.Commit(); err != nil {
			return FleetReservation{}, err
		}
		return r.wire(now), nil
	case LeaseExpired:
		if r.status == LeaseActive {
			if _, err := tx.ExecContext(ctx,
				`UPDATE fleet_reservation SET status=$1 WHERE id=$2`, string(LeaseExpired), id); err != nil {
				return FleetReservation{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return FleetReservation{}, err
		}
		r.status = LeaseExpired
		return r.wire(now), nil
	default:
		nowUTC := now.UTC()
		if _, err := tx.ExecContext(ctx,
			`UPDATE fleet_reservation SET status=$1, released_at=$2 WHERE id=$3`,
			string(LeaseReleased), nowUTC.UnixNano(), id); err != nil {
			return FleetReservation{}, err
		}
		if err := tx.Commit(); err != nil {
			return FleetReservation{}, err
		}
		r.status = LeaseReleased
		r.releasedAt = nowUTC
		return r.wire(now), nil
	}
}

func (s *reservationStore) checkJobAdmission(ctx context.Context, target, reservationID, callerUser string, isSuper, whenIdleOnly bool, now time.Time) error {
	nowNS := now.UTC().UnixNano()
	active, err := scanReservations(ctx, s.db,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at
		 FROM fleet_reservation WHERE status=$1 AND exclusive=1 AND expires_at>$2 ORDER BY expires_at ASC`,
		string(LeaseActive), nowNS)
	if err != nil {
		return err
	}
	if len(active) == 0 {
		return nil
	}

	if target != "" {
		want := TargetSet{nodes: []string{target}}
		var blockers []reservationRow
		for _, r := range active {
			if !r.targets.Contains(target) {
				continue
			}
			if reservationID != "" && r.id == reservationID && (r.holderUser == callerUser || isSuper) {
				return nil
			}
			blockers = append(blockers, r)
		}
		if len(blockers) > 0 {
			return findConflict(blockers, want, true, now)
		}
		return nil
	}

	if !whenIdleOnly {
		return nil
	}
	var allTargets []string
	var blockers []reservationRow
	for _, r := range active {
		if reservationID != "" && r.id == reservationID && (r.holderUser == callerUser || isSuper) {
			continue
		}
		blockers = append(blockers, r)
		allTargets = append(allTargets, r.targets.nodes...)
	}
	if len(blockers) == 0 {
		return nil
	}
	slices.Sort(allTargets)
	allTargets = slices.Compact(allTargets)
	return findConflict(blockers, TargetSet{nodes: allTargets}, true, now)
}

// ── Pure helpers ──────────────────────────────────────────────────────────────

func findConflict(active []reservationRow, want TargetSet, wantExclusive bool, now time.Time) *ReservationConflictError {
	var (
		blockingIDs []string
		hitTargets  []string
		earliest    time.Time
	)
	for _, r := range active {
		if r.effectiveStatus(now) != LeaseActive {
			continue
		}
		if !wantExclusive && !r.exclusive {
			continue
		}
		overlap := want.Overlaps(r.targets)
		if len(overlap) == 0 {
			continue
		}
		blockingIDs = append(blockingIDs, r.id)
		hitTargets = append(hitTargets, overlap...)
		if r.expiresAt.After(earliest) {
			earliest = r.expiresAt
		}
	}
	if len(blockingIDs) == 0 {
		return nil
	}
	slices.Sort(blockingIDs)
	blockingIDs = slices.Compact(blockingIDs)
	slices.Sort(hitTargets)
	hitTargets = slices.Compact(hitTargets)
	retry := max(int(math.Ceil(earliest.Sub(now).Seconds())), 1)
	return &ReservationConflictError{
		Blocking:          blockingIDs,
		Targets:           hitTargets,
		EarliestAvailable: earliest.UTC(),
		RetryAfterSeconds: retry,
	}
}

func computeAvailability(blockingByTarget map[string]reservationRow, filterTarget string) []TargetAvailability {
	targets := make([]string, 0, len(blockingByTarget)+1)
	if filterTarget != "" {
		targets = append(targets, filterTarget)
	} else {
		for t := range blockingByTarget {
			targets = append(targets, t)
		}
		slices.Sort(targets)
	}
	out := make([]TargetAvailability, 0, len(targets))
	for _, t := range targets {
		if r, busy := blockingByTarget[t]; busy {
			out = append(out, TargetAvailability{
				Target:                t,
				AvailableNow:          false,
				NextFreeAt:            r.expiresAt.UTC().Format(time.RFC3339),
				BlockingReservationID: r.id,
			})
		} else {
			out = append(out, TargetAvailability{
				Target:       t,
				AvailableNow: true,
			})
		}
	}
	return out
}

type sqlRowsQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func scanReservations(ctx context.Context, q sqlRowsQuerier, query string, args ...any) ([]reservationRow, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []reservationRow
	for rows.Next() {
		var (
			r                    reservationRow
			targetsJSON, st      string
			excl                 int
			createdNS, expiresNS int64
			releasedNS           int64
		)
		if err := rows.Scan(
			&r.id, &r.org, &r.holderUser, &r.holderLabel,
			&targetsJSON, &excl, &r.reason, &r.idempotencyKey,
			&st, &createdNS, &expiresNS, &releasedNS,
		); err != nil {
			return nil, err
		}
		var nodes []string
		if err := json.Unmarshal([]byte(targetsJSON), &nodes); err != nil {
			return nil, err
		}
		slices.Sort(nodes)
		r.targets = TargetSet{nodes: nodes}
		r.exclusive = excl != 0
		r.status = LeaseStatus(st)
		r.createdAt = time.Unix(0, createdNS).UTC()
		r.expiresAt = time.Unix(0, expiresNS).UTC()
		if releasedNS > 0 {
			r.releasedAt = time.Unix(0, releasedNS).UTC()
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func mintReservationID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "res-" + hex.EncodeToString(b[:])
}

func reservationHolder(c *zip.Ctx) (userID, label string) {
	userID = strings.TrimSpace(c.User())
	if email := strings.TrimSpace(c.UserEmail()); email != "" {
		return userID, email
	}
	return userID, userID
}

// ── Typed HTTP handlers ───────────────────────────────────────────────────────

// mayReserve says whether the caller may hold device d: it is the caller's own, or it is
// the org's fleet and the caller is a person who administers that org. A person's private
// machine is theirs alone, an org admin's included, as it is at the workflow gate.
func mayReserve(c *zip.Ctx, org, user string, d client.HostDevice) bool {
	switch {
	case user != "" && user == d.Owner:
		return true
	case d.Fleet:
		return principal.IsOrgAdmin(c) && !principal.IsApp(c) && principal.Owner(c) == org
	}
	return false
}

func (o ops) reservationsFor(org string) (*reservationStore, error) {
	if o.State.reservations == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "fleet reservation store not mounted")
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, err
	}
	return o.State.reservations.For(ns)
}

func (o ops) now() time.Time {
	if o.State.clock != nil {
		return o.State.clock().UTC()
	}
	return time.Now().UTC()
}

// createFleetReservation atomically acquires a timeboxed reservation across 1 to 16
// fleet machines in the caller's org, each named by its device id. The caller must own
// each machine, or be an admin of the org for a machine of the org's fleet; a machine
// of another person is refused 403 and an id the org does not hold 400.
//
// Targets are sorted canonically before lock acquisition inside a
// single serialized transaction, so contending multi-node requests (the same ids in
// either order) never deadlock: one receives 201 Created and the other receives
// 409 Conflict carrying blocking_reservation_ids, conflicting_targets,
// earliest_available_at, and retry_after_seconds. Expired leases auto-evict on access.
//
// Example: {"targets":["dev_0123456789abcdef0123456789abcdef"],"duration_seconds":900,"exclusive":true,"reason":"15m benchmark window"}
// Response: {"id":"res-a1b2c3d4e5f60708","org":"hanzo","holder":"z@hanzo.ai","targets":["dev_0123456789abcdef0123456789abcdef"],"exclusive":true,"reason":"15m benchmark window","created_at":"2026-12-19T09:00:00Z","expires_at":"2026-12-19T09:15:00Z","status":"active"}
func (o ops) createFleetReservation(ctx context.Context, in *createReservationIn) (*FleetReservation, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	targets, err := parseTargetSet(in.Targets)
	if err != nil {
		return nil, err
	}
	dur, err := parseLeaseDuration(in.DurationSeconds)
	if err != nil {
		return nil, err
	}
	exclusive := true
	if in.Exclusive != nil {
		exclusive = *in.Exclusive
	}
	reason := strings.TrimSpace(in.Reason)
	if len(reason) > maxReservationReason {
		return nil, zip.ErrBadRequest(fmt.Sprintf("reason exceeds %d bytes", maxReservationReason))
	}
	idem := strings.TrimSpace(in.IdempotencyKey)
	if idem == "" {
		idem = strings.TrimSpace(c.Header("Idempotency-Key"))
	}
	userID, label := reservationHolder(c)
	for _, id := range targets.nodes {
		d, err := deviceOf(ctx, org, id)
		if err != nil {
			return nil, err
		}
		if !mayReserve(c, org, userID, d) {
			return nil, zip.ErrForbidden("a machine is reserved by its owner, or by an admin of the org for the org's fleet: " + id)
		}
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	res, err := st.acquire(ctx, acquireReq{
		org:            org,
		holderUser:     userID,
		holderLabel:    label,
		targets:        targets,
		duration:       dur,
		exclusive:      exclusive,
		reason:         reason,
		idempotencyKey: idem,
		now:            o.now(),
	})
	if err != nil {
		var conflict *ReservationConflictError
		if errors.As(err, &conflict) {
			c.SetHeader("Retry-After", strconv.Itoa(conflict.RetryAfterSeconds))
			return nil, conflict.HTTPError()
		}
		return nil, err
	}
	return &res, nil
}

// listFleetReservations returns the caller org's active fleet machine reservations
// (or full history when include_expired=true) alongside computed per-target
// availability and next_free_at timestamps.
//
// Response: {"reservations":[{"id":"res-a1b2c3d4e5f60708","org":"hanzo","holder":"z@hanzo.ai","targets":["dev_0123456789abcdef0123456789abcdef"],"exclusive":true,"created_at":"2026-12-19T09:00:00Z","expires_at":"2026-12-19T09:15:00Z","status":"active"}],"availability":[{"target":"dev_0123456789abcdef0123456789abcdef","available_now":false,"next_free_at":"2026-12-19T09:15:00Z","blocking_reservation_id":"res-a1b2c3d4e5f60708"}],"total":1}
func (o ops) listFleetReservations(ctx context.Context, in *listReservationsIn) (*reservationList, error) {
	_, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	target := ""
	if raw := strings.TrimSpace(in.Target); raw != "" {
		var err error
		target, err = jobTarget(raw)
		if err != nil || target == "" {
			return nil, zip.ErrBadRequest(fmt.Sprintf("invalid reservation target %q", raw))
		}
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	list, err := st.list(ctx, o.now(), target, in.IncludeExpired)
	if err != nil {
		return nil, err
	}
	return &list, nil
}

// deleteFleetReservation immediately releases an active fleet machine reservation.
//
// Only the authenticated holder who acquired the reservation or a platform SuperAdmin
// may release it; other callers receive 403 Forbidden. Releasing an already-released
// or expired reservation is idempotent.
//
// Response: {"id":"res-a1b2c3d4e5f60708","org":"hanzo","holder":"z@hanzo.ai","targets":["dev_0123456789abcdef0123456789abcdef"],"exclusive":true,"created_at":"2026-12-19T09:00:00Z","expires_at":"2026-12-19T09:15:00Z","released_at":"2026-12-19T09:04:00Z","status":"released"}
func (o ops) deleteFleetReservation(ctx context.Context, in *reservationRef) (*FleetReservation, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("reservation id is required")
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	userID, _ := reservationHolder(c)
	res, err := st.release(ctx, id, userID, principal.Super(c), o.now())
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// fleetJobLeaseHints extracts optional reservation_id and when_idle_only hints from
// top-level jobSubmit fields with fallback to the job's JSON input object.
func fleetJobLeaseHints(in *jobSubmit, rawInput []byte) (reservationID string, whenIdleOnly bool) {
	reservationID = strings.TrimSpace(in.ReservationID)
	whenIdleOnly = in.WhenIdleOnly
	if reservationID != "" && whenIdleOnly {
		return reservationID, whenIdleOnly
	}
	var obj struct {
		ReservationID string `json:"reservation_id"`
		WhenIdleOnly  bool   `json:"when_idle_only"`
	}
	if json.Unmarshal(rawInput, &obj) == nil {
		if reservationID == "" {
			reservationID = strings.TrimSpace(obj.ReservationID)
		}
		if !whenIdleOnly && obj.WhenIdleOnly {
			whenIdleOnly = true
		}
	}
	return reservationID, whenIdleOnly
}

// ── Internal plane RPC (shared predicate for workflow enqueue & worker claim) ─

var mountedRes atomic.Pointer[cloud.OrgStore[*reservationStore]]

func exposeReservationCheck(stores *cloud.OrgStore[*reservationStore]) {
	mountedRes.Store(stores)
	cloud.Plane().Post("/compute/reservation-check", planeReservationCheck,
		zip.WithOperationID(client.ComputeReservationCheck),
		zip.WithSummary("Check whether a fleet machine is held under an active exclusive reservation"))
}

// planeReservationCheck answers whether a fleet machine (or shared lane under
// when_idle_only) is currently held by an active exclusive reservation in the
// caller's org. It uses the same checkJobAdmission predicate as submitFleetJob so
// job submission and worker claim never disagree.
func planeReservationCheck(ctx context.Context, in *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
	org := cloud.Who(ctx).Org
	if org == "" {
		return nil, zip.ErrForbidden("reservation-check: no org on the call")
	}
	stores := mountedRes.Load()
	if stores == nil {
		return &client.FleetReservationCheckOut{Reserved: false}, nil
	}
	target := ""
	if raw := strings.TrimSpace(in.Target); raw != "" {
		var err error
		if target, err = jobTarget(raw); err != nil {
			return nil, err
		}
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, err
	}
	st, err := stores.For(ns)
	if err != nil {
		return nil, err
	}
	err = st.checkJobAdmission(cloud.AsSystem(ctx, "background"), target, strings.TrimSpace(in.ReservationID),
		strings.TrimSpace(in.CallerUser), in.IsSuper, in.WhenIdleOnly, time.Now().UTC())
	if err == nil {
		return &client.FleetReservationCheckOut{Reserved: false}, nil
	}
	var conflict *ReservationConflictError
	if errors.As(err, &conflict) {
		return &client.FleetReservationCheckOut{
			Reserved:            true,
			BlockingIDs:         conflict.Blocking,
			Targets:             conflict.Targets,
			EarliestAvailableAt: conflict.EarliestAvailable.UTC().Format(time.RFC3339),
			RetryAfterSeconds:   conflict.RetryAfterSeconds,
		}, nil
	}
	return nil, err
}
