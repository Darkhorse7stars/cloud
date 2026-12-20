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
CREATE TABLE IF NOT EXISTS link_activity_consent (
  org TEXT NOT NULL, subject TEXT NOT NULL, granted_ms BIGINT NOT NULL,
  PRIMARY KEY (org, subject)
);
CREATE TABLE IF NOT EXISTS link_activity_cursor (
  org TEXT NOT NULL, subject TEXT NOT NULL, seq BIGINT NOT NULL,
  PRIMARY KEY (org, subject)
);
CREATE TABLE IF NOT EXISTS link_activity_event (
  org TEXT NOT NULL, subject TEXT NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL,
  event_id TEXT NOT NULL, session_id TEXT NOT NULL, occurred_ms BIGINT NOT NULL,
  stored_ms BIGINT NOT NULL, seq BIGINT NOT NULL,
  PRIMARY KEY (org, subject, provider, account, event_id)
);
CREATE INDEX IF NOT EXISTS ix_link_activity_window ON link_activity_event(org, subject, occurred_ms);
CREATE INDEX IF NOT EXISTS ix_link_activity_stored ON link_activity_event(stored_ms);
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
	errActivityConsent   = errors.New("activity import needs this account's consent, recorded by POST /v1/link/activity/consent")
)

const maxPilotEvents = 100000

// activityRetention is how long an imported event is kept, counted from the moment
// the server stored it (not the time the event occurred). Reads stop seeing an event
// at that age and the purge removes it.
const activityRetention = 90 * 24 * time.Hour

// activityErased counts what an erase removed.
type activityErased struct {
	Events  int64
	Devices int64
}

// grantActivityConsent records the subject's consent, once, and runs record in the same
// transaction: a consent the audit trail did not take is not recorded.
func (s *Store) grantActivityConsent(ctx context.Context, org, subject string, now time.Time, record func(context.Context) error) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	granted := now.UnixMilli()
	if _, err := tx.ExecContext(ctx, `INSERT INTO link_activity_consent(org,subject,granted_ms) VALUES ($1,$2,$3)
	 ON CONFLICT(org,subject) DO NOTHING`, org, subject, granted); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT granted_ms FROM link_activity_consent WHERE org=$1 AND subject=$2`,
		org, subject).Scan(&granted); err != nil {
		return 0, err
	}
	if err := record(ctx); err != nil {
		return 0, err
	}
	return granted, tx.Commit()
}

// eraseActivity removes everything the subject imported and the consent it rested on,
// and runs record in the same transaction: an erase the audit trail did not take does
// not happen. The cursor stays, a bare counter, so a watermark never repeats.
func (s *Store) eraseActivity(ctx context.Context, org, subject string, record func(context.Context, activityErased) error) (activityErased, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return activityErased{}, err
	}
	defer tx.Rollback()
	var out activityErased
	// Taking the consent row's lock first orders an erase against an import in flight.
	if _, err := tx.ExecContext(ctx, `UPDATE link_activity_consent SET granted_ms=granted_ms WHERE org=$1 AND subject=$2`,
		org, subject); err != nil {
		return out, err
	}
	for _, q := range []struct {
		n   *int64
		sql string
	}{
		{&out.Events, `DELETE FROM link_activity_event WHERE org=$1 AND subject=$2`},
		{&out.Devices, `DELETE FROM link_activity_device WHERE org=$1 AND subject=$2`},
		{new(int64), `DELETE FROM link_activity_consent WHERE org=$1 AND subject=$2`},
	} {
		res, err := tx.ExecContext(ctx, q.sql, org, subject)
		if err != nil {
			return out, err
		}
		if *q.n, err = res.RowsAffected(); err != nil {
			return out, err
		}
	}
	if err := record(ctx, out); err != nil {
		return activityErased{}, err
	}
	return out, tx.Commit()
}

// purgeActivity deletes every event stored before the cutoff, and the device
// observations left with no event.
func (s *Store) purgeActivity(ctx context.Context, before time.Time) (events int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM link_activity_event WHERE stored_ms < $1`, before.UnixMilli())
	if err != nil {
		return 0, err
	}
	if events, err = res.RowsAffected(); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM link_activity_device WHERE NOT EXISTS (
	   SELECT 1 FROM link_activity_event e WHERE e.org=link_activity_device.org AND e.subject=link_activity_device.subject
	   AND e.provider=link_activity_device.provider AND e.account=link_activity_device.account
	   AND e.event_id=link_activity_device.event_id)`); err != nil {
		return 0, err
	}
	return events, tx.Commit()
}

// writeActivity adds only explicit session activity. One cursor row serializes writes
// per subject, so a returned watermark cannot acquire new rows after it is read.
func (s *Store) writeActivity(ctx context.Context, org, subject, linkID string, events []activityEvent, now time.Time) (activityReceipt, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return activityReceipt{}, err
	}
	defer tx.Rollback()

	// The consent row's lock, taken here, orders this import against an erase.
	if err := tx.QueryRowContext(ctx, `UPDATE link_activity_consent SET granted_ms=granted_ms
	 WHERE org=$1 AND subject=$2 RETURNING granted_ms`, org, subject).Scan(new(int64)); errors.Is(err, sql.ErrNoRows) {
		return activityReceipt{}, errActivityConsent
	} else if err != nil {
		return activityReceipt{}, err
	}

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
		 (org,subject,provider,account,event_id,session_id,occurred_ms,stored_ms,seq) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		 ON CONFLICT(org,subject,provider,account,event_id) DO NOTHING`,
			org, subject, provider, account, ev.EventID, ev.SessionID, ev.OccurredMS, now.UnixMilli(), r.Watermark)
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

func (s *Store) readActivity(ctx context.Context, org, subject string, from, to time.Time, requested *int64, now time.Time) (activitySummary, error) {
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
	   WHERE org=$1 AND subject=$2 AND occurred_ms >= $3 AND occurred_ms < $4 AND seq <= $5 AND stored_ms >= $6
	 )
	 SELECT (SELECT COUNT(*) FROM events),
	        (SELECT COUNT(*) FROM (SELECT DISTINCT provider,account,session_id FROM events) sessions),
	        (SELECT COUNT(DISTINCT d.machine) FROM link_activity_device d JOIN events e
	         ON e.provider=d.provider AND e.account=d.account AND e.event_id=d.event_id
	         WHERE d.org=$1 AND d.subject=$2 AND d.seq <= $5)`,
		org, subject, from.UnixMilli(), to.UnixMilli(), out.Watermark, now.Add(-activityRetention).UnixMilli()).
		Scan(&out.Events, &out.Sessions, &out.Devices)
	out.HasCoverage = out.Events > 0
	return out, err
}
