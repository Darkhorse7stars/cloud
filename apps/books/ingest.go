package books

// ingest.go — the ONE posting source: a per-org cursor over commerce's ledger
// entries, read by NAME over the internal plane (client.FinanceTxns). commerce's
// prepaid wallet is the source of truth for money moved; this projects each entry
// into a balanced double-entry voucher via a FIXED rule map (no AI, no
// heuristics) and posts it through the choke point. It is READ-ONLY against
// commerce — the plane exposes no mint to it — and that one list is the SOLE
// source, so the books can never double-count a move that is also visible in
// cloud_usage/finance.
//
// IDEMPOTENCY. Every voucher is keyed (commerce_txn, txn.ID), so re-running ingestion —
// on a schedule, after a crash, over an overlapping cursor window — posts each commerce
// transaction exactly once. The cursor is an OPTIMIZATION over that guarantee (it caps
// re-scan), never the correctness boundary.

import (
	"cmp"
	"context"
	"sort"
	"strings"

	"github.com/hanzoai/cloud/finance"
)

// commerceTxn is one ledger entry, projected to the fields the rule map reads.
// Amount is the signed magnitude in cents.
type commerceTxn struct {
	ID string `json:"id"`
	// Kind is the LEDGER'S own classification, parsed once at the boundary with
	// finance.ParseKind and never compared to a string literal here. This field
	// was a bare string matched against "deposit" and "withdraw" — spellings the
	// ledger has never written; it writes finance.deposit and finance.usage — so
	// every row classified as nothing and every posting was skipped. Nothing
	// failed. The strings just never met.
	Kind      finance.Kind `json:"kind"`
	Amount    int64        `json:"amount"`
	Currency  string       `json:"currency"`
	Tags      string       `json:"tags"`
	Notes     string       `json:"notes"`
	CreatedAt string       `json:"createdAt"`
}

// ref is the ledger row's own reference, the one field that ties an entry to the act it
// records. The commerce ledger carries NO order or invoice id of its own (a row is id,
// kind, ref, memo, amount, time), so this is the only real link there is.
func (t commerceTxn) ref() string { return strings.TrimSpace(t.Tags) }

// txnSource is the measurement client to commerce: per-org transactions, live or sandbox.
// Production is commerceReader (the S2S read); tests inject a fake. It is the ONLY client
// to the posting source — there is no second money reader.
type txnSource interface {
	transactions(ctx context.Context, org string, sandbox bool) ([]commerceTxn, error)
}

// kind is the ONE accounting event a commerce transaction maps to. classify is the single
// classifier both ruleFor (revenue posting) and cogsVoucher (cost accrual) read, so the
// type vocabulary lives in exactly one place.
type kind int

const (
	kindNone kind = iota
	kindDeposit
	kindGrant
	kindUsage
	kindPayment
)

// The ledger writes money in (a deposit) and two kinds of money out — metered usage
// and a plan's payment — so this maps those, and a kind it never wrote posts nothing
// rather than guessing a leg.
//
// There is no refund arm because there is no refund kind. A return of unspent
// funds is a NEGATIVE deposit in the ledger, and ruleFor already books a
// negative amount as the exact reversal of its event, which is the same two
// legs a refund has always posted. A third spelling for the same movement is
// how one event comes to be booked twice.
func classify(t commerceTxn) kind {
	switch t.Kind {
	case finance.KindDeposit:
		if isGrant(t) {
			return kindGrant
		}
		return kindDeposit
	case finance.KindUsage:
		return kindUsage
	case finance.KindPayment:
		return kindPayment
	}
	return kindNone
}

// ruleFor maps a commerce transaction to its double-entry voucher via the FIXED rule map:
//
//	deposit / topup (paid) →  Dr 1010 Square-clearing / Cr 2000 Customer Wallet
//	                          (cash arrives; the org's prepaid LIABILITY grows — NOT income)
//	deposit (grant:*)      →  Dr 5200 Promo credit     / Cr 2000 Customer Wallet
//	                          (FREE credit — no cash moved — is a promotional EXPENSE, not
//	                          a processor-cash asset; booking it to 1010 would invent money)
//	withdraw / usage       →  Dr 2000 Customer Wallet  / Cr 4000 AI usage revenue
//	                          (the revenue-RECOGNITION moment: consumed credit becomes revenue)
//	payment (a plan)       →  Dr 2000 Customer Wallet  / Cr 4100 Recurring subscription revenue
//	                          (a plan period paid from the wallet; no cost of goods is matched)
//
// A REFUND is not a fourth row here, because it is not a fourth kind. The ledger
// writes two — money in, money out — and a return of unspent funds is a NEGATIVE
// deposit, which the sign rule below books as the exact reversal of the top-up it
// undoes: the liability draws down against the same clearing account the cash
// arrived through, and no revenue is recognized. A third spelling for one
// movement is how one event comes to be booked twice.
//
// SIGN IS MEANING, not noise. A commerce amount is a signed cents figure: a POSITIVE amount
// is the event above; a NEGATIVE amount is its REVERSAL (a chargeback of a top-up, a
// de-recognition of usage, a clawed-back grant) and books the EXACT OPPOSITE legs — a
// negative deposit is Dr 2000 Customer Wallet / Cr 1010 Square-clearing, a negative usage
// is Dr 4000 Usage revenue / Cr 2000 Customer Wallet. Coercing the sign away with abs()
// would silently drop a real reversal and leave the wallet overstated, so the magnitude is
// booked on the flipped side instead. Only a ZERO amount (no accounting weight) and an
// unknown type are skipped.
func ruleFor(t commerceTxn) (Voucher, bool) {
	if t.Amount == 0 {
		return Voucher{}, false
	}
	k := classify(t)
	if k == kindNone {
		return Voucher{}, false
	}
	reverse := t.Amount < 0
	mag := abs64(t.Amount)
	v := Voucher{
		SourceKind:  "commerce_txn",
		SourceID:    t.ID,
		PostingAt:   t.CreatedAt,
		Ref:         t.ref(),
		Owner:       string(t.Kind),
		Description: cmp.Or(strings.TrimSpace(t.Notes), strings.TrimSpace(t.Tags), string(t.Kind)),
	}
	switch k {
	case kindDeposit:
		v.Legs = entry(reverse, SquareClearing, CustomerWallet, mag)
	case kindGrant:
		v.Legs = entry(reverse, PromoCredit, CustomerWallet, mag)
	case kindUsage:
		v.Legs = entry(reverse, CustomerWallet, UsageRevenue, mag)
	case kindPayment:
		v.Legs = entry(reverse, CustomerWallet, MRR, mag)
	}
	return v, true
}

// entry builds the two-leg body Dr `dr` / Cr `cr` for `amount` cents, swapping the two
// sides when `reverse` is set so a negative-amount transaction books the exact opposite of
// the event it reverses. This is the ONE place sign becomes debit/credit direction.
func entry(reverse bool, dr, cr string, amount int64) []Leg {
	if reverse {
		dr, cr = cr, dr
	}
	return []Leg{{Account: dr, Debit: amount}, {Account: cr, Credit: amount}}
}

// costSource is the measurement client for COST-OF-GOODS matching: given a recognized usage
// transaction it reports the matching cloud/GPU cost in cents and whether a REAL figure
// exists (ok). The production projection reads the ai-owned cloud_usage ledger — the same
// hanzo.cloud_usage cost_cents column the admin compute/o11y surfaces aggregate
// (apps/admin/compute.go, apps/admin/o11y.go) — per org, per usage window. Until that
// projection is wired the default noCost returns ok=false, so the LIVE path books
// revenue-only and never invents a cost number. Tests inject a fake with real figures.
type costSource interface {
	usageCost(ctx context.Context, org string, sandbox bool, t commerceTxn) (cents int64, ok bool)
}

// noCost is the default cost client: NO real figure, so nothing is accrued. Wiring the
// hanzo.cloud_usage cost_cents projection here (per-org, matched to the usage window) is
// the followup that makes COGS — and thus a real gross-margin P&L — book in production.
type noCost struct{}

func (noCost) usageCost(context.Context, string, bool, commerceTxn) (int64, bool) { return 0, false }

// cogsVoucher accrues the cloud/GPU cost of goods MATCHING a recognized usage revenue:
// Dr 5000 Cloud COGS / Cr 2300 Accrued infra payable, for the `cents` the cost client
// reports. It is a SEPARATE voucher (keyed cogs_accrual/txn, never commerce_txn) so revenue
// posting and cost accrual stay orthogonal and independently idempotent — commerce
// transactions remain the SOLE revenue source and are never double-counted. Only a usage
// recognition accrues COGS; a negative (de-recognition) reverses the accrual, keeping cost
// matched to revenue. A non-positive cost books nothing (the gate the client's ok already
// enforces, belt-and-braces so no zero-cost voucher is ever emitted).
func cogsVoucher(t commerceTxn, cents int64) (Voucher, bool) {
	if classify(t) != kindUsage || cents <= 0 {
		return Voucher{}, false
	}
	return Voucher{
		SourceKind:  "cogs_accrual",
		SourceID:    t.ID,
		PostingAt:   t.CreatedAt,
		Ref:         t.ref(),
		Owner:       string(t.Kind),
		Description: "cloud/GPU COGS accrual",
		Legs:        entry(t.Amount < 0, CloudCOGS, AccruedInfra, cents),
	}, true
}

// isGrant reports whether a credit is a FREE promotional grant rather than a paid top-up.
// Grants carry a grant:* DepositKind (grant:starter / referral / affiliate / admin /
// author) in the ledger row's tag, or arrive as a "grant" type. No cash moves, so the
// offsetting debit is a promotional expense, never processor cash.
func isGrant(t commerceTxn) bool {
	return strings.Contains(strings.ToLower(t.Tags), "grant:")
}

// ingestOrg advances one org's books (a single ledger — live OR sandbox) over commerce's
// transactions since the cursor. It posts each mapped voucher idempotently, then advances
// the cursor to the newest transaction time seen. src supplies the rows; st is the org's
// store for this ledger. Returns how many NEW vouchers were posted.
func ingestOrg(ctx context.Context, src txnSource, cost costSource, st *store, org string, sandbox bool) (int, error) {
	return ingestOrgWith(ctx, src, cost, st, org, sandbox, nil)
}

// ingestOrgWith is ingestOrg with a say for the one thing that never fails a delivery: a
// reference link that could not be written. warn (nil to ignore) is told, so the 409 the
// contribution read then answers has a readable cause in the log.
func ingestOrgWith(ctx context.Context, src txnSource, cost costSource, st *store, org string, sandbox bool, warn func(error)) (int, error) {
	txns, err := src.transactions(ctx, org, sandbox)
	if err != nil {
		return 0, err
	}
	cur, err := st.cursor(ctx)
	if err != nil {
		return 0, err
	}
	// Oldest-first so the cursor advances monotonically and postings read chronologically.
	sort.SliceStable(txns, func(i, j int) bool { return txns[i].CreatedAt < txns[j].CreatedAt })

	posted := 0
	// seen is every voucher this delivery maps, posted now or before: linked together at
	// the end, in one transaction, after posting and never as part of it.
	var seen []Voucher
	newCur := cur
	for _, t := range txns {
		// COGS accrual runs OUTSIDE the revenue cursor, over EVERY usage row in the window.
		// The accrual is keyed (cogs_accrual, txn.ID) and idempotency is its correctness
		// boundary — never the revenue cursor — so the cost pass does NOT skip on cur.LastAt.
		// This is what lets the cost client BACKFILL: when the cloud_usage cost projection is
		// wired AFTER the revenue cursor has already advanced past a usage txn, the next sync
		// re-scans that txn and books its matching COGS voucher (posting it exactly once).
		// Coupling this to the revenue cursor would strand every pre-wiring period as
		// revenue-only, overstating gross margin forever. Gated on the client's ok, so the live
		// noCost path still books nothing.
		if cost != nil {
			if cents, has := cost.usageCost(ctx, org, sandbox, t); has {
				if cv, ok := cogsVoucher(t, cents); ok {
					didCOGS, err := st.post(ctx, cv, RoundOffAllowance)
					if err != nil {
						return posted, err
					}
					if didCOGS {
						posted++
					}
					seen = append(seen, cv)
				}
			}
		}
		// Revenue posting: the cursor skip is an OPTIMIZATION (it caps re-scan); idempotency
		// (source_kind, source_id) is the correctness boundary. Reprocess the boundary
		// timestamp (>=) so an equal-timestamp row is never lost.
		v, ok := ruleFor(t)
		if !ok {
			continue
		}
		if cur.LastAt != "" && t.CreatedAt < cur.LastAt {
			// Past the cursor, so not posted again — but a voucher booked before
			// references were kept still gets its link, with the rest, below.
			seen = append(seen, v)
			continue
		}
		didPost, err := st.post(ctx, v, RoundOffAllowance)
		if err != nil {
			return posted, err
		}
		if didPost {
			posted++
		}
		seen = append(seen, v)
		if t.CreatedAt > newCur.LastAt {
			newCur = cursorState{LastAt: t.CreatedAt, LastID: t.ID}
		}
	}
	if newCur != cur {
		if err := st.setCursor(ctx, newCur); err != nil {
			return posted, err
		}
	}
	// Best effort by design: posting is done and stands. An unlinked voucher is reported
	// by the contribution read, and the next delivery links it.
	if err := st.linkVouchers(ctx, seen); err != nil && warn != nil {
		warn(err)
	}
	return posted, nil
}
