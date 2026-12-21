package knowledge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/memproof"
	"hanzo.ai/cloud/sdk/mint"
)

// memory_store.go extends the org's single knowledge.db (SQLite or Postgres via
// sdk/dialect) with Pure-PQ ML-DSA-65 memory integrity tables:
//   - memory_commits: immutable content-addressed anti-poisoning DAG
//   - memory_audit_chain: per-memory SHA-256 hash chain signed with ML-DSA-65
//   - memory_recall_receipts: signed recall receipts binding query + exact hit order
//   - session_memory_injections: forensic injection ledger linking sessions to commits
//   - compiled_knowledge: draft->verified->published compiled records with optimistic locks

var (
	errCommitNotFound     = errors.New("memory: commit not found")
	errCompiledNotFound   = errors.New("memory: compiled record not found")
	errOptimisticConflict = errors.New("memory: content_hash conflict (stale version)")
	errInvalidTransition  = errors.New("memory: invalid compiled lifecycle transition")
)

var (
	memSignerOnce  sync.Once
	memMasterSeed  []byte
	memOrgSigners  sync.Map // org -> *memproof.Signer
	signerOverride func(org string) (*memproof.Signer, error)
)

func masterSigningSeed() []byte {
	memSignerOnce.Do(func() {
		if raw := strings.TrimSpace(env.Or("CLOUD_MEMORY_SIGNING_SEED", "")); raw != "" {
			sum := sha256.Sum256([]byte(raw))
			memMasterSeed = sum[:]
			return
		}
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		memMasterSeed = buf
	})
	return memMasterSeed
}

// orgSigner returns the org's cached FIPS 204 ML-DSA-65 signer.
func orgSigner(org string) (*memproof.Signer, error) {
	if fn := signerOverride; fn != nil {
		return fn(org)
	}
	if v, ok := memOrgSigners.Load(org); ok {
		return v.(*memproof.Signer), nil
	}
	s, err := memproof.DeriveOrgSigner(masterSigningSeed(), org)
	if err != nil {
		return nil, err
	}
	actual, _ := memOrgSigners.LoadOrStore(org, s)
	return actual.(*memproof.Signer), nil
}

func memoryDDL(_ dialect.Dialect) string {
	return `
CREATE TABLE IF NOT EXISTS memory_commits (
  commit_hash TEXT   PRIMARY KEY,
  parent_hash TEXT   NOT NULL DEFAULT '',
  memory_id   TEXT   NOT NULL,
  version     BIGINT NOT NULL,
  change_type TEXT   NOT NULL,
  title       TEXT   NOT NULL DEFAULT '',
  content     TEXT   NOT NULL,
  metadata    TEXT   NOT NULL DEFAULT '',
  actor       TEXT   NOT NULL DEFAULT '',
  ts          TEXT   NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_memory_commits_mem_ver ON memory_commits(memory_id, version);

CREATE TABLE IF NOT EXISTS memory_audit_chain (
  entry_hash      TEXT   PRIMARY KEY,
  id              TEXT   NOT NULL,
  memory_id       TEXT   NOT NULL,
  seq             BIGINT NOT NULL,
  operation       TEXT   NOT NULL,
  commit_hash     TEXT   NOT NULL,
  actor           TEXT   NOT NULL DEFAULT '',
  ts              TEXT   NOT NULL,
  payload_hash    TEXT   NOT NULL,
  prev_entry_hash TEXT   NOT NULL,
  sig_alg         TEXT   NOT NULL,
  key_id          TEXT   NOT NULL,
  public_key      TEXT   NOT NULL,
  signature       TEXT   NOT NULL,
  UNIQUE (memory_id, seq)
);
CREATE INDEX IF NOT EXISTS ix_memory_audit_mem_seq ON memory_audit_chain(memory_id, seq);

CREATE TABLE IF NOT EXISTS memory_recall_receipts (
  receipt_id TEXT PRIMARY KEY,
  tenant     TEXT NOT NULL,
  session_id TEXT NOT NULL DEFAULT '',
  query_hash TEXT NOT NULL,
  hits_json  TEXT NOT NULL,
  ts         TEXT NOT NULL,
  digest     TEXT NOT NULL,
  sig_alg    TEXT NOT NULL,
  key_id     TEXT NOT NULL,
  public_key TEXT NOT NULL,
  signature  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_memory_receipts_session ON memory_recall_receipts(session_id, ts);

CREATE TABLE IF NOT EXISTS session_memory_injections (
  id              TEXT   PRIMARY KEY,
  session_id      TEXT   NOT NULL,
  memory_id       TEXT   NOT NULL,
  commit_hash     TEXT   NOT NULL,
  receipt_id      TEXT   NOT NULL DEFAULT '',
  relevance_score DOUBLE PRECISION NOT NULL DEFAULT 0,
  injected_at     TEXT   NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_session_injections_sess ON session_memory_injections(session_id, injected_at);
CREATE INDEX IF NOT EXISTS ix_session_injections_mem ON session_memory_injections(memory_id, commit_hash);
CREATE INDEX IF NOT EXISTS ix_session_injections_rcpt ON session_memory_injections(receipt_id);

CREATE TABLE IF NOT EXISTS compiled_knowledge (
  id              TEXT   PRIMARY KEY,
  title           TEXT   NOT NULL,
  body            TEXT   NOT NULL,
  claims_json     TEXT   NOT NULL,
  edges_json      TEXT   NOT NULL DEFAULT '[]',
  status          TEXT   NOT NULL DEFAULT 'draft',
  content_hash    TEXT   NOT NULL,
  version         BIGINT NOT NULL DEFAULT 1,
  source_ids_json TEXT   NOT NULL DEFAULT '[]',
  created_by      TEXT   NOT NULL DEFAULT '',
  updated_by      TEXT   NOT NULL DEFAULT '',
  created_at      TEXT   NOT NULL,
  updated_at      TEXT   NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_compiled_status ON compiled_knowledge(status, updated_at);
`
}

// ── Commit DAG + Fail-Closed Signed Audit Chain ───────────────────────────────

type commitWrite struct {
	MemoryID      string
	ChangeType    memproof.ChangeType
	Title         string
	Content       string
	Metadata      string
	Actor         string
	AuditRequired bool
}

// writeCommit appends an immutable content-addressed commit and its ML-DSA-65
// signed per-memory audit chain link inside ONE transaction. When auditRequired
// is true, any signing or audit persistence error atomically rolls back both rows.
func (s *store) writeCommit(ctx context.Context, w commitWrite, signer *memproof.Signer) (memproof.MemoryCommit, *memproof.AuditEntry, error) {
	if strings.TrimSpace(w.MemoryID) == "" {
		return memproof.MemoryCommit{}, nil, errors.New("memory: memory_id is required")
	}
	if !w.ChangeType.Valid() {
		return memproof.MemoryCommit{}, nil, fmt.Errorf("memory: invalid change_type %q", w.ChangeType)
	}
	if err := dialect.Text(w.MemoryID, string(w.ChangeType), w.Title, w.Content, w.Metadata, w.Actor); err != nil {
		return memproof.MemoryCommit{}, nil, fmt.Errorf("memory: commit text: %w", err)
	}

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return memproof.MemoryCommit{}, nil, fmt.Errorf("memory: begin commit tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	commit, entry, err := s.appendCommitTx(ctx, tx, w, signer)
	if err != nil {
		return memproof.MemoryCommit{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return memproof.MemoryCommit{}, nil, fmt.Errorf("memory: commit tx: %w", err)
	}
	return commit, entry, nil
}

func (s *store) appendCommitTx(ctx context.Context, tx *sql.Tx, w commitWrite, signer *memproof.Signer) (memproof.MemoryCommit, *memproof.AuditEntry, error) {
	var parentHash string
	var prevVer int64
	err := tx.QueryRowContext(ctx,
		`SELECT commit_hash, version FROM memory_commits WHERE memory_id=$1 ORDER BY version DESC LIMIT 1`,
		w.MemoryID).Scan(&parentHash, &prevVer)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return memproof.MemoryCommit{}, nil, fmt.Errorf("memory: read parent commit: %w", err)
	}

	ts := time.Now().UTC().Format(time.RFC3339Nano)
	ver := prevVer + 1
	ch := memproof.ComputeCommitHash(w.MemoryID, ver, w.Content, w.Metadata, ts)
	commit := memproof.MemoryCommit{
		CommitHash: ch,
		ParentHash: parentHash,
		MemoryID:   w.MemoryID,
		Version:    ver,
		ChangeType: w.ChangeType,
		Title:      w.Title,
		Content:    w.Content,
		Metadata:   w.Metadata,
		Actor:      w.Actor,
		Timestamp:  ts,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_commits (commit_hash,parent_hash,memory_id,version,change_type,title,content,metadata,actor,ts)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		commit.CommitHash, commit.ParentHash, commit.MemoryID, commit.Version, string(commit.ChangeType),
		commit.Title, commit.Content, commit.Metadata, commit.Actor, commit.Timestamp); err != nil {
		return memproof.MemoryCommit{}, nil, fmt.Errorf("memory: insert commit: %w", err)
	}

	entry, err := s.appendAuditTx(ctx, tx, w.MemoryID, string(w.ChangeType), commit.CommitHash, w.Actor, ts, signer, w.AuditRequired)
	if err != nil {
		return memproof.MemoryCommit{}, nil, err
	}
	return commit, entry, nil
}

func (s *store) appendAuditTx(ctx context.Context, tx *sql.Tx, memoryID, operation, commitHash, actor, ts string, signer *memproof.Signer, required bool) (*memproof.AuditEntry, error) {
	if signer == nil {
		if required {
			return nil, fmt.Errorf("memory: audit_required=true rollback: %w", memproof.ErrNilSigner)
		}
		return nil, nil
	}
	prevHash := memproof.GenesisHash
	var prevSeq int64
	err := tx.QueryRowContext(ctx,
		`SELECT entry_hash, seq FROM memory_audit_chain WHERE memory_id=$1 ORDER BY seq DESC LIMIT 1`,
		memoryID).Scan(&prevHash, &prevSeq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("memory: read prev audit: %w", err)
	}

	payloadSum := sha256.Sum256([]byte(memoryID + "|" + operation + "|" + commitHash + "|" + actor + "|" + ts))
	entry := memproof.AuditEntry{
		ID:          mint.ID("maud"),
		MemoryID:    memoryID,
		Seq:         prevSeq + 1,
		Operation:   operation,
		CommitHash:  commitHash,
		Actor:       actor,
		Timestamp:   ts,
		PayloadHash: hex.EncodeToString(payloadSum[:]),
	}
	if err := memproof.SignAuditEntry(signer, prevHash, &entry); err != nil {
		if required {
			return nil, fmt.Errorf("memory: audit_required=true rollback: %w", err)
		}
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_audit_chain (entry_hash,id,memory_id,seq,operation,commit_hash,actor,ts,payload_hash,prev_entry_hash,sig_alg,key_id,public_key,signature)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		entry.EntryHash, entry.ID, entry.MemoryID, entry.Seq, entry.Operation, entry.CommitHash,
		entry.Actor, entry.Timestamp, entry.PayloadHash, entry.PrevEntryHash,
		entry.SignatureAlg, entry.KeyID, entry.PublicKey, entry.Signature); err != nil {
		if required {
			return nil, fmt.Errorf("memory: audit_required=true rollback: %w", err)
		}
		return nil, nil
	}
	return &entry, nil
}

func (s *store) commitLog(ctx context.Context, memoryID string, limit int) ([]memproof.MemoryCommit, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT commit_hash,parent_hash,memory_id,version,change_type,title,content,metadata,actor,ts
		 FROM memory_commits WHERE memory_id=$1 ORDER BY version DESC LIMIT $2`, memoryID, limit)
	if err != nil {
		return nil, fmt.Errorf("memory: commit log: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]memproof.MemoryCommit, 0)
	for rows.Next() {
		c, err := scanCommit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *store) getCommit(ctx context.Context, memoryID, commitHash string) (memproof.MemoryCommit, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT commit_hash,parent_hash,memory_id,version,change_type,title,content,metadata,actor,ts
		 FROM memory_commits WHERE memory_id=$1 AND commit_hash=$2`, memoryID, commitHash)
	c, err := scanCommit(row)
	if errors.Is(err, sql.ErrNoRows) {
		return memproof.MemoryCommit{}, false, nil
	}
	if err != nil {
		return memproof.MemoryCommit{}, false, err
	}
	return c, true, nil
}

func (s *store) latestCommit(ctx context.Context, memoryID string) (memproof.MemoryCommit, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT commit_hash,parent_hash,memory_id,version,change_type,title,content,metadata,actor,ts
		 FROM memory_commits WHERE memory_id=$1 ORDER BY version DESC LIMIT 1`, memoryID)
	c, err := scanCommit(row)
	if errors.Is(err, sql.ErrNoRows) {
		return memproof.MemoryCommit{}, false, nil
	}
	if err != nil {
		return memproof.MemoryCommit{}, false, err
	}
	return c, true, nil
}

func (s *store) allLatestCommits(ctx context.Context) ([]memproof.MemoryCommit, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.commit_hash,c.parent_hash,c.memory_id,c.version,c.change_type,c.title,c.content,c.metadata,c.actor,c.ts
		 FROM memory_commits c
		 INNER JOIN (SELECT memory_id, MAX(version) AS mv FROM memory_commits GROUP BY memory_id) latest
		   ON c.memory_id = latest.memory_id AND c.version = latest.mv
		 ORDER BY c.memory_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("memory: list latest commits: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]memproof.MemoryCommit, 0)
	for rows.Next() {
		c, err := scanCommit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *store) revertCommit(ctx context.Context, memoryID, targetHash, actor string, signer *memproof.Signer, auditRequired bool) (memproof.MemoryCommit, *memproof.AuditEntry, error) {
	target, found, err := s.getCommit(ctx, memoryID, targetHash)
	if err != nil {
		return memproof.MemoryCommit{}, nil, err
	}
	if !found {
		return memproof.MemoryCommit{}, nil, errCommitNotFound
	}
	if err := memproof.VerifyCommitHash(target); err != nil {
		return memproof.MemoryCommit{}, nil, err
	}
	return s.writeCommit(ctx, commitWrite{
		MemoryID:      memoryID,
		ChangeType:    memproof.ChangeRevert,
		Title:         target.Title,
		Content:       target.Content,
		Metadata:      target.Metadata,
		Actor:         actor,
		AuditRequired: auditRequired,
	}, signer)
}

func (s *store) listAuditChain(ctx context.Context, memoryID string) ([]memproof.AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id,memory_id,seq,operation,commit_hash,actor,ts,payload_hash,prev_entry_hash,entry_hash,sig_alg,key_id,public_key,signature
		 FROM memory_audit_chain WHERE memory_id=$1 ORDER BY seq ASC`, memoryID)
	if err != nil {
		return nil, fmt.Errorf("memory: list audit chain: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]memproof.AuditEntry, 0)
	for rows.Next() {
		var e memproof.AuditEntry
		if err := rows.Scan(&e.ID, &e.MemoryID, &e.Seq, &e.Operation, &e.CommitHash, &e.Actor,
			&e.Timestamp, &e.PayloadHash, &e.PrevEntryHash, &e.EntryHash,
			&e.SignatureAlg, &e.KeyID, &e.PublicKey, &e.Signature); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type rowScanner interface{ Scan(dest ...any) error }

func scanCommit(r rowScanner) (memproof.MemoryCommit, error) {
	var c memproof.MemoryCommit
	var ct string
	if err := r.Scan(&c.CommitHash, &c.ParentHash, &c.MemoryID, &c.Version, &ct,
		&c.Title, &c.Content, &c.Metadata, &c.Actor, &c.Timestamp); err != nil {
		return memproof.MemoryCommit{}, err
	}
	c.ChangeType = memproof.ChangeType(ct)
	return c, nil
}

// ── Recall Receipts & Session Injection Ledger ────────────────────────────────

// SessionInjection records one memory commit injected into an agent session.
type SessionInjection struct {
	// ID uniquely identifies this injection ledger row.
	ID string `json:"id"`
	// SessionID identifies the agent or user session that received the memory.
	SessionID string `json:"session_id"`
	// MemoryID identifies the injected memory document.
	MemoryID string `json:"memory_id"`
	// CommitHash pins the exact immutable commit_hash injected into the session.
	CommitHash string `json:"commit_hash"`
	// ReceiptID links back to the Signed Recall Receipt that surfaced this memory.
	ReceiptID string `json:"receipt_id,omitempty"`
	// RelevanceScore is the retrieval score assigned at recall/injection time.
	RelevanceScore float64 `json:"relevance_score"`
	// InjectedAt is the RFC3339Nano UTC timestamp when injection was recorded.
	InjectedAt string `json:"injected_at"`
}

func (s *store) saveRecallReceipt(ctx context.Context, r memproof.RecallReceipt) error {
	hitsJSON, err := json.Marshal(r.Hits)
	if err != nil {
		return err
	}
	if err := dialect.Text(r.ReceiptID, r.Tenant, r.SessionID, r.QueryHash, r.Timestamp, r.Digest, r.SignatureAlg, r.KeyID, r.PublicKey, r.Signature); err != nil {
		return fmt.Errorf("memory: receipt text: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO memory_recall_receipts (receipt_id,tenant,session_id,query_hash,hits_json,ts,digest,sig_alg,key_id,public_key,signature)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		r.ReceiptID, r.Tenant, r.SessionID, r.QueryHash, string(hitsJSON), r.Timestamp,
		r.Digest, r.SignatureAlg, r.KeyID, r.PublicKey, r.Signature)
	return err
}

func (s *store) getRecallReceipt(ctx context.Context, receiptID string) (memproof.RecallReceipt, bool, error) {
	var r memproof.RecallReceipt
	var hitsRaw string
	err := s.db.QueryRowContext(ctx,
		`SELECT receipt_id,tenant,session_id,query_hash,hits_json,ts,digest,sig_alg,key_id,public_key,signature
		 FROM memory_recall_receipts WHERE receipt_id=$1`, receiptID).
		Scan(&r.ReceiptID, &r.Tenant, &r.SessionID, &r.QueryHash, &hitsRaw, &r.Timestamp,
			&r.Digest, &r.SignatureAlg, &r.KeyID, &r.PublicKey, &r.Signature)
	if errors.Is(err, sql.ErrNoRows) {
		return memproof.RecallReceipt{}, false, nil
	}
	if err != nil {
		return memproof.RecallReceipt{}, false, err
	}
	_ = json.Unmarshal([]byte(hitsRaw), &r.Hits)
	if r.Hits == nil {
		r.Hits = []memproof.RecallHit{}
	}
	return r, true, nil
}

func (s *store) listRecallReceipts(ctx context.Context, sessionID string, limit int) ([]memproof.RecallReceipt, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT receipt_id,tenant,session_id,query_hash,hits_json,ts,digest,sig_alg,key_id,public_key,signature FROM memory_recall_receipts`
	var args []any
	if sessionID != "" {
		q += ` WHERE session_id=$1 ORDER BY ts DESC LIMIT $2`
		args = append(args, sessionID, limit)
	} else {
		q += ` ORDER BY ts DESC LIMIT $1`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]memproof.RecallReceipt, 0)
	for rows.Next() {
		var r memproof.RecallReceipt
		var hitsRaw string
		if err := rows.Scan(&r.ReceiptID, &r.Tenant, &r.SessionID, &r.QueryHash, &hitsRaw, &r.Timestamp,
			&r.Digest, &r.SignatureAlg, &r.KeyID, &r.PublicKey, &r.Signature); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(hitsRaw), &r.Hits)
		if r.Hits == nil {
			r.Hits = []memproof.RecallHit{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *store) recordInjection(ctx context.Context, inj SessionInjection) (SessionInjection, error) {
	if inj.ID == "" {
		inj.ID = mint.ID("minj")
	}
	if inj.InjectedAt == "" {
		inj.InjectedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if err := dialect.Text(inj.ID, inj.SessionID, inj.MemoryID, inj.CommitHash, inj.ReceiptID, inj.InjectedAt); err != nil {
		return SessionInjection{}, err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO session_memory_injections (id,session_id,memory_id,commit_hash,receipt_id,relevance_score,injected_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		inj.ID, inj.SessionID, inj.MemoryID, inj.CommitHash, inj.ReceiptID, inj.RelevanceScore, inj.InjectedAt)
	return inj, err
}

type injectionFilter struct {
	SessionID  string
	MemoryID   string
	CommitHash string
	ReceiptID  string
	Limit      int
}

func (s *store) listInjections(ctx context.Context, f injectionFilter) ([]SessionInjection, error) {
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	var conds []string
	var args []any
	addCond := func(col, val string) {
		if val == "" {
			return
		}
		args = append(args, val)
		conds = append(conds, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	addCond("session_id", f.SessionID)
	addCond("memory_id", f.MemoryID)
	addCond("commit_hash", f.CommitHash)
	addCond("receipt_id", f.ReceiptID)

	q := `SELECT id,session_id,memory_id,commit_hash,receipt_id,relevance_score,injected_at FROM session_memory_injections`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, f.Limit)
	q += fmt.Sprintf(" ORDER BY injected_at DESC LIMIT $%d", len(args))

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]SessionInjection, 0)
	for rows.Next() {
		var r SessionInjection
		if err := rows.Scan(&r.ID, &r.SessionID, &r.MemoryID, &r.CommitHash, &r.ReceiptID, &r.RelevanceScore, &r.InjectedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ── Compiled Knowledge Lifecycle + Optimistic Lock + Derived Backlinks ────────

func (s *store) resolveSources(ctx context.Context, memoryIDs []string) (map[string]memproof.SourceMemory, error) {
	out := make(map[string]memproof.SourceMemory, len(memoryIDs))
	for _, id := range memoryIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, seen := out[id]; seen {
			continue
		}
		c, ok, err := s.latestCommit(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok && c.ChangeType != memproof.ChangeDelete {
			out[id] = memproof.SourceMemory{
				MemoryID:   c.MemoryID,
				CommitHash: c.CommitHash,
				Content:    c.Content,
			}
		}
	}
	return out, nil
}

func (s *store) createCompiled(ctx context.Context, rec memproof.CompiledRecord, sources map[string]memproof.SourceMemory, actor string, signer *memproof.Signer, auditRequired bool) (memproof.CompiledRecord, error) {
	if err := memproof.ValidateCompiledDrafts([]memproof.CompiledRecord{rec}, sources); err != nil {
		return memproof.CompiledRecord{}, err
	}
	if rec.ID == "" {
		rec.ID = mint.ID("kcmp")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	rec.Status = memproof.StatusDraft
	rec.Version = 1
	rec.ContentHash = memproof.ComputeCompiledContentHash(rec.Title, rec.Body, rec.Claims, rec.Edges)
	rec.SourceMemoryIDs = memproof.UniqueSourceIDs(rec.Claims)
	rec.CreatedBy = actor
	rec.UpdatedBy = actor
	rec.CreatedAt = now
	rec.UpdatedAt = now

	claimsJSON, _ := json.Marshal(rec.Claims)
	edgesJSON, _ := json.Marshal(rec.Edges)
	srcJSON, _ := json.Marshal(rec.SourceMemoryIDs)

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return memproof.CompiledRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO compiled_knowledge (id,title,body,claims_json,edges_json,status,content_hash,version,source_ids_json,created_by,updated_by,created_at,updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		rec.ID, rec.Title, rec.Body, string(claimsJSON), string(edgesJSON), string(rec.Status),
		rec.ContentHash, rec.Version, string(srcJSON), rec.CreatedBy, rec.UpdatedBy, rec.CreatedAt, rec.UpdatedAt); err != nil {
		return memproof.CompiledRecord{}, fmt.Errorf("memory: insert compiled: %w", err)
	}
	if _, err := s.appendAuditTx(ctx, tx, "compiled:"+rec.ID, string(memproof.ChangeCompile), rec.ContentHash, actor, now, signer, auditRequired); err != nil {
		return memproof.CompiledRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return memproof.CompiledRecord{}, err
	}
	return rec, nil
}

// updateCompiled performs a manual edit protected by an optimistic content_hash
// lock and unconditionally demotes verified/published records back to draft.
func (s *store) updateCompiled(ctx context.Context, id, expectedHash, title, body string, claims []memproof.CompiledClaim, edges []memproof.CompiledEdge, sources map[string]memproof.SourceMemory, actor string, signer *memproof.Signer, auditRequired bool) (memproof.CompiledRecord, error) {
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return memproof.CompiledRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, found, err := getCompiledTx(ctx, tx, id)
	if err != nil {
		return memproof.CompiledRecord{}, err
	}
	if !found {
		return memproof.CompiledRecord{}, errCompiledNotFound
	}
	if cur.ContentHash != strings.TrimSpace(expectedHash) {
		return memproof.CompiledRecord{}, errOptimisticConflict
	}

	next := cur
	next.Title = title
	next.Body = body
	next.Claims = claims
	next.Edges = edges
	if err := memproof.ValidateCompiledDrafts([]memproof.CompiledRecord{next}, sources); err != nil {
		return memproof.CompiledRecord{}, err
	}
	// Manual edit ALWAYS demotes verified/published back to draft.
	next.Status = memproof.StatusDraft
	next.Version = cur.Version + 1
	next.ContentHash = memproof.ComputeCompiledContentHash(next.Title, next.Body, next.Claims, next.Edges)
	next.SourceMemoryIDs = memproof.UniqueSourceIDs(next.Claims)
	next.UpdatedBy = actor
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	claimsJSON, _ := json.Marshal(next.Claims)
	edgesJSON, _ := json.Marshal(next.Edges)
	srcJSON, _ := json.Marshal(next.SourceMemoryIDs)

	if _, err := tx.ExecContext(ctx,
		`UPDATE compiled_knowledge SET title=$1,body=$2,claims_json=$3,edges_json=$4,status=$5,content_hash=$6,version=$7,source_ids_json=$8,updated_by=$9,updated_at=$10 WHERE id=$11`,
		next.Title, next.Body, string(claimsJSON), string(edgesJSON), string(next.Status),
		next.ContentHash, next.Version, string(srcJSON), next.UpdatedBy, next.UpdatedAt, id); err != nil {
		return memproof.CompiledRecord{}, err
	}
	if _, err := s.appendAuditTx(ctx, tx, "compiled:"+id, "update", next.ContentHash, actor, next.UpdatedAt, signer, auditRequired); err != nil {
		return memproof.CompiledRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return memproof.CompiledRecord{}, err
	}
	return next, nil
}

func (s *store) transitionCompiled(ctx context.Context, id, expectedHash string, target memproof.CompiledStatus, actor string, signer *memproof.Signer, auditRequired bool) (memproof.CompiledRecord, error) {
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return memproof.CompiledRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, found, err := getCompiledTx(ctx, tx, id)
	if err != nil {
		return memproof.CompiledRecord{}, err
	}
	if !found {
		return memproof.CompiledRecord{}, errCompiledNotFound
	}
	if cur.ContentHash != strings.TrimSpace(expectedHash) {
		return memproof.CompiledRecord{}, errOptimisticConflict
	}
	switch target {
	case memproof.StatusVerified:
		if cur.Status != memproof.StatusDraft {
			return memproof.CompiledRecord{}, fmt.Errorf("%w: cannot verify from status %q (must be draft)", errInvalidTransition, cur.Status)
		}
		sources, err := resolveSourcesTx(ctx, tx, cur.SourceMemoryIDs)
		if err != nil {
			return memproof.CompiledRecord{}, err
		}
		if err := memproof.ValidateCompiledDrafts([]memproof.CompiledRecord{cur}, sources); err != nil {
			return memproof.CompiledRecord{}, err
		}
	case memproof.StatusPublished:
		if cur.Status != memproof.StatusVerified {
			return memproof.CompiledRecord{}, fmt.Errorf("%w: cannot publish from status %q (must be verified)", errInvalidTransition, cur.Status)
		}
	default:
		return memproof.CompiledRecord{}, fmt.Errorf("%w: unsupported target %q", errInvalidTransition, target)
	}

	next := cur
	next.Status = target
	next.Version = cur.Version + 1
	next.UpdatedBy = actor
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	if _, err := tx.ExecContext(ctx,
		`UPDATE compiled_knowledge SET status=$1,version=$2,updated_by=$3,updated_at=$4 WHERE id=$5`,
		string(next.Status), next.Version, next.UpdatedBy, next.UpdatedAt, id); err != nil {
		return memproof.CompiledRecord{}, err
	}
	if _, err := s.appendAuditTx(ctx, tx, "compiled:"+id, string(target), next.ContentHash, actor, next.UpdatedAt, signer, auditRequired); err != nil {
		return memproof.CompiledRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return memproof.CompiledRecord{}, err
	}
	return next, nil
}

func resolveSourcesTx(ctx context.Context, tx *sql.Tx, memoryIDs []string) (map[string]memproof.SourceMemory, error) {
	out := make(map[string]memproof.SourceMemory, len(memoryIDs))
	for _, id := range memoryIDs {
		var c memproof.MemoryCommit
		var ct string
		err := tx.QueryRowContext(ctx,
			`SELECT commit_hash,parent_hash,memory_id,version,change_type,title,content,metadata,actor,ts
			 FROM memory_commits WHERE memory_id=$1 ORDER BY version DESC LIMIT 1`, id).
			Scan(&c.CommitHash, &c.ParentHash, &c.MemoryID, &c.Version, &ct,
				&c.Title, &c.Content, &c.Metadata, &c.Actor, &c.Timestamp)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if memproof.ChangeType(ct) != memproof.ChangeDelete {
			out[id] = memproof.SourceMemory{MemoryID: c.MemoryID, CommitHash: c.CommitHash, Content: c.Content}
		}
	}
	return out, nil
}

func getCompiledTx(ctx context.Context, tx *sql.Tx, id string) (memproof.CompiledRecord, bool, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT id,title,body,claims_json,edges_json,status,content_hash,version,source_ids_json,created_by,updated_by,created_at,updated_at
		 FROM compiled_knowledge WHERE id=$1`, id)
	rec, err := scanCompiled(row)
	if errors.Is(err, sql.ErrNoRows) {
		return memproof.CompiledRecord{}, false, nil
	}
	if err != nil {
		return memproof.CompiledRecord{}, false, err
	}
	return rec, true, nil
}

func (s *store) getCompiled(ctx context.Context, id string) (memproof.CompiledRecord, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id,title,body,claims_json,edges_json,status,content_hash,version,source_ids_json,created_by,updated_by,created_at,updated_at
		 FROM compiled_knowledge WHERE id=$1`, id)
	rec, err := scanCompiled(row)
	if errors.Is(err, sql.ErrNoRows) {
		return memproof.CompiledRecord{}, false, nil
	}
	if err != nil {
		return memproof.CompiledRecord{}, false, err
	}
	return rec, true, nil
}

func (s *store) listCompiled(ctx context.Context, status string) ([]memproof.CompiledRecord, error) {
	q := `SELECT id,title,body,claims_json,edges_json,status,content_hash,version,source_ids_json,created_by,updated_by,created_at,updated_at FROM compiled_knowledge`
	var args []any
	if status != "" {
		q += ` WHERE status=$1 ORDER BY updated_at DESC`
		args = append(args, status)
	} else {
		q += ` ORDER BY updated_at DESC`
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]memproof.CompiledRecord, 0)
	for rows.Next() {
		rec, err := scanCompiled(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func scanCompiled(r rowScanner) (memproof.CompiledRecord, error) {
	var rec memproof.CompiledRecord
	var claimsRaw, edgesRaw, srcRaw, st string
	if err := r.Scan(&rec.ID, &rec.Title, &rec.Body, &claimsRaw, &edgesRaw, &st,
		&rec.ContentHash, &rec.Version, &srcRaw, &rec.CreatedBy, &rec.UpdatedBy, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
		return memproof.CompiledRecord{}, err
	}
	rec.Status = memproof.CompiledStatus(st)
	_ = json.Unmarshal([]byte(claimsRaw), &rec.Claims)
	_ = json.Unmarshal([]byte(edgesRaw), &rec.Edges)
	_ = json.Unmarshal([]byte(srcRaw), &rec.SourceMemoryIDs)
	return rec, nil
}
