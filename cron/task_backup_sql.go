// Copyright © 2026 Hanzo AI. MIT License.

package cron

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/hanzoai/pgx/v5"
	hs3 "github.com/hanzos3/go"
	"hanzo.ai/cloud/internal/driver/pq"
	"hanzo.ai/cloud/sdk/env"
)

type sqlBackupParams struct {
	DSN             string `json:"dsn,omitempty"`
	Bucket          string `json:"bucket,omitempty"`
	StatusBucket    string `json:"statusBucket,omitempty"`
	ArchiveEndpoint string `json:"archiveEndpoint,omitempty"` // optional S3 archive endpoint for WAL segment verification
	VerifyWAL       bool   `json:"verifyWAL,omitempty"`
	Keep            int    `json:"keep,omitempty"`
}

func (p *sqlBackupParams) withDefaults() {
	if p.DSN == "" {
		p.DSN = env.First("CLOUD_SQL_ADMIN_DSN", "CLOUD_SQL_DSN")
	}
	if p.Bucket == "" {
		p.Bucket = "hanzo-sql-backups"
	}
	if p.StatusBucket == "" {
		p.StatusBucket = defaultBackupStatusBucket
	}
	if p.ArchiveEndpoint == "" {
		p.ArchiveEndpoint = env.Or("BACKUP_ARCHIVE_ENDPOINT", "")
	}
	if p.Keep <= 0 {
		p.Keep = defaultBackupRetention
	}
}

type sqlDBInventory struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

type sqlBackupManifest struct {
	Kind             string           `json:"kind"`
	Stamp            string           `json:"stamp"`
	At               string           `json:"at"`
	SystemIdentifier string           `json:"system_identifier"`
	CurrentLSN       string           `json:"current_lsn"`
	SwitchedWAL      string           `json:"switched_wal"`
	WALPrefix        string           `json:"wal_prefix,omitempty"`
	WALVerified      bool             `json:"wal_verified"`
	WALSHA256        string           `json:"wal_sha256,omitempty"`
	ArchivedCount    int64            `json:"archived_count"`
	FailedCount      int64            `json:"failed_count"`
	LastArchivedWAL  string           `json:"last_archived_wal,omitempty"`
	TotalBytes       int64            `json:"total_bytes"`
	Databases        []sqlDBInventory `json:"databases"`
}

// sqlSnapshotFn is swappable in unit tests to inject a mock Postgres primary.
var sqlSnapshotFn = collectSQLSnapshot

// runSQLBackup connects directly to the PostgreSQL primary over Pure-PQ
// SCRAM-SHA-256-PLUS (hanzoai/pgx/v5), verifies primary identity, switches WAL,
// optionally verifies archived WAL segment integrity, writes a gzipped
// checkpoint & catalog manifest to sts/s3 (s3-ha) with SHA-256 readback, and
// updates admin.hanzo.ai backup status.
func runSQLBackup(ctx context.Context, raw json.RawMessage) (string, error) {
	var cfg sqlBackupParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return "", fmt.Errorf("sql-backup params: %w", err)
		}
	}
	cfg.withDefaults()

	store, err := openBackupStore()
	if err != nil {
		return "", err
	}
	stamp := backupStamp()
	manifest, err := sqlSnapshotFn(ctx, cfg, stamp)
	if err != nil {
		return "", err
	}

	// Optional WAL segment SHA-256 readback check on archive S3 when configured.
	if cfg.VerifyWAL && cfg.ArchiveEndpoint != "" && manifest.WALPrefix != "" && isValidWALSegment(manifest.SwitchedWAL) {
		sha, err := verifyArchivedWAL(ctx, cfg.ArchiveEndpoint, cfg.Bucket, manifest.WALPrefix, manifest.SwitchedWAL)
		if err != nil {
			return "", fmt.Errorf("verify archived WAL %s: %w", manifest.SwitchedWAL, err)
		}
		manifest.WALVerified = true
		manifest.WALSHA256 = sha
	}

	rawJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(rawJSON); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}

	key := fmt.Sprintf("snapshots/sql-%s.json.gz", stamp)
	shaHex, written, err := putBytesVerified(ctx, store, cfg.Bucket, key, gzBuf.Bytes(), "application/gzip")
	if err != nil {
		return "", err
	}
	pruneSnapshots(ctx, store, cfg.Bucket, "snapshots/sql-", cfg.Keep)

	note := fmt.Sprintf("sysid %s, WAL %s, %d dbs (%dB total), snapshot sha256 %s",
		manifest.SystemIdentifier, manifest.SwitchedWAL, len(manifest.Databases), manifest.TotalBytes, shortSHA(shaHex))
	if manifest.WALVerified {
		note += " (WAL verified)"
	}
	if err := writeBackupStatus(ctx, store, cfg.StatusBucket, "sql-backup", written, shaHex, note); err != nil {
		return "", err
	}
	return fmt.Sprintf("sql-backup ok: %s (%dB, sha256=%s)", key, written, shortSHA(shaHex)), nil
}

func collectSQLSnapshot(ctx context.Context, cfg sqlBackupParams, stamp string) (*sqlBackupManifest, error) {
	if cfg.DSN == "" {
		return nil, fmt.Errorf("sql-backup: CLOUD_SQL_ADMIN_DSN / CLOUD_SQL_DSN not configured")
	}
	pgCfg, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse SQL DSN: %w", err)
	}
	if pgCfg.TLSConfig != nil {
		tlsCfg, terr := pq.EnforceTLS(pgCfg.TLSConfig)
		if terr != nil {
			return nil, fmt.Errorf("enforce PQ TLS for SQL: %w", terr)
		}
		pgCfg.TLSConfig = tlsCfg
	}
	conn, err := pgx.ConnectConfig(ctx, pgCfg)
	if err != nil {
		return nil, fmt.Errorf("connect SQL primary: %w", err)
	}
	defer conn.Close(ctx)

	var inRecovery bool
	if err := conn.QueryRow(ctx, "SELECT pg_is_in_recovery()").Scan(&inRecovery); err != nil {
		return nil, fmt.Errorf("check pg_is_in_recovery: %w", err)
	}
	if inRecovery {
		return nil, fmt.Errorf("connected SQL node is in recovery (not primary)")
	}

	var sysID string
	if err := conn.QueryRow(ctx, "SELECT system_identifier::text FROM pg_control_system()").Scan(&sysID); err != nil {
		return nil, fmt.Errorf("read system_identifier: %w", err)
	}
	if sysID == "" || sysID == "0" {
		return nil, fmt.Errorf("invalid primary system_identifier %q", sysID)
	}

	var currentLSN string
	if err := conn.QueryRow(ctx, "SELECT pg_current_wal_lsn()::text").Scan(&currentLSN); err != nil {
		return nil, fmt.Errorf("read pg_current_wal_lsn: %w", err)
	}

	var archCmd string
	_ = conn.QueryRow(ctx, "SHOW archive_command").Scan(&archCmd)
	walPrefix := parseArchivePrefix(archCmd)

	// Switch WAL so recent transactions are flushed to the WAL archiver.
	var switchedWAL string
	if err := conn.QueryRow(ctx, "SELECT pg_walfile_name(pg_switch_wal())").Scan(&switchedWAL); err != nil {
		return nil, fmt.Errorf("pg_switch_wal: %w", err)
	}

	// Verify primary identity did not change across WAL switch.
	var sysIDAfter string
	if err := conn.QueryRow(ctx, "SELECT system_identifier::text FROM pg_control_system()").Scan(&sysIDAfter); err != nil {
		return nil, fmt.Errorf("re-verify system_identifier: %w", err)
	}
	if sysIDAfter != sysID {
		return nil, fmt.Errorf("primary system_identifier changed during backup (%s -> %s)", sysID, sysIDAfter)
	}

	var archivedCount, failedCount int64
	var lastArchived string
	_ = conn.QueryRow(ctx, "SELECT archived_count, failed_count, coalesce(last_archived_wal, '') FROM pg_stat_archiver").
		Scan(&archivedCount, &failedCount, &lastArchived)

	rows, err := conn.Query(ctx, "SELECT datname, pg_database_size(datname) FROM pg_database WHERE datistemplate = false ORDER BY datname")
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	defer rows.Close()

	var dbs []sqlDBInventory
	var totalBytes int64
	for rows.Next() {
		var d sqlDBInventory
		if err := rows.Scan(&d.Name, &d.Bytes); err != nil {
			return nil, fmt.Errorf("scan database size: %w", err)
		}
		dbs = append(dbs, d)
		totalBytes += d.Bytes
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate databases: %w", err)
	}

	return &sqlBackupManifest{
		Kind:             "sql-checkpoint",
		Stamp:            stamp,
		At:               time.Now().UTC().Format(time.RFC3339),
		SystemIdentifier: sysID,
		CurrentLSN:       currentLSN,
		SwitchedWAL:      switchedWAL,
		WALPrefix:        walPrefix,
		ArchivedCount:    archivedCount,
		FailedCount:      failedCount,
		LastArchivedWAL:  lastArchived,
		TotalBytes:       totalBytes,
		Databases:        dbs,
	}, nil
}

// parseArchivePrefix extracts the --prefix argument from PostgreSQL's
// archive_command (matching backup.sh's sql_run parser).
func parseArchivePrefix(cmd string) string {
	fields := strings.Fields(cmd)
	for i := 0; i < len(fields); i++ {
		if fields[i] == "--prefix" && i+1 < len(fields) {
			return strings.TrimRight(fields[i+1], "/")
		}
		if strings.HasPrefix(fields[i], "--prefix=") {
			return strings.TrimRight(strings.TrimPrefix(fields[i], "--prefix="), "/")
		}
	}
	return ""
}

func isValidWALSegment(seg string) bool {
	if len(seg) != 24 {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// verifyArchivedWAL polls the archive S3 bucket for <walPrefix>/<segment>.gz
// and its companion .sha256 ("<compressed_sha> <raw_sha> <raw_bytes>"), then
// verifies both compressed and gunzipped SHA-256 digests and exact byte length.
func verifyArchivedWAL(ctx context.Context, archiveEndpoint, bucket, walPrefix, segment string) (string, error) {
	cli, err := openArchiveS3Client(archiveEndpoint)
	if err != nil {
		return "", err
	}
	key := walPrefix + "/" + segment + ".gz"
	shaKey := key + ".sha256"

	var wantComp, wantRaw string
	var wantSize int64
	var lastErr error
	for attempt := 0; attempt < 15; attempt++ {
		obj, err := cli.GetObject(ctx, bucket, shaKey, hs3.GetObjectOptions{})
		if err == nil {
			raw, rerr := io.ReadAll(io.LimitReader(obj, 4096))
			_ = obj.Close()
			if rerr == nil {
				parts := strings.Fields(string(raw))
				if len(parts) == 3 {
					sz, serr := strconv.ParseInt(parts[2], 10, 64)
					if serr == nil && sz > 0 {
						wantComp, wantRaw, wantSize = parts[0], parts[1], sz
						lastErr = nil
						break
					}
				}
				lastErr = fmt.Errorf("malformed %s", shaKey)
			} else {
				lastErr = rerr
			}
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("fetch %s: %w", shaKey, lastErr)
	}

	obj, err := cli.GetObject(ctx, bucket, key, hs3.GetObjectOptions{})
	if err != nil {
		return "", fmt.Errorf("get %s: %w", key, err)
	}
	defer obj.Close()

	compHash := sha256.New()
	rawHash := sha256.New()
	gzr, err := gzip.NewReader(io.TeeReader(obj, compHash))
	if err != nil {
		return "", fmt.Errorf("open gzip %s: %w", key, err)
	}
	gotSize, err := io.Copy(rawHash, gzr)
	closeErr := gzr.Close()
	if err != nil {
		return "", fmt.Errorf("gunzip %s: %w", key, err)
	}
	if closeErr != nil {
		return "", fmt.Errorf("gzip trailer %s: %w", key, closeErr)
	}
	// Drain any trailing bytes so compHash sees the full object stream.
	_, _ = io.Copy(io.Discard, io.TeeReader(obj, compHash))

	if gotComp := hex.EncodeToString(compHash.Sum(nil)); gotComp != wantComp {
		return "", fmt.Errorf("WAL compressed sha256 mismatch: got %s, want %s", gotComp, wantComp)
	}
	if gotRaw := hex.EncodeToString(rawHash.Sum(nil)); gotRaw != wantRaw {
		return "", fmt.Errorf("WAL raw sha256 mismatch: got %s, want %s", gotRaw, wantRaw)
	}
	if gotSize != wantSize {
		return "", fmt.Errorf("WAL raw size mismatch: got %d, want %d", gotSize, wantSize)
	}
	return wantComp, nil
}
