// Copyright (c) 2026 Hanzo AI Inc.

package s3

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	labRoleBackup    = "lab-backup"
	labRoleMesh      = "mesh"
	labProbeTimeout  = 5 * time.Second
	maxLabNodes      = 128
	maxLabBackups    = 200
	defaultLabMinGiB = 100
)

var validSourceKinds = map[string]bool{
	"models":  true,
	"sql":     true,
	"git":     true,
	"bucket":  true,
	"archive": true,
}

var validBackupStatuses = map[string]bool{
	"queued":    true,
	"running":   true,
	"verified":  true,
	"completed": true,
	"failed":    true,
}

// labStore persists per-organization lab S3 backup nodes and backup run receipts
// in an isolated tenant SQL store (SQLite locally, Hanzo SQL in production).
type labStore struct {
	base       *goja.BaseHost
	httpClient *http.Client
}

func newLabStore(dataDir string) (*labStore, error) {
	base, err := goja.NewBase(goja.BaseConfig{
		Name:    "s3_lab",
		Migrate: migrateLabStore,
		DataDir: dataDir,
	})
	if err != nil {
		return nil, err
	}
	return &labStore{
		base: base,
		httpClient: &http.Client{
			Timeout: labProbeTimeout,
		},
	}, nil
}

func migrateLabStore(ctx context.Context, tx *sql.Tx, _ dialect.Dialect) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS lab_nodes (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			machine_id TEXT NOT NULL DEFAULT '',
			hanzod_url TEXT NOT NULL DEFAULT '',
			s3_endpoint TEXT NOT NULL,
			bucket_prefix TEXT NOT NULL DEFAULT 'hanzo-lab',
			access_key TEXT NOT NULL DEFAULT '',
			secret_key_ref TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT 'lab-backup',
			min_free_gib BIGINT NOT NULL DEFAULT 100,
			status TEXT NOT NULL DEFAULT 'unknown',
			pressure_tier TEXT NOT NULL DEFAULT '',
			free_bytes BIGINT NOT NULL DEFAULT 0,
			total_bytes BIGINT NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '',
			last_probed_at BIGINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS lab_backups (
			id TEXT PRIMARY KEY,
			node_id TEXT NOT NULL,
			source_kind TEXT NOT NULL,
			source_ref TEXT NOT NULL,
			target_bucket TEXT NOT NULL,
			target_prefix TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'queued',
			verify_sha256 INTEGER NOT NULL DEFAULT 1,
			verified INTEGER NOT NULL DEFAULT 0,
			objects_count BIGINT NOT NULL DEFAULT 0,
			bytes_total BIGINT NOT NULL DEFAULT 0,
			manifest_sha256 TEXT NOT NULL DEFAULT '',
			error_message TEXT NOT NULL DEFAULT '',
			created_at BIGINT NOT NULL,
			completed_at BIGINT NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_lab_backups_node ON lab_backups(node_id, created_at DESC)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("s3 lab migrate: %w", err)
		}
	}
	return nil
}

// ── Typed API shapes (documented for zipdoc / OpenAPI / MCP) ────────────────

// s3LabNode describes one registered local or lab hanzod S3 backup node owned
// by the caller's organization. Raw S3 secret keys are never stored or returned
// here; only an optional KMS secret reference (SecretKeyRef) is kept.
type s3LabNode struct {
	// ID is the stable server-assigned identifier for this lab backup node.
	ID string `json:"id"`
	// Name is the human-friendly lab machine label (for example, "isis").
	Name string `json:"name"`
	// MachineID optionally links this backup target to a Hanzo Machine id (for example, "isis-hanzod").
	MachineID string `json:"machineId,omitempty"`
	// HanzodURL is the node's hanzod control plane URL probed for live storage telemetry (for example, "http://10.0.0.31:3690").
	HanzodURL string `json:"hanzodUrl,omitempty"`
	// S3Endpoint is the node's S3-compatible gateway URL (for example, "http://10.0.0.31:8333").
	S3Endpoint string `json:"s3Endpoint"`
	// BucketPrefix is the default prefix for backup buckets created on this node.
	BucketPrefix string `json:"bucketPrefix"`
	// AccessKey is the non-secret SigV4 access key id configured on this lab node.
	AccessKey string `json:"accessKey,omitempty"`
	// SecretKeyRef names the Hanzo KMS secret holding the SigV4 secret key. The raw secret is never returned.
	SecretKeyRef string `json:"secretKeyRef,omitempty"`
	// Role is "lab-backup" (isolated single-node 000 archive) or "mesh".
	Role string `json:"role"`
	// MinFreeGiB is the disk reserve floor enforced on the lab node before accepting writes.
	MinFreeGiB int64 `json:"minFreeGiB"`
	// Status is the latest probed reachability state: "online", "degraded", "offline", or "unknown".
	Status string `json:"status"`
	// PressureTier is the node's reported storage pressure tier ("normal", "monitor", "warning", "critical", "emergency").
	PressureTier string `json:"pressureTier,omitempty"`
	// FreeBytes is the latest observed free disk space on the lab node in bytes.
	FreeBytes int64 `json:"freeBytes"`
	// TotalBytes is the latest observed total disk capacity on the lab node in bytes.
	TotalBytes int64 `json:"totalBytes"`
	// LastError holds the latest probe error message when the node is unreachable or degraded.
	LastError string `json:"lastError,omitempty"`
	// LastProbedAt is the unix timestamp (seconds) of the most recent health probe.
	LastProbedAt int64 `json:"lastProbedAt,omitempty"`
	// CreatedAt is the unix timestamp (seconds) when the node was registered.
	CreatedAt int64 `json:"createdAt"`
	// SetupCommand is a copyable one-liner to bring up or verify the lab S3 node via hanzod.
	SetupCommand string `json:"setupCommand,omitempty"`
}

// s3LabNodesList is the response envelope for listing registered lab backup nodes.
type s3LabNodesList struct {
	// Nodes is the list of lab backup nodes registered by the caller's organization.
	Nodes []s3LabNode `json:"nodes"`
}

// s3LabNodeCreateIn is the request body for registering a lab machine as a backup S3 node.
type s3LabNodeCreateIn struct {
	// Name is the human-friendly label for the lab machine (required, 1–64 chars).
	Name string `json:"name"`
	// MachineID optionally links to an enrolled hanzod machine id (for example, "isis-hanzod").
	MachineID string `json:"machineId,omitempty"`
	// HanzodURL is the optional http(s) URL of the machine's hanzod daemon (for example, "http://10.0.0.31:3690").
	HanzodURL string `json:"hanzodUrl,omitempty"`
	// S3Endpoint is the required http(s) URL of the machine's S3 gateway (for example, "http://10.0.0.31:8333").
	S3Endpoint string `json:"s3Endpoint"`
	// BucketPrefix is the optional default bucket prefix (defaults to "hanzo-lab").
	BucketPrefix string `json:"bucketPrefix,omitempty"`
	// AccessKey is the optional non-secret SigV4 access key id configured on the lab node.
	AccessKey string `json:"accessKey,omitempty"`
	// SecretKeyRef is the optional Hanzo KMS secret path storing the lab node's SigV4 secret key.
	SecretKeyRef string `json:"secretKeyRef,omitempty"`
	// Role selects "lab-backup" (default, single-node 000 archive) or "mesh".
	Role string `json:"role,omitempty"`
	// MinFreeGiB is the minimum free disk space floor in GiB (defaults to 100 GiB).
	MinFreeGiB int64 `json:"minFreeGiB,omitempty"`
}

// s3LabNodeRef identifies one registered lab backup node by path parameter.
type s3LabNodeRef struct {
	// NodeID is the lab backup node id from the URL path.
	NodeID string `param:"nodeId"`
}

// s3LabNodeDeleteOut confirms removal of a lab backup node registration.
type s3LabNodeDeleteOut struct {
	// Deleted is true once the node registration has been removed.
	Deleted bool `json:"deleted"`
	// ID is the removed lab backup node id.
	ID string `json:"id"`
}

// s3LabBackupRun describes one backup snapshot or sync run targeting a lab S3 node.
type s3LabBackupRun struct {
	// ID is the unique identifier for this backup run.
	ID string `json:"id"`
	// NodeID is the target lab backup node id.
	NodeID string `json:"nodeId"`
	// SourceKind classifies what is backed up: "models", "sql", "git", "bucket", or "archive".
	SourceKind string `json:"sourceKind"`
	// SourceRef names the source path, database, repo, or bucket being backed up.
	SourceRef string `json:"sourceRef"`
	// TargetBucket is the destination S3 bucket on the lab node.
	TargetBucket string `json:"targetBucket"`
	// TargetPrefix is the optional key prefix inside TargetBucket.
	TargetPrefix string `json:"targetPrefix,omitempty"`
	// Status is the current backup state: "queued", "running", "verified", "completed", or "failed".
	Status string `json:"status"`
	// VerifySHA256 is true when integrity verification is required before pruning source data.
	VerifySHA256 bool `json:"verifySha256"`
	// Verified is true once object sizes and checksums have been verified on the lab node.
	Verified bool `json:"verified"`
	// ObjectsCount is the number of objects written in this backup run.
	ObjectsCount int64 `json:"objectsCount"`
	// BytesTotal is the total number of bytes transferred in this backup run.
	BytesTotal int64 `json:"bytesTotal"`
	// ManifestSHA256 is the optional SHA-256 digest of the backup manifest receipt.
	ManifestSHA256 string `json:"manifestSha256,omitempty"`
	// ErrorMessage explains why a failed backup run did not complete.
	ErrorMessage string `json:"errorMessage,omitempty"`
	// CreatedAt is the unix timestamp (seconds) when the backup run was created.
	CreatedAt int64 `json:"createdAt"`
	// CompletedAt is the unix timestamp (seconds) when the backup run finished, or 0 while in flight.
	CompletedAt int64 `json:"completedAt,omitempty"`
}

// s3LabBackupsListIn filters backup run history for the caller's organization.
type s3LabBackupsListIn struct {
	// NodeID optionally narrows results to one target lab backup node.
	NodeID string `query:"nodeId"`
}

// s3LabBackupsList is the response envelope for listing lab backup runs.
type s3LabBackupsList struct {
	// Backups is the list of backup runs ordered newest first.
	Backups []s3LabBackupRun `json:"backups"`
}

// s3LabBackupCreateIn starts or records a backup run into a registered lab S3 node.
type s3LabBackupCreateIn struct {
	// NodeID is the target registered lab backup node id (required).
	NodeID string `json:"nodeId"`
	// SourceKind must be one of "models", "sql", "git", "bucket", or "archive".
	SourceKind string `json:"sourceKind"`
	// SourceRef names the source path, bucket, or dataset to preserve (required).
	SourceRef string `json:"sourceRef"`
	// TargetBucket is the destination S3 bucket on the lab node (required, valid friendly bucket name).
	TargetBucket string `json:"targetBucket"`
	// TargetPrefix is the optional key prefix inside TargetBucket.
	TargetPrefix string `json:"targetPrefix,omitempty"`
	// VerifySHA256 enables checksum verification (defaults to true when omitted).
	VerifySHA256 *bool `json:"verifySha256,omitempty"`
	// Status optionally records an explicit run state ("queued", "running", "verified", "completed", "failed").
	Status string `json:"status,omitempty"`
	// ObjectsCount optionally records the object count for a completed backup receipt.
	ObjectsCount int64 `json:"objectsCount,omitempty"`
	// BytesTotal optionally records the total bytes transferred for a completed backup receipt.
	BytesTotal int64 `json:"bytesTotal,omitempty"`
	// ManifestSHA256 optionally records the verified SHA-256 manifest digest.
	ManifestSHA256 string `json:"manifestSha256,omitempty"`
	// ErrorMessage optionally records an error reason when reporting a failed backup.
	ErrorMessage string `json:"errorMessage,omitempty"`
}

// ── Auth & Validation helpers ───────────────────────────────────────────────

func labAuthRead(ctx context.Context) (string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", err
	}
	return org, nil
}

func labAuthWrite(ctx context.Context) (string, error) {
	if err := makes(ctx); err != nil {
		return "", err
	}
	return labAuthRead(ctx)
}

func validateHTTPURL(raw string, required bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		if required {
			return "", zip.Errorf(http.StatusBadRequest, "url is required")
		}
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", zip.Errorf(http.StatusBadRequest, "invalid http(s) url %q", s)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func newLabID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func labSetupCommand(n s3LabNode) string {
	ep := n.HanzodURL
	if ep == "" {
		ep = "http://127.0.0.1:3690"
	}
	return fmt.Sprintf(
		`curl -sS -X POST %s/v1/storage/up -H "Content-Type: application/json" -d '{"role":"%s","replication":"000","min_free_gib":%d,"rack":"%s-lab"}'`,
		ep, n.Role, n.MinFreeGiB, strings.ToLower(strings.ReplaceAll(n.Name, " ", "-")),
	)
}

func (o ops) requireLab() (*labStore, error) {
	if o.s.State.lab == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "lab backup store is not initialized")
	}
	return o.s.State.lab, nil
}

// ── Handlers ────────────────────────────────────────────────────────────────

// ListLabNodes returns every lab hanzod S3 backup node registered by the caller's
// organization. Raw secret keys are never stored or returned.
func (o ops) listLabNodes(ctx context.Context, _ *cloud.Unit) (*s3LabNodesList, error) {
	org, err := labAuthRead(ctx)
	if err != nil {
		return nil, err
	}
	ls, err := o.requireLab()
	if err != nil {
		return nil, err
	}
	var out []s3LabNode
	err = ls.base.Tx(ctx, org, func(tx *sql.Tx) error {
		rows, qerr := tx.QueryContext(ctx,
			`SELECT id, name, machine_id, hanzod_url, s3_endpoint, bucket_prefix, access_key, secret_key_ref,
			        role, min_free_gib, status, pressure_tier, free_bytes, total_bytes, last_error, last_probed_at, created_at
			   FROM lab_nodes ORDER BY created_at DESC LIMIT $1`,
			maxLabNodes)
		if qerr != nil {
			return qerr
		}
		defer rows.Close()
		for rows.Next() {
			var n s3LabNode
			if serr := rows.Scan(
				&n.ID, &n.Name, &n.MachineID, &n.HanzodURL, &n.S3Endpoint, &n.BucketPrefix,
				&n.AccessKey, &n.SecretKeyRef, &n.Role, &n.MinFreeGiB, &n.Status,
				&n.PressureTier, &n.FreeBytes, &n.TotalBytes, &n.LastError, &n.LastProbedAt, &n.CreatedAt,
			); serr != nil {
				return serr
			}
			n.SetupCommand = labSetupCommand(n)
			out = append(out, n)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list lab nodes: %v", err)
	}
	if out == nil {
		out = []s3LabNode{}
	}
	return &s3LabNodesList{Nodes: out}, nil
}

// RegisterLabNode registers a local or lab machine running hanzod + hanzo-s3 as an
// isolated backup target for the caller's organization. Requires org admin.
func (o ops) registerLabNode(ctx context.Context, in *s3LabNodeCreateIn) (*s3LabNode, error) {
	org, err := labAuthWrite(ctx)
	if err != nil {
		return nil, err
	}
	ls, err := o.requireLab()
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.Errorf(http.StatusBadRequest, "request body is required")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 64 {
		return nil, zip.Errorf(http.StatusBadRequest, "name must be 1–64 characters")
	}
	s3ep, err := validateHTTPURL(in.S3Endpoint, true)
	if err != nil {
		return nil, err
	}
	hanzodURL, err := validateHTTPURL(in.HanzodURL, false)
	if err != nil {
		return nil, err
	}
	role := strings.TrimSpace(strings.ToLower(in.Role))
	if role == "" {
		role = labRoleBackup
	}
	if role != labRoleBackup && role != labRoleMesh {
		return nil, zip.Errorf(http.StatusBadRequest, "role must be %q or %q", labRoleBackup, labRoleMesh)
	}
	prefix := strings.TrimSpace(in.BucketPrefix)
	if prefix == "" {
		prefix = "hanzo-lab"
	}
	minFree := in.MinFreeGiB
	if minFree <= 0 {
		minFree = defaultLabMinGiB
	}
	now := time.Now().Unix()
	node := s3LabNode{
		ID:           newLabID("labnode"),
		Name:         name,
		MachineID:    strings.TrimSpace(in.MachineID),
		HanzodURL:    hanzodURL,
		S3Endpoint:   s3ep,
		BucketPrefix: prefix,
		AccessKey:    strings.TrimSpace(in.AccessKey),
		SecretKeyRef: strings.TrimSpace(in.SecretKeyRef),
		Role:         role,
		MinFreeGiB:   minFree,
		Status:       "unknown",
		CreatedAt:    now,
	}
	node.SetupCommand = labSetupCommand(node)

	err = ls.base.Tx(ctx, org, func(tx *sql.Tx) error {
		_, eerr := tx.ExecContext(ctx,
			`INSERT INTO lab_nodes (
				id, name, machine_id, hanzod_url, s3_endpoint, bucket_prefix, access_key, secret_key_ref,
				role, min_free_gib, status, pressure_tier, free_bytes, total_bytes, last_error, last_probed_at, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, '', 0, 0, '', 0, $12)`,
			node.ID, node.Name, node.MachineID, node.HanzodURL, node.S3Endpoint, node.BucketPrefix,
			node.AccessKey, node.SecretKeyRef, node.Role, node.MinFreeGiB, node.Status, node.CreatedAt)
		return eerr
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "register lab node: %v", err)
	}
	return &node, nil
}

// DeleteLabNode removes a registered lab backup node from the caller's organization.
// Existing objects stored on the physical machine are never deleted by unregistering.
func (o ops) deleteLabNode(ctx context.Context, in *s3LabNodeRef) (*s3LabNodeDeleteOut, error) {
	org, err := labAuthWrite(ctx)
	if err != nil {
		return nil, err
	}
	ls, err := o.requireLab()
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.NodeID)
	if id == "" {
		return nil, zip.Errorf(http.StatusBadRequest, "nodeId is required")
	}
	var affected int64
	err = ls.base.Tx(ctx, org, func(tx *sql.Tx) error {
		res, eerr := tx.ExecContext(ctx, `DELETE FROM lab_nodes WHERE id = $1`, id)
		if eerr != nil {
			return eerr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "delete lab node: %v", err)
	}
	if affected == 0 {
		return nil, zip.Errorf(http.StatusNotFound, "lab backup node not found")
	}
	return &s3LabNodeDeleteOut{Deleted: true, ID: id}, nil
}

// ProbeLabNode checks the live health and storage capacity of a registered lab node
// via its hanzod /v1/storage endpoint (falling back to probing its S3 gateway) and
// persists the observed free/total capacity and pressure tier.
func (o ops) probeLabNode(ctx context.Context, in *s3LabNodeRef) (*s3LabNode, error) {
	org, err := labAuthWrite(ctx)
	if err != nil {
		return nil, err
	}
	ls, err := o.requireLab()
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.NodeID)
	if id == "" {
		return nil, zip.Errorf(http.StatusBadRequest, "nodeId is required")
	}

	var node s3LabNode
	err = ls.base.Tx(ctx, org, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT id, name, machine_id, hanzod_url, s3_endpoint, bucket_prefix, access_key, secret_key_ref,
			        role, min_free_gib, status, pressure_tier, free_bytes, total_bytes, last_error, last_probed_at, created_at
			   FROM lab_nodes WHERE id = $1`,
			id).Scan(
			&node.ID, &node.Name, &node.MachineID, &node.HanzodURL, &node.S3Endpoint, &node.BucketPrefix,
			&node.AccessKey, &node.SecretKeyRef, &node.Role, &node.MinFreeGiB, &node.Status,
			&node.PressureTier, &node.FreeBytes, &node.TotalBytes, &node.LastError, &node.LastProbedAt, &node.CreatedAt,
		)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, zip.Errorf(http.StatusNotFound, "lab backup node not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load lab node: %v", err)
	}

	now := time.Now().Unix()
	node.LastProbedAt = now
	node.LastError = ""

	if node.HanzodURL != "" {
		probeCtx, cancel := context.WithTimeout(ctx, labProbeTimeout)
		defer cancel()
		req, rerr := http.NewRequestWithContext(probeCtx, http.MethodGet, node.HanzodURL+"/v1/storage", nil)
		if rerr == nil {
			resp, derr := ls.httpClient.Do(req)
			if derr != nil {
				node.Status = "offline"
				node.LastError = derr.Error()
			} else {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
				_ = resp.Body.Close()
				var payload struct {
					OK              bool `json:"ok"`
					BinaryInstalled bool `json:"binary_installed"`
					StoragePressure struct {
						FreeBytes  int64  `json:"free_bytes"`
						TotalBytes int64  `json:"total_bytes"`
						Tier       string `json:"tier"`
					} `json:"storage_pressure"`
					Placement struct {
						WriteEndpoints []string `json:"write_endpoints"`
					} `json:"placement"`
				}
				if resp.StatusCode == http.StatusOK && json.Unmarshal(body, &payload) == nil && payload.OK {
					node.FreeBytes = payload.StoragePressure.FreeBytes
					node.TotalBytes = payload.StoragePressure.TotalBytes
					node.PressureTier = payload.StoragePressure.Tier
					if len(payload.Placement.WriteEndpoints) > 0 && payload.StoragePressure.Tier != "critical" && payload.StoragePressure.Tier != "emergency" {
						node.Status = "online"
					} else {
						node.Status = "degraded"
						if len(payload.Placement.WriteEndpoints) == 0 {
							node.LastError = "hanzod reachable, S3 gateway not yet running"
						}
					}
				} else {
					node.Status = "degraded"
					node.LastError = fmt.Sprintf("hanzod /v1/storage returned HTTP %d", resp.StatusCode)
				}
			}
		}
	} else {
		probeCtx, cancel := context.WithTimeout(ctx, labProbeTimeout)
		defer cancel()
		req, rerr := http.NewRequestWithContext(probeCtx, http.MethodHead, node.S3Endpoint+"/", nil)
		if rerr == nil {
			resp, derr := ls.httpClient.Do(req)
			if derr != nil {
				node.Status = "offline"
				node.LastError = derr.Error()
			} else {
				_ = resp.Body.Close()
				// An authenticated S3 gateway answers 403/200/400 on bare HEAD /, proving liveness.
				if resp.StatusCode < 500 {
					node.Status = "online"
				} else {
					node.Status = "degraded"
					node.LastError = fmt.Sprintf("S3 endpoint returned HTTP %d", resp.StatusCode)
				}
			}
		}
	}

	err = ls.base.Tx(ctx, org, func(tx *sql.Tx) error {
		_, uerr := tx.ExecContext(ctx,
			`UPDATE lab_nodes
			    SET status = $1, pressure_tier = $2, free_bytes = $3, total_bytes = $4, last_error = $5, last_probed_at = $6
			  WHERE id = $7`,
			node.Status, node.PressureTier, node.FreeBytes, node.TotalBytes, node.LastError, node.LastProbedAt, node.ID)
		return uerr
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "update lab node probe: %v", err)
	}
	node.SetupCommand = labSetupCommand(node)
	return &node, nil
}

// ListLabBackups returns backup runs and SHA-256 verification receipts for the
// caller's organization, optionally filtered to one lab backup node.
func (o ops) listLabBackups(ctx context.Context, in *s3LabBackupsListIn) (*s3LabBackupsList, error) {
	org, err := labAuthRead(ctx)
	if err != nil {
		return nil, err
	}
	ls, err := o.requireLab()
	if err != nil {
		return nil, err
	}
	nodeFilter := ""
	if in != nil {
		nodeFilter = strings.TrimSpace(in.NodeID)
	}
	var out []s3LabBackupRun
	err = ls.base.Tx(ctx, org, func(tx *sql.Tx) error {
		var (
			rows *sql.Rows
			qerr error
		)
		if nodeFilter != "" {
			rows, qerr = tx.QueryContext(ctx,
				`SELECT id, node_id, source_kind, source_ref, target_bucket, target_prefix,
				        status, verify_sha256, verified, objects_count, bytes_total, manifest_sha256,
				        error_message, created_at, completed_at
				   FROM lab_backups WHERE node_id = $1 ORDER BY created_at DESC LIMIT $2`,
				nodeFilter, maxLabBackups)
		} else {
			rows, qerr = tx.QueryContext(ctx,
				`SELECT id, node_id, source_kind, source_ref, target_bucket, target_prefix,
				        status, verify_sha256, verified, objects_count, bytes_total, manifest_sha256,
				        error_message, created_at, completed_at
				   FROM lab_backups ORDER BY created_at DESC LIMIT $1`,
				maxLabBackups)
		}
		if qerr != nil {
			return qerr
		}
		defer rows.Close()
		for rows.Next() {
			var b s3LabBackupRun
			var vSha, verified int
			if serr := rows.Scan(
				&b.ID, &b.NodeID, &b.SourceKind, &b.SourceRef, &b.TargetBucket, &b.TargetPrefix,
				&b.Status, &vSha, &verified, &b.ObjectsCount, &b.BytesTotal, &b.ManifestSHA256,
				&b.ErrorMessage, &b.CreatedAt, &b.CompletedAt,
			); serr != nil {
				return serr
			}
			b.VerifySHA256 = vSha != 0
			b.Verified = verified != 0
			out = append(out, b)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list lab backups: %v", err)
	}
	if out == nil {
		out = []s3LabBackupRun{}
	}
	return &s3LabBackupsList{Backups: out}, nil
}

// CreateLabBackup schedules or records a verified backup run into a registered
// lab S3 node owned by the caller's organization. Requires org admin.
func (o ops) createLabBackup(ctx context.Context, in *s3LabBackupCreateIn) (*s3LabBackupRun, error) {
	org, err := labAuthWrite(ctx)
	if err != nil {
		return nil, err
	}
	ls, err := o.requireLab()
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.Errorf(http.StatusBadRequest, "request body is required")
	}
	nodeID := strings.TrimSpace(in.NodeID)
	if nodeID == "" {
		return nil, zip.Errorf(http.StatusBadRequest, "nodeId is required")
	}
	kind := strings.TrimSpace(strings.ToLower(in.SourceKind))
	if !validSourceKinds[kind] {
		return nil, zip.Errorf(http.StatusBadRequest, "sourceKind must be one of models, sql, git, bucket, archive")
	}
	sourceRef := strings.TrimSpace(in.SourceRef)
	if sourceRef == "" || len(sourceRef) > 512 {
		return nil, zip.Errorf(http.StatusBadRequest, "sourceRef must be 1–512 characters")
	}
	targetBucket, ok := friendlyParam(in.TargetBucket)
	if !ok {
		return nil, zip.Errorf(http.StatusBadRequest, "targetBucket must be a valid lowercase bucket name")
	}
	status := strings.TrimSpace(strings.ToLower(in.Status))
	if status == "" {
		status = "queued"
	}
	if !validBackupStatuses[status] {
		return nil, zip.Errorf(http.StatusBadRequest, "invalid status %q", status)
	}
	verify := true
	if in.VerifySHA256 != nil {
		verify = *in.VerifySHA256
	}
	now := time.Now().Unix()
	var completedAt int64
	if status == "verified" || status == "completed" || status == "failed" {
		completedAt = now
	}
	run := s3LabBackupRun{
		ID:             newLabID("labbak"),
		NodeID:         nodeID,
		SourceKind:     kind,
		SourceRef:      sourceRef,
		TargetBucket:   targetBucket,
		TargetPrefix:   cleanPrefix(in.TargetPrefix),
		Status:         status,
		VerifySHA256:   verify,
		Verified:       status == "verified",
		ObjectsCount:   max(0, in.ObjectsCount),
		BytesTotal:     max(0, in.BytesTotal),
		ManifestSHA256: strings.TrimSpace(in.ManifestSHA256),
		ErrorMessage:   strings.TrimSpace(in.ErrorMessage),
		CreatedAt:      now,
		CompletedAt:    completedAt,
	}

	var exists int
	err = ls.base.Tx(ctx, org, func(tx *sql.Tx) error {
		if qerr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM lab_nodes WHERE id = $1`, nodeID).Scan(&exists); qerr != nil {
			return qerr
		}
		if exists == 0 {
			return sql.ErrNoRows
		}
		vInt := 0
		if run.VerifySHA256 {
			vInt = 1
		}
		verInt := 0
		if run.Verified {
			verInt = 1
		}
		_, eerr := tx.ExecContext(ctx,
			`INSERT INTO lab_backups (
				id, node_id, source_kind, source_ref, target_bucket, target_prefix,
				status, verify_sha256, verified, objects_count, bytes_total, manifest_sha256,
				error_message, created_at, completed_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			run.ID, run.NodeID, run.SourceKind, run.SourceRef, run.TargetBucket, run.TargetPrefix,
			run.Status, vInt, verInt, run.ObjectsCount, run.BytesTotal, run.ManifestSHA256,
			run.ErrorMessage, run.CreatedAt, run.CompletedAt)
		return eerr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, zip.Errorf(http.StatusNotFound, "lab backup node not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "create lab backup: %v", err)
	}
	return &run, nil
}
