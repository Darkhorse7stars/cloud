package network

// mesh_store.go — durable per-org SQL store for HIP-1473 mesh nodes,
// published application manifests, active replica placements, and failover
// receipts. Opened lazily per organization via cloud.NewOrgStore (SQLite
// locally and in tests; hanzo-sql PostgreSQL in production via manifest.SQLStores).
//
// Each organization has its own isolated store namespace (HIP-0302, HIP-0527),
// so cross-tenant reads or writes are impossible by construction.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hanzoai/cloud/sdk/dialect"
)

var errMeshNotFound = errors.New("network: mesh resource not found")

type meshStore struct {
	db *sql.DB
	d  dialect.Dialect
}

type meshNodeRow struct {
	NodeID               string
	Org                  string
	FailureDomain        string
	ExecutionClasses     []string
	StorageGB            float64
	AvailableHoursPerDay float64
	TrustTier            string
	Status               string
	DisplayName          string
	Platform             string
	Version              string
	LastHeartbeatAt      time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type meshManifestRow struct {
	App            string
	Org            string
	Revision       int64
	Version        string
	ArtifactDigest string
	ManifestDigest string
	Manifest       MeshApplicationManifest
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type meshPlacementRow struct {
	App            string
	NodeID         string
	FailureDomain  string
	ExecutionClass string
	TrustTier      string
	Status         string
	PlacedAt       time.Time
	UpdatedAt      time.Time
}

func openMeshStore(db *sql.DB) (*meshStore, error) {
	s := &meshStore{db: db, d: dialect.Of(db)}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := s.d.Migrate(ctx, db, func(tx *sql.Tx) error {
		for _, ddl := range []string{`
CREATE TABLE IF NOT EXISTS mesh_nodes (
  node_id                 TEXT NOT NULL PRIMARY KEY,
  org                     TEXT NOT NULL,
  failure_domain          TEXT NOT NULL,
  execution_classes_json  TEXT NOT NULL,
  storage_gb              DOUBLE PRECISION NOT NULL DEFAULT 0,
  available_hours_per_day DOUBLE PRECISION NOT NULL DEFAULT 0,
  trust_tier              TEXT NOT NULL,
  status                  TEXT NOT NULL,
  display_name            TEXT NOT NULL DEFAULT '',
  platform                TEXT NOT NULL DEFAULT '',
  version                 TEXT NOT NULL DEFAULT '',
  last_heartbeat_at       BIGINT NOT NULL,
  created_at              BIGINT NOT NULL,
  updated_at              BIGINT NOT NULL
)`, `
CREATE INDEX IF NOT EXISTS ix_mesh_nodes_domain ON mesh_nodes(failure_domain, node_id)`, `
CREATE TABLE IF NOT EXISTS mesh_manifests (
  app             TEXT NOT NULL PRIMARY KEY,
  org             TEXT NOT NULL,
  revision        BIGINT NOT NULL,
  version         TEXT NOT NULL DEFAULT '',
  artifact_digest TEXT NOT NULL DEFAULT '',
  manifest_digest TEXT NOT NULL,
  manifest_json   TEXT NOT NULL,
  created_at      BIGINT NOT NULL,
  updated_at      BIGINT NOT NULL
)`, `
CREATE TABLE IF NOT EXISTS mesh_placements (
  app             TEXT NOT NULL,
  node_id         TEXT NOT NULL,
  failure_domain  TEXT NOT NULL,
  execution_class TEXT NOT NULL,
  trust_tier      TEXT NOT NULL,
  status          TEXT NOT NULL,
  placed_at       BIGINT NOT NULL,
  updated_at      BIGINT NOT NULL,
  PRIMARY KEY (app, node_id)
)`, `
CREATE INDEX IF NOT EXISTS ix_mesh_placements_app ON mesh_placements(app, placed_at, node_id)`, `
CREATE TABLE IF NOT EXISTS mesh_failover_receipts (
  id               TEXT NOT NULL PRIMARY KEY,
  app              TEXT NOT NULL,
  evicted_node     TEXT NOT NULL,
  evicted_domain   TEXT NOT NULL DEFAULT '',
  replacement_node TEXT NOT NULL DEFAULT '',
  failure_domain   TEXT NOT NULL DEFAULT '',
  reason           TEXT NOT NULL,
  status           TEXT NOT NULL,
  reconciled_at    BIGINT NOT NULL,
  seq              BIGINT NOT NULL
)`, `
CREATE INDEX IF NOT EXISTS ix_mesh_failover_app ON mesh_failover_receipts(app, seq DESC)`} {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("network: mesh store migrate: %w", err)
	}
	return s, nil
}

func (s *meshStore) Close() error { return s.db.Close() }

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *meshStore) UpsertNode(ctx context.Context, row meshNodeRow) (meshNodeRow, error) {
	classesJSON, err := json.Marshal(row.ExecutionClasses)
	if err != nil {
		return meshNodeRow{}, fmt.Errorf("encode execution classes: %w", err)
	}
	if err := dialect.Text(row.NodeID, row.Org, row.FailureDomain, string(classesJSON), row.TrustTier, row.Status, row.DisplayName, row.Platform, row.Version); err != nil {
		return meshNodeRow{}, err
	}

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return meshNodeRow{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existingCreated int64
	err = tx.QueryRowContext(ctx, `SELECT created_at FROM mesh_nodes WHERE node_id=$1`, row.NodeID).Scan(&existingCreated)
	switch {
	case err == nil:
		row.CreatedAt = time.UnixMilli(existingCreated).UTC()
	case errors.Is(err, sql.ErrNoRows):
		if row.CreatedAt.IsZero() {
			row.CreatedAt = row.UpdatedAt
		}
	default:
		return meshNodeRow{}, fmt.Errorf("lookup node: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO mesh_nodes (
  node_id, org, failure_domain, execution_classes_json,
  storage_gb, available_hours_per_day, trust_tier, status,
  display_name, platform, version, last_heartbeat_at, created_at, updated_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
ON CONFLICT(node_id) DO UPDATE SET
  org = excluded.org,
  failure_domain = excluded.failure_domain,
  execution_classes_json = excluded.execution_classes_json,
  storage_gb = excluded.storage_gb,
  available_hours_per_day = excluded.available_hours_per_day,
  trust_tier = excluded.trust_tier,
  status = excluded.status,
  display_name = excluded.display_name,
  platform = excluded.platform,
  version = excluded.version,
  last_heartbeat_at = excluded.last_heartbeat_at,
  updated_at = excluded.updated_at`,
		row.NodeID, row.Org, row.FailureDomain, string(classesJSON),
		row.StorageGB, row.AvailableHoursPerDay, row.TrustTier, row.Status,
		row.DisplayName, row.Platform, row.Version,
		row.LastHeartbeatAt.UTC().UnixMilli(), row.CreatedAt.UTC().UnixMilli(), row.UpdatedAt.UTC().UnixMilli())
	if err != nil {
		return meshNodeRow{}, fmt.Errorf("upsert node: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return meshNodeRow{}, fmt.Errorf("commit: %w", err)
	}
	return row, nil
}

func (s *meshStore) DeleteNode(ctx context.Context, nodeID string) error {
	if err := dialect.Text(nodeID); err != nil {
		return err
	}
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `DELETE FROM mesh_nodes WHERE node_id=$1`, nodeID)
	if err != nil {
		return fmt.Errorf("delete node: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n == 0 {
		return errMeshNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (s *meshStore) ListNodes(ctx context.Context) ([]meshNodeRow, error) {
	return queryNodes(ctx, s.db)
}

func queryNodes(ctx context.Context, q sqlQuerier) ([]meshNodeRow, error) {
	rows, err := q.QueryContext(ctx, `
SELECT node_id, org, failure_domain, execution_classes_json,
       storage_gb, available_hours_per_day, trust_tier, status,
       display_name, platform, version, last_heartbeat_at, created_at, updated_at
FROM mesh_nodes ORDER BY node_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]meshNodeRow, 0)
	for rows.Next() {
		var r meshNodeRow
		var classesJSON string
		var lastHB, created, updated int64
		if err := rows.Scan(
			&r.NodeID, &r.Org, &r.FailureDomain, &classesJSON,
			&r.StorageGB, &r.AvailableHoursPerDay, &r.TrustTier, &r.Status,
			&r.DisplayName, &r.Platform, &r.Version, &lastHB, &created, &updated,
		); err != nil {
			return nil, fmt.Errorf("scan node: %w", err)
		}
		if err := json.Unmarshal([]byte(classesJSON), &r.ExecutionClasses); err != nil {
			return nil, fmt.Errorf("decode node execution classes: %w", err)
		}
		r.LastHeartbeatAt = time.UnixMilli(lastHB).UTC()
		r.CreatedAt = time.UnixMilli(created).UTC()
		r.UpdatedAt = time.UnixMilli(updated).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryManifest(ctx context.Context, q sqlQuerier, app string) (meshManifestRow, error) {
	var r meshManifestRow
	var manifestJSON string
	var created, updated int64
	err := q.QueryRowContext(ctx, `
SELECT app, org, revision, version, artifact_digest, manifest_digest, manifest_json, created_at, updated_at
FROM mesh_manifests WHERE app=$1`, app).Scan(
		&r.App, &r.Org, &r.Revision, &r.Version, &r.ArtifactDigest,
		&r.ManifestDigest, &manifestJSON, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return meshManifestRow{}, errMeshNotFound
	}
	if err != nil {
		return meshManifestRow{}, fmt.Errorf("get manifest: %w", err)
	}
	if err := json.Unmarshal([]byte(manifestJSON), &r.Manifest); err != nil {
		return meshManifestRow{}, fmt.Errorf("decode manifest: %w", err)
	}
	r.CreatedAt = time.UnixMilli(created).UTC()
	r.UpdatedAt = time.UnixMilli(updated).UTC()
	return r, nil
}

func queryManifests(ctx context.Context, q sqlQuerier) ([]meshManifestRow, error) {
	rows, err := q.QueryContext(ctx, `
SELECT app, org, revision, version, artifact_digest, manifest_digest, manifest_json, created_at, updated_at
FROM mesh_manifests ORDER BY app ASC`)
	if err != nil {
		return nil, fmt.Errorf("list manifests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]meshManifestRow, 0)
	for rows.Next() {
		var r meshManifestRow
		var manifestJSON string
		var created, updated int64
		if err := rows.Scan(
			&r.App, &r.Org, &r.Revision, &r.Version, &r.ArtifactDigest,
			&r.ManifestDigest, &manifestJSON, &created, &updated,
		); err != nil {
			return nil, fmt.Errorf("scan manifest: %w", err)
		}
		if err := json.Unmarshal([]byte(manifestJSON), &r.Manifest); err != nil {
			return nil, fmt.Errorf("decode manifest: %w", err)
		}
		r.CreatedAt = time.UnixMilli(created).UTC()
		r.UpdatedAt = time.UnixMilli(updated).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryPlacements(ctx context.Context, q sqlQuerier, app string) ([]meshPlacementRow, error) {
	rows, err := q.QueryContext(ctx, `
SELECT app, node_id, failure_domain, execution_class, trust_tier, status, placed_at, updated_at
FROM mesh_placements WHERE app=$1 ORDER BY node_id ASC`, app)
	if err != nil {
		return nil, fmt.Errorf("list placements: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]meshPlacementRow, 0)
	for rows.Next() {
		var r meshPlacementRow
		var placed, updated int64
		if err := rows.Scan(
			&r.App, &r.NodeID, &r.FailureDomain, &r.ExecutionClass,
			&r.TrustTier, &r.Status, &placed, &updated,
		); err != nil {
			return nil, fmt.Errorf("scan placement: %w", err)
		}
		r.PlacedAt = time.UnixMilli(placed).UTC()
		r.UpdatedAt = time.UnixMilli(updated).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryReceipts(ctx context.Context, q sqlQuerier, app string) ([]MeshFailoverReceipt, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, app, evicted_node, evicted_domain, replacement_node, failure_domain, reason, status, reconciled_at
FROM mesh_failover_receipts WHERE app=$1 ORDER BY seq DESC`, app)
	if err != nil {
		return nil, fmt.Errorf("list failover receipts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]MeshFailoverReceipt, 0)
	for rows.Next() {
		var r MeshFailoverReceipt
		var ts int64
		if err := rows.Scan(
			&r.ID, &r.App, &r.EvictedNode, &r.EvictedDomain,
			&r.ReplacementNode, &r.FailureDomain, &r.Reason, &r.Status, &ts,
		); err != nil {
			return nil, fmt.Errorf("scan failover receipt: %w", err)
		}
		r.ReconciledAt = time.UnixMilli(ts).UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

func replacePlacementsTx(ctx context.Context, tx *sql.Tx, app string, rows []meshPlacementRow) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM mesh_placements WHERE app=$1`, app); err != nil {
		return fmt.Errorf("clear placements: %w", err)
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO mesh_placements (app, node_id, failure_domain, execution_class, trust_tier, status, placed_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			app, r.NodeID, r.FailureDomain, r.ExecutionClass, r.TrustTier, r.Status,
			r.PlacedAt.UTC().UnixMilli(), r.UpdatedAt.UTC().UnixMilli(),
		); err != nil {
			return fmt.Errorf("insert placement: %w", err)
		}
	}
	return nil
}

// PublishAndPlace atomically persists a validated manifest revision and runs
// deterministic failure-domain-independent placement against the org's current
// mesh node pool.
func (s *meshStore) PublishAndPlace(ctx context.Context, org string, manifest MeshApplicationManifest, digest string, now time.Time, ttl time.Duration) (meshManifestRow, []meshPlacementRow, []MeshFailoverReceipt, error) {
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("encode manifest: %w", err)
	}
	if err := dialect.Text(manifest.App, org, manifest.Version, manifest.ArtifactDigest, digest, string(manifestJSON)); err != nil {
		return meshManifestRow{}, nil, nil, err
	}

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var rev int64 = 1
	createdAt := now.UTC()
	prev, err := queryManifest(ctx, tx, manifest.App)
	switch {
	case err == nil:
		rev = prev.Revision + 1
		createdAt = prev.CreatedAt
	case !errors.Is(err, errMeshNotFound):
		return meshManifestRow{}, nil, nil, err
	}

	nodes, err := queryNodes(ctx, tx)
	if err != nil {
		return meshManifestRow{}, nil, nil, err
	}
	existing, err := queryPlacements(ctx, tx, manifest.App)
	if err != nil {
		return meshManifestRow{}, nil, nil, err
	}

	plan := planPlacements(manifest.App, manifest, nodes, existing, now.UTC(), ttl)

	mRow := meshManifestRow{
		App:            manifest.App,
		Org:            org,
		Revision:       rev,
		Version:        manifest.Version,
		ArtifactDigest: manifest.ArtifactDigest,
		ManifestDigest: digest,
		Manifest:       manifest,
		CreatedAt:      createdAt,
		UpdatedAt:      now.UTC(),
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO mesh_manifests (app, org, revision, version, artifact_digest, manifest_digest, manifest_json, created_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
ON CONFLICT(app) DO UPDATE SET
  org = excluded.org,
  revision = excluded.revision,
  version = excluded.version,
  artifact_digest = excluded.artifact_digest,
  manifest_digest = excluded.manifest_digest,
  manifest_json = excluded.manifest_json,
  updated_at = excluded.updated_at`,
		mRow.App, mRow.Org, mRow.Revision, mRow.Version, mRow.ArtifactDigest,
		mRow.ManifestDigest, string(manifestJSON),
		mRow.CreatedAt.UnixMilli(), mRow.UpdatedAt.UnixMilli())
	if err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("upsert manifest: %w", err)
	}

	if err := replacePlacementsTx(ctx, tx, manifest.App, plan.active); err != nil {
		return meshManifestRow{}, nil, nil, err
	}

	receipts, err := queryReceipts(ctx, tx, manifest.App)
	if err != nil {
		return meshManifestRow{}, nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("commit: %w", err)
	}
	return mRow, plan.active, receipts, nil
}

// Reconcile evaluates active placements against current node heartbeats and
// status, evicts unhealthy replicas, promotes replacement nodes in independent
// failure domains, and durably appends FailoverReceipts.
func (s *meshStore) Reconcile(ctx context.Context, app string, now time.Time, ttl time.Duration) (meshManifestRow, placementPlan, []MeshFailoverReceipt, error) {
	if err := dialect.Text(app); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	mRow, err := queryManifest(ctx, tx, app)
	if err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}
	nodes, err := queryNodes(ctx, tx)
	if err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}
	existing, err := queryPlacements(ctx, tx, app)
	if err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}

	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM mesh_failover_receipts WHERE app=$1`, app).Scan(&maxSeq); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("max receipt seq: %w", err)
	}

	nowUTC := now.UTC()
	plan := planPlacements(app, mRow.Manifest, nodes, existing, nowUTC, ttl)
	newReceipts := buildFailoverReceipts(app, plan, nowUTC, maxSeq)

	if err := replacePlacementsTx(ctx, tx, app, plan.active); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}

	tsMilli := nowUTC.UnixMilli()
	for i, r := range newReceipts {
		seq := maxSeq + int64(i+1)
		if _, err := tx.ExecContext(ctx, `
INSERT INTO mesh_failover_receipts (id, app, evicted_node, evicted_domain, replacement_node, failure_domain, reason, status, reconciled_at, seq)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
			r.ID, r.App, r.EvictedNode, r.EvictedDomain, r.ReplacementNode,
			r.FailureDomain, r.Reason, r.Status, tsMilli, seq,
		); err != nil {
			return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("insert failover receipt: %w", err)
		}
		newReceipts[i].ReconciledAt = time.UnixMilli(tsMilli).UTC().Format(time.RFC3339Nano)
	}

	if err := tx.Commit(); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("commit: %w", err)
	}
	return mRow, plan, newReceipts, nil
}

// GetApp returns one published app's manifest, stored placements, current node
// inventory (for live health computation), and durable failover history.
func (s *meshStore) GetApp(ctx context.Context, app string) (meshManifestRow, []meshPlacementRow, []meshNodeRow, []MeshFailoverReceipt, error) {
	mRow, err := queryManifest(ctx, s.db, app)
	if err != nil {
		return meshManifestRow{}, nil, nil, nil, err
	}
	placements, err := queryPlacements(ctx, s.db, app)
	if err != nil {
		return meshManifestRow{}, nil, nil, nil, err
	}
	nodes, err := queryNodes(ctx, s.db)
	if err != nil {
		return meshManifestRow{}, nil, nil, nil, err
	}
	receipts, err := queryReceipts(ctx, s.db, app)
	if err != nil {
		return meshManifestRow{}, nil, nil, nil, err
	}
	return mRow, placements, nodes, receipts, nil
}

// ListApps returns all published manifests alongside their placements and the
// current node pool for live status computation.
func (s *meshStore) ListApps(ctx context.Context) ([]meshManifestRow, map[string][]meshPlacementRow, []meshNodeRow, error) {
	manifests, err := queryManifests(ctx, s.db)
	if err != nil {
		return nil, nil, nil, err
	}
	nodes, err := queryNodes(ctx, s.db)
	if err != nil {
		return nil, nil, nil, err
	}
	byApp := make(map[string][]meshPlacementRow, len(manifests))
	for _, m := range manifests {
		ps, err := queryPlacements(ctx, s.db, m.App)
		if err != nil {
			return nil, nil, nil, err
		}
		byApp[m.App] = ps
	}
	return manifests, byApp, nodes, nil
}
