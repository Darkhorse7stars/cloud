// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package localstore implements the embedded encrypted-SQLite event store used
// by single-box local OSS deployments when no ClickHouse datastore or NATS bus
// is configured. Cluster deployments never open this package's store.
package localstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
	_ "hanzo.ai/sqlite"
)

// Row is one normalized fact stored locally in encrypted SQLite.
type Row struct {
	Org         string
	Signal      string
	Time        time.Time
	ID          string
	Name        string
	Kind        string
	Message     string
	Severity    uint8
	Duration    uint64
	Product     string
	Env         string
	Service     string
	Release     string
	URL         string
	Path        string
	DistinctID  string
	AnonymousID string
	SessionID   string
	Attributes  map[string]string
}

// Counts holds aggregated web and commerce overview metrics for one org/window.
type Counts struct {
	Pageviews int64
	Visitors  int64
	Sessions  int64
	Orders    int64
	Revenue   float64
}

// Store persists local events in an encrypted SQLite database via locus.
type Store struct {
	db *sql.DB
}

// Open opens and migrates the local event SQLite database under dir.
func Open(ctx context.Context, dir string) (*Store, error) {
	if dir == "" {
		return nil, fmt.Errorf("localstore: CLOUD_DATA_DIR is required")
	}
	st, err := locus.Use(ctx, nil, namespace.System(), "event", dir, func(db *sql.DB) (*Store, error) {
		s := &Store{db: db}
		if err := s.migrate(ctx); err != nil {
			return nil, err
		}
		return s, nil
	})
	if err != nil {
		return nil, fmt.Errorf("localstore: open: %w", err)
	}
	return st, nil
}

// Close closes the underlying database handle.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS event_fact (
  org             TEXT NOT NULL,
  signal          TEXT NOT NULL,
  time_ns         BIGINT NOT NULL,
  id              TEXT NOT NULL,
  name            TEXT NOT NULL,
  kind            TEXT NOT NULL DEFAULT '',
  message         TEXT NOT NULL DEFAULT '',
  severity        INTEGER NOT NULL DEFAULT 0,
  duration        BIGINT NOT NULL DEFAULT 0,
  product         TEXT NOT NULL DEFAULT '',
  env             TEXT NOT NULL DEFAULT '',
  service         TEXT NOT NULL DEFAULT '',
  release         TEXT NOT NULL DEFAULT '',
  url             TEXT NOT NULL DEFAULT '',
  path            TEXT NOT NULL DEFAULT '',
  distinct_id     TEXT NOT NULL DEFAULT '',
  anonymous_id    TEXT NOT NULL DEFAULT '',
  session_id      TEXT NOT NULL DEFAULT '',
  attributes_json TEXT NOT NULL DEFAULT '{}',
  PRIMARY KEY (org, signal, id)
);
CREATE INDEX IF NOT EXISTS ix_event_fact_org_sig_time ON event_fact(org, signal, time_ns DESC);`
	return dialect.Of(s.db).Migrate(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ddl)
		return err
	})
}

// Insert writes a batch of normalized rows synchronously inside one transaction.
func (s *Store) Insert(ctx context.Context, rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO event_fact (
			org, signal, time_ns, id, name, kind, message, severity, duration,
			product, env, service, release, url, path, distinct_id, anonymous_id, session_id, attributes_json
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
		ON CONFLICT(org, signal, id) DO NOTHING`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, r := range rows {
		if strings.TrimSpace(r.Org) == "" {
			return fmt.Errorf("refusing unattributed event")
		}
		attrs := "{}"
		if len(r.Attributes) > 0 {
			if b, merr := json.Marshal(r.Attributes); merr == nil {
				attrs = string(b)
			}
		}
		ts := r.Time
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		if _, err := stmt.ExecContext(ctx,
			r.Org, r.Signal, ts.UTC().UnixNano(), r.ID, r.Name, r.Kind, r.Message,
			int(r.Severity), int64(r.Duration), r.Product, r.Env, r.Service, r.Release,
			r.URL, r.Path, r.DistinctID, r.AnonymousID, r.SessionID, attrs,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Recent returns up to limit rows for org and signal, newest first.
func (s *Store) Recent(ctx context.Context, org, signal string, limit int) ([]Row, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, time_ns, name, kind, distinct_id, session_id, product, url, path, attributes_json
		FROM event_fact
		WHERE org = $1 AND signal = $2
		ORDER BY time_ns DESC
		LIMIT $3`, org, signal, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]Row, 0, min(limit, 32))
	for rows.Next() {
		var r Row
		var timeNS int64
		var attrsRaw string
		if err := rows.Scan(&r.ID, &timeNS, &r.Name, &r.Kind, &r.DistinctID, &r.SessionID, &r.Product, &r.URL, &r.Path, &attrsRaw); err != nil {
			return nil, err
		}
		r.Org, r.Signal = org, signal
		r.Time = time.Unix(0, timeNS).UTC()
		if attrsRaw != "" && attrsRaw != "{}" {
			_ = json.Unmarshal([]byte(attrsRaw), &r.Attributes)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Overview computes web and commerce counts for org within [start, end).
func (s *Store) Overview(ctx context.Context, org, signal, botKey, agentKey string, start, end time.Time) (Counts, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, kind, distinct_id, anonymous_id, session_id, attributes_json
		FROM event_fact
		WHERE org = $1 AND signal = $2 AND time_ns >= $3 AND time_ns < $4`,
		org, signal, start.UTC().UnixNano(), end.UTC().UnixNano())
	if err != nil {
		return Counts{}, err
	}
	defer func() { _ = rows.Close() }()

	visitors := map[string]bool{}
	sessions := map[string]bool{}
	var out Counts
	for rows.Next() {
		var name, kind, distinctID, anonID, sessionID, attrsRaw string
		if err := rows.Scan(&name, &kind, &distinctID, &anonID, &sessionID, &attrsRaw); err != nil {
			return Counts{}, err
		}
		var attrs map[string]string
		_ = json.Unmarshal([]byte(attrsRaw), &attrs)
		if kind == "page" && attrs[botKey] != "true" && attrs[agentKey] != "true" {
			out.Pageviews++
			if distinctID != "" {
				visitors[distinctID] = true
			} else if anonID != "" {
				visitors[anonID] = true
			}
			if sessionID != "" {
				sessions[sessionID] = true
			}
		}
		if name == "order_completed" && attrs["test"] != "true" {
			out.Orders++
		}
		if rev, err := strconv.ParseFloat(attrs["revenue"], 64); err == nil {
			out.Revenue += rev
		}
	}
	out.Visitors = int64(len(visitors))
	out.Sessions = int64(len(sessions))
	return out, rows.Err()
}
