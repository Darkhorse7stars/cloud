package dataroom

import (
	"context"
	"database/sql"

	"hanzo.ai/cloud/sdk/dialect"
)

// migrate is the NewBase Migrate hook: creates the per-tenant tables and applies
// idempotent additive column migrations inside the transaction holding the store's
// migration lock.
func migrate(ctx context.Context, tx *sql.Tx, d dialect.Dialect) error {
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	additions := []struct {
		table, col, def string
	}{
		{"document", "drive_file_id", "TEXT"},
		{"document", "drive_modified_time", "TEXT"},
		{"dataroom", "drive_id", "TEXT"},
		{"dataroom", "drive_folder_id", "TEXT"},
		{"dataroom", "drive_web_view_link", "TEXT"},
		{"dataroom", "drive_sync_mode", "TEXT"},
		{"dataroom", "last_synced_at", "BIGINT"},
		{"dataroom_document", "folder_path", "TEXT"},
		{"link", "enable_watermark", "BIGINT NOT NULL DEFAULT 0"},
	}
	for _, a := range additions {
		has, err := d.HasColumn(ctx, tx, a.table, a.col)
		if err != nil {
			return err
		}
		if !has {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE "+a.table+" ADD COLUMN "+a.col+" "+a.def); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS ix_doc_drive ON document(drive_file_id)`)
	return err
}

// schema is the per-tenant DDL — idempotent (IF NOT EXISTS), in the dialect SQLite
// and PostgreSQL share so one tenant is either an encrypted SQLite file or a schema
// on hanzo-sql. A file made when these columns said INTEGER is left as it is: SQLite
// gives BIGINT the same affinity.
//
// Booleans are stored as BIGINT 0/1, timestamps as BIGINT unix milliseconds, and
// document storage references as opaque object-storage keys (bytes live in object
// storage on cloud.S3, never in the relational store). Tenant isolation is enforced
// by the per-tenant store selected from the validated org.
const schema = `
CREATE TABLE IF NOT EXISTS document (
  id           TEXT PRIMARY KEY,
  name         TEXT NOT NULL,
  file_key     TEXT NOT NULL,
  content_type TEXT,
  type         TEXT,
  num_pages    BIGINT,
  file_size    BIGINT,
  created_at   BIGINT NOT NULL,
  updated_at   BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS dataroom (
  id          TEXT PRIMARY KEY,
  p_id        TEXT NOT NULL UNIQUE,
  name        TEXT NOT NULL,
  description TEXT,
  created_at  BIGINT NOT NULL,
  updated_at  BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS dataroom_document (
  id          TEXT PRIMARY KEY,
  dataroom_id TEXT NOT NULL,
  document_id TEXT NOT NULL,
  order_index BIGINT,
  created_at  BIGINT NOT NULL,
  UNIQUE(dataroom_id, document_id)
);
CREATE INDEX IF NOT EXISTS ix_dd_room ON dataroom_document(dataroom_id);

CREATE TABLE IF NOT EXISTS link (
  id              TEXT PRIMARY KEY,
  link_type       TEXT NOT NULL DEFAULT 'DATAROOM_LINK',
  dataroom_id     TEXT,
  document_id     TEXT,
  name            TEXT,
  password_hash   TEXT,
  email_protected BIGINT NOT NULL DEFAULT 1,
  allow_list      TEXT NOT NULL DEFAULT '[]',
  deny_list       TEXT NOT NULL DEFAULT '[]',
  allow_download  BIGINT NOT NULL DEFAULT 0,
  expires_at      BIGINT,
  is_archived     BIGINT NOT NULL DEFAULT 0,
  created_at      BIGINT NOT NULL,
  updated_at      BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_link_room ON link(dataroom_id);

CREATE TABLE IF NOT EXISTS viewer (
  id         TEXT PRIMARY KEY,
  email      TEXT NOT NULL UNIQUE,
  verified   BIGINT NOT NULL DEFAULT 0,
  created_at BIGINT NOT NULL,
  updated_at BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS view (
  id           TEXT PRIMARY KEY,
  link_id      TEXT NOT NULL,
  dataroom_id  TEXT,
  document_id  TEXT,
  viewer_id    TEXT,
  viewer_email TEXT,
  view_type    TEXT NOT NULL DEFAULT 'DATAROOM_VIEW',
  verified     BIGINT NOT NULL DEFAULT 0,
  viewed_at    BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_view_link ON view(link_id);

CREATE TABLE IF NOT EXISTS page_view (
  id             TEXT PRIMARY KEY,
  view_id        TEXT NOT NULL,
  link_id        TEXT NOT NULL,
  document_id    TEXT,
  dataroom_id    TEXT,
  page_number    BIGINT NOT NULL,
  version_number BIGINT,
  duration       BIGINT NOT NULL DEFAULT 0,
  viewed_at      BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_pv_link ON page_view(link_id);
CREATE INDEX IF NOT EXISTS ix_pv_view ON page_view(view_id);

-- The audit trail (audit.go): one row per owner action and per visitor act or
-- refusal. Rows are only ever inserted. The id sorts by time, so it is also the
-- paging cursor.
CREATE TABLE IF NOT EXISTS audit (
  id         TEXT PRIMARY KEY,
  created_at BIGINT NOT NULL,
  actor      TEXT NOT NULL,
  kind       TEXT NOT NULL,
  action     TEXT NOT NULL,
  outcome    TEXT NOT NULL,
  subject    TEXT,
  link_id    TEXT,
  detail     TEXT,
  CHECK (kind IN ('owner','visitor')),
  CHECK (outcome IN ('ok','denied'))
);
CREATE INDEX IF NOT EXISTS ix_audit_link ON audit(link_id, id);

-- === trust center ===========================================================
-- An org's trust center: what it publishes about its own security, and the
-- endpoint through which an outsider asks for the part only an auditor can vouch
-- for.
--
-- It adds three tables and reuses everything else. A gated artifact's BYTES are a
-- document row above; a grant is a link row above, time-boxed and addressed to one
-- party; and who read what, page by page, is the view and page_view rows above —
-- so the access record is the same record the data room already keeps, and there
-- is no second document store, no second grant and no second trail: the audit
-- table above records the centre's own decisions beside everything else.

-- The center itself. One row per tenant, id 'center', so it cannot be duplicated.
CREATE TABLE IF NOT EXISTS trust_center (
  id         TEXT PRIMARY KEY,
  slug       TEXT NOT NULL,
  name       TEXT NOT NULL,
  published  BIGINT NOT NULL DEFAULT 0,
  nda        TEXT,
  room_id    TEXT,
  created_at BIGINT NOT NULL,
  updated_at BIGINT NOT NULL
);

-- One published item. Its KIND is the taxonomy a page renders by; its ATTESTER is
-- who vouched for it; its TIER is who may read it.
--
-- THE LAST CHECK IS THE WHOLE SAFETY OF THIS DESIGN. Tier defaults to gated, so a
-- kind nobody has thought of yet is private on arrival and someone has to publish
-- it deliberately. On top of that an auditor-attested item can NEVER be public —
-- refused by the database, so no path through Go can publish one, including a path
-- written later by someone who has not read this file.
CREATE TABLE IF NOT EXISTS trust_artifact (
  id          TEXT PRIMARY KEY,
  kind        TEXT NOT NULL,
  name        TEXT NOT NULL,
  summary     TEXT,
  framework   TEXT,
  attester    TEXT NOT NULL,
  tier        TEXT NOT NULL DEFAULT 'gated',
  document_id TEXT,
  body        TEXT,
  retired     BIGINT NOT NULL DEFAULT 0,
  created_at  BIGINT NOT NULL,
  updated_at  BIGINT NOT NULL,
  CHECK (tier IN ('public','gated')),
  CHECK (attester IN ('self','auditor')),
  CHECK (attester <> 'auditor' OR tier = 'gated')
);
CREATE INDEX IF NOT EXISTS ix_ta_tier ON trust_artifact(tier, retired);

-- Someone asking to read the gated tier, and what was decided. A granted request
-- carries the link it became, so the queue and the live grants are one list.
CREATE TABLE IF NOT EXISTS trust_request (
  id          TEXT PRIMARY KEY,
  email       TEXT NOT NULL,
  party       TEXT,
  reason      TEXT,
  artifact_id TEXT,
  nda         TEXT,
  state       TEXT NOT NULL DEFAULT 'open',
  note        TEXT,
  link_id     TEXT,
  expires_at  BIGINT,
  decided_by  TEXT,
  decided_at  BIGINT,
  created_at  BIGINT NOT NULL,
  CHECK (state IN ('open','granted','refused'))
);
CREATE INDEX IF NOT EXISTS ix_tr_state ON trust_request(state, created_at);
-- One OPEN ask per party per target: asking twice is the same ask, and it is also
-- what keeps an anonymous caller from filling a tenant's store.
CREATE UNIQUE INDEX IF NOT EXISTS ux_tr_open
  ON trust_request(email, COALESCE(artifact_id,'')) WHERE state='open';
`
