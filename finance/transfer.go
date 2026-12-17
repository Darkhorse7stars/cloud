package finance

// transfer.go — MOVING A BALANCE BETWEEN TWO WALLETS, in one org's books or two.
//
// A person who works in an org of their own has their money in that org's books, and
// a balance left in the org they came from is money nobody can spend. A transfer
// carries it: the amount leaves one wallet and arrives in the other, exactly, and
// nothing is minted and nothing is revenue. It is not a deposit (that is money Hanzo
// mints, funding:platform → wallet) and not usage (wallet → revenue:platform); the
// money is the customer's before and after, so the two legs meet in a THIRD account,
// transfer:platform, and the platform's funding and revenue never move.
//
// TWO BOOKS, ONE ORDER. An org's books are its own file, so there is no transaction
// across them, and the order is what keeps the money safe:
//
//  1. SOURCE FIRST, with its balance read in the same transaction as the debit. The
//     money leaves a wallet that held it, so it can never be spent twice, and a short
//     wallet is refused before the destination is touched.
//  2. DESTINATION SECOND, idempotent on its own ref. A failure between the two leaves
//     the amount debited and not yet credited — in flight, visible as a nonzero
//     transfer account in the source's book, and finished by asking the SAME transfer again.
//
// Never the other way round: credit first and a failed debit has created money.
//
// A transfer is complete when its transit accounts net to zero across the two books.
// Both legs are keyed on the transfer's Ref, so asking again answers the first and
// posts nothing, and a Ref that already names another transfer is refused
// ([ErrRefTaken]) rather than answered with the first one's entries.
//
// ONLY CREDIT MOVES. A wallet's cash is money a customer paid, and a refund or a
// payout accrues on it where it was paid; moving it between books would move the
// obligation without the payment. A wallet whose credit does not cover the amount is
// refused ([ErrShortWallet]) however much cash it holds.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/treasury/ledger"
	"hanzo.ai/cloud/money"
	"hanzo.ai/cloud/sdk/mint"
)

// acctTransfer is the root of where the two legs of a transfer meet. It is the
// platform's, not the customer's. EACH LEG NAMES THE OTHER END in the account it meets
// at — transfer:to:<org>:<wallet> in the source's book, transfer:from:<org>:<wallet> in
// the destination's — so a ref that names another pair of wallets cannot be mistaken
// for this one, and what the source's book holds for a pair is what the destination's
// holds, negated: zero when the transfer is complete.
const acctTransfer = "transfer"

// transferProgram groups every transfer leg, so a leg is found by the transfer's own
// ref and is never confused with a deposit or a reversal that shares its kind.
const transferProgram = "transfer"

// Party is one end of a transfer: whose books, and which wallet in them. A Subject
// is "<owner>/<name>" for a person in the signup org, and empty for the org's own
// pool (see walletAcct).
type Party struct {
	Org     string
	Subject string
}

// ErrBadParty is a Subject that is neither the org's pool (empty) nor <org>/<name> in
// the org it names. walletAcct reads anything else as the pool — a bare "bob", "hanzo/"
// or "other/bob" would carry the org's own money — so a transfer refuses it first.
var ErrBadParty = errors.New("a wallet is <org>/<name> in its own org, or empty for the org's pool")

// valid reports whether p names the pool or one person of its own org, exactly as
// written: no padding, one slash, a name.
func (p Party) valid() error {
	if p.Subject == "" {
		return nil
	}
	owner, name, ok := strings.Cut(p.Subject, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") ||
		p.Subject != strings.TrimSpace(p.Subject) || !strings.EqualFold(owner, strings.TrimSpace(p.Org)) {
		return fmt.Errorf("finance: transfer subject %q: %w", p.Subject, ErrBadParty)
	}
	return nil
}

// TransferInput names the two wallets, the amount and the transfer's own name.
type TransferInput struct {
	From, To Party
	// Amount is exact: the same 18-decimal USD every balance is. A caller moving a
	// whole wallet reads the balance first and names it.
	Amount money.Amount
	// Ref is the transfer's name and its idempotency key in BOTH books. It is
	// required, because a retry of a transfer that carries none is a second transfer.
	Ref string
	// Notes says who moved it and why; it is the memo on both legs.
	Notes string
	Test  bool
}

// Transferred is what a transfer posted. Out is the entry that took the amount from
// the source and In the entry that gave it to the destination. Posted is false when
// the transfer was already complete and this call changed nothing.
type Transferred struct {
	Out, In string
	Amount  money.Amount
	Posted  bool
}

// Transferer is the ledger that can move a balance between wallets. The in-process
// finance client is one; callers reach it by interface assertion, as they reach
// [Reverser].
type Transferer interface {
	Transfer(ctx context.Context, in TransferInput) (Transferred, error)
}

var _ Transferer = (*ledgerFinance)(nil)

// transitOut is where the source's leg meets the transfer: the destination it was sent
// to. transitIn is where the destination's leg meets it: the source it came from.
func transitOut(in TransferInput, to string) string {
	return acctTransfer + ":to:" + in.To.Org + ":" + to
}
func transitIn(in TransferInput, from string) string {
	return acctTransfer + ":from:" + in.From.Org + ":" + from
}

// A ref is the transfer's name in its SOURCE's books, so each leg is keyed by the org it
// leaves: the destination's in-leg carries the source org, and a second org using the same
// ref is another transfer, never a claim on the first one's arrival (which would leave the
// first's debit in transit for good).
func outRef(ref string) string         { return "transfer:" + ref + ":out" }
func inRef(fromOrg, ref string) string { return "transfer:" + fromOrg + ":" + ref + ":in" }

// Transfer carries in.Amount of credit from in.From's wallet to in.To's, exactly
// once per in.Ref. See the file comment for the order and what a failure leaves.
func (f *ledgerFinance) Transfer(ctx context.Context, in TransferInput) (Transferred, error) {
	if in.Amount.Sign() <= 0 {
		return Transferred{}, fmt.Errorf("finance: a transfer amount must be positive, got %s", in.Amount)
	}
	if strings.TrimSpace(in.Ref) == "" {
		return Transferred{}, errors.New("finance: a transfer names itself: ref is required")
	}
	if in.From.Org == "" || in.To.Org == "" {
		return Transferred{}, errors.New("finance: a transfer names the books at both ends")
	}
	if err := in.From.valid(); err != nil {
		return Transferred{}, err
	}
	if err := in.To.valid(); err != nil {
		return Transferred{}, err
	}
	from, to := walletAcct(in.From.Subject), walletAcct(in.To.Subject)
	if in.From.Org == in.To.Org && from == to {
		return Transferred{}, errors.New("finance: a transfer moves money between two wallets, and these are one")
	}

	// The destination is judged BEFORE the source is debited: a ref its books already
	// hold for another pair of wallets is refused here, where nothing has moved, and
	// not after the source has paid for it.
	if err := f.checkIn(ctx, in, from, to); err != nil {
		return Transferred{}, err
	}
	out, postedOut, err := f.sendOut(ctx, in, from, to)
	if err != nil {
		return Transferred{}, err
	}
	got, postedIn, err := f.takeIn(ctx, in, from, to)
	if err != nil {
		// The amount has left the source and not reached the destination: in flight.
		// The same transfer asked again finishes it, and nothing was lost.
		return Transferred{Out: out, Amount: in.Amount}, fmt.Errorf("finance: transfer %s left %s and has not reached %s: ask it again to finish: %w", in.Ref, in.From.Org, in.To.Org, err)
	}
	return Transferred{Out: out, In: got, Amount: in.Amount, Posted: postedOut || postedIn}, nil
}

// sendOut takes the amount from the source wallet: a negative deposit, the mirror of
// how money enters, met by transfer:platform. The wallet's credit is read in the
// same transaction as the debit, so two transfers racing for one balance cannot both
// have it.
func (f *ledgerFinance) sendOut(ctx context.Context, in TransferInput, from, to string) (string, bool, error) {
	store, err := f.storeFor(in.From.Org, in.Test)
	if err != nil {
		return "", false, err
	}
	var id string
	posted := false
	if err := store.Tx(ctx, func(tx ledger.Tx) error {
		prior, ok, gerr := tx.EntryByRef(string(KindDeposit), transferProgram, outRef(in.Ref))
		if gerr != nil {
			return gerr
		}
		if ok {
			if prior.Amount.Cmp(in.Amount.Neg()) != 0 || !touches(prior, from) || !touches(prior, transitOut(in, to)) {
				return fmt.Errorf("finance: transfer ref %q %w", in.Ref, ErrRefTaken)
			}
			id = prior.ID
			return nil // already left the source
		}
		credit, berr := tx.Balance(from)
		if berr != nil {
			return berr
		}
		if credit.Cmp(in.Amount) < 0 {
			return fmt.Errorf("finance: transfer %s from %s: %w (%s of %s)", in.Ref, from, ErrShortWallet, credit, in.Amount)
		}
		id, posted = mint.ID("xfr"), true
		return tx.Insert(ledger.JournalEntry{
			ID: id, Kind: string(KindDeposit), Program: transferProgram, Ref: outRef(in.Ref),
			Memo: in.Notes, Amount: in.Amount.Neg(), CreatedAt: time.Now().Unix(),
		}, []ledger.Posting{
			{Account: from, Amount: in.Amount.Neg()},
			{Account: transitOut(in, to), Amount: in.Amount},
		})
	}); err != nil {
		return "", false, err
	}
	if posted {
		if err := f.settle(in.From.Org, in.Test, "the transfer out"); err != nil {
			return "", false, err
		}
	}
	return id, posted, nil
}

// checkIn reads the destination's books and refuses a ref they already hold for
// another transfer. It writes nothing.
func (f *ledgerFinance) checkIn(ctx context.Context, in TransferInput, from, to string) error {
	store, err := f.storeFor(in.To.Org, in.Test)
	if err != nil {
		return err
	}
	return store.Tx(ctx, func(tx ledger.Tx) error {
		prior, ok, gerr := tx.EntryByRef(string(KindDeposit), transferProgram, inRef(in.From.Org, in.Ref))
		if gerr != nil || !ok {
			return gerr
		}
		if prior.Amount.Cmp(in.Amount) != 0 || !touches(prior, to) || !touches(prior, transitIn(in, from)) {
			return fmt.Errorf("finance: transfer ref %q %w", in.Ref, ErrRefTaken)
		}
		return nil
	})
}

// takeIn gives the amount to the destination wallet: a deposit, met by a transfer
// account and not by funding:platform, so what arrived is the customer's
// own money and not something Hanzo minted.
func (f *ledgerFinance) takeIn(ctx context.Context, in TransferInput, from, to string) (string, bool, error) {
	store, err := f.storeFor(in.To.Org, in.Test)
	if err != nil {
		return "", false, err
	}
	var id string
	posted := false
	if err := store.Tx(ctx, func(tx ledger.Tx) error {
		prior, ok, gerr := tx.EntryByRef(string(KindDeposit), transferProgram, inRef(in.From.Org, in.Ref))
		if gerr != nil {
			return gerr
		}
		if ok {
			if prior.Amount.Cmp(in.Amount) != 0 || !touches(prior, to) || !touches(prior, transitIn(in, from)) {
				return fmt.Errorf("finance: transfer ref %q %w", in.Ref, ErrRefTaken)
			}
			id = prior.ID
			return nil
		}
		id, posted = mint.ID("xfr"), true
		return tx.Insert(ledger.JournalEntry{
			ID: id, Kind: string(KindDeposit), Program: transferProgram, Ref: inRef(in.From.Org, in.Ref),
			Memo: in.Notes, Amount: in.Amount, CreatedAt: time.Now().Unix(),
		}, []ledger.Posting{
			{Account: transitIn(in, from), Amount: in.Amount.Neg()},
			{Account: to, Amount: in.Amount},
		})
	}); err != nil {
		return "", false, err
	}
	if posted {
		if err := f.settle(in.To.Org, in.Test, "the transfer in"); err != nil {
			return "", false, err
		}
		told(in.To.Org)
	}
	return id, posted, nil
}

// touches reports whether entry e posted to account acct: the leg of a transfer is
// its wallet's, and a ref that names another wallet's leg is another transfer.
func touches(e ledger.JournalEntry, acct string) bool {
	for _, p := range e.Postings {
		if p.Account == acct {
			return true
		}
	}
	return false
}
