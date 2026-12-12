package billing

// ledger.go serves GET /v1/billing/ledger — the org's own postings, signed, over
// the window ?range= names.
//
// It is the widest projection of the one ledger this package reads: a DEPOSIT
// credits the wallet and every other posting debits it, so the deposit half is
// what a credits page shows and the debit half is what a usage page rolls up.
// One read, one vocabulary, so no two readings of a customer's money can
// contradict each other.
//
// WHY IT LIVES IN THE BILLING PACKAGE. It does not add a billing system; it
// projects the one that already exists. The wallet — prepaid balance, the
// deposit/withdraw ledger, the saved cards — is commerce's store, and this
// package already owns the per-org subject pinning that keeps a read inside the
// caller's own org (the whole tenant-isolation argument in billing.go).
//
// It answered at /v1/finance/ledger beside five siblings, and the siblings are
// gone rather than moved. /v1/finance was a second spelling of one capability:
// balance and usage were this package's own reads under another name, and
// credits, invoices and payment-methods were addresses commerce already serves
// under /v1/billing. HIP-0139 §7 closes a shared address by fold, never by
// alias, so a fold onto an address somebody already answers is a deletion — the
// compose refuses one METHOD+path declared twice, and it is right to.
//
// TENANT ISOLATION. Identical to the /v1/billing/* reads: the org is the
// VALIDATED IAM owner (principal.OrgFrom, parked by the composer's
// cloud.Bridge), never a client-supplied subject or org, so a caller reads ONLY
// its own org's wallet and can never widen scope.
//
// SHAPE. It is a TYPED op where the rest of /v1/billing/* stays raw, and that is
// the difference worth knowing: the raw routes serve commerce's own bytes, body
// and status; this one owns its shape and can therefore declare it, so the
// document, the MCP tool, the CLI command and the SDK method all follow from one
// declaration.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	commercepeer "hanzo.ai/cloud/client/commerce"
	"hanzo.ai/cloud/finance"
	"hanzo.ai/cloud/money"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// mountLedger registers the ledger read as a typed op. Called from routes, so it
// ships with the rest of the customer money surface.
func mountLedger(app cloud.Router, o ops) {
	g := app.Group("/v1/billing")
	g.Get("/ledger", o.ledger,
		zip.WithResponseHeader("Cache-Control")) // per-org double-entry postings over ?range=
}

// ── the contract (typed, USD cents, matching @hanzo/finance-ui types.ts) ──

// noStore is the Cache-Control every per-tenant money answer declares: the
// number is a live wallet read, so neither the browser nor an intermediary may
// replay it. Each finance Out states it via zip.HeaderCoder and each
// registration declares it via zip.WithResponseHeader, so the directive is part
// of the published contract — visible to the document, the SDKs and the tool
// schema — rather than a slot some handler writes on the way out.
func noStore() map[string]string { return map[string]string{"Cache-Control": "no-store"} }

// financeLedgerEntry is one posting of GET /v1/billing/ledger?range= — a signed move
// on the org's wallet (deposit positive, withdraw negative).
type financeLedgerEntry struct {
	ID           string `json:"id"`
	Date         string `json:"date,omitempty"`
	Account      string `json:"account,omitempty"`
	Description  string `json:"description,omitempty"`
	Cents        int64  `json:"cents"`
	Currency     string `json:"currency"`
	BalanceCents *int64 `json:"balanceCents,omitempty"`
	// AmountUsd is the signed posting amount exact to 18 decimal places (from
	// the ledger's atto-USD value, never rounded to cents or 0 for sub-cent
	// usage calls), so summing AmountUsd across all postings reconciles to the
	// exact wallet balance with zero hidden drift.
	AmountUsd string `json:"amountUsd,omitempty"`
}

// postings is the GET /v1/billing/ledger answer — a bare array on the body.
type postings []financeLedgerEntry

func (postings) ResponseHeaders() map[string]string { return noStore() }

// window narrows a finance read to its span.
type window struct {
	// Range is the window: 24h, 7d, 30d or 90d. Anything else — including
	// absent — is 30d, so a typo silently widens the window to a month rather
	// than failing.
	Range string `json:"range"`
}

// ── commerce wire shapes (only the fields we project) ──

// commerceBalance is commerce GET /v1/billing/balance ({balance,holds,available} cents).
//
// Account names WHICH wallet the cents belong to — the billing subject this binary
// resolved with the one rule (account.Payer), the same subject the ai spend gate debits
// and a top-up credits. It is cloud-resolved, never decoded from upstream (commerce does
// not send it), so it is empty on the split-deploy proxy path and omitted from the JSON
// there rather than rendered as a blank account.
//
// It exists because "which account am I funding?" had no answer a client could trust: a
// browser could only guess by decoding its own token, and a guess that disagrees with the
// server is exactly how money lands in an account the gate never reads. Echoing the
// resolved subject lets a checkout SHOW the payer before the customer pays, from the same
// resolution that will actually be credited.
type commerceBalance struct {
	// Balance is the wallet's settled balance in whole USD cents, floored.
	Balance int64 `json:"balance"`
	// Holds is the reserved amount in whole USD cents (0 on the co-resident ledger,
	// where in-flight reservations live in the AI gate pod).
	Holds int64 `json:"holds"`
	// Available is the spendable balance in whole USD cents (Cash + Line + Credit).
	Available int64 `json:"available"`
	// Account echoes the server-resolved billing subject within the org's ledger.
	Account string `json:"account,omitempty"`
	// Cash is whole USD cents the customer paid via card or wire.
	Cash int64 `json:"cash"`
	// Credit is whole USD cents Hanzo minted (signup, promotional, and admin grants).
	Credit int64 `json:"credit"`
	// Prepaid is Cash plus Line in whole USD cents — what pays for third-party model makers.
	Prepaid int64 `json:"prepaid"`
	// CreditLimit is the org's postpaid credit line in whole USD cents, absent when none is configured.
	CreditLimit *int64 `json:"creditLimit,omitempty"`
	// Due is whole USD cents owed against the credit line, rounded up, absent when no line is configured.
	Due *int64 `json:"due,omitempty"`
	// Line is whole USD cents remaining to draw on the credit line, absent when no line is configured.
	Line *int64 `json:"line,omitempty"`
	// BalanceUsd is the wallet's exact spendable balance in decimal USD (unrounded, 18-dp).
	BalanceUsd string `json:"balanceUsd,omitempty"`
	// CashUsd is exact paid cash in decimal USD (unrounded, 18-dp).
	CashUsd string `json:"cashUsd,omitempty"`
	// CreditUsd is exact granted credit in decimal USD (unrounded, 18-dp).
	CreditUsd string `json:"creditUsd,omitempty"`
	// PrepaidUsd is exact prepaid (Cash + Line) in decimal USD (unrounded, 18-dp).
	PrepaidUsd string `json:"prepaidUsd,omitempty"`
}

func (commerceBalance) ResponseHeaders() map[string]string { return noStore() }

// commerceTxn is one ledger row as the three projections below read it. Amount is the
// magnitude in cents. This ONE row shape backs credits, usage, and ledger — a single
// read projected three ways, never a second meter.
//
// Kind is the ONE vocabulary (apps/finance owns it), never a string this file spells
// for itself. Two wires deliver these rows — the internal plane, carrying the ledger's
// own kinds, and commerce's S2S HTTP, carrying its own `deposit`/`withdraw` — and each
// is translated into finance.Kind at ITS OWN boundary, so the projections classify on
// one typed value and can never be handed a spelling they silently skip. They were:
// the reader matched commerce's words against the ledger's kinds, so on the peer path
// credits rendered empty, usage totalled 0, and a customer's own grant signed negative.
type commerceTxn struct {
	// Type is commerce's raw HTTP wire word, decoded on the S2S path only. It is
	// translated into Kind by commerceKind and never classified on directly.
	Type      string       `json:"type"`
	Kind      finance.Kind `json:"-"`
	ID        string       `json:"id"`
	Amount    int64        `json:"amount"`
	Exact     money.Amount `json:"-"`
	Currency  string       `json:"currency"`
	Tags      string       `json:"tags"`
	Notes     string       `json:"notes"`
	CreatedAt string       `json:"createdAt"`
}

// commerceKind translates commerce's OWN HTTP wire vocabulary into the ledger's. It is
// the one place those two words appear, because they belong to an upstream this fleet
// does not own; every reader downstream of it sees finance.Kind and nothing else.
func commerceKind(wire string) finance.Kind {
	switch strings.ToLower(strings.TrimSpace(wire)) {
	case "deposit":
		return finance.KindDeposit
	case "withdraw":
		return finance.KindUsage
	default:
		return finance.KindUnknown
	}
}

// kindLabel is the plain word a customer reads for a posting that carries neither
// notes nor tags. Rendering, not classification — which is why it lives here and not
// beside the kinds.
func kindLabel(k finance.Kind) string {
	switch k {
	case finance.KindDeposit:
		return "Credit"
	case finance.KindPayment:
		return "Plan"
	case finance.KindHold:
		return "Held for a payment"
	}
	return "Usage"
}

// ── the ops ──

// ledger answers the org's own postings inside `range=`, each as a signed
// entry: a DEPOSIT CREDITS the wallet (positive, account `credits:<org>`), a
// HOLD sets money aside for a payment agreed and not yet made (negative, account
// `held:<org>`) and its return gives it back (positive), and every other posting
// DEBITS it (negative, account `usage:<org>`), described by its notes or its
// tags. The sign is the posting's own meaning, read through ONE
// vocabulary shared with the ledger that wrote it — a reader with its own
// spelling for `deposit` rendered a customer's grant as a charge.
//
// This is the closest projection of the truth. The org's double-entry postings
// are the source of record — balanced, only ever appended, one file per org —
// and this lane is that list, wider than either half of it: the deposits are the
// grants /v1/billing/credits lists and the debits are the spend /v1/billing/usage
// rolls up. It answers 503 where this deployment runs no ledger, rather than
// reporting an empty wallet.
//
// A row whose timestamp will not parse is KEPT rather than dropped — a malformed
// date must show up in a money list, not vanish from it. `balanceCents` is
// omitted: these are MOVEMENTS, and the standing balance is /v1/billing/balance.
//
// Cents are ROUNDED from the ledger's exact 18-decimal USD. Scoped to the
// caller's own org, where the org's ledger file is the tenant boundary; 401
// without a validated principal.
//
// Example: {"range": "30d"}
func (o ops) ledger(ctx context.Context, in *window) (*postings, error) {
	org, subject, err := payer(ctx)
	if err != nil {
		return nil, err
	}
	// The ledger is read over the plane from the process that holds it
	// (financeTxns); the HTTP proxy's address is not asked. That gate answered 501
	// in every process but commerce's, which is every process the ledger is read
	// from now that each app is its own.
	txns, err := financeTxns(o.s, ctx, org, subject)
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().UTC().Add(-rangeWindow(in.Range))
	rows := make(postings, 0, len(txns))
	for _, t := range txns {
		if ts, perr := parseFinanceTime(t.CreatedAt); perr == nil && ts.Before(cutoff) {
			continue
		}
		// A source entry moves money between the wallet's credit and its cash and
		// leaves the balance where it was: nothing entered or left the wallet.
		if t.Kind == finance.KindSource {
			continue
		}
		// A deposit carries its own sign — a reversal is a negative deposit and reads
		// as money out — and so does a hold, the other way round: money set aside
		// leaves the wallet, and a hold given up is a negative hold that returns it.
		// Every other posting debits the wallet.
		cents := -abs64(t.Amount)
		exact := absAmount(t.Exact).Neg()
		account := "usage:" + org
		switch t.Kind {
		case finance.KindDeposit:
			account, cents, exact = "credits:"+org, t.Amount, t.Exact
		case finance.KindHold:
			account, cents, exact = "held:"+org, -t.Amount, t.Exact.Neg()
		}
		entry := financeLedgerEntry{
			ID:          cmp.Or(t.ID, "entry"),
			Date:        t.CreatedAt,
			Account:     account,
			Description: cmp.Or(strings.TrimSpace(t.Notes), strings.TrimSpace(t.Tags), kindLabel(t.Kind)),
			Cents:       cents,
			Currency:    cmp.Or(strings.ToLower(t.Currency), "usd"),
		}
		if !exact.IsZero() {
			entry.AmountUsd = exact.String()
		}
		rows = append(rows, entry)
	}
	return &rows, nil
}

// ── finance helpers ──

// THE LEDGER ANSWERS FOR THE SUBJECT THE BALANCE ANSWERS FOR. org names the books
// and subject names the wallet inside them — the pair balance.go resolves through
// principal.Subject, handed on unchanged — so a customer's movements and their
// spendable total describe one account. Where the payer IS the org the subject
// resolves to the org and the answer is the pool's; where the payer is a person
// it is that person's. The org rides the caller (cloud.For) and the subject rides
// the argument: an org in the payload would let a caller name another tenant's
// books, while a subject can only address a wallet inside its own.
// financeTxns reads the org's commerce ledger ONCE (the single transactions read the
// credits/usage/ledger projections share). Tolerates the wrapped {transactions:[…]}
// shape and a bare array.
func financeTxns(s *cloud.Service[state], ctx context.Context, org, subject string) ([]commerceTxn, error) {
	// The ledger's own entries, from the process that holds them. Credits, usage and
	// the ledger page are three projections of this one list, and all three answered
	// 501 from a process without the ledger — which is every process but commerce.
	peer, served, err := peerTxns(ctx, org, subject)
	if err != nil {
		s.Log.Warn("finance transactions read failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusBadGateway, "billing upstream unreachable")
	}
	if served {
		return peer, nil
	}
	// NOT served means ErrNoPeer, and ErrNoPeer means this deployment runs no
	// commerce at all (peerTxns returns served=true for every other failure). The
	// HTTP fallback that used to sit here could not answer that case: it dialled
	// CLOUD_COMMERCE_HTTP_URL, which production points at commerce.hanzo.svc:8001,
	// and that Service selects `app.kubernetes.io/name: cloud` on targetPort 8000 —
	// this pod's own public edge. So the call left the process, came back through
	// the edge, and re-entered the binary that had already said it has no
	// ledger. That re-entry is what the transport's maxDepth counter exists to
	// survive, and what killed the billing gate once.
	//
	// A ledger this fleet does not run is an outage, not an empty list.
	return nil, zip.Errorf(http.StatusServiceUnavailable, "billing ledger is not available on this deployment")
}

// rangeWindow maps a finance range token to a duration; an absent/unknown range
// defaults to 30 days.
func rangeWindow(r string) time.Duration {
	switch strings.TrimSpace(r) {
	case "24h":
		return 24 * time.Hour
	case "7d":
		return 7 * 24 * time.Hour
	case "90d":
		return 90 * 24 * time.Hour
	default: // "30d" and anything unrecognized
		return 30 * 24 * time.Hour
	}
}

// parseFinanceTime parses a commerce RFC3339 timestamp (with or without sub-seconds).
func parseFinanceTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339Nano, s)
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func absAmount(a money.Amount) money.Amount {
	if a.IsNeg() {
		return a.Neg()
	}
	return a
}

// peerTxns reads the ledger over the internal plane. ok=false means this deployment
// runs no commerce, and the caller falls back to the configured commerce URL — the
// split deploy, which is a real shape and not a failure. A non-nil err is a REAL read
// failure: the peer is here and it did not answer, which is an outage and must reach
// the customer as one rather than as somebody else's ledger.
//
// Only the ROUTER may state absence (cloud.ErrNoPeer); it owns the manifest. Absence
// inferred from a failed call is how a dead peer became a phantom split deploy.
//
// The amount arrives as its exact 18-decimal integer and is flattened to cents HERE,
// at the boundary where commerceTxn is already a cents-shaped view. The wire keeps
// the precision so the day that view stops being cents-shaped, nothing upstream has
// to be re-plumbed to find it.
func peerTxns(ctx context.Context, org, subject string) ([]commerceTxn, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, txnsPeerTimeout)
	defer cancel()
	// The generated peer client, not three loose strings: it is this call with the
	// app name, the op name and the In/Out pair already fixed to each other, so
	// the compiler checks what only a running fleet could check here.
	reply, err := commercepeer.FinanceTxns(cloud.For(ctx, org), &client.TxnsIn{Subject: subject})
	if err != nil {
		if errors.Is(err, cloud.ErrNoPeer) {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("transactions: commerce ledger read: %w", err)
	}
	if reply == nil {
		// A void reply is not an empty ledger. Nothing was read, so nothing is known.
		return nil, true, errors.New("transactions: commerce answered nothing")
	}
	out := make([]commerceTxn, 0, len(reply.Rows))
	for _, t := range reply.Rows {
		amt, perr := money.ParseUSD(t.Amount.Decimal)
		if perr != nil {
			// A total we cannot read exactly is not a total we report — and it is the
			// peer's answer that is wrong, not the peer that is absent.
			return nil, true, fmt.Errorf("transactions: %w", perr)
		}
		if amt.IsZero() {
			// An entry that moved nothing — a hold's return that found nothing held,
			// posted so a hold landing after it is refused — is a record, not money
			// in or out.
			continue
		}
		out = append(out, commerceTxn{
			ID: t.ID,
			// The peer boundary: the ledger's own kind, parsed back into the ONE
			// vocabulary. It arrives as text and stops being text here.
			Kind:      finance.ParseKind(t.Kind),
			Amount:    rowCents(finance.ParseKind(t.Kind), amt),
			Exact:     amt,
			Currency:  "usd",
			Tags:      t.Ref,
			Notes:     t.Memo,
			CreatedAt: time.Unix(t.CreatedAt, 0).UTC().Format(time.RFC3339),
		})
	}
	return out, true, nil
}

// rowCents is a posting in the whole cents the ledger page shows. Money out rounds UP
// (CentsUp) and money in rounds down (CentsDown): a charge never shows as less than it
// was, and a nonzero charge never shows as 0 — the page can then only understate the
// balance, as the balance read (floored) does, never overstate it. Sub-cent debits
// rounded to nearest left the page's sum above the balance by the drift.
func rowCents(k finance.Kind, a money.Amount) int64 {
	if k == finance.KindDeposit {
		return a.CentsDown()
	}
	return a.CentsUp()
}

// txnsPeerTimeout bounds the ledger read behind an interactive billing page.
const txnsPeerTimeout = 10 * time.Second
