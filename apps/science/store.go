package science

// store.go — lightweight per-org orchestration metadata store for /v1/science.
//
// NO DUPLICATE EVIDENCE DATABASE: this store holds ONLY program charters/budgets,
// study epistemic modes + pre-registered expected-run manifests, and append-only
// operation pointer records linking shared run_id across the eight existing Hanzo
// APIs. Raw attempts, traces, scores, datasets, and analytics events stay in their
// authoritative subsystems (/v1/research, /v1/benchmark, /v1/eval, /v1/dataset,
// /v1/experiment, /v1/o11y, /v1/analytics, /v1/flag).

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
)

type store struct {
	db *sql.DB
}

func openStore(db *sql.DB) (*store, error) {
	s := &store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *store) Close() error { return s.db.Close() }

func (s *store) migrate() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS science_program (
  project            TEXT NOT NULL DEFAULT '',
  id                 TEXT NOT NULL,
  name               TEXT NOT NULL DEFAULT '',
  owner              TEXT NOT NULL DEFAULT '',
  charter            TEXT NOT NULL DEFAULT '',
  compute_budget_usd REAL NOT NULL DEFAULT 0,
  compute_spent_usd  REAL NOT NULL DEFAULT 0,
  acceptance_policy  TEXT NOT NULL DEFAULT '{}',
  surfaces           TEXT NOT NULL DEFAULT '[]',
  created_by         TEXT NOT NULL DEFAULT '',
  created_at         TEXT NOT NULL DEFAULT '',
  updated_at         TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (project, id)
);
CREATE TABLE IF NOT EXISTS science_study (
  project              TEXT NOT NULL DEFAULT '',
  id                   TEXT NOT NULL,
  program_id           TEXT NOT NULL DEFAULT '',
  title                TEXT NOT NULL DEFAULT '',
  question             TEXT NOT NULL DEFAULT '',
  mode                 TEXT NOT NULL DEFAULT 'exploratory',
  parent_study_id      TEXT NOT NULL DEFAULT '',
  expected_runs        TEXT NOT NULL DEFAULT '[]',
  preregistration_hash TEXT NOT NULL DEFAULT '',
  preregistered_at     TEXT NOT NULL DEFAULT '',
  created_by           TEXT NOT NULL DEFAULT '',
  created_at           TEXT NOT NULL DEFAULT '',
  updated_at           TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (project, id)
);
CREATE TABLE IF NOT EXISTS science_operation (
  id                 TEXT NOT NULL,
  project            TEXT NOT NULL DEFAULT '',
  program_id         TEXT NOT NULL DEFAULT '',
  kind               TEXT NOT NULL,
  surface            TEXT NOT NULL,
  upstream_ref       TEXT NOT NULL DEFAULT '',
  run_id             TEXT NOT NULL,
  study_id           TEXT NOT NULL DEFAULT '',
  benchmark_id       TEXT NOT NULL DEFAULT '',
  candidate_id       TEXT NOT NULL DEFAULT '',
  item_id            TEXT NOT NULL DEFAULT '',
  trace_id           TEXT NOT NULL DEFAULT '',
  agent_model        TEXT NOT NULL DEFAULT '',
  agent_harness      TEXT NOT NULL DEFAULT '',
  mcp_client         TEXT NOT NULL DEFAULT '',
  experiment_group   TEXT NOT NULL DEFAULT '',
  status             TEXT NOT NULL DEFAULT 'complete',
  confirmatory_claim INTEGER NOT NULL DEFAULT 0,
  discovery_kind     TEXT NOT NULL DEFAULT '',
  summary            TEXT NOT NULL DEFAULT '',
  metadata           TEXT NOT NULL DEFAULT '',
  recorded_by        TEXT NOT NULL DEFAULT '',
  recorded_at        TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (project, id)
);
CREATE INDEX IF NOT EXISTS idx_science_op_run ON science_operation (project, run_id);
CREATE INDEX IF NOT EXISTS idx_science_op_study ON science_operation (project, study_id);`

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	d := dialect.Of(s.db)
	if err := d.Migrate(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
		for _, c := range []struct{ name, ddl string }{
			{"agent_model", "TEXT NOT NULL DEFAULT ''"},
			{"agent_harness", "TEXT NOT NULL DEFAULT ''"},
			{"mcp_client", "TEXT NOT NULL DEFAULT ''"},
			{"experiment_group", "TEXT NOT NULL DEFAULT ''"},
			{"discovery_kind", "TEXT NOT NULL DEFAULT ''"},
			{"memory_receipts", "TEXT NOT NULL DEFAULT ''"},
		} {
			has, err := d.HasColumn(ctx, tx, "science_operation", c.name)
			if err != nil {
				return err
			}
			if has {
				continue
			}
			if _, err := tx.ExecContext(ctx, `ALTER TABLE science_operation ADD COLUMN `+c.name+` `+c.ddl); err != nil {
				return fmt.Errorf("add %s: %w", c.name, err)
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("science migrate: %w", err)
	}
	return nil
}

// ── programs ──────────────────────────────────────────────────────────────────

func (s *store) upsertProgram(ctx context.Context, p Program) error {
	pol, err := json.Marshal(p.AcceptancePolicy)
	if err != nil {
		return err
	}
	surfs, err := json.Marshal(p.Surfaces)
	if err != nil {
		return err
	}
	if err := dialect.Text(p.Project, p.ID, p.Name, p.Owner, p.Charter, p.CreatedBy, p.CreatedAt, p.UpdatedAt); err != nil {
		return fmt.Errorf("science upsert program: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO science_program (project, id, name, owner, charter, compute_budget_usd, compute_spent_usd, acceptance_policy, surfaces, created_by, created_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
ON CONFLICT (project, id) DO UPDATE SET
  name = EXCLUDED.name,
  owner = EXCLUDED.owner,
  charter = EXCLUDED.charter,
  compute_budget_usd = EXCLUDED.compute_budget_usd,
  compute_spent_usd = EXCLUDED.compute_spent_usd,
  acceptance_policy = EXCLUDED.acceptance_policy,
  surfaces = EXCLUDED.surfaces,
  updated_at = EXCLUDED.updated_at`,
		p.Project, p.ID, p.Name, p.Owner, p.Charter, p.ComputeBudgetUSD, p.ComputeSpentUSD,
		string(pol), string(surfs), p.CreatedBy, p.CreatedAt, p.UpdatedAt)
	if err != nil {
		return fmt.Errorf("science upsert program: %w", err)
	}
	return nil
}

func (s *store) getProgram(ctx context.Context, project, id string) (Program, bool, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT project, id, name, owner, charter, compute_budget_usd, compute_spent_usd, acceptance_policy, surfaces, created_by, created_at, updated_at
FROM science_program WHERE project=$1 AND id=$2`, project, id)
	p, err := scanProgram(row)
	if err == sql.ErrNoRows {
		return Program{}, false, nil
	}
	if err != nil {
		return Program{}, false, err
	}
	return p, true, nil
}

func (s *store) listPrograms(ctx context.Context, project string) ([]Program, error) {
	q := `SELECT project, id, name, owner, charter, compute_budget_usd, compute_spent_usd, acceptance_policy, surfaces, created_by, created_at, updated_at FROM science_program`
	var args []any
	if project != "" {
		q += ` WHERE project=$1`
		args = append(args, project)
	}
	q += ` ORDER BY project, id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("science list programs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Program
	for rows.Next() {
		p, err := scanProgram(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ── studies ───────────────────────────────────────────────────────────────────

func (s *store) upsertStudy(ctx context.Context, st Study) error {
	planned, err := json.Marshal(st.ExpectedRuns)
	if err != nil {
		return err
	}
	if err := dialect.Text(st.Project, st.ID, st.ProgramID, st.Title, st.Question, string(st.Mode),
		st.ParentStudyID, st.PreregistrationHash, st.PreregisteredAt, st.CreatedBy, st.CreatedAt, st.UpdatedAt); err != nil {
		return fmt.Errorf("science upsert study: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO science_study (project, id, program_id, title, question, mode, parent_study_id, expected_runs, preregistration_hash, preregistered_at, created_by, created_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
ON CONFLICT (project, id) DO UPDATE SET
  program_id = EXCLUDED.program_id,
  title = EXCLUDED.title,
  question = EXCLUDED.question,
  mode = EXCLUDED.mode,
  parent_study_id = EXCLUDED.parent_study_id,
  expected_runs = EXCLUDED.expected_runs,
  preregistration_hash = EXCLUDED.preregistration_hash,
  preregistered_at = EXCLUDED.preregistered_at,
  updated_at = EXCLUDED.updated_at`,
		st.Project, st.ID, st.ProgramID, st.Title, st.Question, string(st.Mode),
		st.ParentStudyID, string(planned), st.PreregistrationHash, st.PreregisteredAt,
		st.CreatedBy, st.CreatedAt, st.UpdatedAt)
	if err != nil {
		return fmt.Errorf("science upsert study: %w", err)
	}
	return nil
}

func (s *store) getStudy(ctx context.Context, project, id string) (Study, bool, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT project, id, program_id, title, question, mode, parent_study_id, expected_runs, preregistration_hash, preregistered_at, created_by, created_at, updated_at
FROM science_study WHERE project=$1 AND id=$2`, project, id)
	st, err := scanStudy(row)
	if err == sql.ErrNoRows {
		return Study{}, false, nil
	}
	if err != nil {
		return Study{}, false, err
	}
	return st, true, nil
}

func (s *store) listStudies(ctx context.Context, project, programID string, mode StudyMode) ([]Study, error) {
	q := `SELECT project, id, program_id, title, question, mode, parent_study_id, expected_runs, preregistration_hash, preregistered_at, created_by, created_at, updated_at FROM science_study WHERE 1=1`
	var args []any
	add := func(col string, val any) {
		args = append(args, val)
		q += fmt.Sprintf(" AND %s=$%d", col, len(args))
	}
	if project != "" {
		add("project", project)
	}
	if programID != "" {
		add("program_id", programID)
	}
	if mode != "" {
		add("mode", string(mode))
	}
	q += ` ORDER BY project, id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("science list studies: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Study{}
	for rows.Next() {
		st, err := scanStudy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ── operations (append-only; failed and partial runs are ALWAYS preserved) ────

func (s *store) appendOperation(ctx context.Context, op Operation) error {
	if err := dialect.Text(op.ID, op.Project, op.ProgramID, string(op.Kind), op.Surface, op.UpstreamRef,
		op.Ref.RunID, op.Ref.StudyID, op.Ref.BenchmarkID, op.Ref.CandidateID, op.Ref.ItemID, op.Ref.TraceID,
		op.Ref.AgentModel, op.Ref.AgentHarness, op.Ref.MCPClient, op.Ref.ExperimentGroup,
		string(op.Status), op.DiscoveryKind, op.Summary, string(op.Metadata), op.RecordedBy, op.RecordedAt); err != nil {
		return fmt.Errorf("science append operation: %w", err)
	}
	claim := 0
	if op.ConfirmatoryClaim {
		claim = 1
	}
	var memRcpts string
	if len(op.MemoryReceipts) > 0 {
		raw, err := json.Marshal(op.MemoryReceipts)
		if err != nil {
			return fmt.Errorf("science marshal memory_receipts: %w", err)
		}
		memRcpts = string(raw)
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO science_operation (
  id, project, program_id, kind, surface, upstream_ref,
  run_id, study_id, benchmark_id, candidate_id, item_id, trace_id,
  agent_model, agent_harness, mcp_client, experiment_group,
  status, confirmatory_claim, discovery_kind, summary, metadata, memory_receipts, recorded_by, recorded_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24)`,
		op.ID, op.Project, op.ProgramID, string(op.Kind), op.Surface, op.UpstreamRef,
		op.Ref.RunID, op.Ref.StudyID, op.Ref.BenchmarkID, op.Ref.CandidateID, op.Ref.ItemID, op.Ref.TraceID,
		op.Ref.AgentModel, op.Ref.AgentHarness, op.Ref.MCPClient, op.Ref.ExperimentGroup,
		string(op.Status), claim, op.DiscoveryKind, op.Summary, string(op.Metadata), memRcpts, op.RecordedBy, op.RecordedAt)
	if err != nil {
		return fmt.Errorf("science append operation: %w", err)
	}
	return nil
}

type opQuery struct {
	project         string
	programID       string
	runID           string
	studyID         string
	benchmarkID     string
	candidateID     string
	agentModel      string
	agentHarness    string
	mcpClient       string
	experimentGroup string
	kind            OperationKind
	status          OperationStatus
}

func (s *store) listOperations(ctx context.Context, f opQuery) ([]Operation, error) {
	q := `SELECT id, project, program_id, kind, surface, upstream_ref,
  run_id, study_id, benchmark_id, candidate_id, item_id, trace_id,
  agent_model, agent_harness, mcp_client, experiment_group,
  status, confirmatory_claim, discovery_kind, summary, metadata, memory_receipts, recorded_by, recorded_at
FROM science_operation WHERE 1=1`
	var args []any
	add := func(col string, val any) {
		args = append(args, val)
		q += fmt.Sprintf(" AND %s=$%d", col, len(args))
	}
	if f.project != "" {
		add("project", f.project)
	}
	if f.programID != "" {
		add("program_id", f.programID)
	}
	if f.runID != "" {
		add("run_id", f.runID)
	}
	if f.studyID != "" {
		add("study_id", f.studyID)
	}
	if f.benchmarkID != "" {
		add("benchmark_id", f.benchmarkID)
	}
	if f.candidateID != "" {
		add("candidate_id", f.candidateID)
	}
	if f.agentModel != "" {
		add("agent_model", f.agentModel)
	}
	if f.agentHarness != "" {
		add("agent_harness", f.agentHarness)
	}
	if f.mcpClient != "" {
		add("mcp_client", f.mcpClient)
	}
	if f.experimentGroup != "" {
		add("experiment_group", f.experimentGroup)
	}
	if f.kind != "" {
		add("kind", string(f.kind))
	}
	if f.status != "" {
		add("status", string(f.status))
	}
	q += ` ORDER BY recorded_at ASC, id ASC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("science list operations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Operation{}
	for rows.Next() {
		op, err := scanOperation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanProgram(sc scanner) (Program, error) {
	var p Program
	var pol, surfs string
	if err := sc.Scan(&p.Project, &p.ID, &p.Name, &p.Owner, &p.Charter,
		&p.ComputeBudgetUSD, &p.ComputeSpentUSD, &pol, &surfs,
		&p.CreatedBy, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return Program{}, err
	}
	if pol != "" {
		_ = json.Unmarshal([]byte(pol), &p.AcceptancePolicy)
	}
	if surfs != "" {
		_ = json.Unmarshal([]byte(surfs), &p.Surfaces)
	}
	return p, nil
}

func scanStudy(sc scanner) (Study, error) {
	var st Study
	var mode, planned string
	if err := sc.Scan(&st.Project, &st.ID, &st.ProgramID, &st.Title, &st.Question,
		&mode, &st.ParentStudyID, &planned, &st.PreregistrationHash, &st.PreregisteredAt,
		&st.CreatedBy, &st.CreatedAt, &st.UpdatedAt); err != nil {
		return Study{}, err
	}
	st.Mode = StudyMode(mode)
	if planned != "" {
		_ = json.Unmarshal([]byte(planned), &st.ExpectedRuns)
	}
	return st, nil
}

func scanOperation(sc scanner) (Operation, error) {
	var op Operation
	var kind, status, meta, memRcpts string
	var claim int
	if err := sc.Scan(&op.ID, &op.Project, &op.ProgramID, &kind, &op.Surface, &op.UpstreamRef,
		&op.Ref.RunID, &op.Ref.StudyID, &op.Ref.BenchmarkID, &op.Ref.CandidateID, &op.Ref.ItemID, &op.Ref.TraceID,
		&op.Ref.AgentModel, &op.Ref.AgentHarness, &op.Ref.MCPClient, &op.Ref.ExperimentGroup,
		&status, &claim, &op.DiscoveryKind, &op.Summary, &meta, &memRcpts, &op.RecordedBy, &op.RecordedAt); err != nil {
		return Operation{}, err
	}
	op.Kind = OperationKind(kind)
	op.Status = OperationStatus(status)
	op.ConfirmatoryClaim = claim != 0
	if meta != "" {
		op.Metadata = json.RawMessage(meta)
	}
	if memRcpts != "" {
		_ = json.Unmarshal([]byte(memRcpts), &op.MemoryReceipts)
	}
	return op, nil
}
