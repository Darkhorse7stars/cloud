package experiment

// store.go — the experiment REGISTRY: one per-org (per HIP-0302, physically isolated)
// database holding each experiment's definition + decision. This is the ONLY
// state the primitive owns; assignment lives in flags, outcomes in analytics,
// evidence in research. The org is the physical tenant boundary — a distinct org
// resolves to a distinct {DataDir}/orgs/{slug}/experiments.db (or a schema of that
// name on hanzo-sql), so one org's query can never reach another's rows. project is a
// first-class COLUMN, so an org's experiments across its projects aggregate in one
// store. Its SQL is the dialect both engines share (sdk/dialect).

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"hanzo.ai/cloud/apps/event"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
)

type store struct {
	db *sql.DB
}

// openStore wraps an org DB — already opened + pragma'd by cloud.OrgDB — into the
// experiments store, running its migration. It is the open func cloud.OrgStore calls
// once per org file.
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
CREATE TABLE IF NOT EXISTS experiment (
  project        TEXT NOT NULL DEFAULT '',
  id             TEXT NOT NULL,
  name           TEXT NOT NULL DEFAULT '',
  subject_kind   TEXT NOT NULL DEFAULT 'user',
  flag_key       TEXT NOT NULL,
  exposure_event TEXT NOT NULL DEFAULT '',
  metric_event   TEXT NOT NULL,
  variants       TEXT NOT NULL DEFAULT '[]',
  policy_version BIGINT NOT NULL DEFAULT 1,
  status         TEXT NOT NULL DEFAULT 'running',
  winner         TEXT NOT NULL DEFAULT '',
  created_by     TEXT NOT NULL DEFAULT '',
  created_at     TEXT NOT NULL DEFAULT '',
  decided_by     TEXT NOT NULL DEFAULT '',
  decided_at     TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (project, id)
);
CREATE TABLE IF NOT EXISTS experiment_exposure (
  fact_id        TEXT NOT NULL,
  project        TEXT NOT NULL DEFAULT '',
  experiment_id  TEXT NOT NULL,
  subject_id     TEXT NOT NULL,
  variant        TEXT NOT NULL,
  policy_version BIGINT NOT NULL DEFAULT 1,
  occurred_at    TEXT NOT NULL,
  PRIMARY KEY (project, experiment_id, subject_id, policy_version)
);
CREATE INDEX IF NOT EXISTS ix_experiment_exposure_lookup
  ON experiment_exposure (project, experiment_id, occurred_at, policy_version);`
	ctx, cancel := context.WithTimeout(cloud.AsSystem(context.Background(), "migrate"), time.Minute)
	defer cancel()
	d := dialect.Of(s.db)
	if err := d.Migrate(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
		has, err := d.HasColumn(ctx, tx, "experiment", "policy_version")
		if err != nil {
			return err
		}
		if !has {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE experiment ADD COLUMN policy_version BIGINT NOT NULL DEFAULT 1`); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("experiments migrate: %w", err)
	}
	return nil
}

// create inserts a new experiment. It fails if (project, id) already exists — an
// experiment id is claimed once, never silently overwritten (a re-create would
// stomp the assignment flag mid-run).
func (s *store) create(ctx context.Context, e Trial) error {
	variants, err := json.Marshal(e.Arms)
	if err != nil {
		return err
	}
	if err := dialect.Text(e.Project, e.ID, e.Name, string(e.SubjectKind), e.FlagKey, e.ExposureEvent, e.MetricEvent,
		string(e.Status), e.CreatedBy, e.CreatedAt); err != nil {
		return fmt.Errorf("experiments create: %w", err)
	}
	pv := e.PolicyVersion
	if pv == 0 {
		pv = 1
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO experiment (project, id, name, subject_kind, flag_key, exposure_event, metric_event, variants, policy_version, status, created_by, created_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		e.Project, e.ID, e.Name, string(e.SubjectKind), e.FlagKey, e.ExposureEvent, e.MetricEvent,
		string(variants), int64(pv), string(e.Status), e.CreatedBy, e.CreatedAt)
	if err != nil {
		return fmt.Errorf("experiments create: %w", err)
	}
	return nil
}

func (s *store) get(ctx context.Context, project, id string) (Trial, bool, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT project, id, name, subject_kind, flag_key, exposure_event, metric_event, variants, policy_version, status, winner, created_by, created_at, decided_by, decided_at
FROM experiment WHERE project=$1 AND id=$2`, project, id)
	e, err := scanExperiment(row)
	if err == sql.ErrNoRows {
		return Trial{}, false, nil
	}
	if err != nil {
		return Trial{}, false, err
	}
	return e, true, nil
}

func (s *store) list(ctx context.Context, project string) ([]Trial, error) {
	q := `
SELECT project, id, name, subject_kind, flag_key, exposure_event, metric_event, variants, policy_version, status, winner, created_by, created_at, decided_by, decided_at
FROM experiment`
	var args []any
	if project != "" {
		q += ` WHERE project=$1`
		args = append(args, project)
	}
	q += ` ORDER BY project, id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("experiments list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Trial{}
	for rows.Next() {
		e, err := scanExperiment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// updatePolicy updates the experiment's variant policy and monotonically
// increments policy_version so future exposures record the new version without
// rewriting prior exposure facts.
func (s *store) updatePolicy(ctx context.Context, project, id string, arms []Arm) (Trial, error) {
	variants, err := json.Marshal(arms)
	if err != nil {
		return Trial{}, err
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE experiment SET variants=$1, policy_version=policy_version+1 WHERE project=$2 AND id=$3`,
		string(variants), project, id)
	if err != nil {
		return Trial{}, fmt.Errorf("experiments update policy: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return Trial{}, sql.ErrNoRows
	}
	exp, found, err := s.get(ctx, project, id)
	if err != nil {
		return Trial{}, err
	}
	if !found {
		return Trial{}, sql.ErrNoRows
	}
	return exp, nil
}

// decide records the promotion of a winner: status -> decided, the winning variant,
// who decided when, and increments policy_version because promoting a winner is a
// rollout policy mutation.
func (s *store) decide(ctx context.Context, project, id, winner, by, at string) error {
	if err := dialect.Text(winner, by, at); err != nil {
		return fmt.Errorf("experiments decide: %w", err)
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE experiment SET status=$1, winner=$2, decided_by=$3, decided_at=$4, policy_version=policy_version+1 WHERE project=$5 AND id=$6`,
		string(StatusDecided), winner, by, at, project, id)
	if err != nil {
		return fmt.Errorf("experiments decide: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// recordExposure persists one immutable ExperimentExposure fact. Exposure rows
// are append-only: a duplicate (project, experiment_id, subject_id, policy_version)
// is ignored rather than overwritten so historical attribution cannot mutate.
func (s *store) recordExposure(ctx context.Context, f event.Fact[event.ExperimentExposure]) error {
	pv := f.Data.PolicyVersion
	if pv == 0 {
		pv = 1
	}
	occ := f.OccurredAt.UTC()
	if occ.IsZero() {
		occ = time.Now().UTC()
	}
	occStr := occ.Format(time.RFC3339Nano)
	if err := dialect.Text(f.ID, f.Project, f.Data.ExperimentID, f.Data.SubjectID, f.Data.Variant, occStr); err != nil {
		return fmt.Errorf("experiments record exposure: %w", err)
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO experiment_exposure (fact_id, project, experiment_id, subject_id, variant, policy_version, occurred_at)
VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (project, experiment_id, subject_id, policy_version) DO NOTHING`,
		f.ID, f.Project, f.Data.ExperimentID, f.Data.SubjectID, f.Data.Variant, int64(pv), occStr)
	if err != nil {
		return fmt.Errorf("experiments record exposure: %w", err)
	}
	return nil
}

// listExposures returns all recorded immutable ExperimentExposure facts for one
// experiment up to end (inclusive when non-zero), ordered deterministically from
// earliest to latest so first-exposure attribution is stable across policy changes.
func (s *store) listExposures(ctx context.Context, org, project, experimentID string, end time.Time) ([]event.Fact[event.ExperimentExposure], error) {
	q := `
SELECT fact_id, project, experiment_id, subject_id, variant, policy_version, occurred_at
FROM experiment_exposure
WHERE project=$1 AND experiment_id=$2`
	args := []any{project, experimentID}
	if !end.IsZero() {
		q += ` AND occurred_at <= $3`
		args = append(args, end.UTC().Format(time.RFC3339Nano))
	}
	q += ` ORDER BY occurred_at ASC, policy_version ASC, fact_id ASC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("experiments list exposures: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []event.Fact[event.ExperimentExposure]
	for rows.Next() {
		var (
			factID, proj, expID, subj, variant, occStr string
			pv                                         int64
		)
		if err := rows.Scan(&factID, &proj, &expID, &subj, &variant, &pv, &occStr); err != nil {
			return nil, err
		}
		occ, _ := time.Parse(time.RFC3339Nano, occStr)
		if occ.IsZero() {
			occ, _ = time.Parse(time.RFC3339, occStr)
		}
		if pv < 1 {
			pv = 1
		}
		out = append(out, event.Fact[event.ExperimentExposure]{
			ID:         factID,
			Org:        org,
			Project:    proj,
			Subject:    subj,
			OccurredAt: occ.UTC(),
			RecordedAt: occ.UTC(),
			Schema:     event.SchemaExperimentExposure,
			Data: event.ExperimentExposure{
				ExperimentID:  expID,
				SubjectID:     subj,
				Variant:       variant,
				PolicyVersion: uint64(pv),
			},
		})
	}
	return out, rows.Err()
}

// scanner unifies *sql.Row and *sql.Rows for scanExperiment.
type scanner interface {
	Scan(dest ...any) error
}

func scanExperiment(sc scanner) (Trial, error) {
	var e Trial
	var kind, status, variants string
	var pv int64
	if err := sc.Scan(&e.Project, &e.ID, &e.Name, &kind, &e.FlagKey, &e.ExposureEvent, &e.MetricEvent,
		&variants, &pv, &status, &e.Winner, &e.CreatedBy, &e.CreatedAt, &e.DecidedBy, &e.DecidedAt); err != nil {
		return Trial{}, err
	}
	if pv < 1 {
		pv = 1
	}
	e.PolicyVersion = uint64(pv)
	e.SubjectKind = SubjectKind(kind)
	e.Status = Status(status)
	if err := json.Unmarshal([]byte(variants), &e.Arms); err != nil {
		return Trial{}, fmt.Errorf("experiments: variants decode: %w", err)
	}
	return e, nil
}
