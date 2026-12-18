package guide

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/tenure"
	"hanzo.ai/namespace"
)

// Store is one org's guide database. Isolation is PHYSICAL: cloud.OrgStore opens a
// distinct database per org (the file {DataDir}/orgs/{org}/guide.db, or a schema on
// hanzo-sql), so there is no org column and no cross-org query is expressible. Its
// SQL is the dialect both engines share (sdk/dialect). It holds these tables:
//
//   - progress:   one row per step whose state has diverged from the todo default.
//   - actions:    the Business AI action ledger — every "do it for me" tool call,
//     its args, and its outcome. It is both the audit-visible record and
//     the backing state for the "acted" auto-detect signal.
//   - curriculum: at most one row — the org's custom curriculum override (raw doc).
//
// The caller (guide.Use) opens it through cloud.NewOrgStoreAt; openStore below is
// the per-org open func. cloud.OrgDB has already applied the WAL/busy pragmas and
// single-writer bound, so openStore only migrates.
//
// A step's note is a sealed column (internal/org, field.go): what a person wrote about
// their own progress rests as ciphertext, bound to the org, the step and the column.
type Store struct {
	db     *sql.DB
	fields *tenure.Fields
}

// subsystem names the store, and keys its sealed column.
const subsystem = "guide"

var progressKey, progressSealed = []string{"step_id"}, []string{"note"}

// openStore opens the org's guide database for ns and keys its sealed column. master is
// cloud.Deps.MasterKey; with none the store does not open, so no note is ever written in
// the clear because a key was missing.
func openStore(master []byte) func(namespace.Namespace, *sql.DB) (*Store, error) {
	return func(ns namespace.Namespace, db *sql.DB) (*Store, error) {
		c, err := tenure.NewCipher(master)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("guide: %w", err)
		}
		fields, err := c.Fields(ns, subsystem)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("guide: %w", err)
		}
		s := &Store{db: db, fields: fields}
		if err := s.migrate(); err != nil {
			_ = db.Close()
			return nil, err
		}
		return s, nil
	}
}

func (s *Store) migrate() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS guide_progress (
  step_id    TEXT PRIMARY KEY,
  state      TEXT NOT NULL,
  source     TEXT NOT NULL DEFAULT '',
  note       TEXT NOT NULL DEFAULT '',
  updated_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS guide_actions (
  id         TEXT PRIMARY KEY,
  step_id    TEXT NOT NULL,
  tool       TEXT NOT NULL,
  args       TEXT NOT NULL DEFAULT '',
  result     TEXT NOT NULL DEFAULT '',
  ok         BIGINT NOT NULL DEFAULT 0,
  err        TEXT NOT NULL DEFAULT '',
  created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_guide_actions_tool_ok ON guide_actions(tool, ok);
CREATE INDEX IF NOT EXISTS ix_guide_actions_created ON guide_actions(created_at);
CREATE TABLE IF NOT EXISTS guide_curriculum (
  id         BIGINT PRIMARY KEY CHECK (id = 1),
  doc        TEXT NOT NULL,
  updated_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS guide_ventures (
  slug                    TEXT PRIMARY KEY,
  venture_org             TEXT NOT NULL,
  studio_org              TEXT NOT NULL,
  title                   TEXT NOT NULL,
  thesis                  TEXT NOT NULL DEFAULT '',
  sponsor                 TEXT NOT NULL DEFAULT '',
  owner                   TEXT NOT NULL DEFAULT '',
  stage                   TEXT NOT NULL DEFAULT 'intake',
  status                  TEXT NOT NULL DEFAULT 'active',
  imported                BIGINT NOT NULL DEFAULT 0,
  playbook_version        TEXT NOT NULL DEFAULT '',
  initial_budget_micro_usd BIGINT NOT NULL DEFAULT 0,
  spend_micro_usd         BIGINT NOT NULL DEFAULT 0,
  pending_decisions       BIGINT NOT NULL DEFAULT 0,
  failed_runs             BIGINT NOT NULL DEFAULT 0,
  evidence                TEXT NOT NULL DEFAULT '[]',
  latest_evidence         TEXT NOT NULL DEFAULT '',
  formation_id            TEXT NOT NULL DEFAULT '',
  setup_json              TEXT NOT NULL DEFAULT '{}',
  created_at              BIGINT NOT NULL,
  updated_at              BIGINT NOT NULL
);
`
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	d := dialect.Of(s.db)
	if err := d.Migrate(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ddl)
		return err
	}); err != nil {
		return fmt.Errorf("guide migrate: %w", err)
	}
	// A SQLite file from before the note was sealed holds it in plaintext. Seal it in
	// place, before any read, so the store never reads a value it did not write and
	// cmd/sqlmove copies ciphertext. hanzo-sql tables are born sealed, and Upgrade leaves
	// them alone. It is a walk in small transactions of its own, after the schema has
	// committed.
	if _, err := s.fields.Upgrade(context.Background(), s.db, "guide_progress", progressKey, progressSealed); err != nil {
		return fmt.Errorf("guide migrate: %w", err)
	}
	return nil
}

// Close closes the underlying database. Idempotent-safe via sql.DB.
func (s *Store) Close() error { return s.db.Close() }

// StateRow is a step's persisted progress.
type StateRow struct {
	State     State  `json:"state"`
	Source    string `json:"source,omitempty"`
	Note      string `json:"note,omitempty"`
	UpdatedAt int64  `json:"updatedAt,omitempty"`
}

// States returns every recorded progress row keyed by step id. Steps with no row
// are implicitly todo (the engine's stateOf default) — absence is the todo state,
// so a fresh org needs no seeding.
func (s *Store) States(ctx context.Context) (map[string]StateRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT step_id, state, source, note, updated_at FROM guide_progress`)
	if err != nil {
		return nil, fmt.Errorf("load progress: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]StateRow, 16)
	for rows.Next() {
		var id string
		var r StateRow
		if err := rows.Scan(&id, &r.State, &r.Source, &r.Note, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan progress: %w", err)
		}
		row := s.fields.Row("guide_progress", id)
		r.Note = row.Open("note", r.Note)
		if err := row.Err(); err != nil {
			return nil, fmt.Errorf("open progress %s: %w", id, err)
		}
		out[id] = r
	}
	return out, rows.Err()
}

// SetState upserts a step's state with its source ("manual"|"agent"|"auto") and an
// optional note.
func (s *Store) SetState(ctx context.Context, stepID string, state State, source, note string, now int64) error {
	if err := dialect.Text(stepID, string(state), source, note); err != nil {
		return fmt.Errorf("set state: %w", err)
	}
	row := s.fields.Row("guide_progress", stepID)
	sealed := row.Seal("note", note)
	if err := row.Err(); err != nil {
		return fmt.Errorf("set state: %w", err)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO guide_progress (step_id, state, source, note, updated_at) VALUES ($1,$2,$3,$4,$5)
		 ON CONFLICT(step_id) DO UPDATE SET state=excluded.state, source=excluded.source, note=excluded.note, updated_at=excluded.updated_at`,
		stepID, string(state), source, sealed, now)
	if err != nil {
		return fmt.Errorf("set state: %w", err)
	}
	return nil
}

// ResetState removes a step's row, returning it to the implicit todo default.
func (s *Store) ResetState(ctx context.Context, stepID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM guide_progress WHERE step_id=$1`, stepID); err != nil {
		return fmt.Errorf("reset state: %w", err)
	}
	return nil
}

// ActionRecord is one Business AI tool execution — the audit-visible ledger row.
type ActionRecord struct {
	// ID identifies this one execution. The ledger is append-only, so an id is
	// never reused and never updated.
	ID string `json:"id"`
	// StepID is the checklist step the Business AI was acting on.
	StepID string `json:"stepId"`
	// Tool is the MCP tool that was dispatched, by name.
	Tool string `json:"tool"`
	// Args is the JSON the tool was called with, recorded as TEXT exactly as sent —
	// including whatever the AI drafted into it — so a run can be read back and
	// reproduced. It is a string, not an object.
	Args string `json:"args,omitempty"`
	// Result is the tool's own answer, likewise recorded as JSON text. Present on a
	// failed run too, where the tool answered but the answer was a refusal.
	Result string `json:"result,omitempty"`
	// OK is whether the tool ran to completion. It is the ledger's own verdict, not
	// the tool's opinion of the outcome — a tool that succeeded at reporting bad
	// news is ok.
	OK bool `json:"ok"`
	// Err is why the run failed, when it did. Empty on a successful run.
	Err string `json:"err,omitempty"`
	// CreatedAt is when the run was recorded, as Unix seconds. The ledger is read
	// newest-first on this column.
	CreatedAt int64 `json:"createdAt"`
}

// AddAction appends an action-ledger row.
func (s *Store) AddAction(ctx context.Context, a ActionRecord) error {
	if err := dialect.Text(a.ID, a.StepID, a.Tool, a.Args, a.Result, a.Err); err != nil {
		return fmt.Errorf("add action: %w", err)
	}
	ok := 0
	if a.OK {
		ok = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO guide_actions (id, step_id, tool, args, result, ok, err, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		a.ID, a.StepID, a.Tool, a.Args, a.Result, ok, a.Err, a.CreatedAt)
	if err != nil {
		return fmt.Errorf("add action: %w", err)
	}
	return nil
}

// ListActions returns the most-recent actions first, bounded by limit.
func (s *Store) ListActions(ctx context.Context, limit int) ([]ActionRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, step_id, tool, args, result, ok, err, created_at FROM guide_actions ORDER BY created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list actions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]ActionRecord, 0, 16)
	for rows.Next() {
		var a ActionRecord
		var ok int
		if err := rows.Scan(&a.ID, &a.StepID, &a.Tool, &a.Args, &a.Result, &ok, &a.Err, &a.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan action: %w", err)
		}
		a.OK = ok != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// HasSuccessfulAction reports whether a prior "do it for me" call on tool succeeded
// — the backing predicate for the "acted" auto-detect signal. A successful call
// means the real, audited effect (e.g. a Content draft) landed in the sibling
// subsystem, so the step's done-criterion is met.
func (s *Store) HasSuccessfulAction(ctx context.Context, tool string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM guide_actions WHERE tool=$1 AND ok=1 LIMIT 1`, tool).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("has action: %w", err)
	}
	return true, nil
}

// GetCurriculum returns the org's custom curriculum doc, or (nil,false) when the
// org uses the built-in default.
func (s *Store) GetCurriculum(ctx context.Context) ([]byte, bool, error) {
	var doc string
	err := s.db.QueryRowContext(ctx, `SELECT doc FROM guide_curriculum WHERE id=1`).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get curriculum: %w", err)
	}
	return []byte(doc), true, nil
}

// SetCurriculum stores the org's custom curriculum doc (the raw validated source).
func (s *Store) SetCurriculum(ctx context.Context, doc []byte, now int64) error {
	if err := dialect.Text(string(doc)); err != nil {
		return fmt.Errorf("set curriculum: %w", err)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO guide_curriculum (id, doc, updated_at) VALUES (1,$1,$2)
		 ON CONFLICT(id) DO UPDATE SET doc=excluded.doc, updated_at=excluded.updated_at`,
		string(doc), now)
	if err != nil {
		return fmt.Errorf("set curriculum: %w", err)
	}
	return nil
}

// ClearCurriculum removes the org override, reverting to the built-in default.
func (s *Store) ClearCurriculum(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM guide_curriculum WHERE id=1`); err != nil {
		return fmt.Errorf("clear curriculum: %w", err)
	}
	return nil
}

// adopt moves from's progress, action ledger and curriculum into s: copy, then
// from forgets exactly what was copied.
func (s *Store) adopt(ctx context.Context, from *Store) error {
	c, err := s.copyFrom(ctx, from)
	if err != nil {
		return err
	}
	return from.forget(ctx, c)
}

// copied is what copyFrom read out of a store, as that store held it.
type copied struct {
	steps  []copiedStep
	acts   []ActionRecord
	doc    string
	docAt  int64
	custom bool
}

// copiedStep is one progress row with its note still sealed, so forget can
// match the row exactly.
type copiedStep struct {
	id, state, source, sealed string
	at                        int64
}

// copyFrom writes from's progress, action ledger and curriculum into s in one
// transaction. A step or curriculum s already holds is replaced only by a newer
// one (updated_at), so what was written to s while the move waited stands, and
// an action s already holds is not added twice; a repeated copy changes nothing.
// A note is opened under from's key and sealed under s's.
func (s *Store) copyFrom(ctx context.Context, from *Store) (copied, error) {
	var c copied
	rows, err := from.db.QueryContext(ctx, `SELECT step_id, state, source, note, updated_at FROM guide_progress`)
	if err != nil {
		return c, fmt.Errorf("copy progress: %w", err)
	}
	for rows.Next() {
		var r copiedStep
		if err := rows.Scan(&r.id, &r.state, &r.source, &r.sealed, &r.at); err != nil {
			_ = rows.Close()
			return c, fmt.Errorf("copy progress: %w", err)
		}
		c.steps = append(c.steps, r)
	}
	if err := rows.Close(); err != nil {
		return c, fmt.Errorf("copy progress: %w", err)
	}
	if c.acts, err = from.ListActions(ctx, math.MaxInt32); err != nil {
		return c, err
	}
	err = from.db.QueryRowContext(ctx, `SELECT doc, updated_at FROM guide_curriculum WHERE id=1`).Scan(&c.doc, &c.docAt)
	c.custom = err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return c, fmt.Errorf("copy curriculum: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return c, fmt.Errorf("copy: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range c.steps {
		opened := from.fields.Row("guide_progress", r.id)
		note := opened.Open("note", r.sealed)
		if err := opened.Err(); err != nil {
			return c, fmt.Errorf("copy progress %s: %w", r.id, err)
		}
		row := s.fields.Row("guide_progress", r.id)
		resealed := row.Seal("note", note)
		if err := row.Err(); err != nil {
			return c, fmt.Errorf("copy progress %s: %w", r.id, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO guide_progress (step_id, state, source, note, updated_at) VALUES ($1,$2,$3,$4,$5)
			 ON CONFLICT(step_id) DO UPDATE SET state=excluded.state, source=excluded.source, note=excluded.note, updated_at=excluded.updated_at
			 WHERE excluded.updated_at > guide_progress.updated_at`,
			r.id, r.state, r.source, resealed, r.at); err != nil {
			return c, fmt.Errorf("copy progress %s: %w", r.id, err)
		}
	}
	for _, a := range c.acts {
		ok := 0
		if a.OK {
			ok = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO guide_actions (id, step_id, tool, args, result, ok, err, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			 ON CONFLICT(id) DO NOTHING`,
			a.ID, a.StepID, a.Tool, a.Args, a.Result, ok, a.Err, a.CreatedAt); err != nil {
			return c, fmt.Errorf("copy action %s: %w", a.ID, err)
		}
	}
	if c.custom {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO guide_curriculum (id, doc, updated_at) VALUES (1,$1,$2)
			 ON CONFLICT(id) DO UPDATE SET doc=excluded.doc, updated_at=excluded.updated_at
			 WHERE excluded.updated_at > guide_curriculum.updated_at`,
			c.doc, c.docAt); err != nil {
			return c, fmt.Errorf("copy curriculum: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return c, fmt.Errorf("copy: %w", err)
	}
	return c, nil
}

// forget deletes from s exactly the rows c read out of it, in one transaction:
// each was copied, or is older than the row the new store holds. A progress row
// or curriculum written since differs from what was read (a note is sealed
// afresh on every write) and stays; an action is append-only, so its id is the
// row.
func (s *Store) forget(ctx context.Context, c copied) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("forget: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range c.steps {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM guide_progress WHERE step_id=$1 AND state=$2 AND source=$3 AND note=$4 AND updated_at=$5`,
			r.id, r.state, r.source, r.sealed, r.at); err != nil {
			return fmt.Errorf("forget progress %s: %w", r.id, err)
		}
	}
	for _, a := range c.acts {
		if _, err := tx.ExecContext(ctx, `DELETE FROM guide_actions WHERE id=$1`, a.ID); err != nil {
			return fmt.Errorf("forget action %s: %w", a.ID, err)
		}
	}
	if c.custom {
		if _, err := tx.ExecContext(ctx, `DELETE FROM guide_curriculum WHERE id=1 AND doc=$1 AND updated_at=$2`, c.doc, c.docAt); err != nil {
			return fmt.Errorf("forget curriculum: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("forget: %w", err)
	}
	return nil
}
