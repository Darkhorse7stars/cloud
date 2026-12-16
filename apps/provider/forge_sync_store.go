package provider

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
)

// ForgeSyncLink maps one GitHub issue, pull request, or comment to its Factory
// counterpart and stores the SHA-256 fingerprint of the last synced state so
// echoed webhooks are recognized and dropped before writing.
type ForgeSyncLink struct {
	Owner      string
	Repo       string
	Kind       string // "issue", "pr", or "comment"
	GitHubID   int64
	FactoryID  int64
	LastHash   string
	LastOrigin string // "github" or "factory"
	UpdatedAt  int64
}

func normalizeSyncCoord(owner, repo, kind string) (string, string, string) {
	return strings.ToLower(strings.TrimSpace(owner)),
		strings.ToLower(strings.TrimSpace(repo)),
		strings.ToLower(strings.TrimSpace(kind))
}

// SyncLinkByGitHub returns the link for a GitHub issue, pull request, or comment.
func (s *Store) SyncLinkByGitHub(ctx context.Context, owner, repo, kind string, githubID int64) (ForgeSyncLink, bool, error) {
	if s == nil || githubID <= 0 {
		return ForgeSyncLink{}, false, nil
	}
	owner, repo, kind = normalizeSyncCoord(owner, repo, kind)
	if err := dialect.Text(owner, repo, kind); err != nil {
		return ForgeSyncLink{}, false, fmt.Errorf("sync link by github: %w", err)
	}
	var l ForgeSyncLink
	err := s.db.QueryRowContext(ctx,
		`SELECT owner, repo, kind, github_id, factory_id, last_hash, last_origin, updated_at
		 FROM forge_sync_links
		 WHERE owner = $1 AND repo = $2 AND kind = $3 AND github_id = $4`,
		owner, repo, kind, githubID,
	).Scan(&l.Owner, &l.Repo, &l.Kind, &l.GitHubID, &l.FactoryID, &l.LastHash, &l.LastOrigin, &l.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ForgeSyncLink{}, false, nil
	}
	if err != nil {
		return ForgeSyncLink{}, false, fmt.Errorf("sync link by github: %w", err)
	}
	return l, true, nil
}

// SyncLinkByFactory returns the link for a Factory issue, pull request, or comment.
func (s *Store) SyncLinkByFactory(ctx context.Context, owner, repo, kind string, factoryID int64) (ForgeSyncLink, bool, error) {
	if s == nil || factoryID <= 0 {
		return ForgeSyncLink{}, false, nil
	}
	owner, repo, kind = normalizeSyncCoord(owner, repo, kind)
	if err := dialect.Text(owner, repo, kind); err != nil {
		return ForgeSyncLink{}, false, fmt.Errorf("sync link by factory: %w", err)
	}
	var l ForgeSyncLink
	err := s.db.QueryRowContext(ctx,
		`SELECT owner, repo, kind, github_id, factory_id, last_hash, last_origin, updated_at
		 FROM forge_sync_links
		 WHERE owner = $1 AND repo = $2 AND kind = $3 AND factory_id = $4`,
		owner, repo, kind, factoryID,
	).Scan(&l.Owner, &l.Repo, &l.Kind, &l.GitHubID, &l.FactoryID, &l.LastHash, &l.LastOrigin, &l.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ForgeSyncLink{}, false, nil
	}
	if err != nil {
		return ForgeSyncLink{}, false, fmt.Errorf("sync link by factory: %w", err)
	}
	return l, true, nil
}

// UpsertSyncLink atomically records or updates the 1:1 link between a GitHub
// item and its Factory counterpart. Any conflicting stale row holding the same
// factory_id for another github_id is cleared inside the same transaction so
// re-pairing after a closed duplicate never hits the UNIQUE constraint.
func (s *Store) UpsertSyncLink(ctx context.Context, l ForgeSyncLink) error {
	if s == nil || l.GitHubID <= 0 || l.FactoryID <= 0 {
		return nil
	}
	l.Owner, l.Repo, l.Kind = normalizeSyncCoord(l.Owner, l.Repo, l.Kind)
	l.LastHash = strings.TrimSpace(l.LastHash)
	l.LastOrigin = strings.ToLower(strings.TrimSpace(l.LastOrigin))
	if err := dialect.Text(l.Owner, l.Repo, l.Kind, l.LastHash, l.LastOrigin); err != nil {
		return fmt.Errorf("upsert sync link: %w", err)
	}
	now := l.UpdatedAt
	if now <= 0 {
		now = time.Now().Unix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("upsert sync link: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM forge_sync_links
		 WHERE owner = $1 AND repo = $2 AND kind = $3 AND factory_id = $4 AND github_id <> $5`,
		l.Owner, l.Repo, l.Kind, l.FactoryID, l.GitHubID,
	); err != nil {
		return fmt.Errorf("upsert sync link: clear prior factory link: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO forge_sync_links (owner, repo, kind, github_id, factory_id, last_hash, last_origin, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 ON CONFLICT (owner, repo, kind, github_id) DO UPDATE SET
		   factory_id  = excluded.factory_id,
		   last_hash   = excluded.last_hash,
		   last_origin = excluded.last_origin,
		   updated_at  = excluded.updated_at`,
		l.Owner, l.Repo, l.Kind, l.GitHubID, l.FactoryID, l.LastHash, l.LastOrigin, now,
	); err != nil {
		return fmt.Errorf("upsert sync link: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("upsert sync link: commit: %w", err)
	}
	return nil
}
