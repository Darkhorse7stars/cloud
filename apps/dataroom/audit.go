package dataroom

// audit.go is the data room's audit trail: one append-only row per thing that was
// done to a room or through one, with who did it and when.
//
// WHAT IS RECORDED. Every action the owner takes (a room, a document, a share
// link, a Drive link or sync, the trust centre) and everything a visitor does
// through a link: opening a session, a page read, the bytes of a document, and each
// REFUSAL on the way — an expired or archived link, an address the lists turn away,
// a wrong password, a session that was never opened. A refusal is exactly the
// event an owner needs to see and exactly the one a rolled-back transaction would
// lose, so refusals are written on their own after the rollback.
//
// WHO. For the owner's actions the actor is the validated user the identity
// boundary attested, never anything the caller wrote. For a visitor it is the
// address they stated, which is recorded UNVERIFIED like everywhere else on the
// viewer surface, or "anonymous" when none was given.
//
// ATOMICITY. A success row is inserted in the transaction that made the change, so
// an action cannot commit without its record: if the insert fails the action does
// not happen. The read of a document's bytes is the exception that proves it: what
// serves the bytes decides first whether it will, then records the read, and sends
// nothing if the record cannot be written, so no row says served what was refused. A refusal row is best effort — the refusal stands whether or not it
// could be written down.
//
// view and page_view stay the analytics read-model (counts per page); this table
// is the trail (who, what, when, and what was refused). Neither is derived from
// the other.

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/goja"
)

// Who an event is about. Owner events carry a validated user; visitor events carry
// whatever address the visitor stated.
const (
	byOwner   = "owner"
	byVisitor = "visitor"
)

// What came of it.
const (
	done   = "ok"
	denied = "denied"
)

// event is one line of the trail, before it has an id or a time.
type event struct {
	// actor is who did it. Empty means the caller's own validated user (owner events)
	// or an anonymous visitor.
	actor string
	// kind is byOwner or byVisitor.
	kind string
	// action is the dotted verb: document.create, link.archive, view.authenticate.
	action string
	// outcome is done or denied.
	outcome string
	// subject is the id acted on: the document, room, link, view or request.
	subject string
	// link is the share link the act went through, when it went through one.
	link string
	// detail is a short phrase: why a refusal happened, or what a read covered. It
	// never carries a secret — a password attempted is not recorded, only that it
	// was wrong.
	detail string
}

// denials collects the events of a dispatch that answered a refusal. They are
// written after the transaction that refused has rolled back.
type denials struct{ events []event }

type denialsKey struct{}

func withDenials(ctx context.Context) (context.Context, *denials) {
	d := &denials{}
	return context.WithValue(ctx, denialsKey{}, d), d
}

// deny answers a refusal and queues its event for the trail. A dispatch without a
// queue (a caller outside Dispatch) still answers; it just leaves no row.
func deny(ctx context.Context, status int, msg string, e event) (*goja.Response, error) {
	if d, ok := ctx.Value(denialsKey{}).(*denials); ok {
		e.outcome = denied
		d.events = append(d.events, e)
	}
	return errResp(status, msg)
}

// seq orders events that land in the same millisecond within this process.
var seq atomic.Uint32

// auditID is time-ordered: 12 hex digits of unix milliseconds, 6 of a process
// counter, 8 random. Sorting ids sorts events by time, which is what makes a
// cursor over them one comparison.
func auditID() (string, error) {
	k, err := randKey()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("au_%012x%06x%s", time.Now().UnixMilli(), seq.Add(1)&0xffffff, k[:8]), nil
}

// record writes one event inside tx. An owner event without an actor takes the
// validated user of ctx, or "system" when the act has no request behind it (an
// in-process Ingest); a visitor event without an address is "anonymous".
func record(ctx context.Context, tx *sql.Tx, e event) error {
	if e.kind == "" {
		e.kind = byOwner
	}
	if e.outcome == "" {
		e.outcome = done
	}
	if e.actor == "" {
		switch {
		case e.kind == byVisitor:
			e.actor = "anonymous"
		case actor(ctx) != "":
			e.actor = actor(ctx)
		default:
			e.actor = "system"
		}
	}
	id, err := auditID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO audit (id, created_at, actor, kind, action, outcome, subject, link_id, detail)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		id, millis(), e.actor, e.kind, e.action, e.outcome, nul(e.subject), nul(e.link), nul(e.detail))
	return err
}

// flush writes the denials a rolled-back dispatch collected, in their own
// transaction. Failing to write one is logged and nothing more: the visitor was
// already refused, and turning that into a 500 would tell them something false.
func (e *engine) flush(ctx context.Context, org string, d *denials) {
	if len(d.events) == 0 {
		return
	}
	if err := e.base.Tx(ctx, org, func(tx *sql.Tx) error {
		for _, ev := range d.events {
			if err := record(ctx, tx, ev); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		luxlog.Default().Error("dataroom: denial not recorded in the audit trail", "err", err)
	}
}

// defaultPage and maxPage bound one read of the trail.
const (
	defaultPage = 50
	maxPage     = 200
)

// auditRow is one stored event as the trail's reader sees it.
type auditRow struct {
	id, actor, kind, action, outcome string
	at                               int64
	subject, link, detail            sql.NullString
}

// handleAuditList reads the trail newest first, one page at a time. The cursor is
// the id of the last event of the previous page; ids sort by time, so "older than
// the cursor" is one comparison and a page never repeats or skips a row that was
// already there when it was asked for.
func handleAuditList(ctx context.Context, tx *sql.Tx, params map[string]string) (*goja.Response, error) {
	limit := defaultPage
	if v := strings.TrimSpace(params["limit"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return errResp(http.StatusBadRequest, "limit is a positive number")
		}
		limit = min(n, maxPage)
	}
	query := `SELECT id, created_at, actor, kind, action, outcome, subject, link_id, detail FROM audit WHERE 1 = 1`
	var args []any
	if link := strings.TrimSpace(params["link"]); link != "" {
		args = append(args, link)
		query += fmt.Sprintf(" AND link_id = $%d", len(args))
	}
	if cursor := strings.TrimSpace(params["cursor"]); cursor != "" {
		args = append(args, cursor)
		query += fmt.Sprintf(" AND id < $%d", len(args))
	}
	args = append(args, limit+1)
	query += fmt.Sprintf(" ORDER BY id DESC LIMIT $%d", len(args))

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	page := dataroomAuditPage{Events: make([]dataroomAuditEvent, 0, limit)}
	for rows.Next() {
		var r auditRow
		if err := rows.Scan(&r.id, &r.at, &r.actor, &r.kind, &r.action, &r.outcome, &r.subject, &r.link, &r.detail); err != nil {
			return nil, err
		}
		if len(page.Events) == limit {
			// One more row than asked for exists: there is another page, and it starts
			// below the last event this one carries.
			page.Next = page.Events[limit-1].ID
			break
		}
		page.Events = append(page.Events, dataroomAuditEvent{
			Action: r.action, Actor: r.actor, At: r.at, Detail: r.detail.String, ID: r.id,
			Kind: r.kind, Link: r.link.String, Outcome: r.outcome, Subject: r.subject.String,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResp(http.StatusOK, page)
}
