package device

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
)

// Store is one org's linked-source registry: a per-org SQLite file (HIP-0302),
// opened once by cloud.OrgStore. Two tables and no secret column: `sources`
// holds the device's PUBLIC key and what it reported about itself, and
// `source_providers` holds the state of each provider instance the source
// reaches. A provider login or key never reaches either.
//
// Every statement is predicated on `subject`, the validated principal: a person,
// or the org's application identity for a fleet device. The file is the org
// boundary and the subject is the owner boundary inside it. The only reads past
// the subject are a member's reads of what the org shares with them (ListOrg,
// GetOrg, GetTeamShared) and the ban (banned), a count of the org's revoked rows
// holding the key of the row that links, beats, reports usage, takes a lease or
// holds a session; there is no org-admin or SuperAdmin read.
//
// A method that takes an id answers errNotFound for one the registry never mints
// (minted), so no other text reaches a query.
type Store struct {
	db *sql.DB
	d  dialect.Dialect
}

var (
	errKind       = errors.New("source: kind cannot change after link")
	errKeyRevoked = errors.New("source: key revoked")
	errNotFound   = errors.New("source: not found")
	errRevoked    = errors.New("source: revoked")
	errCap        = errors.New("source: too many linked sources")
	errLinkRate   = errors.New("source: too many links this hour")
	errTooSoon    = errors.New("source: heartbeat too soon")
	errStale      = errors.New("source: heartbeat not newer than the last")
	// errFleetSession refuses a fleet subject anything that acts for a person.
	errFleetSession = errors.New("source: a fleet device holds no session")
)

// notOwned reports that err from Owns is the registry's answer "not this
// subject's live device", rather than a fault reaching the registry.
func notOwned(err error) bool {
	return errors.Is(err, errNotFound) || errors.Is(err, errRevoked) ||
		errors.Is(err, errKeyRevoked) || errors.Is(err, errFleetSession)
}

const (
	// maxActive is the cap on a person's non-revoked devices.
	maxActive = 25
	// maxLinksPerHour bounds new links per person; relinking the same install is
	// not a new link.
	maxLinksPerHour = 10
	// maxFleet and maxFleetLinksPerHour are the same two bounds for the org's
	// application identity, whose one subject holds every node of the fleet.
	maxFleet             = 1024
	maxFleetLinksPerHour = 128
	// minBeat is the least gap between two heartbeats of one source.
	minBeat = 10 * time.Second
)

// fleetRow is the SQL predicate for a row the org's application identity owns: its
// subject carries the `app:` mark (fleet).
const fleetRow = `substr(subject, 1, 4) = 'app:'`

// minted reports that id is one of prefixes, an underscore and 32 lowercase hex
// digits: the shape mint.ID makes.
func minted(id string, prefixes ...string) bool {
	p, h, ok := strings.Cut(id, "_")
	return ok && slices.Contains(prefixes, p) && len(h) == 32 && strings.Trim(h, "0123456789abcdef") == ""
}

// deviceID reports that id names a device: `dev_`, or `src_` for one linked before
// /v1/devices, then 32 lowercase hex digits.
func deviceID(id string) bool { return minted(id, "dev", "src") }

// banned is errKeyRevoked when key may not act for subject in this org: a revoked
// row holds it under subject itself, or under any subject once a signed heartbeat
// proved the key (last_seen set). A revoked row the key never beat on proves
// nothing about the key, since linking takes only its public half, so it binds its
// own subject and, when subject is an application, every fleet row: a person's key
// is banned by no row it never signed on. q is the store or the write transaction
// the act runs in.
func banned(ctx context.Context, q dialect.Querier, key, subject string) error {
	unproven := ""
	if fleet(subject) {
		unproven = ` OR ` + fleetRow
	}
	var n int
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sources WHERE key=$1 AND revoked_at<>0 AND (subject=$2 OR last_seen<>0`+unproven+`)`, key, subject).Scan(&n); err != nil {
		return fmt.Errorf("ban: %w", err)
	}
	if n > 0 {
		return errKeyRevoked
	}
	return nil
}

// limits are the active and hourly link bounds for subject.
func limits(subject string) (active, hourly int) {
	if fleet(subject) {
		return maxFleet, maxFleetLinksPerHour
	}
	return maxActive, maxLinksPerHour
}

// row is one linked install. Key is its public device key.
type row struct {
	ID               string
	Kind             string // desktop | mobile | tablet | browser | cli | node; fixed at link
	Subject          string
	Name             string
	OS               string
	Arch             string
	Version          string
	Key              string
	Zap              string
	LastSeen         int64 // unix seconds of the last accepted heartbeat; 0 = never
	BeatAt           int64 // the `at` of the last accepted heartbeat, unix seconds
	LinkedAt         int64
	RevokedAt        int64  // 0 = active
	ShareScope       string // private | devices | team | org; default private
	ExecutionClasses []string
	Accelerator      string
	MemoryGB         int
	GPUs             []DeviceGPU
	// RunJobs is the owner's opt-in to teammates' jobs running on this machine: a
	// separate choice from sharing a model provider, off at link, never set for a fleet device.
	RunJobs   bool
	Providers []prov
}

// prov is the reported state of one provider instance on a source.
type prov struct {
	Provider   string
	Instance   string
	Kind       string
	State      string
	Plan       string
	Shared     bool
	Models     []string
	ShareScope string
}

// beat is what a heartbeat changes.
type beat struct {
	At               int64
	Version          string
	Zap              string
	ExecutionClasses []string
	HasExecClasses   bool
	Accelerator      string
	MemoryGB         int
	GPUs             []DeviceGPU
	HasGPUs          bool
	Providers        []prov
}

func openStore(db *sql.DB) (*Store, error) {
	s := &Store{db: db, d: dialect.Of(db)}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := s.d.Migrate(ctx, db, func(tx *sql.Tx) error {
		for _, ddl := range []string{`
CREATE TABLE IF NOT EXISTS sources (
  owner       TEXT NOT NULL,
  subject     TEXT NOT NULL,
  kind        TEXT NOT NULL,
  id          TEXT NOT NULL PRIMARY KEY,
  name        TEXT NOT NULL,
  os          TEXT NOT NULL,
  arch        TEXT NOT NULL,
  version     TEXT NOT NULL,
  key         TEXT NOT NULL,
  zap         TEXT NOT NULL DEFAULT '',
  last_seen   BIGINT NOT NULL DEFAULT 0,
  beat_at     BIGINT NOT NULL DEFAULT 0,
  linked_at   BIGINT NOT NULL,
  revoked_at             BIGINT NOT NULL DEFAULT 0,
  share_scope            TEXT NOT NULL DEFAULT 'private',
  execution_classes_json TEXT NOT NULL DEFAULT '[]',
  accelerator            TEXT NOT NULL DEFAULT '',
  memory_gb              BIGINT NOT NULL DEFAULT 0,
  gpus_json              TEXT NOT NULL DEFAULT '[]',
  run_jobs               BIGINT NOT NULL DEFAULT 0
)`, `
CREATE INDEX IF NOT EXISTS ix_sources_subject ON sources(subject, last_seen)`, `
CREATE INDEX IF NOT EXISTS ix_sources_key ON sources(key)`, `
CREATE TABLE IF NOT EXISTS source_providers (
  id          TEXT NOT NULL,
  provider    TEXT NOT NULL,
  instance    TEXT NOT NULL,
  kind        TEXT NOT NULL,
  state       TEXT NOT NULL,
  plan        TEXT NOT NULL DEFAULT '',
  shared      BIGINT NOT NULL DEFAULT 0,
  models_json TEXT NOT NULL DEFAULT '[]',
  share_scope TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (id, instance)
)`, `
CREATE TABLE IF NOT EXISTS source_cost (
  owner    TEXT NOT NULL,
  subject  TEXT NOT NULL,
  source   TEXT NOT NULL,
  day      TEXT NOT NULL,
  provider TEXT NOT NULL,
  model    TEXT NOT NULL,
  input    BIGINT NOT NULL,
  output   BIGINT NOT NULL,
  cache    BIGINT NOT NULL,
  cost_usd DOUBLE PRECISION,
  PRIMARY KEY (source, day, provider, model)
)`, `
CREATE INDEX IF NOT EXISTS ix_source_cost_subject ON source_cost(subject, day)`, `
CREATE TABLE IF NOT EXISTS source_snapshot (
  owner    TEXT NOT NULL,
  subject  TEXT NOT NULL,
  source   TEXT NOT NULL,
  provider TEXT NOT NULL,
  json     TEXT NOT NULL,
  PRIMARY KEY (source, provider)
)`, `
CREATE TABLE IF NOT EXISTS source_lease (
  source     TEXT NOT NULL,
  instance   TEXT NOT NULL,
  lease      TEXT NOT NULL,
  subject    TEXT NOT NULL,
  expires_at BIGINT NOT NULL,
  PRIMARY KEY (source, instance)
)`, `
CREATE TABLE IF NOT EXISTS provider_accounts (
  owner       TEXT NOT NULL,
  subject     TEXT NOT NULL,
  id          TEXT NOT NULL PRIMARY KEY,
  provider    TEXT NOT NULL,
  label       TEXT NOT NULL,
  key_ref     TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  created_at  BIGINT NOT NULL,
  share_scope TEXT NOT NULL DEFAULT 'private'
)`, `
CREATE INDEX IF NOT EXISTS ix_provider_accounts_subject ON provider_accounts(subject, created_at)`} {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
		}
		for _, m := range []struct {
			table, col, ddl string
		}{
			{"sources", "usage_at", `ALTER TABLE sources ADD COLUMN usage_at BIGINT NOT NULL DEFAULT 0`},
			{"sources", "share_scope", `ALTER TABLE sources ADD COLUMN share_scope TEXT NOT NULL DEFAULT 'private'`},
			{"sources", "execution_classes_json", `ALTER TABLE sources ADD COLUMN execution_classes_json TEXT NOT NULL DEFAULT '[]'`},
			{"sources", "accelerator", `ALTER TABLE sources ADD COLUMN accelerator TEXT NOT NULL DEFAULT ''`},
			{"sources", "memory_gb", `ALTER TABLE sources ADD COLUMN memory_gb BIGINT NOT NULL DEFAULT 0`},
			{"sources", "gpus_json", `ALTER TABLE sources ADD COLUMN gpus_json TEXT NOT NULL DEFAULT '[]'`},
			{"sources", "run_jobs", `ALTER TABLE sources ADD COLUMN run_jobs BIGINT NOT NULL DEFAULT 0`},
			{"source_providers", "shared", `ALTER TABLE source_providers ADD COLUMN shared BIGINT NOT NULL DEFAULT 0`},
			{"source_providers", "models_json", `ALTER TABLE source_providers ADD COLUMN models_json TEXT NOT NULL DEFAULT '[]'`},
			{"source_providers", "share_scope", `ALTER TABLE source_providers ADD COLUMN share_scope TEXT NOT NULL DEFAULT ''`},
			{"provider_accounts", "share_scope", `ALTER TABLE provider_accounts ADD COLUMN share_scope TEXT NOT NULL DEFAULT 'private'`},
		} {
			has, err := s.d.HasColumn(ctx, tx, m.table, m.col)
			if err != nil {
				return err
			}
			if !has {
				if _, err = tx.ExecContext(ctx, m.ddl); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("source: migrate: %w", err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

const cols = `id, subject, kind, name, os, arch, version, key, zap, last_seen, beat_at, linked_at, revoked_at, share_scope, execution_classes_json, accelerator, memory_gb, gpus_json, run_jobs`

type scanner interface{ Scan(...any) error }

func scan(r scanner) (row, error) {
	var d row
	var execClassesJSON, gpusJSON string
	var runJobs int64
	err := r.Scan(&d.ID, &d.Subject, &d.Kind, &d.Name, &d.OS, &d.Arch, &d.Version, &d.Key, &d.Zap,
		&d.LastSeen, &d.BeatAt, &d.LinkedAt, &d.RevokedAt, &d.ShareScope, &execClassesJSON, &d.Accelerator, &d.MemoryGB, &gpusJSON, &runJobs)
	d.RunJobs = runJobs != 0
	d.ShareScope = normalizeShareScope(d.ShareScope)
	if execClassesJSON != "" && execClassesJSON != "[]" {
		var ecs []string
		if json.Unmarshal([]byte(execClassesJSON), &ecs) == nil && len(ecs) > 0 {
			d.ExecutionClasses = ecs
		}
	}
	if gpusJSON != "" && gpusJSON != "[]" {
		var gpus []DeviceGPU
		if json.Unmarshal([]byte(gpusJSON), &gpus) == nil && len(gpus) > 0 {
			d.GPUs = gpus
		}
	}
	return d, err
}

type query interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// providers fills d.Providers from q.
func providers(ctx context.Context, q query, d *row) error {
	rows, err := q.QueryContext(ctx,
		`SELECT provider, instance, kind, state, plan, shared, models_json, share_scope FROM source_providers WHERE id=$1 ORDER BY instance`, d.ID)
	if err != nil {
		return fmt.Errorf("providers: %w", err)
	}
	defer rows.Close()
	d.Providers = nil
	for rows.Next() {
		var p prov
		var shared int64
		var modelsJSON string
		if err := rows.Scan(&p.Provider, &p.Instance, &p.Kind, &p.State, &p.Plan, &shared, &modelsJSON, &p.ShareScope); err != nil {
			return fmt.Errorf("providers: %w", err)
		}
		p.Shared = shared != 0
		if modelsJSON != "" && modelsJSON != "[]" {
			var ms []string
			if err := json.Unmarshal([]byte(modelsJSON), &ms); err == nil && len(ms) > 0 {
				p.Models = ms
			}
		}
		d.Providers = append(d.Providers, p)
	}
	return rows.Err()
}

func encodeExecutionClasses(ecs []string) (string, error) {
	if len(ecs) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(ecs)
	if err != nil {
		return "", fmt.Errorf("source: execution_classes: %w", err)
	}
	return string(b), nil
}

func encodeDeviceGPUs(gpus []DeviceGPU) (string, error) {
	if len(gpus) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(gpus)
	if err != nil {
		return "", fmt.Errorf("source: gpus: %w", err)
	}
	return string(b), nil
}

// Link registers d for its subject, or refreshes the subject's active source that
// already holds the same device key (idempotent on subject+key) and reports
// created=false. A banned key (banned) is errKeyRevoked either way: a row linked
// before the ban does not keep the key alive.
func (s *Store) Link(ctx context.Context, owner string, d row, id string, now time.Time) (row, bool, error) {
	execClassesJSON, err := encodeExecutionClasses(d.ExecutionClasses)
	if err != nil {
		return row{}, false, err
	}
	gpusJSON, err := encodeDeviceGPUs(d.GPUs)
	if err != nil {
		return row{}, false, err
	}
	if err := dialect.Text(d.Subject, d.Kind, d.Name, d.OS, d.Arch, d.Version, d.Key, d.Zap, execClassesJSON, d.Accelerator, gpusJSON); err != nil {
		return row{}, false, fmt.Errorf("source: %w", err)
	}
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return row{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := banned(ctx, tx, d.Key, d.Subject); err != nil {
		return row{}, false, err
	}

	got, err := scan(tx.QueryRowContext(ctx,
		`SELECT `+cols+` FROM sources WHERE subject=$1 AND key=$2 AND revoked_at=0`, d.Subject, d.Key))
	switch {
	case err == nil:
		if got.Kind != d.Kind {
			return row{}, false, errKind
		}
		ecs := got.ExecutionClasses
		if d.ExecutionClasses != nil {
			ecs = d.ExecutionClasses
		}
		ecsJSON, err := encodeExecutionClasses(ecs)
		if err != nil {
			return row{}, false, err
		}
		accel := got.Accelerator
		if d.Accelerator != "" {
			accel = d.Accelerator
		}
		memGB := got.MemoryGB
		if d.MemoryGB > 0 {
			memGB = d.MemoryGB
		}
		gpus := got.GPUs
		if d.GPUs != nil {
			gpus = d.GPUs
		}
		relinkGPUsJSON, err := encodeDeviceGPUs(gpus)
		if err != nil {
			return row{}, false, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE sources SET name=$1, os=$2, arch=$3, version=$4, zap=$5, execution_classes_json=$6, accelerator=$7, memory_gb=$8, gpus_json=$9 WHERE id=$10 AND subject=$11`,
			d.Name, d.OS, d.Arch, d.Version, d.Zap, ecsJSON, accel, memGB, relinkGPUsJSON, got.ID, d.Subject); err != nil {
			return row{}, false, fmt.Errorf("relink: %w", err)
		}
		if err := providers(ctx, tx, &got); err != nil {
			return row{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return row{}, false, fmt.Errorf("commit: %w", err)
		}
		got.Name, got.OS, got.Arch, got.Version, got.Zap = d.Name, d.OS, d.Arch, d.Version, d.Zap
		got.ExecutionClasses, got.Accelerator, got.MemoryGB, got.GPUs = ecs, accel, memGB, gpus
		return got, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return row{}, false, fmt.Errorf("lookup: %w", err)
	}

	capActive, capHourly := limits(d.Subject)
	var active, recent int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sources WHERE subject=$1 AND revoked_at=0`, d.Subject).Scan(&active); err != nil {
		return row{}, false, fmt.Errorf("count: %w", err)
	}
	if active >= capActive {
		return row{}, false, errCap
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sources WHERE subject=$1 AND linked_at>$2`,
		d.Subject, now.Add(-time.Hour).Unix()).Scan(&recent); err != nil {
		return row{}, false, fmt.Errorf("count: %w", err)
	}
	if recent >= capHourly {
		return row{}, false, errLinkRate
	}
	d.ID, d.LinkedAt = id, now.Unix()
	d.ShareScope = normalizeShareScope(d.ShareScope)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sources (owner, subject, kind, id, name, os, arch, version, key, zap, linked_at, share_scope, execution_classes_json, accelerator, memory_gb, gpus_json)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		owner, d.Subject, d.Kind, d.ID, d.Name, d.OS, d.Arch, d.Version, d.Key, d.Zap, d.LinkedAt, d.ShareScope, execClassesJSON, d.Accelerator, d.MemoryGB, gpusJSON); err != nil {
		return row{}, false, fmt.Errorf("insert: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return row{}, false, fmt.Errorf("commit: %w", err)
	}
	return d, true, nil
}

// List is the subject's active sources, newest heartbeat first.
func (s *Store) List(ctx context.Context, subject string) ([]row, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+cols+` FROM sources WHERE subject=$1 AND revoked_at=0 ORDER BY last_seen DESC, linked_at DESC, id`, subject)
	if err != nil {
		return nil, fmt.Errorf("list: %w", err)
	}
	return s.readRows(ctx, rows)
}

// ListOrg returns the subject's own active devices PLUS the non-revoked devices in
// this org store a member may read: those whose share_scope is 'team' or 'org',
// and the org's fleet devices. Newest heartbeat first.
func (s *Store) ListOrg(ctx context.Context, subject string) ([]row, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+cols+` FROM sources WHERE revoked_at=0 AND (subject=$1 OR share_scope IN ('team', 'org') OR `+fleetRow+`) ORDER BY last_seen DESC, linked_at DESC, id`, subject)
	if err != nil {
		return nil, fmt.Errorf("list org: %w", err)
	}
	return s.readRows(ctx, rows)
}

func (s *Store) readRows(ctx context.Context, rows *sql.Rows) ([]row, error) {
	var out []row
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("list: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("list: %w", err)
	}
	_ = rows.Close()
	for i := range out {
		if err := providers(ctx, s.db, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Hosts is the org's active devices that id names, or that subject owns; either
// narrows and both together narrow further. A device is its id: its name is
// whatever its owner typed, and nothing here looks at it.
func (s *Store) Hosts(ctx context.Context, id, subject string) ([]row, error) {
	q, args := `SELECT `+cols+` FROM sources WHERE revoked_at=0`, []any{}
	if id != "" {
		args = append(args, id)
		q += fmt.Sprintf(` AND id=$%d`, len(args))
	}
	if subject != "" {
		args = append(args, subject)
		q += fmt.Sprintf(` AND subject=$%d`, len(args))
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY id`, args...)
	if err != nil {
		return nil, fmt.Errorf("hosts: %w", err)
	}
	var out []row
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("hosts: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("hosts: %w", err)
	}
	_ = rows.Close()
	for i := range out {
		if err := providers(ctx, s.db, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Get is the subject's own source by id, revoked or not. Another person's id is
// errNotFound, the same answer as an id that does not exist.
func (s *Store) Get(ctx context.Context, subject, id string) (row, error) {
	if !deviceID(id) {
		return row{}, errNotFound
	}
	d, err := scan(s.db.QueryRowContext(ctx,
		`SELECT `+cols+` FROM sources WHERE subject=$1 AND id=$2`, subject, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, errNotFound
	}
	if err != nil {
		return row{}, fmt.Errorf("get: %w", err)
	}
	if err := providers(ctx, s.db, &d); err != nil {
		return row{}, err
	}
	return d, nil
}

// owned is nil when subject's device id is active: not revoked (errRevoked) and its
// key not banned (banned, errKeyRevoked). It is the one rule for a session on the
// device, the relay's and the plane's (Owns).
func (s *Store) owned(ctx context.Context, subject, id string) error {
	_, err := s.ownedKey(ctx, subject, id)
	return err
}

// ownedKey returns the active device's registered Ed25519 public key when subject
// owns id, it is not revoked, and its key is not banned.
func (s *Store) ownedKey(ctx context.Context, subject, id string) (string, error) {
	r, err := s.Get(ctx, subject, id)
	if err != nil {
		return "", err
	}
	if r.RevokedAt != 0 {
		return "", errRevoked
	}
	if err := banned(ctx, s.db, r.Key, subject); err != nil {
		return "", err
	}
	return r.Key, nil
}

// GetTeamShared returns a non-revoked source in this org store that has been
// explicitly shared with the team or org (`share_scope IN ('team', 'org')`).
// Private, devices-only, revoked, or absent sources all return errNotFound.
func (s *Store) GetTeamShared(ctx context.Context, id string) (row, error) {
	if !deviceID(id) {
		return row{}, errNotFound
	}
	d, err := scan(s.db.QueryRowContext(ctx,
		`SELECT `+cols+` FROM sources WHERE id=$1 AND revoked_at=0 AND share_scope IN ('team', 'org')`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, errNotFound
	}
	if err != nil {
		return row{}, fmt.Errorf("get team: %w", err)
	}
	if err := providers(ctx, s.db, &d); err != nil {
		return row{}, err
	}
	return d, nil
}

// GetOrg returns a non-revoked device in this org store that a member may read:
// one shared with the team or org, or a fleet device. It reads and never
// dispatches; dispatch takes GetTeamShared, which a fleet device never meets.
func (s *Store) GetOrg(ctx context.Context, id string) (row, error) {
	if !deviceID(id) {
		return row{}, errNotFound
	}
	d, err := scan(s.db.QueryRowContext(ctx,
		`SELECT `+cols+` FROM sources WHERE id=$1 AND revoked_at=0 AND (share_scope IN ('team', 'org') OR `+fleetRow+`)`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, errNotFound
	}
	if err != nil {
		return row{}, fmt.Errorf("get org: %w", err)
	}
	if err := providers(ctx, s.db, &d); err != nil {
		return row{}, err
	}
	return d, nil
}

// SetShareScope updates the sharing scope of a source owned by subject.
// Another person's source is errNotFound; a revoked source is errRevoked.
func (s *Store) SetShareScope(ctx context.Context, subject, id, scope string) (row, error) {
	if !deviceID(id) {
		return row{}, errNotFound
	}
	if err := dialect.Text(subject, scope); err != nil {
		return row{}, fmt.Errorf("source: %w", err)
	}
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return row{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	d, err := scan(tx.QueryRowContext(ctx, `SELECT `+cols+` FROM sources WHERE subject=$1 AND id=$2`, subject, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, errNotFound
	}
	if err != nil {
		return row{}, fmt.Errorf("get: %w", err)
	}
	if d.RevokedAt != 0 {
		return row{}, errRevoked
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sources SET share_scope=$1 WHERE id=$2 AND subject=$3`, scope, id, subject); err != nil {
		return row{}, fmt.Errorf("share: %w", err)
	}
	if err := providers(ctx, tx, &d); err != nil {
		return row{}, err
	}
	if err := tx.Commit(); err != nil {
		return row{}, fmt.Errorf("commit: %w", err)
	}
	d.ShareScope = scope
	return d, nil
}

// SetRunJobs records whether the owner of source id lets teammates' jobs run on it.
// Another person's source is errNotFound; a revoked source is errRevoked.
func (s *Store) SetRunJobs(ctx context.Context, subject, id string, on bool) (row, error) {
	if !deviceID(id) {
		return row{}, errNotFound
	}
	if err := dialect.Text(subject); err != nil {
		return row{}, fmt.Errorf("source: %w", err)
	}
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return row{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	d, err := scan(tx.QueryRowContext(ctx, `SELECT `+cols+` FROM sources WHERE subject=$1 AND id=$2`, subject, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, errNotFound
	}
	if err != nil {
		return row{}, fmt.Errorf("get: %w", err)
	}
	if d.RevokedAt != 0 {
		return row{}, errRevoked
	}
	v := 0
	if on {
		v = 1
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sources SET run_jobs=$1 WHERE id=$2 AND subject=$3`, v, id, subject); err != nil {
		return row{}, fmt.Errorf("jobs: %w", err)
	}
	if err := providers(ctx, tx, &d); err != nil {
		return row{}, err
	}
	if err := tx.Commit(); err != nil {
		return row{}, fmt.Errorf("commit: %w", err)
	}
	d.RunJobs = on
	return d, nil
}

// Revoke revokes the subject's own device id and drops its providers, snapshots and
// leases. Revoking twice answers the same row; fresh is true only for the call that
// revoked it.
func (s *Store) Revoke(ctx context.Context, subject, id string, now time.Time) (d row, fresh bool, err error) {
	if !deviceID(id) {
		return row{}, false, errNotFound
	}
	return s.revoke(ctx, `subject=$1 AND id=$2`, now, subject, id)
}

// RevokeFleet is Revoke for one of the org's fleet devices, whoever linked it:
// errNotFound when id names no fleet device.
func (s *Store) RevokeFleet(ctx context.Context, id string, now time.Time) (d row, fresh bool, err error) {
	if !deviceID(id) {
		return row{}, false, errNotFound
	}
	return s.revoke(ctx, `id=$1 AND `+fleetRow, now, id)
}

// revoke revokes the one row where selects, and reports whether this call did.
func (s *Store) revoke(ctx context.Context, where string, now time.Time, args ...any) (row, bool, error) {
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return row{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	d, err := scan(tx.QueryRowContext(ctx, `SELECT `+cols+` FROM sources WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, errNotFound
	}
	if err != nil {
		return row{}, false, fmt.Errorf("get: %w", err)
	}
	fresh := d.RevokedAt == 0
	if fresh {
		d.RevokedAt = now.Unix()
		if _, err := tx.ExecContext(ctx, `UPDATE sources SET revoked_at=$1 WHERE id=$2 AND subject=$3`, d.RevokedAt, d.ID, d.Subject); err != nil {
			return row{}, false, fmt.Errorf("revoke: %w", err)
		}
	}
	for _, q := range []string{`DELETE FROM source_providers WHERE id=$1`, `DELETE FROM source_snapshot WHERE source=$1`, `DELETE FROM source_lease WHERE source=$1`} {
		if _, err := tx.ExecContext(ctx, q, d.ID); err != nil {
			return row{}, false, fmt.Errorf("revoke: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return row{}, false, fmt.Errorf("commit: %w", err)
	}
	return d, fresh, nil
}

// Beat records a heartbeat for the subject's source: version and zap as given,
// last_seen as now, and the provider set replaced whole. It refuses a revoked
// source (errRevoked), a banned key (banned, errKeyRevoked), a beat under minBeat
// after the last (errTooSoon) and one whose signed `at` is not newer than the last
// accepted (errStale), so a captured beat cannot be replayed.
func (s *Store) Beat(ctx context.Context, subject, id string, b beat, now time.Time) error {
	if !deviceID(id) {
		return errNotFound
	}
	if err := dialect.Text(b.Version, b.Zap, b.Accelerator); err != nil {
		return fmt.Errorf("source: %w", err)
	}
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	d, err := scan(tx.QueryRowContext(ctx, `SELECT `+cols+` FROM sources WHERE subject=$1 AND id=$2`, subject, id))
	if errors.Is(err, sql.ErrNoRows) {
		return errNotFound
	}
	if err != nil {
		return fmt.Errorf("get: %w", err)
	}
	if d.RevokedAt != 0 {
		return errRevoked
	}
	if err := banned(ctx, tx, d.Key, subject); err != nil {
		return err
	}
	switch {
	case d.LastSeen != 0 && now.Sub(time.Unix(d.LastSeen, 0)) < minBeat:
		return errTooSoon
	case b.At <= d.BeatAt:
		return errStale
	}
	ecs := d.ExecutionClasses
	if b.HasExecClasses {
		ecs = b.ExecutionClasses
	}
	ecsJSON, err := encodeExecutionClasses(ecs)
	if err != nil {
		return err
	}
	if err := dialect.Text(ecsJSON); err != nil {
		return fmt.Errorf("source: %w", err)
	}
	accel := d.Accelerator
	if b.Accelerator != "" {
		accel = b.Accelerator
	}
	memGB := d.MemoryGB
	if b.MemoryGB > 0 {
		memGB = b.MemoryGB
	}
	gpus := d.GPUs
	if b.HasGPUs {
		gpus = b.GPUs
	}
	gpusJSON, err := encodeDeviceGPUs(gpus)
	if err != nil {
		return err
	}
	if err := dialect.Text(gpusJSON); err != nil {
		return fmt.Errorf("source: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sources SET version=$1, zap=$2, last_seen=$3, beat_at=$4, execution_classes_json=$5, accelerator=$6, memory_gb=$7, gpus_json=$8 WHERE id=$9 AND subject=$10`,
		b.Version, b.Zap, now.Unix(), b.At, ecsJSON, accel, memGB, gpusJSON, id, subject); err != nil {
		return fmt.Errorf("beat: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM source_providers WHERE id=$1`, id); err != nil {
		return fmt.Errorf("beat: %w", err)
	}
	for _, p := range b.Providers {
		modelsJSON := "[]"
		if len(p.Models) > 0 {
			mb, err := json.Marshal(p.Models)
			if err != nil {
				return fmt.Errorf("source: models: %w", err)
			}
			modelsJSON = string(mb)
		}
		if err := dialect.Text(p.Provider, p.Instance, p.Kind, p.State, p.Plan, modelsJSON, p.ShareScope); err != nil {
			return fmt.Errorf("source: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO source_providers (id, provider, instance, kind, state, plan, shared, models_json, share_scope) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			id, p.Provider, p.Instance, p.Kind, p.State, p.Plan, bit(p.Shared), modelsJSON, p.ShareScope); err != nil {
			return fmt.Errorf("beat: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func bit(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
