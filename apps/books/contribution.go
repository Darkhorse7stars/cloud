package books

// contribution.go — the per-reference CONTRIBUTION read: what one act (an order, a
// charge, a usage call) earned and cost, computed from the vouchers the ONE ledger
// already holds. It posts nothing and keeps no second ledger; every figure is a sum of
// GL legs and names the vouchers it summed, so each can be traced back to its source.
//
// THE REFERENCE. The commerce ledger carries no order or invoice id: a row is id, kind,
// ref, memo, amount, time. Its Ref is the one field that ties a row to the act it
// records, so that is the reference (ingest.go keeps it beside each voucher). The acts
// that undo one spell it in the ledger's own words — "reverse:<entry id>" (finance
// reverse.go), "refund:<ref>" (draw.go) and "return:<ref>" (hold.go) — and the read
// closes over exactly those, so a paid-then-refunded order is ONE reference with both
// of its entries, and a cost accrued for any of its entries (cogs_accrual, keyed by the
// entry id) rides with it. Nothing else is inferred.
//
// THE COMPONENTS, each a signed sum of integer cents over the matched vouchers' legs:
//
//	revenue     income accounts, vouchers whose income net is credit (recognized)
//	refunds     income accounts, vouchers whose income net is debit (de-recognized), as a
//	            positive magnitude
//	cogs        5000 Cloud COGS, net of any reversal of the accrual
//	otherCosts  every other expense account actually posted under the reference
//	            (promotional credit today; 5100 fees when something posts it)
//
//	contribution = revenue − refunds − cogs − otherCosts, exactly.
//
// Shipping, payment fees, supplier COGS and ad spend are NOT here: the commerce ledger
// row has no field for them, so nothing posts them and nothing is invented.
//
// ATTRIBUTION. No consented attribution input exists in this repository (affiliate
// referral is a payout rule, not marketing attribution of an order), so the result
// states confidence "unknown" and never a channel.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/hanzoai/cloud/finance"
	"github.com/hanzoai/cloud/sdk/dialect"
)

// errNoReference is a reference this org's books hold no voucher for. It is also what
// another org's reference reads as: an org's books are its own store (a schema on
// hanzo-sql, a file under embedded SQLite), so a read can only reach its caller's.
var errNoReference = errors.New("books: no voucher carries that reference")

// incompleteError is the refusal to answer over a ledger the read cannot see all of:
// Unlinked commerce vouchers (entries or their cost accruals) carry no reference (they were posted before references were
// kept, and commerce's newest page no longer reaches them), so any of them could belong
// to the group and a figure over the rest could be wrong.
type incompleteError struct {
	Unlinked int64
	Oldest   string
}

func (e *incompleteError) Error() string {
	return fmt.Sprintf("books: %d commerce vouchers carry no reference, so the group cannot be known complete", e.Unlinked)
}

// ambiguousError is the refusal to add together acts that merely share a ref: the ledger
// keys a ref by (kind, wallet), so one ref can name a usage row and a payment row, or two
// wallets' rows of one kind.
type ambiguousError struct {
	Owners []map[string]any
}

func (e *ambiguousError) Error() string { return "books: the reference names more than one act" }

// errTooLarge is a group the closure could not finish within its bound.
var errTooLarge = errors.New("books: the reference group is too large to read")

// VoucherRef names one voucher a figure was summed from: its id in this ledger and the
// (sourceKind, sourceId) it was booked under, which is how it traces to the source.
type VoucherRef struct {
	// ID is the voucher's id in this org's ledger.
	ID int64 `json:"id"`
	// SourceKind is what booked it: commerce_txn, or cogs_accrual for matched cost.
	SourceKind string `json:"sourceKind"`
	// SourceID is the source event's id within that kind.
	SourceID string `json:"sourceId"`
}

// Component is one line of a contribution: a sum in whole cents and the vouchers it
// is the sum of. A component with no voucher is zero and says so with an empty list.
type Component struct {
	// Cents is the component in whole cents, in its natural sign.
	Cents int64 `json:"cents"`
	// Vouchers are the vouchers whose legs make up Cents.
	Vouchers []VoucherRef `json:"vouchers"`
}

// Attribution states how well the contribution can be tied to a marketing source.
type Attribution struct {
	// Confidence is "unknown" unless a consented attribution input exists. None does
	// today, so it is always "unknown"; no channel or source is ever guessed.
	Confidence string `json:"confidence"`
}

// Contribution is what one reference earned and cost, traced to its vouchers.
type Contribution struct {
	// Ref is the reference read, with any refund/return/reverse spelling removed.
	Ref string `json:"ref"`
	// Revenue is income recognized under the reference.
	Revenue Component `json:"revenue"`
	// Refunds is income de-recognized under it, as a positive magnitude.
	Refunds Component `json:"refunds"`
	// COGS is the matched cloud/GPU cost, net of reversals.
	COGS Component `json:"cogs"`
	// OtherCosts is every other expense actually posted under the reference.
	OtherCosts Component `json:"otherCosts"`
	// ContributionCents is revenue − refunds − cogs − otherCosts, in whole cents.
	ContributionCents int64 `json:"contributionCents"`
	// Attribution is the marketing attribution of the reference; see Attribution.
	Attribution Attribution `json:"attribution"`
	// Vouchers is every voucher carrying the reference, ascending, including those
	// (a wallet top-up) that move no income or cost.
	Vouchers []VoucherRef `json:"vouchers"`
}

// maxRounds bounds the closure. A group is an act, its attempts, their undos and their
// cost accruals, which settles in a few rounds; a group still growing past the bound is
// refused rather than read short. inChunk bounds the values bound into one IN list, well
// under every engine's parameter limit. Both are variables so a test can state them.
var (
	maxRounds = 16
	inChunk   = 500
)

// contributionOf reads the contribution of ref from st, the caller's own org's books.
func contributionOf(ctx context.Context, st *store, ref string) (Contribution, error) {
	ref = strings.TrimSpace(ref)
	if err := dialect.Text(ref); err != nil {
		return Contribution{}, fmt.Errorf("books contribution: %w", err)
	}
	// A read that cannot see the whole ledger's references gives no figure at all.
	if inc, err := st.unlinked(ctx); err != nil {
		return Contribution{}, err
	} else if inc != nil {
		return Contribution{}, inc
	}
	// The asker does not say which kind it means, so a ref with an attempt suffix is read
	// both ways: as written (a usage ref "job#2") and with the suffix off (a payment's
	// retry). A group that then spans kinds is refused as ambiguous, never summed.
	p := parseRef(ref, "")
	pay := parseRef(ref, string(finance.KindPayment))
	if p.Base == "" && p.Target == "" {
		return Contribution{}, errNoReference
	}
	// An entry id is never a reference: only a reversal names one, and only by its own
	// spelling. A plain ref is matched as a ref, never as an id.
	ids, bases := map[string]bool{}, map[string]bool{}
	if p.Target != "" {
		ids[p.Target] = true
	} else {
		bases[p.Base] = true
	}
	// The suffix-stripped reading is a payment's retry and nothing else: it admits payment
	// entries only, so usage "job" is never pulled in by asking for usage "job#2".
	payBases := map[string]bool{}
	if pay.Base != "" && pay.Base != p.Base {
		payBases[pay.Base] = true
	}
	found := map[int64]matched{}
	settled := false
	for round := 0; round < maxRounds && !settled; round++ {
		before := len(ids) + len(bases)
		rows, err := st.matchVouchers(ctx, ids, bases, payBases)
		if err != nil {
			return Contribution{}, err
		}
		for _, r := range rows {
			found[r.v.ID] = r
			if r.v.SourceKind == "commerce_txn" {
				ids[r.v.SourceID] = true
			}
			if r.base != "" {
				bases[r.base] = true
			}
			if r.target != "" {
				ids[r.target] = true
			}
		}
		settled = len(ids)+len(bases) == before
	}
	if !settled {
		return Contribution{}, errTooLarge
	}
	if len(found) == 0 {
		return Contribution{}, errNoReference
	}
	if amb := ambiguity(found); amb != nil {
		return Contribution{}, amb
	}
	vids := make([]int64, 0, len(found))
	for id := range found {
		vids = append(vids, id)
	}
	sort.Slice(vids, func(i, j int) bool { return vids[i] < vids[j] })
	legs, err := st.legsOf(ctx, vids)
	if err != nil {
		return Contribution{}, err
	}

	base := p.Base
	if base == "" {
		base = ref
	}
	c := Contribution{Ref: base, Attribution: Attribution{Confidence: "unknown"}}
	c.Revenue.Vouchers, c.Refunds.Vouchers = []VoucherRef{}, []VoucherRef{}
	c.COGS.Vouchers, c.OtherCosts.Vouchers = []VoucherRef{}, []VoucherRef{}
	c.Vouchers = make([]VoucherRef, 0, len(vids))
	for _, id := range vids {
		v := found[id].v
		c.Vouchers = append(c.Vouchers, v)
		var income, cogs, other int64
		for _, l := range legs[id] {
			switch accountByNumber[l.Account].Type {
			case Income:
				income += l.Credit - l.Debit
			case Expense:
				if l.Account == CloudCOGS {
					cogs += l.Debit - l.Credit
				} else {
					other += l.Debit - l.Credit
				}
			}
		}
		switch {
		case income > 0:
			c.Revenue.Cents += income
			c.Revenue.Vouchers = append(c.Revenue.Vouchers, v)
		case income < 0:
			c.Refunds.Cents += -income
			c.Refunds.Vouchers = append(c.Refunds.Vouchers, v)
		}
		if cogs != 0 {
			c.COGS.Cents += cogs
			c.COGS.Vouchers = append(c.COGS.Vouchers, v)
		}
		if other != 0 {
			c.OtherCosts.Cents += other
			c.OtherCosts.Vouchers = append(c.OtherCosts.Vouchers, v)
		}
	}
	c.ContributionCents = c.Revenue.Cents - c.Refunds.Cents - c.COGS.Cents - c.OtherCosts.Cents
	return c, nil
}

// ambiguity finds the acts in a group that merely share a ref. The origins are the
// commerce entries that are not an undo or a cost accrual; one reference has ONE kind,
// and within a kind each exact ref (attempts differ by suffix) is one entry. Anything
// else is two acts, which are listed by kind and never added together.
func ambiguity(found map[int64]matched) *ambiguousError {
	byOwner := map[string][]string{}
	byKey := map[[2]string]int{}
	for _, m := range found {
		if m.v.SourceKind != "commerce_txn" || m.undo {
			continue
		}
		byOwner[m.owner] = append(byOwner[m.owner], m.v.SourceID)
		byKey[[2]string{m.owner, m.ref}]++
	}
	dup := false
	for _, n := range byKey {
		dup = dup || n > 1
	}
	if len(byOwner) <= 1 && !dup {
		return nil
	}
	owners := make([]string, 0, len(byOwner))
	for o := range byOwner {
		owners = append(owners, o)
	}
	sort.Strings(owners)
	out := &ambiguousError{}
	for _, o := range owners {
		ids := byOwner[o]
		sort.Strings(ids)
		out.Owners = append(out.Owners, map[string]any{"kind": o, "entries": ids})
	}
	return out
}

type matched struct {
	v      VoucherRef
	ref    string
	base   string
	target string
	owner  string
	undo   bool
}

// chunks splits vals into slices of at most inChunk.
func chunks(vals []string) [][]string {
	var out [][]string
	for len(vals) > 0 {
		n := min(inChunk, len(vals))
		out = append(out, vals[:n])
		vals = vals[n:]
	}
	return out
}

// matchVouchers returns the vouchers that belong to a group so far: those booked for one
// of its entry ids (the entry, or the cost accrued for it), those whose reference has one
// of its bases, and those that are the reversal of one of its entries.
func (s *store) matchVouchers(ctx context.Context, ids, bases, payBases map[string]bool) ([]matched, error) {
	const sel = `SELECT v.id, v.source_kind, v.source_id, r.ref, r.base, r.target_id, r.owner FROM voucher v
		 JOIN voucher_ref r ON r.source_kind = v.source_kind AND r.source_id = v.source_id WHERE `
	seen := map[int64]bool{}
	var out []matched
	run := func(where string, vals []string) error {
		for _, ch := range chunks(vals) {
			var args dialect.Args
			rows, err := s.db.QueryContext(ctx, sel+strings.Replace(where, "?", marks(&args, ch), 1), args.Values()...)
			if err != nil {
				return fmt.Errorf("books contribution: %w", err)
			}
			for rows.Next() {
				var m matched
				if err := rows.Scan(&m.v.ID, &m.v.SourceKind, &m.v.SourceID, &m.ref, &m.base, &m.target, &m.owner); err != nil {
					_ = rows.Close()
					return err
				}
				m.undo = parseRef(m.ref, m.owner).Undo
				if !seen[m.v.ID] {
					seen[m.v.ID] = true
					out = append(out, m)
				}
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run("v.source_kind IN ('commerce_txn','cogs_accrual') AND v.source_id IN (?)", keys(ids)); err != nil {
		return nil, err
	}
	if err := run("r.base IN (?)", keys(bases)); err != nil {
		return nil, err
	}
	if err := run("r.owner = '"+string(finance.KindPayment)+"' AND r.base IN (?)", keys(payBases)); err != nil {
		return nil, err
	}
	if err := run("r.target_id IN (?)", keys(ids)); err != nil {
		return nil, err
	}
	return out, nil
}

// unlinked reports the commerce vouchers (entries AND their cost accruals: the read joins
// both) with no reference row, or nil when there are none.
func (s *store) unlinked(ctx context.Context) (*incompleteError, error) {
	var n int64
	var oldest sql.NullString
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), MIN(v.posting_at) FROM voucher v
		 LEFT JOIN voucher_ref r ON r.source_kind = v.source_kind AND r.source_id = v.source_id
		 WHERE v.source_kind IN ('commerce_txn','cogs_accrual') AND r.source_id IS NULL`).Scan(&n, &oldest); err != nil {
		return nil, fmt.Errorf("books contribution: %w", err)
	}
	if n == 0 {
		return nil, nil
	}
	return &incompleteError{Unlinked: n, Oldest: oldest.String}, nil
}

// legsOf reads the GL legs of the given vouchers, by voucher id.
func (s *store) legsOf(ctx context.Context, vids []int64) (map[int64][]Leg, error) {
	out := map[int64][]Leg{}
	for len(vids) > 0 {
		n := min(inChunk, len(vids))
		var args dialect.Args
		ph := make([]string, n)
		for i, id := range vids[:n] {
			ph[i] = args.Mark(id)
		}
		vids = vids[n:]
		rows, err := s.db.QueryContext(ctx,
			`SELECT voucher_id, account, debit, credit FROM gl_entry WHERE voucher_id IN (`+strings.Join(ph, ",")+`)`,
			args.Values()...)
		if err != nil {
			return nil, fmt.Errorf("books contribution legs: %w", err)
		}
		for rows.Next() {
			var id int64
			var l Leg
			if err := rows.Scan(&id, &l.Account, &l.Debit, &l.Credit); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[id] = append(out[id], l)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// marks binds each value as the next parameter and returns the comma-joined placeholders.
func marks(args *dialect.Args, vals []string) string {
	ph := make([]string, len(vals))
	for i, v := range vals {
		ph[i] = args.Mark(v)
	}
	return strings.Join(ph, ",")
}
