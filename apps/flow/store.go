package flow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/principal"
)

const (
	flowStoreSubsystem = "flow"

	idemStateInFlight = "in_flight"
	idemStateSettled  = "settled"

	runStatusRunning   = "running"
	runStatusSucceeded = "succeeded"
	runStatusCompleted = "completed"
	runStatusFailed    = "failed"
)

// flowStore is one org's durable SQLite/PostgreSQL store: its workflows, its
// run ledger and its idempotency claims. Every mutation commits before the HTTP
// handler answers, so workflows, stage uniqueness, idempotency replay and run
// traces survive process restarts and hard SIGKILLs.
type flowStore struct {
	db *sql.DB
}

func openFlowStore(db *sql.DB) (*flowStore, error) {
	s := &flowStore{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *flowStore) Close() error { return s.db.Close() }

func (s *flowStore) migrate() error {
	d := dialect.Of(s.db)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return d.Migrate(ctx, s.db, func(tx *sql.Tx) error {
		const ddl = `
CREATE TABLE IF NOT EXISTS flow_runs (
  id                   TEXT PRIMARY KEY,
  org                  TEXT NOT NULL,
  principal_user       TEXT NOT NULL DEFAULT '',
  workflow_id          TEXT NOT NULL,
  stage                TEXT NOT NULL DEFAULT '',
  opportunity_id       TEXT NOT NULL DEFAULT '',
  person_id            TEXT NOT NULL DEFAULT '',
  action               TEXT NOT NULL DEFAULT '',
  object_type          TEXT NOT NULL DEFAULT '',
  object_id            TEXT NOT NULL DEFAULT '',
  approval_id          TEXT NOT NULL DEFAULT '',
  approval_receipt_id  TEXT NOT NULL DEFAULT '',
  idempotency_key      TEXT NOT NULL DEFAULT '',
  flow_idempotency_key TEXT NOT NULL DEFAULT '',
  payload_hash         TEXT NOT NULL DEFAULT '',
  status               TEXT NOT NULL,
  response_json        TEXT NOT NULL DEFAULT '',
  created_at           BIGINT NOT NULL,
  updated_at           BIGINT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_flow_runs_stage
  ON flow_runs(org, workflow_id, opportunity_id, object_type, object_id, stage)
  WHERE stage <> '' AND status IN ('running', 'succeeded', 'completed');
CREATE INDEX IF NOT EXISTS ix_flow_runs_org_wf
  ON flow_runs(org, workflow_id, created_at);
CREATE INDEX IF NOT EXISTS ix_flow_runs_org_idem
  ON flow_runs(org, workflow_id, idempotency_key);

CREATE TABLE IF NOT EXISTS flow_idempotency (
  org            TEXT NOT NULL,
  idem_key       TEXT NOT NULL,
  principal_user TEXT NOT NULL DEFAULT '',
  workflow_id    TEXT NOT NULL,
  stage          TEXT NOT NULL DEFAULT '',
  payload_digest TEXT NOT NULL,
  run_id         TEXT NOT NULL DEFAULT '',
  response_json  TEXT NOT NULL DEFAULT '',
  state          TEXT NOT NULL,
  created_at     BIGINT NOT NULL,
  updated_at     BIGINT NOT NULL,
  PRIMARY KEY (org, idem_key)
);

CREATE TABLE IF NOT EXISTS flow_workflows (
  id          TEXT PRIMARY KEY,
  org         TEXT NOT NULL,
  name        TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  data        TEXT NOT NULL,
  locked      INTEGER NOT NULL DEFAULT 0,
  enabled     INTEGER NOT NULL DEFAULT 0,
  schedule    TEXT NOT NULL DEFAULT '',
  created_at  BIGINT NOT NULL,
  updated_at  BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_flow_workflows_org
  ON flow_workflows(org, created_at);
`
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("flow migrate: %w", err)
		}
		// Upgrade legacy 3-column ux_flow_runs_stage(org, workflow_id, stage) in-place
		// so reusable workflow templates never collide across distinct opportunities/objects.
		var idxDef string
		if d.Postgres() {
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(indexdef, '') FROM pg_indexes WHERE indexname = 'ux_flow_runs_stage' AND schemaname = current_schema()`).Scan(&idxDef)
		} else {
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'index' AND name = 'ux_flow_runs_stage'`).Scan(&idxDef)
		}
		if idxDef != "" && !strings.Contains(idxDef, "opportunity_id") {
			if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS ux_flow_runs_stage`); err != nil {
				return fmt.Errorf("flow migrate drop legacy stage index: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS ux_flow_runs_stage ON flow_runs(org, workflow_id, opportunity_id, object_type, object_id, stage) WHERE stage <> '' AND status IN ('running', 'succeeded', 'completed')`); err != nil {
				return fmt.Errorf("flow migrate recreate stage index: %w", err)
			}
		}
		// Ensure principal_user exists on pre-existing flow_runs and flow_idempotency tables.
		for _, tbl := range []string{"flow_runs", "flow_idempotency"} {
			hasCol, herr := d.HasColumn(ctx, tx, tbl, "principal_user")
			if herr != nil {
				return fmt.Errorf("flow migrate check %s.principal_user: %w", tbl, herr)
			}
			if !hasCol {
				if _, err := tx.ExecContext(ctx, `ALTER TABLE `+tbl+` ADD COLUMN principal_user TEXT NOT NULL DEFAULT ''`); err != nil {
					return fmt.Errorf("flow migrate add %s.principal_user: %w", tbl, err)
				}
			}
		}
		// Ensure enabled and schedule exist on pre-existing flow_workflows tables.
		for _, col := range []struct{ name, ddl string }{
			{"enabled", `ALTER TABLE flow_workflows ADD COLUMN enabled INTEGER NOT NULL DEFAULT 0`},
			{"schedule", `ALTER TABLE flow_workflows ADD COLUMN schedule TEXT NOT NULL DEFAULT ''`},
		} {
			hasCol, herr := d.HasColumn(ctx, tx, "flow_workflows", col.name)
			if herr != nil {
				return fmt.Errorf("flow migrate check flow_workflows.%s: %w", col.name, herr)
			}
			if !hasCol {
				if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
					return fmt.Errorf("flow migrate add flow_workflows.%s: %w", col.name, err)
				}
			}
		}
		return nil
	})
}

type durableFlowRun struct {
	ID                 string `json:"id"`
	Org                string `json:"org_id"`
	PrincipalUser      string `json:"principal_user,omitempty"`
	WorkflowID         string `json:"workflow_id"`
	Stage              string `json:"stage,omitempty"`
	OpportunityID      string `json:"opportunity_id,omitempty"`
	PersonID           string `json:"person_id,omitempty"`
	Action             string `json:"action,omitempty"`
	ObjectType         string `json:"object_type,omitempty"`
	ObjectID           string `json:"object_id,omitempty"`
	ApprovalID         string `json:"approval_id,omitempty"`
	ApprovalReceiptID  string `json:"approval_receipt_id,omitempty"`
	IdempotencyKey     string `json:"idempotency_key,omitempty"`
	FlowIdempotencyKey string `json:"flow_idempotency_key,omitempty"`
	PayloadHash        string `json:"payload_hash,omitempty"`
	Status             string `json:"status"`
	ResponseJSON       string `json:"-"`
	CreatedAt          int64  `json:"created_at"`
	UpdatedAt          int64  `json:"updated_at"`
}

type flowIdemClaim struct {
	fresh             bool
	replayed          bool
	conflictPrincipal bool
	conflictMismatch  bool
	conflictInFlight  bool
	claimedRunID      string
	responseJSON      string
}

// ClaimIdempotency atomically claims (org, idemKey) bound to principalUser,
// workflowID, stage, payloadDigest, and runID. A different authenticated caller
// attempting to replay another subject's Idempotency-Key fails closed (403).
// Empty idemKey is never stored or matched (no missing-key wildcard).
func (s *flowStore) ClaimIdempotency(ctx context.Context, org, principalUser, idemKey, workflowID, stage, payloadDigest, runID string) (flowIdemClaim, error) {
	if idemKey == "" {
		return flowIdemClaim{fresh: true}, nil
	}
	if err := dialect.Text(org, principalUser, idemKey, workflowID, stage, payloadDigest, runID); err != nil {
		return flowIdemClaim{}, fmt.Errorf("claim idempotency: %w", err)
	}
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO flow_idempotency (org,idem_key,principal_user,workflow_id,stage,payload_digest,run_id,response_json,state,created_at,updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,'',$8,$9,$10)
ON CONFLICT(org, idem_key) DO NOTHING`,
		org, idemKey, principalUser, workflowID, stage, payloadDigest, runID, idemStateInFlight, now, now)
	if err != nil {
		return flowIdemClaim{}, fmt.Errorf("claim idempotency: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return flowIdemClaim{fresh: true, claimedRunID: runID}, nil
	}
	var existingPrincipal, existingWF, existingStage, existingDigest, existingRunID, existingResp, existingState string
	err = s.db.QueryRowContext(ctx,
		`SELECT principal_user,workflow_id,stage,payload_digest,run_id,response_json,state FROM flow_idempotency WHERE org=$1 AND idem_key=$2`,
		org, idemKey).Scan(&existingPrincipal, &existingWF, &existingStage, &existingDigest, &existingRunID, &existingResp, &existingState)
	if err != nil {
		return flowIdemClaim{}, fmt.Errorf("read idempotency: %w", err)
	}
	if existingPrincipal != principalUser {
		return flowIdemClaim{conflictPrincipal: true}, nil
	}
	if existingWF != workflowID || existingStage != stage || existingDigest != payloadDigest {
		return flowIdemClaim{conflictMismatch: true}, nil
	}
	if existingState == idemStateSettled {
		return flowIdemClaim{replayed: true, claimedRunID: existingRunID, responseJSON: existingResp}, nil
	}
	return flowIdemClaim{conflictInFlight: true, claimedRunID: existingRunID}, nil
}

func (s *flowStore) SettleIdempotency(ctx context.Context, org, idemKey, runID, responseJSON string) error {
	if idemKey == "" {
		return nil
	}
	if err := dialect.Text(org, idemKey, runID, responseJSON); err != nil {
		return fmt.Errorf("settle idempotency: %w", err)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE flow_idempotency SET run_id=$1, response_json=$2, state=$3, updated_at=$4 WHERE org=$5 AND idem_key=$6`,
		runID, responseJSON, idemStateSettled, time.Now().UnixMilli(), org, idemKey)
	return err
}

func (s *flowStore) ReleaseIdempotency(ctx context.Context, org, idemKey string) {
	if idemKey == "" {
		return
	}
	_, _ = s.db.ExecContext(ctx,
		`DELETE FROM flow_idempotency WHERE org=$1 AND idem_key=$2 AND state=$3`,
		org, idemKey, idemStateInFlight)
}

// ReserveStageRun atomically inserts a running stage row guarded by the unique
// partial index ux_flow_runs_stage(org, workflow_id, stage). Returns (false, nil)
// if an active or completed run already exists for that workflow stage.
func (s *flowStore) ReserveStageRun(ctx context.Context, rec durableFlowRun) (bool, error) {
	if err := dialect.Text(rec.ID, rec.Org, rec.PrincipalUser, rec.WorkflowID, rec.Stage, rec.OpportunityID, rec.PersonID,
		rec.Action, rec.ObjectType, rec.ObjectID, rec.ApprovalID, rec.ApprovalReceiptID,
		rec.IdempotencyKey, rec.FlowIdempotencyKey, rec.PayloadHash, rec.Status, rec.ResponseJSON); err != nil {
		return false, fmt.Errorf("reserve stage run: %w", err)
	}
	now := time.Now().UnixMilli()
	if rec.CreatedAt == 0 {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO flow_runs (id,org,principal_user,workflow_id,stage,opportunity_id,person_id,action,object_type,object_id,approval_id,approval_receipt_id,idempotency_key,flow_idempotency_key,payload_hash,status,response_json,created_at,updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
		rec.ID, rec.Org, rec.PrincipalUser, rec.WorkflowID, rec.Stage, rec.OpportunityID, rec.PersonID,
		rec.Action, rec.ObjectType, rec.ObjectID, rec.ApprovalID, rec.ApprovalReceiptID,
		rec.IdempotencyKey, rec.FlowIdempotencyKey, rec.PayloadHash, rec.Status, rec.ResponseJSON,
		rec.CreatedAt, rec.UpdatedAt)
	if err != nil {
		if dialect.Unique(err) {
			return false, nil
		}
		return false, fmt.Errorf("reserve stage run: %w", err)
	}
	return true, nil
}

func (s *flowStore) CompleteStageRun(ctx context.Context, org, runID, status, approvalReceiptID, responseJSON string) error {
	if err := dialect.Text(org, runID, status, approvalReceiptID, responseJSON); err != nil {
		return fmt.Errorf("complete stage run: %w", err)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE flow_runs SET status=$1, approval_receipt_id=$2, response_json=$3, updated_at=$4 WHERE org=$5 AND id=$6`,
		status, approvalReceiptID, responseJSON, time.Now().UnixMilli(), org, runID)
	return err
}

// RecordApprovalConsumed durably persists the minted apps/auto approval receipt
// on the running stage row BEFORE external workflow effects are dispatched.
func (s *flowStore) RecordApprovalConsumed(ctx context.Context, org, runID, approvalReceiptID string) error {
	if err := dialect.Text(org, runID, approvalReceiptID); err != nil {
		return fmt.Errorf("record approval consumed: %w", err)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE flow_runs SET approval_receipt_id=$1, updated_at=$2 WHERE org=$3 AND id=$4`,
		approvalReceiptID, time.Now().UnixMilli(), org, runID)
	return err
}

// FindSettledRunByClaim looks up ONLY the exact claimed run bound to
// (org, runID, principalUser, workflowID, stage, payloadDigest) so crash
// recovery between CompleteStageRun and SettleIdempotency never matches
// caller-supplied body aliases or another principal's run.
func (s *flowStore) FindSettledRunByClaim(ctx context.Context, org, runID, principalUser, workflowID, stage, payloadDigest string) (string, bool, error) {
	if runID == "" || principalUser == "" {
		return "", false, nil
	}
	var resp string
	err := s.db.QueryRowContext(ctx,
		`SELECT response_json FROM flow_runs
WHERE id=$1 AND org=$2 AND principal_user=$3 AND workflow_id=$4 AND stage=$5 AND payload_hash=$6
  AND status IN ($7, $8) AND response_json <> ''`,
		runID, org, principalUser, workflowID, stage, payloadDigest, runStatusSucceeded, runStatusCompleted).Scan(&resp)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("find settled run by claim: %w", err)
	}
	return resp, true, nil
}

func (s *flowStore) ReleaseStageRun(ctx context.Context, org, runID string) {
	if runID == "" {
		return
	}
	_, _ = s.db.ExecContext(ctx,
		`DELETE FROM flow_runs WHERE org=$1 AND id=$2 AND status=$3`,
		org, runID, runStatusRunning)
}

func (s *flowStore) RecordCompletedRun(ctx context.Context, rec durableFlowRun) error {
	_, err := s.ReserveStageRun(ctx, rec)
	return err
}

// ListRuns reads durable flow run records scoped strictly to (org, workflowID)
// with exact-match optional filters. Empty filter values are omitted; non-empty
// idempotencyKey matches ONLY exact persisted idempotency_key or
// flow_idempotency_key (never matching empty-key rows).
func (s *flowStore) ListRuns(ctx context.Context, org, workflowID, opportunityID, idemKey, stage string) ([]durableFlowRun, error) {
	args := []any{org, workflowID}
	bind := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	q := `SELECT id,org,workflow_id,stage,opportunity_id,person_id,action,object_type,object_id,approval_id,approval_receipt_id,idempotency_key,flow_idempotency_key,payload_hash,status,response_json,created_at,updated_at
FROM flow_runs WHERE org=$1 AND workflow_id=$2`
	if opportunityID = strings.TrimSpace(opportunityID); opportunityID != "" {
		q += ` AND opportunity_id=` + bind(opportunityID)
	}
	if idemKey = strings.TrimSpace(idemKey); idemKey != "" {
		p := bind(idemKey)
		q += ` AND (idempotency_key=` + p + ` OR flow_idempotency_key=` + p + `)`
	}
	if stage = strings.TrimSpace(stage); stage != "" {
		q += ` AND stage=` + bind(stage)
	}
	q += ` ORDER BY created_at DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list flow runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []durableFlowRun
	for rows.Next() {
		var r durableFlowRun
		if err := rows.Scan(&r.ID, &r.Org, &r.WorkflowID, &r.Stage, &r.OpportunityID, &r.PersonID,
			&r.Action, &r.ObjectType, &r.ObjectID, &r.ApprovalID, &r.ApprovalReceiptID,
			&r.IdempotencyKey, &r.FlowIdempotencyKey, &r.PayloadHash, &r.Status, &r.ResponseJSON,
			&r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan flow run: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ── workflows ───────────────────────────────────────────────────────────────

const workflowColumns = `id,name,description,data,locked,enabled,schedule,created_at,updated_at`

func scanWorkflow(row interface{ Scan(...any) error }) (flowWorkflow, error) {
	var w flowWorkflow
	var data string
	var locked int
	var enabled int
	if err := row.Scan(&w.ID, &w.Name, &w.Description, &data, &locked, &enabled, &w.Schedule, &w.CreatedAt, &w.UpdatedAt); err != nil {
		return w, err
	}
	w.Data = json.RawMessage(data)
	w.Locked = locked != 0
	w.Enabled = enabled != 0
	return w, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// PutWorkflow inserts a new workflow into org.
func (s *flowStore) PutWorkflow(ctx context.Context, org string, w flowWorkflow) error {
	if err := dialect.Text(org, w.ID, w.Name, w.Description, string(w.Data), w.Schedule); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO flow_workflows (id,org,name,description,data,locked,enabled,schedule,created_at,updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		w.ID, org, w.Name, w.Description, string(w.Data), boolInt(w.Locked), boolInt(w.Enabled), w.Schedule, w.CreatedAt, w.UpdatedAt)
	if err != nil {
		return fmt.Errorf("insert flow workflow: %w", err)
	}
	return nil
}

// GetWorkflow reads one workflow of org. ok is false when org holds no such id.
func (s *flowStore) GetWorkflow(ctx context.Context, org, id string) (flowWorkflow, bool, error) {
	w, err := scanWorkflow(s.db.QueryRowContext(ctx, `SELECT `+workflowColumns+` FROM flow_workflows WHERE org=$1 AND id=$2`, org, id))
	if errors.Is(err, sql.ErrNoRows) {
		return flowWorkflow{}, false, nil
	}
	if err != nil {
		return flowWorkflow{}, false, fmt.Errorf("read flow workflow: %w", err)
	}
	return w, true, nil
}

// ListWorkflows reads one page of org's workflows, newest first, and how many
// there are in all.
func (s *flowStore) ListWorkflows(ctx context.Context, org string, page, size int) ([]flowWorkflow, int, error) {
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_workflows WHERE org=$1`, org).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count flow workflows: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+workflowColumns+` FROM flow_workflows WHERE org=$1 ORDER BY created_at DESC, id LIMIT $2 OFFSET $3`,
		org, size, (page-1)*size)
	if err != nil {
		return nil, 0, fmt.Errorf("list flow workflows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []flowWorkflow
	for rows.Next() {
		w, err := scanWorkflow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan flow workflow: %w", err)
		}
		out = append(out, w)
	}
	return out, total, rows.Err()
}

// UpdateWorkflow writes a workflow's mutable fields back.
func (s *flowStore) UpdateWorkflow(ctx context.Context, org string, w flowWorkflow) error {
	if err := dialect.Text(org, w.ID, w.Name, w.Description, string(w.Data), w.Schedule); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE flow_workflows SET name=$3, description=$4, data=$5, locked=$6, enabled=$7, schedule=$8, updated_at=$9 WHERE org=$1 AND id=$2`,
		org, w.ID, w.Name, w.Description, string(w.Data), boolInt(w.Locked), boolInt(w.Enabled), w.Schedule, w.UpdatedAt)
	if err != nil {
		return fmt.Errorf("update flow workflow: %w", err)
	}
	return nil
}

type enabledFlowRecord struct {
	Org  string
	Flow flowWorkflow
}

// ListEnabledFlows reads every enabled flow stored in this org database so
// startup reconciliation can re-arm durable schedules on the shared tasks engine.
func (s *flowStore) ListEnabledFlows(ctx context.Context) ([]enabledFlowRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT org,`+workflowColumns+` FROM flow_workflows WHERE enabled=1 ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, fmt.Errorf("list enabled flows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []enabledFlowRecord
	for rows.Next() {
		var org string
		var w flowWorkflow
		var data string
		var locked int
		var enabled int
		if err := rows.Scan(&org, &w.ID, &w.Name, &w.Description, &data, &locked, &enabled, &w.Schedule, &w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan enabled flow: %w", err)
		}
		w.Data = json.RawMessage(data)
		w.Locked = locked != 0
		w.Enabled = enabled != 0
		out = append(out, enabledFlowRecord{Org: org, Flow: w})
	}
	return out, rows.Err()
}

// DeleteWorkflow removes a workflow and every run and idempotency claim it
// accumulated.
func (s *flowStore) DeleteWorkflow(ctx context.Context, org, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM flow_workflows WHERE org=$1 AND id=$2`, org, id); err != nil {
		return fmt.Errorf("delete flow workflow: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM flow_runs WHERE org=$1 AND workflow_id=$2`, org, id); err != nil {
		return fmt.Errorf("delete flow runs: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM flow_idempotency WHERE org=$1 AND workflow_id=$2`, org, id); err != nil {
		return fmt.Errorf("delete flow idempotency: %w", err)
	}
	return nil
}

func (r durableFlowRun) toMap() map[string]any {
	out := map[string]any{
		"id":          r.ID,
		"run_id":      r.ID,
		"org_id":      r.Org,
		"workflow_id": r.WorkflowID,
		"status":      r.Status,
	}
	if r.ResponseJSON != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(r.ResponseJSON), &parsed) == nil && parsed != nil {
			for k, v := range parsed {
				out[k] = v
			}
		}
	}
	// Authoritative server columns always win over anything echoed in response_json.
	out["id"] = r.ID
	out["run_id"] = r.ID
	out["org_id"] = r.Org
	out["workflow_id"] = r.WorkflowID
	out["status"] = r.Status
	if r.Stage != "" {
		out["stage"] = r.Stage
	}
	if r.OpportunityID != "" {
		out["opportunity_id"] = r.OpportunityID
	}
	if r.IdempotencyKey != "" {
		out["idempotency_key"] = r.IdempotencyKey
	}
	if r.FlowIdempotencyKey != "" {
		out["flow_idempotency_key"] = r.FlowIdempotencyKey
	}
	if r.ApprovalID != "" {
		out["approval_id"] = r.ApprovalID
	}
	if r.ApprovalReceiptID != "" {
		out["approval_receipt_id"] = r.ApprovalReceiptID
	}
	if r.PayloadHash != "" {
		out["payload_hash"] = r.PayloadHash
	}
	return out
}

var (
	mountedMu     sync.Mutex
	mountedStores *cloud.OrgStore[*flowStore]
)

// Shutdown stops the durable flow scheduler worker and closes all open per-org
// flow ledger stores. Idempotent.
func Shutdown(ctx context.Context) error {
	stopFlowScheduler(ctx)
	mountedMu.Lock()
	stores := mountedStores
	mountedStores = nil
	mountedMu.Unlock()
	if stores == nil {
		return nil
	}
	return stores.CloseAll()
}

func (o ops) storeForOrg(org string) (*flowStore, error) {
	if o.s.State.stores == nil {
		return nil, errors.New("flow: durable store not configured")
	}
	ns, err := principal.OrgNamespace(org, principal.DefaultProject)
	if err != nil {
		return nil, err
	}
	return o.s.State.stores.For(ns)
}
