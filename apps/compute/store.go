// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// store.go persists compute state (machines, providers, managed clusters, node
// pools, agent bindings, and migrated usage/audit records) natively in Cloud's
// per-org SQL store (PostgreSQL in production via cloud.OrgStore, isolated
// SQLite in local dev/unit tests). Zero SQLite-on-S3 replicas, zero xorm, and
// zero Casvisor envelopes.
package compute

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"zap-proto.io/zip"
)

// providerRecord is one org-owned BYOC cloud provider row in compute_provider.
// Plaintext secrets are never stored or returned here — CredentialsRef holds a
// KMS path or sealed handle only.
type providerRecord struct {
	Owner          string
	Name           string
	Project        string
	DisplayName    string
	Category       string
	Type           string
	Region         string
	State          string
	ProviderURL    string
	ClusterID      string
	CostReadScope  string
	CredentialsRef string
	CreatedTime    string
	UpdatedTime    string
}

// usageRecord preserves migrated Visor audit/usage rows and records native
// compute lifecycle events in Postgres.
type usageRecord struct {
	ID          string
	Owner       string
	Org         string
	UserName    string
	Method      string
	RequestURI  string
	Action      string
	ObjectJSON  string
	Status      string
	CreatedTime string
}

type computeStore struct {
	db *sql.DB
}

func openComputeStore(db *sql.DB) (*computeStore, error) {
	s := &computeStore{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *computeStore) Close() error { return s.db.Close() }

func (s *computeStore) migrate() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS compute_machine (
  owner        TEXT NOT NULL,
  name         TEXT NOT NULL,
  id           TEXT NOT NULL DEFAULT '',
  provider     TEXT NOT NULL DEFAULT '',
  display_name TEXT NOT NULL DEFAULT '',
  region       TEXT NOT NULL DEFAULT '',
  zone         TEXT NOT NULL DEFAULT '',
  type         TEXT NOT NULL DEFAULT '',
  size         TEXT NOT NULL DEFAULT '',
  state        TEXT NOT NULL DEFAULT '',
  image        TEXT NOT NULL DEFAULT '',
  os           TEXT NOT NULL DEFAULT '',
  public_ip    TEXT NOT NULL DEFAULT '',
  private_ip   TEXT NOT NULL DEFAULT '',
  cpu_size     TEXT NOT NULL DEFAULT '',
  mem_size     TEXT NOT NULL DEFAULT '',
  tag          TEXT NOT NULL DEFAULT '',
  created_time TEXT NOT NULL DEFAULT '',
  updated_time TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (owner, name)
);
CREATE TABLE IF NOT EXISTS compute_provider (
  owner           TEXT NOT NULL,
  name            TEXT NOT NULL,
  project         TEXT NOT NULL DEFAULT '',
  display_name    TEXT NOT NULL DEFAULT '',
  category        TEXT NOT NULL DEFAULT '',
  type            TEXT NOT NULL DEFAULT '',
  region          TEXT NOT NULL DEFAULT '',
  state           TEXT NOT NULL DEFAULT 'active',
  provider_url    TEXT NOT NULL DEFAULT '',
  cluster_id      TEXT NOT NULL DEFAULT '',
  cost_read_scope TEXT NOT NULL DEFAULT '',
  credentials_ref TEXT NOT NULL DEFAULT '',
  created_time    TEXT NOT NULL DEFAULT '',
  updated_time    TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (owner, name)
);
CREATE TABLE IF NOT EXISTS compute_node_pool (
  owner        TEXT NOT NULL,
  name         TEXT NOT NULL,
  provider     TEXT NOT NULL DEFAULT '',
  cluster_id   TEXT NOT NULL DEFAULT '',
  pool_id      TEXT NOT NULL DEFAULT '',
  size         TEXT NOT NULL DEFAULT '',
  count        INTEGER NOT NULL DEFAULT 0,
  min_nodes    INTEGER NOT NULL DEFAULT 0,
  max_nodes    INTEGER NOT NULL DEFAULT 0,
  auto_scale   INTEGER NOT NULL DEFAULT 0,
  state        TEXT NOT NULL DEFAULT '',
  created_time TEXT NOT NULL DEFAULT '',
  updated_time TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (owner, name)
);
CREATE INDEX IF NOT EXISTS ix_compute_node_pool_cluster
  ON compute_node_pool (owner, cluster_id);
CREATE TABLE IF NOT EXISTS compute_cluster (
  owner        TEXT NOT NULL,
  id           TEXT NOT NULL,
  name         TEXT NOT NULL,
  provider     TEXT NOT NULL DEFAULT '',
  region_slug  TEXT NOT NULL DEFAULT '',
  version      TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL DEFAULT '',
  tags_json    TEXT NOT NULL DEFAULT '[]',
  created_time TEXT NOT NULL DEFAULT '',
  updated_time TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (owner, id)
);
CREATE TABLE IF NOT EXISTS compute_agent_binding (
  owner        TEXT NOT NULL,
  name         TEXT NOT NULL,
  machine_id   TEXT NOT NULL DEFAULT '',
  org          TEXT NOT NULL DEFAULT '',
  agent_name   TEXT NOT NULL DEFAULT '',
  provider     TEXT NOT NULL DEFAULT '',
  public_ip    TEXT NOT NULL DEFAULT '',
  bot_version  TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL DEFAULT '',
  message      TEXT NOT NULL DEFAULT '',
  created_time TEXT NOT NULL DEFAULT '',
  updated_time TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (owner, name)
);
CREATE TABLE IF NOT EXISTS compute_usage_record (
  owner        TEXT NOT NULL,
  id           TEXT NOT NULL,
  org          TEXT NOT NULL DEFAULT '',
  user_name    TEXT NOT NULL DEFAULT '',
  method       TEXT NOT NULL DEFAULT '',
  request_uri  TEXT NOT NULL DEFAULT '',
  action       TEXT NOT NULL DEFAULT '',
  object_json  TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL DEFAULT '',
  created_time TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (owner, id)
);`
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return dialect.Of(s.db).Migrate(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ddl)
		return err
	})
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

// ---- machines ----

func (s *computeStore) listMachines(ctx context.Context, owner string) ([]visorMachine, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT owner, name, id, provider, display_name, region, zone, type, size, state,
       image, os, public_ip, private_ip, cpu_size, mem_size, tag, created_time
FROM compute_machine WHERE owner=$1 ORDER BY created_time DESC, name ASC`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []visorMachine
	for rows.Next() {
		var m visorMachine
		if err := rows.Scan(&m.Owner, &m.Name, &m.Id, &m.Provider, &m.DisplayName,
			&m.Region, &m.Zone, &m.Type, &m.Size, &m.State, &m.Image, &m.Os,
			&m.PublicIp, &m.PrivateIp, &m.CpuSize, &m.MemSize, &m.Tag, &m.CreatedTime); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *computeStore) getMachine(ctx context.Context, owner, name string) (visorMachine, bool, error) {
	var m visorMachine
	err := s.db.QueryRowContext(ctx, `
SELECT owner, name, id, provider, display_name, region, zone, type, size, state,
       image, os, public_ip, private_ip, cpu_size, mem_size, tag, created_time
FROM compute_machine WHERE owner=$1 AND (name=$2 OR id=$2) LIMIT 1`, owner, name).
		Scan(&m.Owner, &m.Name, &m.Id, &m.Provider, &m.DisplayName,
			&m.Region, &m.Zone, &m.Type, &m.Size, &m.State, &m.Image, &m.Os,
			&m.PublicIp, &m.PrivateIp, &m.CpuSize, &m.MemSize, &m.Tag, &m.CreatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return visorMachine{}, false, nil
	}
	if err != nil {
		return visorMachine{}, false, err
	}
	return m, true, nil
}

func (s *computeStore) upsertMachine(ctx context.Context, m visorMachine) error {
	if err := dialect.Text(m.Owner, m.Name, m.Id, m.Provider, m.DisplayName, m.Region, m.Zone, m.Type, m.Size, m.State, m.Image, m.Os, m.PublicIp, m.PrivateIp, m.CpuSize, m.MemSize, m.Tag, m.CreatedTime); err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	now := nowRFC3339()
	if m.CreatedTime == "" {
		m.CreatedTime = now
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
INSERT INTO compute_machine
  (owner, name, id, provider, display_name, region, zone, type, size, state, image, os, public_ip, private_ip, cpu_size, mem_size, tag, created_time, updated_time)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
ON CONFLICT (owner, name) DO UPDATE SET
  id=excluded.id, provider=excluded.provider, display_name=excluded.display_name,
  region=excluded.region, zone=excluded.zone, type=excluded.type, size=excluded.size,
  state=excluded.state, image=excluded.image, os=excluded.os,
  public_ip=excluded.public_ip, private_ip=excluded.private_ip,
  cpu_size=excluded.cpu_size, mem_size=excluded.mem_size, tag=excluded.tag,
  updated_time=excluded.updated_time`,
		m.Owner, m.Name, m.Id, m.Provider, m.DisplayName, m.Region, m.Zone, m.Type, m.Size,
		m.State, m.Image, m.Os, m.PublicIp, m.PrivateIp, m.CpuSize, m.MemSize, m.Tag, m.CreatedTime, now)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *computeStore) deleteMachine(ctx context.Context, owner, name string) (bool, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM compute_machine WHERE owner=$1 AND (name=$2 OR id=$2)`, owner, name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ---- providers ----

func (s *computeStore) listProviders(ctx context.Context, owner string) ([]providerRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT owner, name, project, display_name, category, type, region, state,
       provider_url, cluster_id, cost_read_scope, credentials_ref, created_time, updated_time
FROM compute_provider WHERE owner=$1 ORDER BY name ASC`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []providerRecord
	for rows.Next() {
		var p providerRecord
		if err := rows.Scan(&p.Owner, &p.Name, &p.Project, &p.DisplayName, &p.Category,
			&p.Type, &p.Region, &p.State, &p.ProviderURL, &p.ClusterID, &p.CostReadScope,
			&p.CredentialsRef, &p.CreatedTime, &p.UpdatedTime); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *computeStore) upsertProvider(ctx context.Context, p providerRecord) error {
	if err := dialect.Text(p.Owner, p.Name, p.Project, p.DisplayName, p.Category, p.Type, p.Region, p.State, p.ProviderURL, p.ClusterID, p.CostReadScope, p.CredentialsRef); err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	now := nowRFC3339()
	if p.CreatedTime == "" {
		p.CreatedTime = now
	}
	if p.State == "" {
		p.State = "active"
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
INSERT INTO compute_provider
  (owner, name, project, display_name, category, type, region, state, provider_url, cluster_id, cost_read_scope, credentials_ref, created_time, updated_time)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
ON CONFLICT (owner, name) DO UPDATE SET
  project=excluded.project, display_name=excluded.display_name, category=excluded.category,
  type=excluded.type, region=excluded.region, state=excluded.state,
  provider_url=excluded.provider_url, cluster_id=excluded.cluster_id,
  cost_read_scope=excluded.cost_read_scope, credentials_ref=excluded.credentials_ref,
  updated_time=excluded.updated_time`,
		p.Owner, p.Name, p.Project, p.DisplayName, p.Category, p.Type, p.Region, p.State,
		p.ProviderURL, p.ClusterID, p.CostReadScope, p.CredentialsRef, p.CreatedTime, now)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *computeStore) deleteProvider(ctx context.Context, owner, name string) (bool, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM compute_provider WHERE owner=$1 AND name=$2`, owner, name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ---- node pools ----

type storedNodePool struct {
	Owner    string
	Provider string
	visorNodePool
}

func (s *computeStore) listNodePools(ctx context.Context, owner string) ([]storedNodePool, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT owner, name, provider, cluster_id, pool_id, size, count, min_nodes, max_nodes, auto_scale, state, created_time
FROM compute_node_pool WHERE owner=$1 ORDER BY cluster_id ASC, name ASC`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []storedNodePool
	for rows.Next() {
		var p storedNodePool
		var auto int
		if err := rows.Scan(&p.Owner, &p.Name, &p.Provider, &p.ClusterID, &p.PoolID,
			&p.Size, &p.Count, &p.MinNodes, &p.MaxNodes, &auto, &p.State, &p.CreatedTime); err != nil {
			return nil, err
		}
		p.AutoScale = auto != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *computeStore) getNodePool(ctx context.Context, owner, poolKey string) (storedNodePool, bool, error) {
	var p storedNodePool
	var auto int
	err := s.db.QueryRowContext(ctx, `
SELECT owner, name, provider, cluster_id, pool_id, size, count, min_nodes, max_nodes, auto_scale, state, created_time
FROM compute_node_pool WHERE owner=$1 AND (name=$2 OR pool_id=$2) LIMIT 1`, owner, poolKey).
		Scan(&p.Owner, &p.Name, &p.Provider, &p.ClusterID, &p.PoolID,
			&p.Size, &p.Count, &p.MinNodes, &p.MaxNodes, &auto, &p.State, &p.CreatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return storedNodePool{}, false, nil
	}
	if err != nil {
		return storedNodePool{}, false, err
	}
	p.AutoScale = auto != 0
	return p, true, nil
}

func (s *computeStore) upsertNodePool(ctx context.Context, p storedNodePool) error {
	if err := dialect.Text(p.Owner, p.Name, p.Provider, p.ClusterID, p.PoolID, p.Size, p.State); err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	now := nowRFC3339()
	if p.CreatedTime == "" {
		p.CreatedTime = now
	}
	auto := 0
	if p.AutoScale {
		auto = 1
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
INSERT INTO compute_node_pool
  (owner, name, provider, cluster_id, pool_id, size, count, min_nodes, max_nodes, auto_scale, state, created_time, updated_time)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
ON CONFLICT (owner, name) DO UPDATE SET
  provider=excluded.provider, cluster_id=excluded.cluster_id, pool_id=excluded.pool_id,
  size=excluded.size, count=excluded.count, min_nodes=excluded.min_nodes,
  max_nodes=excluded.max_nodes, auto_scale=excluded.auto_scale, state=excluded.state,
  updated_time=excluded.updated_time`,
		p.Owner, p.Name, p.Provider, p.ClusterID, p.PoolID, p.Size, p.Count,
		p.MinNodes, p.MaxNodes, auto, p.State, p.CreatedTime, now)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *computeStore) deleteNodePool(ctx context.Context, owner, poolKey string) (bool, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM compute_node_pool WHERE owner=$1 AND (name=$2 OR pool_id=$2)`, owner, poolKey)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ---- managed clusters ----

func (s *computeStore) listClusters(ctx context.Context, owner string) ([]visorKubernetesCluster, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, name, region_slug, status, tags_json
FROM compute_cluster WHERE owner=$1 ORDER BY created_time DESC, name ASC`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []visorKubernetesCluster
	for rows.Next() {
		var c visorKubernetesCluster
		var tagsJSON string
		if err := rows.Scan(&c.ID, &c.Name, &c.RegionSlug, &c.Status, &tagsJSON); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(tagsJSON), &c.Tags)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *computeStore) getCluster(ctx context.Context, owner, id string) (visorKubernetesCluster, bool, error) {
	var c visorKubernetesCluster
	var tagsJSON string
	err := s.db.QueryRowContext(ctx, `
SELECT id, name, region_slug, status, tags_json
FROM compute_cluster WHERE owner=$1 AND (id=$2 OR name=$2) LIMIT 1`, owner, id).
		Scan(&c.ID, &c.Name, &c.RegionSlug, &c.Status, &tagsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return visorKubernetesCluster{}, false, nil
	}
	if err != nil {
		return visorKubernetesCluster{}, false, err
	}
	_ = json.Unmarshal([]byte(tagsJSON), &c.Tags)
	return c, true, nil
}

func (s *computeStore) upsertCluster(ctx context.Context, owner, provider, version string, c visorKubernetesCluster) error {
	if err := dialect.Text(owner, c.ID, c.Name, provider, c.RegionSlug, version, c.Status); err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	tagsBytes, _ := json.Marshal(c.Tags)
	if len(tagsBytes) == 0 || string(tagsBytes) == "null" {
		tagsBytes = []byte("[]")
	}
	now := nowRFC3339()
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
INSERT INTO compute_cluster
  (owner, id, name, provider, region_slug, version, status, tags_json, created_time, updated_time)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (owner, id) DO UPDATE SET
  name=excluded.name, provider=excluded.provider, region_slug=excluded.region_slug,
  version=excluded.version, status=excluded.status, tags_json=excluded.tags_json,
  updated_time=excluded.updated_time`,
		owner, c.ID, c.Name, provider, c.RegionSlug, version, c.Status, string(tagsBytes), now, now)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *computeStore) deleteCluster(ctx context.Context, owner, id string) (bool, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	_, _ = tx.ExecContext(ctx, `DELETE FROM compute_node_pool WHERE owner=$1 AND cluster_id=$2`, owner, id)
	res, err := tx.ExecContext(ctx, `DELETE FROM compute_cluster WHERE owner=$1 AND (id=$2 OR name=$2)`, owner, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ---- agent bindings ----

func (s *computeStore) listAgentBindings(ctx context.Context, owner string) ([]agentBinding, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT owner, name, machine_id, org, agent_name, provider, public_ip, bot_version, status, message, created_time, updated_time
FROM compute_agent_binding WHERE owner=$1 ORDER BY name ASC`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []agentBinding
	for rows.Next() {
		var b agentBinding
		if err := rows.Scan(&b.Owner, &b.Name, &b.MachineId, &b.Org, &b.AgentName,
			&b.Provider, &b.PublicIp, &b.BotVersion, &b.Status, &b.Message,
			&b.CreatedTime, &b.UpdatedTime); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *computeStore) getAgentBinding(ctx context.Context, owner, name string) (agentBinding, bool, error) {
	var b agentBinding
	err := s.db.QueryRowContext(ctx, `
SELECT owner, name, machine_id, org, agent_name, provider, public_ip, bot_version, status, message, created_time, updated_time
FROM compute_agent_binding WHERE owner=$1 AND name=$2 LIMIT 1`, owner, name).
		Scan(&b.Owner, &b.Name, &b.MachineId, &b.Org, &b.AgentName,
			&b.Provider, &b.PublicIp, &b.BotVersion, &b.Status, &b.Message,
			&b.CreatedTime, &b.UpdatedTime)
	if errors.Is(err, sql.ErrNoRows) {
		return agentBinding{}, false, nil
	}
	if err != nil {
		return agentBinding{}, false, err
	}
	return b, true, nil
}

func (s *computeStore) upsertAgentBinding(ctx context.Context, b agentBinding) (agentBinding, error) {
	if err := dialect.Text(b.Owner, b.Name, b.MachineId, b.Org, b.AgentName, b.Provider, b.PublicIp, b.BotVersion, b.Status, b.Message); err != nil {
		return agentBinding{}, zip.ErrBadRequest(err.Error())
	}
	now := nowRFC3339()
	if b.CreatedTime == "" {
		b.CreatedTime = now
	}
	b.UpdatedTime = now
	if b.Org == "" {
		b.Org = b.Owner
	}
	if b.MachineId == "" {
		b.MachineId = b.Owner + "/" + b.Name
	}
	if b.Status == "" {
		b.Status = "Pending"
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return agentBinding{}, err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
INSERT INTO compute_agent_binding
  (owner, name, machine_id, org, agent_name, provider, public_ip, bot_version, status, message, created_time, updated_time)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
ON CONFLICT (owner, name) DO UPDATE SET
  machine_id=excluded.machine_id, org=excluded.org, agent_name=excluded.agent_name,
  provider=excluded.provider, public_ip=excluded.public_ip, bot_version=excluded.bot_version,
  status=excluded.status, message=excluded.message, updated_time=excluded.updated_time`,
		b.Owner, b.Name, b.MachineId, b.Org, b.AgentName, b.Provider, b.PublicIp,
		b.BotVersion, b.Status, b.Message, b.CreatedTime, b.UpdatedTime)
	if err != nil {
		return agentBinding{}, err
	}
	if err := tx.Commit(); err != nil {
		return agentBinding{}, err
	}
	return b, nil
}

func (s *computeStore) deleteAgentBinding(ctx context.Context, owner, name string) error {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM compute_agent_binding WHERE owner=$1 AND name=$2`, owner, name); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- usage / audit records ----

func (s *computeStore) upsertUsageRecord(ctx context.Context, r usageRecord) error {
	if strings.TrimSpace(r.ID) == "" {
		return fmt.Errorf("usage record id required")
	}
	if err := dialect.Text(r.Owner, r.ID, r.Org, r.UserName, r.Method, r.RequestURI, r.Action, r.ObjectJSON, r.Status, r.CreatedTime); err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	if r.CreatedTime == "" {
		r.CreatedTime = nowRFC3339()
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
INSERT INTO compute_usage_record
  (owner, id, org, user_name, method, request_uri, action, object_json, status, created_time)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (owner, id) DO NOTHING`,
		r.Owner, r.ID, r.Org, r.UserName, r.Method, r.RequestURI, r.Action, r.ObjectJSON, r.Status, r.CreatedTime)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *computeStore) countUsageRecords(ctx context.Context, owner string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM compute_usage_record WHERE owner=$1`, owner).Scan(&n)
	return n, err
}
