package ledger

// queue.go — the usage queue on hanzo-sql, which every pod shares.
//
// A debit that travels on the pod's own bus waits on that pod's disk: when the pod
// goes, so does the queue. With the deployment's hanzo-sql configured, Post writes
// the debit to the table below instead, keyed by its Ref, so a pod that enqueues the
// same act twice (a retried request, a replayed message) leaves one row; Drain on any
// pod claims rows, posts them to the books under the same Ref, and deletes them.
// A row is posted at least once and moves money once: the books keep a debit only
// once per Ref.
//
// Without hanzo-sql (one process, files) there is no other pod to lose the queue to,
// and the pod's bus carries the debits as before (bus.go).

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"hanzo.ai/namespace"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
)

// queueSubsystem is the store's name in the system namespace.
const queueSubsystem = "usage-queue"

// claimFor is how long a drain holds the rows it claimed. One that dies leaves its
// rows to be claimed again after this.
const claimFor = time.Minute

type queue struct{ db *sql.DB }

// queued is one claimed row.
type queued struct {
	ref      string
	org      string
	body     []byte
	attempts int
}

var shared struct {
	mu sync.Mutex
	q  *queue
}

// sharedQueue is the deployment's usage queue, or nil when it keeps no hanzo-sql. A
// store that cannot be opened now is an error, tried again by the next caller.
func sharedQueue() (*queue, error) {
	if locus.DSN() == "" {
		return nil, nil
	}
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if shared.q != nil {
		return shared.q, nil
	}
	db, err := locus.Open(namespace.System(), queueSubsystem, "")
	if err != nil {
		return nil, fmt.Errorf("usage queue: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err = dialect.Of(db).Migrate(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS usage_queue (
  ref           TEXT   PRIMARY KEY NOT NULL,
  org           TEXT   NOT NULL,
  body          TEXT   NOT NULL,
  enqueued_at   BIGINT NOT NULL,
  claimed_until BIGINT NOT NULL DEFAULT 0,
  attempts      BIGINT NOT NULL DEFAULT 0
)`)
		return err
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("usage queue: %w", err)
	}
	shared.q = &queue{db: db}
	return shared.q, nil
}

// resetQueue closes the queue and forgets it, for a test that points the process at
// another server.
func resetQueue() {
	shared.mu.Lock()
	if shared.q != nil {
		_ = shared.q.db.Close()
	}
	shared.q = nil
	shared.mu.Unlock()
}

// enqueue holds a debit until it is posted. The Ref is the key: a debit already
// queued is left as it is.
func (q *queue) enqueue(ctx context.Context, ref, org string, body []byte) error {
	_, err := q.db.ExecContext(ctx,
		`INSERT INTO usage_queue (ref, org, body, enqueued_at) VALUES ($1, $2, $3, $4) ON CONFLICT (ref) DO NOTHING`,
		ref, org, string(body), time.Now().UnixMilli())
	return err
}

// claim takes up to n rows no other drain holds, oldest first. Each is held for
// claimFor. The row's claim is re-read by the outer condition, so two drains racing
// for one row cannot both take it.
func (q *queue) claim(ctx context.Context, n int) ([]queued, error) {
	now := time.Now().UnixMilli()
	rows, err := q.db.QueryContext(ctx,
		`UPDATE usage_queue SET claimed_until = $1, attempts = attempts + 1
		  WHERE claimed_until <= $2 AND ref IN (
		        SELECT ref FROM usage_queue WHERE claimed_until <= $3 ORDER BY enqueued_at LIMIT $4)
		  RETURNING ref, org, body, attempts`,
		now+claimFor.Milliseconds(), now, now, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []queued
	for rows.Next() {
		var r queued
		var body string
		var attempts int64
		if err := rows.Scan(&r.ref, &r.org, &body, &attempts); err != nil {
			return nil, err
		}
		r.body, r.attempts = []byte(body), int(attempts)
		out = append(out, r)
	}
	return out, rows.Err()
}

// done removes a posted (or set aside) row.
func (q *queue) done(ref string) error {
	_, err := q.db.ExecContext(context.Background(), `DELETE FROM usage_queue WHERE ref = $1`, ref)
	return err
}

// later holds a row that could not be posted until after d.
func (q *queue) later(ref string, d time.Duration) error {
	_, err := q.db.ExecContext(context.Background(),
		`UPDATE usage_queue SET claimed_until = $1 WHERE ref = $2`, time.Now().Add(d).UnixMilli(), ref)
	return err
}

// depth is how many debits wait.
func (q *queue) depth(ctx context.Context) (int, error) {
	var n int
	err := q.db.QueryRowContext(ctx, `SELECT count(*) FROM usage_queue`).Scan(&n)
	return n, err
}
