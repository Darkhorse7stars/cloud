package books

// refs.go — the reference a commerce voucher's source entry carried, and how it is kept.
//
// The ledger spells an act that undoes another in its own words, and a payment asked
// again after a refund as a new attempt (finance/draw.go, hold.go, reverse.go):
//
//	<ref>                    the act
//	<ref>#<n>                the n-th retry of it after a refund (a PAYMENT only)
//	refund:<ref>[#<n>]       its refund        return:<ref>[#<n>]   a hold given back
//	reverse:<entry id>       the reversal of a deposit, which names an ENTRY, not a ref
//
// parseRef reduces a raw ref to what a group is keyed by: a base ref (attempt suffix and
// refund/return spelling removed) or the entry id a reversal undoes.

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	"github.com/hanzoai/cloud/finance"
	"github.com/hanzoai/cloud/sdk/dialect"
)

var attemptSuffix = regexp.MustCompile(`#[0-9]+$`)

// refParts is a ref read in the ledger's own spelling.
type refParts struct {
	// Base is the group key of a plain, refund or return ref. Empty for a reversal.
	Base string
	// Target is the entry id a reversal undoes. Empty otherwise.
	Target string
	// Undo is true for a refund, return or reversal spelling.
	Undo bool
}

// parseRef reads a ref in the ledger's spelling. The #<n> attempt suffix is stripped only
// for a payment's ref: draw.go writes it for payments alone, and a usage ref "job#2" is its
// own act, not a retry of "job".
func parseRef(ref, owner string) refParts {
	strip := func(r string) string {
		if owner == string(finance.KindPayment) {
			return attemptSuffix.ReplaceAllString(r, "")
		}
		return r
	}
	if id, ok := strings.CutPrefix(ref, "reverse:"); ok && id != "" {
		return refParts{Target: id, Undo: true}
	}
	for _, p := range []string{"refund:", "return:"} {
		if rest, ok := strings.CutPrefix(ref, p); ok && rest != "" {
			return refParts{Base: strip(rest), Undo: true}
		}
	}
	return refParts{Base: strip(ref)}
}

// linkable reports whether a voucher belongs to the commerce ledger, the only source
// whose vouchers carry a reference.
func linkable(v Voucher) bool {
	return v.SourceKind == "commerce_txn" || v.SourceKind == "cogs_accrual"
}

// linkVouchers records the reference of every commerce voucher given, in ONE transaction,
// skipping the ones already recorded. It runs AFTER the vouchers are posted and never
// takes part in posting: a failure here leaves a voucher unlinked, which the contribution
// read reports as incomplete and the next delivery repairs; it never fails or undoes a
// posting. A ref the store would refuse (not valid text) is recorded as no ref at all,
// so the voucher is placed (it can match nothing) rather than left unlinked forever.
func (s *store) linkVouchers(ctx context.Context, vs []Voucher) error {
	todo := make([]Voucher, 0, len(vs))
	for _, v := range vs {
		if linkable(v) {
			todo = append(todo, v)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	have := map[[2]string]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT source_kind, source_id FROM voucher_ref`)
	if err != nil {
		return fmt.Errorf("books link refs: %w", err)
	}
	for rows.Next() {
		var k, id string
		if err := rows.Scan(&k, &id); err != nil {
			_ = rows.Close()
			return err
		}
		have[[2]string{k, id}] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var missing []Voucher
	for _, v := range todo {
		if !have[[2]string{v.SourceKind, v.SourceID}] {
			missing = append(missing, v)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, v := range missing {
		if err := insertRef(ctx, tx, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func insertRef(ctx context.Context, tx *sql.Tx, v Voucher) error {
	ref := strings.TrimSpace(v.Ref)
	if dialect.Text(ref, v.Owner) != nil {
		ref = ""
	}
	p := parseRef(ref, v.Owner)
	// The row exists only for a voucher that is posted; ON CONFLICT keeps it idempotent.
	_, err := tx.ExecContext(ctx,
		`INSERT INTO voucher_ref (source_kind, source_id, ref, base, target_id, owner)
		 SELECT CAST($1 AS TEXT), CAST($2 AS TEXT), CAST($3 AS TEXT), CAST($4 AS TEXT), CAST($5 AS TEXT), CAST($6 AS TEXT)
		 WHERE EXISTS (SELECT 1 FROM voucher WHERE source_kind = $1 AND source_id = $2)
		 ON CONFLICT(source_kind, source_id) DO NOTHING`,
		v.SourceKind, v.SourceID, ref, p.Base, p.Target, v.Owner)
	if err != nil {
		return fmt.Errorf("books link ref: %w", err)
	}
	return nil
}
