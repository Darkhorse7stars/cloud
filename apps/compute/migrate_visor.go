// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// migrate_visor.go implements a one-shot, idempotent SQLite → Cloud Postgres
// migration helper for retiring deploy/visor and its s3://visor-db SQLite
// replicas without losing any tenant compute records.
//
// It matches the exact xorm SQLite schema in live s3://visor-db/orgs/<org>/visor.db
// (including xorm's cluster_i_d / pool_i_d column names) and uses Cloud's already-
// linked hanzo.ai/sqlite driver. Plaintext credentials (machine.remote_password,
// provider.client_secret) are NEVER copied into Postgres; if a provider carried
// a secret, CredentialsRef is stamped with a KMS migration marker so operators
// re-bind the secret through Hanzo KMS.
package compute

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	_ "hanzo.ai/sqlite"
)

// MigrationReport summarizes one idempotent visor.db → Cloud Postgres import.
type MigrationReport struct {
	Org           string `json:"org"`
	Machines      int    `json:"machines"`
	Providers     int    `json:"providers"`
	NodePools     int    `json:"nodePools"`
	AgentBindings int    `json:"agentBindings"`
	UsageRecords  int    `json:"usageRecords"`
}

// MigrateVisorSQLite imports all compute records from a legacy Visor SQLite
// database file (e.g. downloaded from s3://visor-db/orgs/<org>/visor.db) into
// Cloud's native Postgres computeStore. Safe to run repeatedly (idempotent
// upsert / ON CONFLICT DO NOTHING).
func MigrateVisorSQLite(ctx context.Context, sqlitePath, org string, dst *computeStore) (MigrationReport, error) {
	rep := MigrationReport{Org: org}
	if dst == nil {
		return rep, fmt.Errorf("migrate visor: nil destination store")
	}
	if strings.TrimSpace(sqlitePath) == "" {
		return rep, fmt.Errorf("migrate visor: empty sqlite path")
	}

	dsn := sqlitePath
	if !strings.HasPrefix(dsn, "file:") {
		dsn = "file:" + sqlitePath + "?mode=ro"
	}
	src, err := sql.Open("sqlite", dsn)
	if err != nil {
		return rep, fmt.Errorf("migrate visor: open %s: %w", sqlitePath, err)
	}
	defer func() { _ = src.Close() }()

	tables, err := sqliteTables(ctx, src)
	if err != nil {
		return rep, fmt.Errorf("migrate visor: list tables: %w", err)
	}

	if tables["machine"] {
		n, err := migrateMachines(ctx, src, org, dst)
		if err != nil {
			return rep, err
		}
		rep.Machines = n
	}
	if tables["provider"] {
		n, err := migrateProviders(ctx, src, org, dst)
		if err != nil {
			return rep, err
		}
		rep.Providers = n
	}
	if tables["node_pool"] {
		n, err := migrateNodePools(ctx, src, org, dst)
		if err != nil {
			return rep, err
		}
		rep.NodePools = n
	}
	if tables["agent_binding"] {
		n, err := migrateAgentBindings(ctx, src, org, dst)
		if err != nil {
			return rep, err
		}
		rep.AgentBindings = n
	}
	if tables["record"] {
		n, err := migrateUsageRecords(ctx, src, org, dst)
		if err != nil {
			return rep, err
		}
		rep.UsageRecords = n
	}
	return rep, nil
}

// MigrateVisorDir walks a downloaded s3://visor-db/orgs directory
// (<orgsDir>/<org>/visor.db), skips "_global" lease tables, and migrates every
// org database into its native Cloud Postgres computeStore.
func MigrateVisorDir(ctx context.Context, orgsDir string, openOrg func(org string) (*computeStore, error)) ([]MigrationReport, error) {
	entries, err := os.ReadDir(orgsDir)
	if err != nil {
		return nil, fmt.Errorf("migrate visor dir %s: %w", orgsDir, err)
	}
	var reports []MigrationReport
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		org := e.Name()
		if org == "_global" || strings.HasPrefix(org, ".") {
			continue
		}
		dbPath := filepath.Join(orgsDir, org, "visor.db")
		if _, err := os.Stat(dbPath); err != nil {
			continue
		}
		st, err := openOrg(org)
		if err != nil {
			return reports, fmt.Errorf("open store for org %s: %w", org, err)
		}
		rep, err := MigrateVisorSQLite(ctx, dbPath, org, st)
		if err != nil {
			return reports, err
		}
		reports = append(reports, rep)
	}
	return reports, nil
}

func sqliteTables(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func ns(v sql.NullString) string { return strings.TrimSpace(v.String) }

func migrateMachines(ctx context.Context, src *sql.DB, fallbackOrg string, dst *computeStore) (int, error) {
	rows, err := src.QueryContext(ctx, `
SELECT owner, name, id, provider, display_name, region, zone, type, size, state,
       image, os, public_ip, private_ip, cpu_size, mem_size, tag, created_time
FROM machine`)
	if err != nil {
		return 0, fmt.Errorf("migrate visor machines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var owner, name, id, prov, disp, reg, zone, typ, sz, st, img, osName, pub, priv, cpu, mem, tag, ct sql.NullString
		if err := rows.Scan(&owner, &name, &id, &prov, &disp, &reg, &zone, &typ, &sz, &st,
			&img, &osName, &pub, &priv, &cpu, &mem, &tag, &ct); err != nil {
			return count, err
		}
		m := visorMachine{
			Owner:       cmp.Or(ns(owner), fallbackOrg),
			Name:        ns(name),
			Id:          ns(id),
			Provider:    ns(prov),
			DisplayName: ns(disp),
			Region:      ns(reg),
			Zone:        ns(zone),
			Type:        ns(typ),
			Size:        ns(sz),
			State:       ns(st),
			Image:       ns(img),
			Os:          ns(osName),
			PublicIp:    ns(pub),
			PrivateIp:   ns(priv),
			CpuSize:     ns(cpu),
			MemSize:     ns(mem),
			Tag:         ns(tag),
			CreatedTime: ns(ct),
		}
		if m.Name == "" {
			continue
		}
		if err := dst.upsertMachine(ctx, m); err != nil {
			return count, err
		}
		count++
	}
	return count, rows.Err()
}

func migrateProviders(ctx context.Context, src *sql.DB, fallbackOrg string, dst *computeStore) (int, error) {
	rows, err := src.QueryContext(ctx, `
SELECT owner, name, project, display_name, category, type, region, state,
       provider_url, cluster_i_d, cost_read_scope, created_time, updated_time,
       CASE WHEN COALESCE(client_secret, '') != '' THEN 1 ELSE 0 END
FROM provider`)
	if err != nil {
		return 0, fmt.Errorf("migrate visor providers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var owner, name, proj, disp, cat, typ, reg, st, purl, cid, crs, ct, ut sql.NullString
		var hasSecret int
		if err := rows.Scan(&owner, &name, &proj, &disp, &cat, &typ, &reg, &st,
			&purl, &cid, &crs, &ct, &ut, &hasSecret); err != nil {
			return count, err
		}
		pOwner := cmp.Or(ns(owner), fallbackOrg)
		pName := ns(name)
		if pName == "" {
			continue
		}
		credRef := ""
		if hasSecret != 0 {
			// Never copy plaintext client_secret into Postgres; record the canonical
			// KMS path where the rotated provider credential should live.
			credRef = fmt.Sprintf("kms://%s/compute/providers/%s", pOwner, pName)
		}
		if err := dst.upsertProvider(ctx, providerRecord{
			Owner:          pOwner,
			Name:           pName,
			Project:        ns(proj),
			DisplayName:    ns(disp),
			Category:       ns(cat),
			Type:           ns(typ),
			Region:         ns(reg),
			State:          ns(st),
			ProviderURL:    ns(purl),
			ClusterID:      ns(cid),
			CostReadScope:  ns(crs),
			CredentialsRef: credRef,
			CreatedTime:    ns(ct),
			UpdatedTime:    ns(ut),
		}); err != nil {
			return count, err
		}
		count++
	}
	return count, rows.Err()
}

func migrateNodePools(ctx context.Context, src *sql.DB, fallbackOrg string, dst *computeStore) (int, error) {
	rows, err := src.QueryContext(ctx, `
SELECT owner, name, provider, cluster_i_d, pool_i_d, size,
       COALESCE(count, 0), COALESCE(min_nodes, 0), COALESCE(max_nodes, 0),
       COALESCE(auto_scale, 0), state, created_time
FROM node_pool`)
	if err != nil {
		return 0, fmt.Errorf("migrate visor node_pools: %w", err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var owner, name, prov, cid, pid, sz, st, ct sql.NullString
		var cnt, minN, maxN, auto int
		if err := rows.Scan(&owner, &name, &prov, &cid, &pid, &sz, &cnt, &minN, &maxN, &auto, &st, &ct); err != nil {
			return count, err
		}
		pName := ns(name)
		if pName == "" {
			continue
		}
		if err := dst.upsertNodePool(ctx, storedNodePool{
			Owner:    cmp.Or(ns(owner), fallbackOrg),
			Provider: ns(prov),
			visorNodePool: visorNodePool{
				Name:        pName,
				CreatedTime: ns(ct),
				ClusterID:   ns(cid),
				PoolID:      ns(pid),
				Size:        ns(sz),
				Count:       cnt,
				MinNodes:    minN,
				MaxNodes:    maxN,
				AutoScale:   auto != 0,
				State:       ns(st),
			},
		}); err != nil {
			return count, err
		}
		count++
	}
	return count, rows.Err()
}

func migrateAgentBindings(ctx context.Context, src *sql.DB, fallbackOrg string, dst *computeStore) (int, error) {
	rows, err := src.QueryContext(ctx, `
SELECT owner, name, machine_id, org, agent_name, provider, public_ip,
       bot_version, status, message, created_time, updated_time
FROM agent_binding`)
	if err != nil {
		return 0, fmt.Errorf("migrate visor agent_bindings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var owner, name, mid, org, ag, prov, pub, ver, st, msg, ct, ut sql.NullString
		if err := rows.Scan(&owner, &name, &mid, &org, &ag, &prov, &pub, &ver, &st, &msg, &ct, &ut); err != nil {
			return count, err
		}
		bName := ns(name)
		if bName == "" {
			continue
		}
		if _, err := dst.upsertAgentBinding(ctx, agentBinding{
			Owner:       cmp.Or(ns(owner), fallbackOrg),
			Name:        bName,
			MachineId:   ns(mid),
			Org:         cmp.Or(ns(org), fallbackOrg),
			AgentName:   ns(ag),
			Provider:    ns(prov),
			PublicIp:    ns(pub),
			BotVersion:  ns(ver),
			Status:      ns(st),
			Message:     ns(msg),
			CreatedTime: ns(ct),
			UpdatedTime: ns(ut),
		}); err != nil {
			return count, err
		}
		count++
	}
	return count, rows.Err()
}

func migrateUsageRecords(ctx context.Context, src *sql.DB, fallbackOrg string, dst *computeStore) (int, error) {
	rows, err := src.QueryContext(ctx, `
SELECT id, owner, organization, user, method, request_uri, action, object, response, created_time
FROM record`)
	if err != nil {
		return 0, fmt.Errorf("migrate visor records: %w", err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var id int64
		var owner, org, user, method, uri, action, obj, resp, ct sql.NullString
		if err := rows.Scan(&id, &owner, &org, &user, &method, &uri, &action, &obj, &resp, &ct); err != nil {
			return count, err
		}
		if err := dst.upsertUsageRecord(ctx, usageRecord{
			ID:          "visor-" + strconv.FormatInt(id, 10),
			Owner:       cmp.Or(ns(owner), fallbackOrg),
			Org:         cmp.Or(ns(org), fallbackOrg),
			UserName:    ns(user),
			Method:      ns(method),
			RequestURI:  ns(uri),
			Action:      ns(action),
			ObjectJSON:  ns(obj),
			Status:      ns(resp),
			CreatedTime: ns(ct),
		}); err != nil {
			return count, err
		}
		count++
	}
	return count, rows.Err()
}
