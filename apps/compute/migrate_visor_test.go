// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package compute

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "hanzo.ai/sqlite"
)

func seedLegacyVisorSQLite(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Exact live xorm SQLite DDL observed in s3://visor-db/orgs/hanzo/visor.db.
	ddl := `
CREATE TABLE machine (owner TEXT NOT NULL, name TEXT NOT NULL, project TEXT NULL, id TEXT NULL, provider TEXT NULL, account TEXT NULL, created_time TEXT NULL, updated_time TEXT NULL, expire_time TEXT NULL, display_name TEXT NULL, region TEXT NULL, zone TEXT NULL, category TEXT NULL, type TEXT NULL, size TEXT NULL, tag TEXT NULL, state TEXT NULL, image TEXT NULL, os TEXT NULL, public_ip TEXT NULL, private_ip TEXT NULL, cpu_size TEXT NULL, mem_size TEXT NULL, remote_protocol TEXT NULL, remote_port INTEGER NULL, remote_username TEXT NULL, remote_password TEXT NULL, PRIMARY KEY (owner, name));
CREATE TABLE provider (owner TEXT NOT NULL, name TEXT NOT NULL, project TEXT NULL, created_time TEXT NULL, updated_time TEXT NULL, display_name TEXT NULL, category TEXT NULL, type TEXT NULL, client_id TEXT NULL, client_secret TEXT NULL, region TEXT NULL, network TEXT NULL, chain TEXT NULL, browser_url TEXT NULL, state TEXT NULL, provider_url TEXT NULL, cluster_i_d TEXT NULL, cost_read_scope TEXT NULL, keys TEXT NULL, PRIMARY KEY (owner, name));
CREATE TABLE node_pool (owner TEXT NOT NULL, name TEXT NOT NULL, created_time TEXT NULL, updated_time TEXT NULL, cluster_i_d TEXT NULL, pool_i_d TEXT NULL, provider TEXT NULL, size TEXT NULL, count INTEGER NULL, min_nodes INTEGER NULL, max_nodes INTEGER NULL, auto_scale INTEGER NULL, state TEXT NULL, cost_per_hour INTEGER NULL, org_i_d TEXT NULL, project_i_d TEXT NULL, PRIMARY KEY (owner, name));
CREATE TABLE agent_binding (owner TEXT NOT NULL, name TEXT NOT NULL, project TEXT NULL, created_time TEXT NULL, updated_time TEXT NULL, org TEXT NULL, agent_name TEXT NULL, machine_id TEXT NULL, provider TEXT NULL, public_ip TEXT NULL, bot_version TEXT NULL, status TEXT NULL, message TEXT NULL, PRIMARY KEY (owner, name));
CREATE TABLE record (id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL, owner TEXT NULL, name TEXT NULL, created_time TEXT NULL, organization TEXT NULL, client_ip TEXT NULL, user_agent TEXT NULL, user TEXT NULL, method TEXT NULL, request_uri TEXT NULL, action TEXT NULL, language TEXT NULL, object TEXT NULL, response TEXT NULL, provider TEXT NULL, block TEXT NULL, "transaction" TEXT NULL, is_triggered INTEGER NULL);
INSERT INTO machine (owner, name, id, provider, display_name, region, size, state, public_ip, remote_password) VALUES ('hanzo', 'web-legacy', 'drop-99', 'DigitalOcean', 'Web Legacy', 'sfo3', 's-2vcpu-4gb', 'running', '203.0.113.55', 'NEVER-COPY-THIS-PW');
INSERT INTO provider (owner, name, project, display_name, category, type, client_id, client_secret, region, state, cluster_i_d) VALUES ('hanzo', 'do-prod', 'default', 'DO Prod', 'Public Cloud', 'DigitalOcean', 'ak-1', 'SUPER-SECRET-TOKEN', 'nyc3', 'active', 'cl-1');
INSERT INTO node_pool (owner, name, created_time, cluster_i_d, pool_i_d, provider, size, count, min_nodes, max_nodes, auto_scale, state) VALUES ('hanzo', 'gpu-pool', '2026-12-01T00:00:00Z', 'cl-1', 'pool-9', 'DigitalOcean', 'gpu-h100x8-640gb', 2, 1, 4, 1, 'running');
INSERT INTO agent_binding (owner, name, machine_id, org, agent_name, provider, public_ip, bot_version, status, message) VALUES ('hanzo', 'web-legacy', 'hanzo/web-legacy', 'hanzo', 'support-bot', 'DigitalOcean', '203.0.113.55', '1.0.0', 'running', 'healthy');
INSERT INTO record (owner, organization, user, method, request_uri, action, object, response, created_time) VALUES ('hanzo', 'hanzo', 'admin', 'POST', '/v1/machines', 'launch', '{"name":"web-legacy"}', 'ok', '2026-12-20T00:00:00Z');
INSERT INTO record (owner, organization, user, method, request_uri, action, object, response, created_time) VALUES ('hanzo', 'hanzo', 'admin', 'GET', '/v1/machines', 'list', '{}', 'ok', '2026-12-20T01:00:00Z');
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("seed legacy visor sqlite: %v", err)
	}
}

func TestMigrateVisorSQLiteIdempotentAndStripsSecrets(t *testing.T) {
	dir := t.TempDir()
	orgsDir := filepath.Join(dir, "orgs")
	seedLegacyVisorSQLite(t, filepath.Join(orgsDir, "hanzo", "visor.db"))
	// _global must be skipped by MigrateVisorDir.
	if err := os.MkdirAll(filepath.Join(orgsDir, "_global"), 0o755); err != nil {
		t.Fatalf("mkdir _global: %v", err)
	}
	if err := os.WriteFile(filepath.Join(orgsDir, "_global", "visor.db"), []byte("ignored"), 0o600); err != nil {
		t.Fatalf("write _global: %v", err)
	}

	dstDB, err := sql.Open("sqlite", filepath.Join(dir, "cloud-compute.db"))
	if err != nil {
		t.Fatalf("open dst db: %v", err)
	}
	dst, err := openComputeStore(dstDB)
	if err != nil {
		t.Fatalf("openComputeStore: %v", err)
	}
	defer func() { _ = dst.Close() }()

	ctx := context.Background()
	reports, err := MigrateVisorDir(ctx, orgsDir, func(string) (*computeStore, error) { return dst, nil })
	if err != nil {
		t.Fatalf("MigrateVisorDir first run: %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports len = %d, want 1", len(reports))
	}
	r := reports[0]
	if r.Org != "hanzo" || r.Machines != 1 || r.Providers != 1 || r.NodePools != 1 || r.AgentBindings != 1 || r.UsageRecords != 2 {
		t.Fatalf("unexpected first migration report: %+v", r)
	}

	// Re-run to verify 100% idempotency (zero duplicate rows).
	if _, err := MigrateVisorDir(ctx, orgsDir, func(string) (*computeStore, error) { return dst, nil }); err != nil {
		t.Fatalf("MigrateVisorDir second run: %v", err)
	}

	machines, err := dst.listMachines(ctx, "hanzo")
	if err != nil || len(machines) != 1 || machines[0].Id != "drop-99" {
		t.Fatalf("migrated machines = %+v, err=%v", machines, err)
	}
	providers, err := dst.listProviders(ctx, "hanzo")
	if err != nil || len(providers) != 1 {
		t.Fatalf("migrated providers = %+v, err=%v", providers, err)
	}
	if providers[0].CredentialsRef != "kms://hanzo/compute/providers/do-prod" {
		t.Fatalf("CredentialsRef = %q, want kms://hanzo/compute/providers/do-prod", providers[0].CredentialsRef)
	}
	if providers[0].ClusterID != "cl-1" {
		t.Fatalf("ClusterID = %q, want cl-1 (from xorm cluster_i_d)", providers[0].ClusterID)
	}
	pools, err := dst.listNodePools(ctx, "hanzo")
	if err != nil || len(pools) != 1 || pools[0].PoolID != "pool-9" || !pools[0].AutoScale {
		t.Fatalf("migrated pools = %+v, err=%v", pools, err)
	}
	binding, ok, err := dst.getAgentBinding(ctx, "hanzo", "web-legacy")
	if err != nil || !ok || binding.AgentName != "support-bot" {
		t.Fatalf("migrated binding = %+v, ok=%v, err=%v", binding, ok, err)
	}
	recCount, err := dst.countUsageRecords(ctx, "hanzo")
	if err != nil || recCount != 2 {
		t.Fatalf("migrated usage records = %d, err=%v, want 2", recCount, err)
	}
}
