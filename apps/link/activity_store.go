package link

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

const activityDDL = `
CREATE TABLE IF NOT EXISTS link_activity_cursor (
  org TEXT NOT NULL, subject TEXT NOT NULL, seq BIGINT NOT NULL,
  PRIMARY KEY (org, subject)
);
CREATE TABLE IF NOT EXISTS link_activity_event (
  org TEXT NOT NULL, subject TEXT NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL,
  event_id TEXT NOT NULL, session_id TEXT NOT NULL, occurred_ms BIGINT NOT NULL,
  seq BIGINT NOT NULL,
  PRIMARY KEY (org, subject, provider, account, event_id)
);
CREATE INDEX IF NOT EXISTS ix_link_activity_window ON link_activity_event(org, subject, occurred_ms);
CREATE TABLE IF NOT EXISTS link_activity_device (
  org TEXT NOT NULL, subject TEXT NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL,
  event_id TEXT NOT NULL, machine TEXT NOT NULL, seq BIGINT NOT NULL,
  PRIMARY KEY (org, subject, provider, account, event_id, machine)
);`

var (
	errActivityLink      = errors.New("activity requires an active Muse link with a known account")
	errActivityConflict  = errors.New("event ID already belongs to a different session or time")
	errActivityWatermark = errors.New("invalid activity watermark")
	errActivityCapacity  = errors.New("pilot activity storage limit reached")
)

const maxPilotEvents = 100000

// writeActivity adds only explicit session activity. One cursor row serializes writes
// per subject, so a returned watermark cannot acquire new rows after it is read.
func (s *Store) writeActivity(ctx context.Context, org, subject, linkID string, events []activityEvent) (activityReceipt, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return activityReceipt{}, err
	}
	defer tx.Rollback()

	var provider, account, machine string
	// A value-preserving UPDATE takes the link row lock in PostgreSQL (and the
	// write lock in SQLite). Revocation and import therefore have one order.
	err = tx.QueryRowContext(ctx, `UPDATE links SET last_seen=last_seen
	 WHERE org=$1 AND subject=$2 AND id=$3 AND status=$4
	 RETURNING provider,account,machine`, org, subject, linkID, StatusLinked).
		Scan(&provider, &account, &machine)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (provider != "muse" || account == "" || machine == "")) {
		return activityReceipt{}, errActivityLink
	}
	if err != nil {
		return activityReceipt{}, err
	}

	// Do not copy the device-registered account label into the activity ledger.
	// This is a stable dedupe label, not provider attestation or anonymization.
	digest := sha256.Sum256([]byte(account))
	account = hex.EncodeToString(digest[:])

	var r activityReceipt
	err = tx.QueryRowContext(ctx, `INSERT INTO link_activity_cursor(org,subject,seq) VALUES ($1,$2,1)
	 ON CONFLICT(org,subject) DO UPDATE SET seq=link_activity_cursor.seq+1 RETURNING seq`,
		org, subject).Scan(&r.Watermark)
	if err != nil {
		return r, err
	}

	for _, ev := range events {
		res, err := tx.ExecContext(ctx, `INSERT INTO link_activity_event
		 (org,subject,provider,account,event_id,session_id,occurred_ms,seq) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		 ON CONFLICT(org,subject,provider,account,event_id) DO NOTHING`,
			org, subject, provider, account, ev.EventID, ev.SessionID, ev.OccurredMS, r.Watermark)
		if err != nil {
			return r, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return r, err
		}
		if n == 0 {
			var session string
			var occurred int64
			err = tx.QueryRowContext(ctx, `SELECT session_id,occurred_ms FROM link_activity_event
			 WHERE org=$1 AND subject=$2 AND provider=$3 AND account=$4 AND event_id=$5`,
				org, subject, provider, account, ev.EventID).Scan(&session, &occurred)
			if err != nil {
				return r, err
			}
			if session != ev.SessionID || occurred != ev.OccurredMS {
				return r, errActivityConflict
			}
		}
		r.Inserted += n
		// Device observations affect coverage, not the unique event or session count.
		_, err = tx.ExecContext(ctx, `INSERT INTO link_activity_device
		 (org,subject,provider,account,event_id,machine,seq) VALUES ($1,$2,$3,$4,$5,$6,$7)
		 ON CONFLICT(org,subject,provider,account,event_id,machine) DO NOTHING`,
			org, subject, provider, account, ev.EventID, machine, r.Watermark)
		if err != nil {
			return r, err
		}
	}
	var used int64
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM link_activity_device WHERE org=$1 AND subject=$2`,
		org, subject).Scan(&used); err != nil {
		return r, err
	}
	if used > maxPilotEvents {
		return r, errActivityCapacity
	}
	r.Duplicate = int64(len(events)) - r.Inserted
	if err := tx.Commit(); err != nil {
		return activityReceipt{}, err
	}
	return r, nil
}

func (s *Store) readActivity(ctx context.Context, org, subject string, from, to time.Time, requested *int64) (activitySummary, error) {
	var out activitySummary
	err := s.db.QueryRowContext(ctx, `SELECT seq FROM link_activity_cursor WHERE org=$1 AND subject=$2`, org, subject).Scan(&out.Watermark)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if requested != nil {
		if *requested < 0 || *requested > out.Watermark {
			return out, errActivityWatermark
		}
		out.Watermark = *requested
	}

	// All three counters share the same immutable cutoff, time range and scope.
	err = s.db.QueryRowContext(ctx, `
	 WITH events AS (
	   SELECT provider,account,event_id,session_id FROM link_activity_event
	   WHERE org=$1 AND subject=$2 AND occurred_ms >= $3 AND occurred_ms < $4 AND seq <= $5
	 )
	 SELECT (SELECT COUNT(*) FROM events),
	        (SELECT COUNT(*) FROM (SELECT DISTINCT provider,account,session_id FROM events) sessions),
	        (SELECT COUNT(DISTINCT d.machine) FROM link_activity_device d JOIN events e
	         ON e.provider=d.provider AND e.account=d.account AND e.event_id=d.event_id
	         WHERE d.org=$1 AND d.subject=$2 AND d.seq <= $5)`,
		org, subject, from.UnixMilli(), to.UnixMilli(), out.Watermark).
		Scan(&out.Events, &out.Sessions, &out.Devices)
	out.HasCoverage = out.Events > 0
	return out, err
}
