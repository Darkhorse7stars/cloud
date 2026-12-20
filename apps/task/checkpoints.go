package task

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/once"
	"zap-proto.io/zip"
)

const (
	taskIdemInFlight = "in_flight"
	taskIdemSettled  = "settled"
)

// StageCheckpoint is one durable workflow-stage checkpoint stored in the org's
// SQLite/PostgreSQL task database. It survives process restarts and is rebuilt
// strictly within (org, project_key, workflow_id, opportunity_id).
type StageCheckpoint struct {
	Org                string
	ProjectKey         string
	WorkflowID         string
	Stage              string
	OpportunityID      string
	PersonID           string
	IssueNumber        int
	FlowRunID          string
	IdempotencyKey     string
	TaskIdempotencyKey string
	PayloadHash        string
	CheckpointDigest   string
	ApprovalID         string
	ApprovalReceiptID  string
	CommsReceiptID     string
	ContractReceiptID  string
	Status             string
	CompletedAt        string
	UpdatedAt          int64
}

type taskIdemClaim struct {
	fresh            bool
	replayed         bool
	conflictMismatch bool
	conflictInFlight bool
	responseJSON     string
}

func migrateCheckpoints(ctx context.Context, tx *sql.Tx) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS task_idempotency (
  org            TEXT NOT NULL,
  project_key    TEXT NOT NULL,
  idem_key       TEXT NOT NULL,
  payload_digest TEXT NOT NULL,
  issue_number   BIGINT NOT NULL DEFAULT 0,
  response_json  TEXT NOT NULL DEFAULT '',
  state          TEXT NOT NULL,
  created_at     BIGINT NOT NULL,
  updated_at     BIGINT NOT NULL,
  PRIMARY KEY (org, project_key, idem_key)
);

CREATE TABLE IF NOT EXISTS task_checkpoints (
  org                  TEXT NOT NULL,
  project_key          TEXT NOT NULL,
  workflow_id          TEXT NOT NULL,
  stage                TEXT NOT NULL,
  opportunity_id       TEXT NOT NULL DEFAULT '',
  person_id            TEXT NOT NULL DEFAULT '',
  issue_number         BIGINT NOT NULL DEFAULT 0,
  flow_run_id          TEXT NOT NULL DEFAULT '',
  idempotency_key      TEXT NOT NULL DEFAULT '',
  task_idempotency_key TEXT NOT NULL DEFAULT '',
  payload_hash         TEXT NOT NULL DEFAULT '',
  checkpoint_digest    TEXT NOT NULL DEFAULT '',
  approval_id          TEXT NOT NULL DEFAULT '',
  approval_receipt_id  TEXT NOT NULL DEFAULT '',
  comms_receipt_id     TEXT NOT NULL DEFAULT '',
  contract_receipt_id  TEXT NOT NULL DEFAULT '',
  status               TEXT NOT NULL DEFAULT 'done',
  completed_at         TEXT NOT NULL DEFAULT '',
  updated_at           BIGINT NOT NULL,
  PRIMARY KEY (org, project_key, workflow_id, stage)
);
CREATE INDEX IF NOT EXISTS ix_task_checkpoints_lookup
  ON task_checkpoints(org, project_key, workflow_id, opportunity_id);
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("task checkpoints migrate: %w", err)
	}
	return nil
}

// ClaimTaskIdempotency atomically claims (org, projectKey, idemKey) bound to
// payloadDigest. Empty idemKey is never stored or matched (no wildcard).
func (s *Store) ClaimTaskIdempotency(ctx context.Context, org, projectKey, idemKey, payloadDigest string) (taskIdemClaim, error) {
	if idemKey == "" {
		return taskIdemClaim{fresh: true}, nil
	}
	pk := strings.ToUpper(strings.TrimSpace(projectKey))
	if err := dialect.Text(org, pk, idemKey, payloadDigest); err != nil {
		return taskIdemClaim{}, fmt.Errorf("claim task idempotency: %w", err)
	}
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO task_idempotency (org,project_key,idem_key,payload_digest,issue_number,response_json,state,created_at,updated_at)
VALUES ($1,$2,$3,$4,0,'',$5,$6,$7)
ON CONFLICT(org, project_key, idem_key) DO NOTHING`,
		org, pk, idemKey, payloadDigest, taskIdemInFlight, now, now)
	if err != nil {
		return taskIdemClaim{}, fmt.Errorf("claim task idempotency: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return taskIdemClaim{fresh: true}, nil
	}
	var existingDigest, existingResp, existingState string
	err = s.db.QueryRowContext(ctx,
		`SELECT payload_digest,response_json,state FROM task_idempotency WHERE org=$1 AND project_key=$2 AND idem_key=$3`,
		org, pk, idemKey).Scan(&existingDigest, &existingResp, &existingState)
	if err != nil {
		return taskIdemClaim{}, fmt.Errorf("read task idempotency: %w", err)
	}
	if existingDigest != payloadDigest {
		return taskIdemClaim{conflictMismatch: true}, nil
	}
	if existingState == taskIdemSettled {
		return taskIdemClaim{replayed: true, responseJSON: existingResp}, nil
	}
	return taskIdemClaim{conflictInFlight: true}, nil
}

func (s *Store) SettleTaskIdempotency(ctx context.Context, org, projectKey, idemKey string, issueNumber int, responseJSON string) error {
	if idemKey == "" {
		return nil
	}
	pk := strings.ToUpper(strings.TrimSpace(projectKey))
	if err := dialect.Text(org, pk, idemKey, responseJSON); err != nil {
		return fmt.Errorf("settle task idempotency: %w", err)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE task_idempotency SET issue_number=$1, response_json=$2, state=$3, updated_at=$4
WHERE org=$5 AND project_key=$6 AND idem_key=$7`,
		issueNumber, responseJSON, taskIdemSettled, time.Now().UnixMilli(), org, pk, idemKey)
	return err
}

func (s *Store) ReleaseTaskIdempotency(ctx context.Context, org, projectKey, idemKey string) {
	if idemKey == "" {
		return
	}
	pk := strings.ToUpper(strings.TrimSpace(projectKey))
	_, _ = s.db.ExecContext(ctx,
		`DELETE FROM task_idempotency WHERE org=$1 AND project_key=$2 AND idem_key=$3 AND state=$4`,
		org, pk, idemKey, taskIdemInFlight)
}

// UpsertStageCheckpoint durably persists a stage checkpoint row before the
// caller acknowledges completion.
func (s *Store) UpsertStageCheckpoint(ctx context.Context, cp StageCheckpoint) error {
	cp.ProjectKey = strings.ToUpper(strings.TrimSpace(cp.ProjectKey))
	if err := dialect.Text(cp.Org, cp.ProjectKey, cp.WorkflowID, cp.Stage, cp.OpportunityID, cp.PersonID,
		cp.FlowRunID, cp.IdempotencyKey, cp.TaskIdempotencyKey, cp.PayloadHash, cp.CheckpointDigest,
		cp.ApprovalID, cp.ApprovalReceiptID, cp.CommsReceiptID, cp.ContractReceiptID, cp.Status, cp.CompletedAt); err != nil {
		return fmt.Errorf("upsert checkpoint: %w", err)
	}
	if cp.UpdatedAt == 0 {
		cp.UpdatedAt = time.Now().UnixMilli()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO task_checkpoints (org,project_key,workflow_id,stage,opportunity_id,person_id,issue_number,flow_run_id,idempotency_key,task_idempotency_key,payload_hash,checkpoint_digest,approval_id,approval_receipt_id,comms_receipt_id,contract_receipt_id,status,completed_at,updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
ON CONFLICT(org, project_key, workflow_id, stage) DO UPDATE SET
  opportunity_id=excluded.opportunity_id,
  person_id=excluded.person_id,
  issue_number=excluded.issue_number,
  flow_run_id=excluded.flow_run_id,
  idempotency_key=excluded.idempotency_key,
  task_idempotency_key=excluded.task_idempotency_key,
  payload_hash=excluded.payload_hash,
  checkpoint_digest=excluded.checkpoint_digest,
  approval_id=excluded.approval_id,
  approval_receipt_id=excluded.approval_receipt_id,
  comms_receipt_id=excluded.comms_receipt_id,
  contract_receipt_id=excluded.contract_receipt_id,
  status=excluded.status,
  completed_at=excluded.completed_at,
  updated_at=excluded.updated_at`,
		cp.Org, cp.ProjectKey, cp.WorkflowID, cp.Stage, cp.OpportunityID, cp.PersonID,
		cp.IssueNumber, cp.FlowRunID, cp.IdempotencyKey, cp.TaskIdempotencyKey, cp.PayloadHash,
		cp.CheckpointDigest, cp.ApprovalID, cp.ApprovalReceiptID, cp.CommsReceiptID,
		cp.ContractReceiptID, cp.Status, cp.CompletedAt, cp.UpdatedAt)
	if err != nil {
		return fmt.Errorf("upsert checkpoint: %w", err)
	}
	return nil
}

// ListStageCheckpoints rebuilds durable stage checkpoints for (org, projectKey)
// matching exact workflowID and/or opportunityID filters.
func (s *Store) ListStageCheckpoints(ctx context.Context, org, projectKey, workflowID, opportunityID string) ([]StageCheckpoint, error) {
	args := []any{org}
	bind := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	q := `SELECT org,project_key,workflow_id,stage,opportunity_id,person_id,issue_number,flow_run_id,idempotency_key,task_idempotency_key,payload_hash,checkpoint_digest,approval_id,approval_receipt_id,comms_receipt_id,contract_receipt_id,status,completed_at,updated_at
FROM task_checkpoints WHERE org=$1`
	if pk := strings.ToUpper(strings.TrimSpace(projectKey)); pk != "" {
		q += ` AND project_key=` + bind(pk)
	}
	if wf := strings.TrimSpace(workflowID); wf != "" {
		q += ` AND workflow_id=` + bind(wf)
	}
	if opp := strings.TrimSpace(opportunityID); opp != "" {
		q += ` AND opportunity_id=` + bind(opp)
	}
	q += ` ORDER BY updated_at ASC, stage ASC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list checkpoints: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []StageCheckpoint
	for rows.Next() {
		var cp StageCheckpoint
		if err := rows.Scan(&cp.Org, &cp.ProjectKey, &cp.WorkflowID, &cp.Stage, &cp.OpportunityID, &cp.PersonID,
			&cp.IssueNumber, &cp.FlowRunID, &cp.IdempotencyKey, &cp.TaskIdempotencyKey, &cp.PayloadHash,
			&cp.CheckpointDigest, &cp.ApprovalID, &cp.ApprovalReceiptID, &cp.CommsReceiptID,
			&cp.ContractReceiptID, &cp.Status, &cp.CompletedAt, &cp.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan checkpoint: %w", err)
		}
		out = append(out, cp)
	}
	return out, rows.Err()
}

// GetStageCheckpointByNumber reads one durable checkpoint issue by (org, projectKey, number).
func (s *Store) GetStageCheckpointByNumber(ctx context.Context, org, projectKey string, number int) (StageCheckpoint, bool, error) {
	pk := strings.ToUpper(strings.TrimSpace(projectKey))
	row := s.db.QueryRowContext(ctx,
		`SELECT org,project_key,workflow_id,stage,opportunity_id,person_id,issue_number,flow_run_id,idempotency_key,task_idempotency_key,payload_hash,checkpoint_digest,approval_id,approval_receipt_id,comms_receipt_id,contract_receipt_id,status,completed_at,updated_at
FROM task_checkpoints WHERE org=$1 AND project_key=$2 AND issue_number=$3 LIMIT 1`, org, pk, number)
	var cp StageCheckpoint
	err := row.Scan(&cp.Org, &cp.ProjectKey, &cp.WorkflowID, &cp.Stage, &cp.OpportunityID, &cp.PersonID,
		&cp.IssueNumber, &cp.FlowRunID, &cp.IdempotencyKey, &cp.TaskIdempotencyKey, &cp.PayloadHash,
		&cp.CheckpointDigest, &cp.ApprovalID, &cp.ApprovalReceiptID, &cp.CommsReceiptID,
		&cp.ContractReceiptID, &cp.Status, &cp.CompletedAt, &cp.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return StageCheckpoint{}, false, nil
	}
	if err != nil {
		return StageCheckpoint{}, false, fmt.Errorf("get checkpoint: %w", err)
	}
	return cp, true, nil
}

func checkpointToIssueView(cp StageCheckpoint) issueView {
	status := cp.Status
	if status == "" {
		status = "done"
	}
	ts := cp.UpdatedAt / 1000
	return issueView{
		ID:                fmt.Sprintf("chk_%s_%d", cp.ProjectKey, cp.IssueNumber),
		Identifier:        ident(cp.ProjectKey, cp.IssueNumber),
		ProjectKey:        cp.ProjectKey,
		Number:            cp.IssueNumber,
		Num:               cp.IssueNumber,
		OrgID:             cp.Org,
		Kind:              "issue",
		Source:            "crm",
		Title:             "Stage checkpoint: " + cp.Stage,
		Status:            status,
		Priority:          "none",
		Labels:            []string{},
		Stage:             cp.Stage,
		WorkflowID:        cp.WorkflowID,
		OpportunityID:     cp.OpportunityID,
		FlowRunID:         cp.FlowRunID,
		CheckpointDigest:  cp.CheckpointDigest,
		PayloadHash:       cp.PayloadHash,
		IdempotencyKey:    cp.IdempotencyKey,
		ApprovalID:        cp.ApprovalID,
		ApprovalReceiptID: cp.ApprovalReceiptID,
		CommsReceiptID:    cp.CommsReceiptID,
		ContractReceiptID: cp.ContractReceiptID,
		CompletedAt:       cp.CompletedAt,
		CreatedAt:         ts,
		UpdatedAt:         ts,
	}
}

type checkpointInput struct {
	OrgID              string
	Stage              string
	WorkflowID         string
	OpportunityID      string
	PersonID           string
	FlowRunID          string
	IdempotencyKey     string
	TaskIdempotencyKey string
	PayloadHash        string
	CheckpointDigest   string
	ApprovalID         string
	ApprovalReceiptID  string
	CommsReceiptID     string
	ContractReceiptID  string
}

func (c checkpointInput) active() bool {
	return strings.TrimSpace(c.Stage) != "" || strings.TrimSpace(c.WorkflowID) != "" || strings.TrimSpace(c.CheckpointDigest) != ""
}

func issueCreateDigest(projectKey string, in *newIssue) string {
	b, _ := json.Marshal(struct {
		Key               string `json:"key"`
		Title             string `json:"title"`
		Description       string `json:"description"`
		Status            string `json:"status"`
		Priority          string `json:"priority"`
		Stage             string `json:"stage"`
		WorkflowID        string `json:"workflow_id"`
		OpportunityID     string `json:"opportunity_id"`
		PersonID          string `json:"person_id"`
		FlowRunID         string `json:"flow_run_id"`
		PayloadHash       string `json:"payload_hash"`
		CheckpointDigest  string `json:"checkpoint_digest"`
		ApprovalID        string `json:"approval_id"`
		ApprovalReceiptID string `json:"approval_receipt_id"`
		CommsReceiptID    string `json:"comms_receipt_id"`
		ContractReceiptID string `json:"contract_receipt_id"`
	}{
		Key:               strings.ToUpper(strings.TrimSpace(projectKey)),
		Title:             strings.TrimSpace(in.Title),
		Description:       in.Description,
		Status:            strings.TrimSpace(in.Status),
		Priority:          strings.TrimSpace(in.Priority),
		Stage:             strings.TrimSpace(in.checkpoint.Stage),
		WorkflowID:        strings.TrimSpace(in.checkpoint.WorkflowID),
		OpportunityID:     strings.TrimSpace(in.checkpoint.OpportunityID),
		PersonID:          strings.TrimSpace(in.checkpoint.PersonID),
		FlowRunID:         strings.TrimSpace(in.checkpoint.FlowRunID),
		PayloadHash:       strings.TrimSpace(in.checkpoint.PayloadHash),
		CheckpointDigest:  strings.TrimSpace(in.checkpoint.CheckpointDigest),
		ApprovalID:        strings.TrimSpace(in.checkpoint.ApprovalID),
		ApprovalReceiptID: strings.TrimSpace(in.checkpoint.ApprovalReceiptID),
		CommsReceiptID:    strings.TrimSpace(in.checkpoint.CommsReceiptID),
		ContractReceiptID: strings.TrimSpace(in.checkpoint.ContractReceiptID),
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func ensureCheckpointProject(ctx context.Context, st *Store, org, rawKey string) (Project, error) {
	key := strings.ToUpper(strings.TrimSpace(rawKey))
	if key == "" {
		return Project{}, zip.ErrBadRequest("project key required")
	}
	if !keyRE.MatchString(key) {
		// Derive a valid uppercase key if the caller passed a repo-like slug.
		key = deriveKey(rawKey)
		if !keyRE.MatchString(key) {
			return Project{}, zip.ErrBadRequest("invalid project key")
		}
	}
	p, err := st.GetProject(ctx, org, key)
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, errNotFound) {
		return Project{}, zip.Errorf(http.StatusInternalServerError, "task: get project: %v", err)
	}
	now := time.Now().Unix()
	np := Project{ID: mint.ID("prj"), Org: org, Key: key, Name: key, CreatedAt: now, UpdatedAt: now}
	if cerr := st.CreateProject(ctx, np); cerr != nil {
		if errors.Is(cerr, errConflict) {
			return st.GetProject(ctx, org, key)
		}
		return Project{}, zip.Errorf(http.StatusInternalServerError, "task: create project: %v", cerr)
	}
	return np, nil
}

func (o ops) createDurableCheckpoint(ctx context.Context, in *newIssue, headerIdemKey string) (*issueView, error) {
	if err := csrf(ctx, changes); err != nil {
		return nil, err
	}
	st, org, err := o.index(ctx)
	if err != nil {
		return nil, err
	}
	if bodyOrg := strings.TrimSpace(in.checkpoint.OrgID); bodyOrg != "" && bodyOrg != org {
		return nil, zip.ErrForbidden("org mismatch: tenant comes strictly from authenticated principal")
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "done"
	}
	if !statuses[status] {
		return nil, zip.ErrBadRequest("unknown status")
	}
	idemKey, err := once.Clean("Idempotency-Key", headerIdemKey)
	if err != nil {
		return nil, err
	}
	if idemKey == "" {
		idemKey, err = once.Clean("task_idempotency_key", in.checkpoint.TaskIdempotencyKey)
		if err != nil {
			return nil, err
		}
	}
	if idemKey == "" {
		idemKey, err = once.Clean("idempotency_key", in.checkpoint.IdempotencyKey)
		if err != nil {
			return nil, err
		}
	}

	proj, err := ensureCheckpointProject(ctx, st, org, in.Key)
	if err != nil {
		return nil, err
	}
	digest := issueCreateDigest(proj.Key, in)
	if idemKey != "" {
		claim, cerr := st.ClaimTaskIdempotency(ctx, org, proj.Key, idemKey, digest)
		if cerr != nil {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "task: idempotency unavailable: %v", cerr)
		}
		switch {
		case claim.conflictMismatch:
			return nil, zip.ErrConflict("idempotency_payload_mismatch: Idempotency-Key already used for a different task checkpoint")
		case claim.replayed:
			var prev issueView
			if json.Unmarshal([]byte(claim.responseJSON), &prev) == nil {
				return &prev, nil
			}
			return nil, zip.Errorf(http.StatusInternalServerError, "task: corrupt cached idempotency response")
		case claim.conflictInFlight:
			return nil, zip.ErrConflict("task checkpoint with this Idempotency-Key is already in progress")
		}
	}
	settled := false
	defer func() {
		if !settled && idemKey != "" {
			st.ReleaseTaskIdempotency(ctx, org, proj.Key, idemKey)
		}
	}()

	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = "Stage checkpoint: " + strings.TrimSpace(in.checkpoint.Stage)
	}
	now := time.Now().UTC()
	nowUnix := now.Unix()
	extRef := ""
	if wf := strings.TrimSpace(in.checkpoint.WorkflowID); wf != "" && strings.TrimSpace(in.checkpoint.Stage) != "" {
		extRef = "flow:" + wf + ":" + strings.TrimSpace(in.checkpoint.Stage)
	}
	created, err := st.CreateIssueOnce(ctx, Issue{
		ID:          mint.ID("issue"),
		ProjectID:   proj.ID,
		Org:         org,
		Kind:        "issue",
		Source:      "crm",
		ExtRef:      extRef,
		Title:       title,
		Description: in.Description,
		Status:      status,
		Priority:    "none",
		CreatedAt:   nowUnix,
		UpdatedAt:   nowUnix,
	}, idemKey)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "task: create checkpoint issue: %v", err)
	}

	completedAt := now.Format(time.RFC3339Nano)
	wfID := strings.TrimSpace(in.checkpoint.WorkflowID)
	stage := strings.TrimSpace(in.checkpoint.Stage)
	if wfID == "" {
		wfID = fmt.Sprintf("issue-%d", created.Number)
	}
	if stage == "" {
		stage = fmt.Sprintf("stage-%d", created.Number)
	}
	cp := StageCheckpoint{
		Org:                org,
		ProjectKey:         proj.Key,
		WorkflowID:         wfID,
		Stage:              stage,
		OpportunityID:      strings.TrimSpace(in.checkpoint.OpportunityID),
		PersonID:           strings.TrimSpace(in.checkpoint.PersonID),
		IssueNumber:        created.Number,
		FlowRunID:          strings.TrimSpace(in.checkpoint.FlowRunID),
		IdempotencyKey:     strings.TrimSpace(in.checkpoint.IdempotencyKey),
		TaskIdempotencyKey: idemKey,
		PayloadHash:        strings.TrimSpace(in.checkpoint.PayloadHash),
		CheckpointDigest:   strings.TrimSpace(in.checkpoint.CheckpointDigest),
		ApprovalID:         strings.TrimSpace(in.checkpoint.ApprovalID),
		ApprovalReceiptID:  strings.TrimSpace(in.checkpoint.ApprovalReceiptID),
		CommsReceiptID:     strings.TrimSpace(in.checkpoint.CommsReceiptID),
		ContractReceiptID:  strings.TrimSpace(in.checkpoint.ContractReceiptID),
		Status:             status,
		CompletedAt:        completedAt,
		UpdatedAt:          now.UnixMilli(),
	}
	if err := st.UpsertStageCheckpoint(ctx, cp); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "task: persist stage checkpoint: %v", err)
	}
	v := indexIssue(proj.Key, created)
	v.Num = created.Number
	v.OrgID = org
	v.Stage = cp.Stage
	v.WorkflowID = cp.WorkflowID
	v.OpportunityID = cp.OpportunityID
	v.FlowRunID = cp.FlowRunID
	v.CheckpointDigest = cp.CheckpointDigest
	v.PayloadHash = cp.PayloadHash
	v.IdempotencyKey = cp.IdempotencyKey
	v.ApprovalID = cp.ApprovalID
	v.ApprovalReceiptID = cp.ApprovalReceiptID
	v.CommsReceiptID = cp.CommsReceiptID
	v.ContractReceiptID = cp.ContractReceiptID
	v.CompletedAt = cp.CompletedAt

	if idemKey != "" {
		raw, _ := json.Marshal(v)
		if err := st.SettleTaskIdempotency(ctx, org, proj.Key, idemKey, created.Number, string(raw)); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "task: persist idempotency: %v", err)
		}
		settled = true
	}
	return &v, nil
}
