package captable

// ledger.go derives the cap table's ledger and keeps what the ledger cannot derive.
//
// The ledger is a chronological, append-only list of what happened to the company's
// securities: an ISSUANCE when a certificate, grant, SAFE, note or investment is
// recorded, a TRANSFER when shares move between holders, and a CANCELLATION when a
// row is deleted. Nothing here is stored as a ledger. An issuance is read off the
// row that records it; the two events a row cannot show are written when they
// happen, in the same transaction as the change they describe:
//
//   - a transfer is a row in `transfer`, written by shares.transfer;
//   - a deletion is a row in `cancellation`, written by every delete route, holding
//     what the deleted row held, so the row's issuance stays on the ledger.
//
// A tenant file made before those two tables existed has issuances only, which is
// the whole of its history.
//
// Shares are conserved by construction: replaying the entries (an issuance adds its
// quantity to the holder, a transfer moves it, a cancellation removes it) gives each
// holder's certificates as the summary counts them. Two derivations make that hold:
//
//   - A certificate a partial transfer created is not an issuance. It is the landing
//     of that transfer.
//   - A certificate's issuance is its quantity when it was issued: what it holds now
//     plus what partial transfers took out of it, issued to the holder it had before
//     its first whole transfer.

import (
	"context"
	"database/sql"
	"net/http"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/goja"
)

// The ledger's vocabulary.
const (
	kindIssuance     = "ISSUANCE"
	kindTransfer     = "TRANSFER"
	kindCancellation = "CANCELLATION"

	instrumentShares     = "SHARES"
	instrumentOption     = "OPTION"
	instrumentSafe       = "SAFE"
	instrumentNote       = "NOTE"
	instrumentInvestment = "INVESTMENT"
)

// cancelled is what a deleted row held, kept so the ledger can still show it.
type cancelled struct {
	instrument   string
	rowID        string
	ref          string
	stakeholder  string
	shareClassID *string
	quantity     int64
	price        *float64
	amount       *float64
	issueDate    *string
	rowCreatedAt int64
}

// holderName is a stakeholder's current name, or "" when the id is not a stakeholder
// of the company.
func holderName(ctx context.Context, tx *sql.Tx, org, id string) (string, error) {
	var name string
	err := tx.QueryRowContext(ctx, `SELECT name FROM stakeholder WHERE id = $1 AND company_id = $2`, id, org).Scan(&name)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return name, err
}

// recordCancellation writes what a row held, just before the row is deleted.
func recordCancellation(ctx context.Context, tx *sql.Tx, org string, c cancelled) error {
	name, err := holderName(ctx, tx, org, c.stakeholder)
	if err != nil {
		return err
	}
	id, err := newID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO cancellation
		  (id, company_id, instrument, row_id, ref, stakeholder_id, holder_name,
		   share_class_id, quantity, price, amount, issue_date, cancel_date,
		   row_created_at, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		id, org, c.instrument, c.rowID, c.ref, c.stakeholder, name,
		strPtrArg(c.shareClassID), c.quantity, floatPtrArg(c.price), floatPtrArg(c.amount),
		strPtrArg(c.issueDate), todayUTC(), c.rowCreatedAt, time.Now().UnixMilli())
	return err
}

// transfer is one recorded movement of shares between two holders.
type transfer struct {
	shareID      string // the certificate the shares left
	newShareID   string // the certificate they landed on: shareID again on a whole transfer
	certificate  string // the landing certificate's number
	fromID       string
	toID         string
	shareClassID string
	quantity     int64
	price        *float64
	date         string
}

// recordTransfer writes a transfer. created_at rises strictly within a company, so
// the order transfers were made in is the order they sort in.
func recordTransfer(ctx context.Context, tx *sql.Tx, org string, t transfer) error {
	fromName, err := holderName(ctx, tx, org, t.fromID)
	if err != nil {
		return err
	}
	toName, err := holderName(ctx, tx, org, t.toID)
	if err != nil {
		return err
	}
	var last int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(created_at), 0) FROM transfer WHERE company_id = $1`, org).Scan(&last); err != nil {
		return err
	}
	at := time.Now().UnixMilli()
	if at <= last {
		at = last + 1
	}
	id, err := newID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO transfer
		  (id, company_id, share_id, new_share_id, certificate_id, from_stakeholder_id,
		   from_name, to_stakeholder_id, to_name, share_class_id, quantity,
		   price_per_share, transfer_date, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		id, org, t.shareID, t.newShareID, t.certificate, t.fromID, fromName,
		t.toID, toName, t.shareClassID, t.quantity, floatPtrArg(t.price), t.date, at)
	return err
}

// row is a ledger entry with the keys it sorts by.
type row struct {
	entry   captableLedgerEntry
	rank    int
	created int64
}

// names resolves a stakeholder to the name the company knows them by now, falling
// back to the name recorded with the event once they have been deleted.
type names map[string]string

func (n names) holder(id, recorded string) *captableLedgerHolder {
	name, ok := n[id]
	if !ok {
		name = recorded
	}
	return &captableLedgerHolder{Name: name, StakeholderID: id}
}

// dateOf is the date text of an event: the recorded date, else the UTC day the row
// was written.
func dateOf(recorded *string, createdAt int64) string {
	if recorded != nil && strings.TrimSpace(*recorded) != "" {
		return *recorded
	}
	return time.UnixMilli(createdAt).UTC().Format("2006-01-02")
}

func handleLedger(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	who := names{}
	rows, err := tx.QueryContext(ctx, `SELECT id, name FROM stakeholder WHERE company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			_ = rows.Close()
			return nil, err
		}
		who[id] = name
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}

	class := map[string]string{}
	rows, err = tx.QueryContext(ctx, `SELECT id, name FROM share_class WHERE company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			_ = rows.Close()
			return nil, err
		}
		class[id] = name
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}
	className := func(id *string) *string {
		if id == nil {
			return nil
		}
		n, ok := class[*id]
		if !ok {
			return nil
		}
		return &n
	}

	var out []row
	add := func(e captableLedgerEntry, rank int, created int64) {
		out = append(out, row{entry: e, rank: rank, created: created})
	}

	// Transfers: what the shares did, and what the certificates they touched were.
	type moved struct {
		transfer
		id, fromName, toName string
		created              int64
	}
	var transfers []moved
	rows, err = tx.QueryContext(ctx, `
		SELECT id, share_id, new_share_id, certificate_id, from_stakeholder_id, from_name,
		       to_stakeholder_id, to_name, share_class_id, quantity, price_per_share,
		       transfer_date, created_at
		FROM transfer
		WHERE company_id = $1
		ORDER BY created_at ASC, id ASC`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m moved
		var price sql.NullFloat64
		if err := rows.Scan(&m.id, &m.shareID, &m.newShareID, &m.certificate, &m.fromID, &m.fromName,
			&m.toID, &m.toName, &m.shareClassID, &m.quantity, &price, &m.date, &m.created); err != nil {
			_ = rows.Close()
			return nil, err
		}
		m.price = nullFloatPtr(price)
		transfers = append(transfers, m)
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}
	landed := map[string]bool{}   // certificates a partial transfer created
	took := map[string]int64{}    // shares partial transfers took out of a certificate
	origin := map[string]*moved{} // the first whole transfer of a certificate
	for i := range transfers {
		m := &transfers[i]
		if m.newShareID != m.shareID {
			landed[m.newShareID] = true
			took[m.shareID] += m.quantity
		} else if origin[m.shareID] == nil {
			origin[m.shareID] = m
		}
		cls := m.shareClassID
		price := m.price
		add(captableLedgerEntry{
			Date:           m.date,
			From:           who.holder(m.fromID, m.fromName),
			ID:             m.id,
			Instrument:     instrumentShares,
			Kind:           kindTransfer,
			Price:          price,
			Quantity:       m.quantity,
			Ref:            m.certificate,
			ShareClassID:   &cls,
			ShareClassName: className(&cls),
			To:             who.holder(m.toID, m.toName),
		}, 1, m.created)
	}

	// Certificates: live rows, then the ones that were cancelled.
	type lot struct {
		id, ref, holder, holderName string
		classID                     *string
		qty                         int64
		price                       *float64
		issued                      *string
		created                     int64
	}
	var lots []lot
	rows, err = tx.QueryContext(ctx, `
		SELECT id, certificate_id, stakeholder_id, share_class_id, quantity,
		       price_per_share, issue_date, created_at
		FROM share
		WHERE company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var l lot
		var cls string
		var price sql.NullFloat64
		var issued sql.NullString
		if err := rows.Scan(&l.id, &l.ref, &l.holder, &cls, &l.qty, &price, &issued, &l.created); err != nil {
			_ = rows.Close()
			return nil, err
		}
		l.classID, l.price, l.issued = &cls, nullFloatPtr(price), nullStrPtr(issued)
		lots = append(lots, l)
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}

	// Cancellations: the entry itself, and for a row that is gone the issuance it
	// had, rebuilt from what it held.
	rows, err = tx.QueryContext(ctx, `
		SELECT id, instrument, row_id, ref, stakeholder_id, holder_name, share_class_id,
		       quantity, price, amount, issue_date, cancel_date, row_created_at, created_at
		FROM cancellation
		WHERE company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, instrument, rowID, ref, holder, holderNm, cancelDate string
		var cls, issued sql.NullString
		var qty, rowCreated, created int64
		var price, amount sql.NullFloat64
		if err := rows.Scan(&id, &instrument, &rowID, &ref, &holder, &holderNm, &cls,
			&qty, &price, &amount, &issued, &cancelDate, &rowCreated, &created); err != nil {
			_ = rows.Close()
			return nil, err
		}
		classID := nullStrPtr(cls)
		add(captableLedgerEntry{
			Amount:         nullFloatPtr(amount),
			Date:           cancelDate,
			From:           who.holder(holder, holderNm),
			ID:             id,
			Instrument:     instrument,
			Kind:           kindCancellation,
			Price:          nullFloatPtr(price),
			Quantity:       qty,
			Ref:            ref,
			ShareClassID:   classID,
			ShareClassName: className(classID),
		}, 2, created)
		if instrument == instrumentShares {
			lots = append(lots, lot{id: rowID, ref: ref, holder: holder, holderName: holderNm, classID: classID,
				qty: qty, price: nullFloatPtr(price), issued: nullStrPtr(issued), created: rowCreated})
			continue
		}
		e := captableLedgerEntry{
			Amount:         nullFloatPtr(amount),
			Date:           dateOf(nullStrPtr(issued), rowCreated),
			ID:             rowID,
			Instrument:     instrument,
			Kind:           kindIssuance,
			Price:          nullFloatPtr(price),
			Quantity:       qty,
			Ref:            ref,
			ShareClassID:   classID,
			ShareClassName: className(classID),
			To:             who.holder(holder, holderNm),
		}
		add(e, 0, rowCreated)
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}

	for _, l := range lots {
		if landed[l.id] {
			continue
		}
		holder, holderNm := l.holder, l.holderName
		if m := origin[l.id]; m != nil {
			holder, holderNm = m.fromID, m.fromName
		}
		add(captableLedgerEntry{
			Date:           dateOf(l.issued, l.created),
			ID:             l.id,
			Instrument:     instrumentShares,
			Kind:           kindIssuance,
			Price:          l.price,
			Quantity:       l.qty + took[l.id],
			Ref:            l.ref,
			ShareClassID:   l.classID,
			ShareClassName: className(l.classID),
			To:             who.holder(holder, holderNm),
		}, 0, l.created)
	}

	// Grants, SAFEs, notes and investments that are still on the table.
	rows, err = tx.QueryContext(ctx, `
		SELECT o.id, o.grant_id, o.stakeholder_id, ep.share_class_id, o.quantity,
		       o.exercise_price, o.issue_date, o.created_at
		FROM option o
		LEFT JOIN equity_plan ep ON ep.id = o.equity_plan_id
		WHERE o.company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, ref, holder string
		var cls, issued sql.NullString
		var qty, created int64
		var price float64
		if err := rows.Scan(&id, &ref, &holder, &cls, &qty, &price, &issued, &created); err != nil {
			_ = rows.Close()
			return nil, err
		}
		classID := nullStrPtr(cls)
		add(captableLedgerEntry{
			Date:           dateOf(nullStrPtr(issued), created),
			ID:             id,
			Instrument:     instrumentOption,
			Kind:           kindIssuance,
			Price:          &price,
			Quantity:       qty,
			Ref:            ref,
			ShareClassID:   classID,
			ShareClassName: className(classID),
			To:             who.holder(holder, ""),
		}, 0, created)
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}

	for _, src := range []struct{ table, instrument string }{
		{"safe", instrumentSafe},
		{"convertible_note", instrumentNote},
	} {
		rows, err = tx.QueryContext(ctx, `
			SELECT id, public_id, stakeholder_id, capital, issue_date, created_at
			FROM `+src.table+`
			WHERE company_id = $1`, org)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, ref, holder string
			var issued sql.NullString
			var capital float64
			var created int64
			if err := rows.Scan(&id, &ref, &holder, &capital, &issued, &created); err != nil {
				_ = rows.Close()
				return nil, err
			}
			add(captableLedgerEntry{
				Amount:     &capital,
				Date:       dateOf(nullStrPtr(issued), created),
				ID:         id,
				Instrument: src.instrument,
				Kind:       kindIssuance,
				Ref:        ref,
				To:         who.holder(holder, ""),
			}, 0, created)
		}
		if err := closeRows(rows); err != nil {
			return nil, err
		}
	}

	rows, err = tx.QueryContext(ctx, `
		SELECT inv.id, inv.round_id, inv.stakeholder_id, inv.share_class_id, inv.amount,
		       inv.date, inv.created_at, r.price_per_share
		FROM investment inv
		LEFT JOIN round r ON r.id = inv.round_id
		WHERE inv.company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, roundID, holder string
		var cls, date sql.NullString
		var amount float64
		var created int64
		var price sql.NullFloat64
		if err := rows.Scan(&id, &roundID, &holder, &cls, &amount, &date, &created, &price); err != nil {
			_ = rows.Close()
			return nil, err
		}
		classID := nullStrPtr(cls)
		add(captableLedgerEntry{
			Amount:         &amount,
			Date:           dateOf(nullStrPtr(date), created),
			ID:             id,
			Instrument:     instrumentInvestment,
			Kind:           kindIssuance,
			Price:          nullFloatPtr(price),
			Ref:            roundID,
			ShareClassID:   classID,
			ShareClassName: className(classID),
			To:             who.holder(holder, ""),
		}, 0, created)
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.entry.Date != b.entry.Date {
			return a.entry.Date < b.entry.Date
		}
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		if a.created != b.created {
			return a.created < b.created
		}
		if a.entry.Instrument != b.entry.Instrument {
			return a.entry.Instrument < b.entry.Instrument
		}
		if a.entry.Ref != b.entry.Ref {
			return a.entry.Ref < b.entry.Ref
		}
		return a.entry.ID < b.entry.ID
	})
	entries := make([]captableLedgerEntry, len(out))
	for i, r := range out {
		entries[i] = r.entry
	}
	return jsonResponse(http.StatusOK, captableLedger{Data: entries})
}

// closeRows ends a result set and reports why it stopped.
func closeRows(rows *sql.Rows) error {
	err := rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	return err
}
