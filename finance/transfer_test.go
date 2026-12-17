package finance

import (
	"context"
	"errors"
	"testing"

	"hanzo.ai/cloud/apps/treasury/ledger"
	"hanzo.ai/cloud/money"
)

// transit is what one org's file holds in every transfer account: the money it has
// sent that the other end has not been told of, negated for the end that received it.
func transit(t *testing.T, f *ledgerFinance, org string) money.Amount {
	t.Helper()
	store, err := f.storeFor(org, false)
	if err != nil {
		t.Fatal(err)
	}
	total := money.Zero()
	if err := store.Tx(context.Background(), func(tx ledger.Tx) error {
		p, ok := tx.(interface {
			Prefixed(string) (money.Amount, error)
		})
		if !ok {
			t.Fatal("this ledger cannot total an account prefix")
		}
		var perr error
		total, perr = p.Prefixed(acctTransfer + ":")
		return perr
	}); err != nil {
		t.Fatal(err)
	}
	return total
}

// bookBalance reads one account of one org's file: the books' own number, not a
// wallet's spendable balance.
func bookBalance(t *testing.T, f *ledgerFinance, org, acct string) money.Amount {
	t.Helper()
	store, err := f.storeFor(org, false)
	if err != nil {
		t.Fatal(err)
	}
	var bal money.Amount
	if err := store.Tx(context.Background(), func(tx ledger.Tx) error {
		var berr error
		bal, berr = tx.Balance(acct)
		return berr
	}); err != nil {
		t.Fatal(err)
	}
	return bal
}

func usd(t *testing.T, s string) money.Amount {
	t.Helper()
	a, err := money.ParseUSD(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return a
}

// A balance moves from the wallet it was stranded in to its owner's own org, to the
// exact amount, and the move is a transfer: nothing is minted, nothing is revenue.
func TestTransferCarriesABalanceExactlyAndMintsNothing(t *testing.T) {
	ctx := context.Background()
	f := New(Local(t.TempDir(), testMaster))
	defer func() { _ = f.Close() }()

	const wallet = "hanzo/wec324"
	amount := usd(t, "199.993897001") // a balance with a fraction of a cent, as production holds one
	if _, err := f.Deposit(ctx, money.DepositInput{Org: "hanzo", Subject: wallet, Amount: amount, Ref: "grant-wec324"}); err != nil {
		t.Fatal(err)
	}
	fundingBefore := bookBalance(t, f, "hanzo", acctFunding)

	got, err := f.Transfer(ctx, TransferInput{
		From: Party{Org: "hanzo", Subject: wallet}, To: Party{Org: "wec324"},
		Amount: amount, Ref: "carry:hanzo/wec324", Notes: "carried to the person's own org",
	})
	if err != nil || !got.Posted || got.Out == "" || got.In == "" || got.Out == got.In {
		t.Fatalf("transfer = %+v, %v", got, err)
	}

	// Exact to the last digit, both ends.
	if b, _ := f.Balance(ctx, "hanzo", wallet, "usd", false); b.Sign() != 0 {
		t.Fatalf("the source still holds %s", b)
	}
	dest, err := f.Balance(ctx, "wec324", "", "usd", false)
	if err != nil || dest.Cmp(amount) != 0 {
		t.Fatalf("the destination holds %s, want exactly %s (%v)", dest, amount, err)
	}

	// Nothing minted, nothing earned: funding and revenue stand where they stood in
	// both books, and the two legs meet in transfer:platform, which nets to zero.
	for _, org := range []string{"hanzo", "wec324"} {
		if rev := bookBalance(t, f, org, acctRevenue); rev.Sign() != 0 {
			t.Fatalf("%s recognised %s of revenue for a transfer", org, rev)
		}
	}
	if fundingAfter := bookBalance(t, f, "hanzo", acctFunding); fundingAfter.Cmp(fundingBefore) != 0 {
		t.Fatalf("funding moved from %s to %s: money was minted", fundingBefore, fundingAfter)
	}
	if got := bookBalance(t, f, "wec324", acctFunding); got.Sign() != 0 {
		t.Fatalf("the destination minted %s", got)
	}
	if out, in := transit(t, f, "hanzo"), transit(t, f, "wec324"); out.Cmp(amount) != 0 || out.Add(in).Sign() != 0 {
		t.Fatalf("transit holds %s and %s, want the amount and its negation", out, in)
	}
	if spent, _ := f.SumUsageSince(ctx, "hanzo", false, "", "", 0); spent != 0 {
		t.Fatalf("a transfer read as %d cents of spend", spent)
	}
}

// Asking again answers the first and posts nothing; the same ref for another amount
// or another wallet is refused, never answered with the first one's entries.
func TestTransferIsExactlyOncePerRef(t *testing.T) {
	ctx := context.Background()
	f := New(Local(t.TempDir(), testMaster))
	defer func() { _ = f.Close() }()
	if _, err := f.Deposit(ctx, money.DepositInput{Org: "hanzo", Subject: "hanzo/ada", Amount: money.FromCents(1000), Ref: "g"}); err != nil {
		t.Fatal(err)
	}
	in := TransferInput{From: Party{"hanzo", "hanzo/ada"}, To: Party{Org: "ada"}, Amount: money.FromCents(700), Ref: "carry:ada"}
	first, err := f.Transfer(ctx, in)
	if err != nil || !first.Posted {
		t.Fatalf("first = %+v, %v", first, err)
	}
	again, err := f.Transfer(ctx, in)
	if err != nil || again.Posted || again.Out != first.Out || again.In != first.In {
		t.Fatalf("a repeat = %+v, %v, want the first's entries and nothing posted", again, err)
	}
	mustBalance(t, f, "hanzo", "hanzo/ada", 300)
	mustBalance(t, f, "ada", "", 700)

	other := in
	other.Amount = money.FromCents(100)
	if _, err := f.Transfer(ctx, other); !errors.Is(err, ErrRefTaken) {
		t.Fatalf("the same ref for another amount = %v, want ErrRefTaken", err)
	}
	elsewhere := in
	elsewhere.To = Party{Org: "bob"}
	if _, err := f.Transfer(ctx, elsewhere); !errors.Is(err, ErrRefTaken) {
		t.Fatalf("the same ref for another destination = %v, want ErrRefTaken", err)
	}
	mustBalance(t, f, "hanzo", "hanzo/ada", 300)
	mustBalance(t, f, "ada", "", 700)
	mustBalance(t, f, "bob", "", 0)

	// The same ref from another source into the same destination: refused BEFORE the
	// second source is debited, not after it has paid for money that cannot arrive.
	if _, err := f.Deposit(ctx, money.DepositInput{Org: "elsewhere", Subject: "elsewhere/cy", Amount: money.FromCents(900), Ref: "g2"}); err != nil {
		t.Fatal(err)
	}
	rival := in
	rival.From = Party{"elsewhere", "elsewhere/cy"}
	if _, err := f.Transfer(ctx, rival); !errors.Is(err, ErrRefTaken) {
		t.Fatalf("the same ref from another org's wallet = %v, want ErrRefTaken", err)
	}
	mustBalance(t, f, "elsewhere", "elsewhere/cy", 900)
	if inflight := transit(t, f, "elsewhere"); inflight.Sign() != 0 {
		t.Fatalf("the refused transfer left %s in transit at the second source", inflight)
	}
	mustBalance(t, f, "ada", "", 700)
}

// A wallet that does not hold the amount is refused before anything is posted at
// either end — including one whose cash would cover it, because only credit moves.
func TestTransferRefusesWhatTheSourceCannotCover(t *testing.T) {
	ctx := context.Background()
	f := New(Local(t.TempDir(), testMaster))
	defer func() { _ = f.Close() }()
	if _, err := f.Deposit(ctx, money.DepositInput{Org: "hanzo", Subject: "hanzo/eve", Amount: money.FromCents(500), Ref: "g"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Deposit(ctx, money.DepositInput{Org: "hanzo", Subject: "hanzo/eve", Amount: money.FromCents(9000), Ref: "pay_1", Cash: true}); err != nil {
		t.Fatal(err)
	}
	_, err := f.Transfer(ctx, TransferInput{From: Party{"hanzo", "hanzo/eve"}, To: Party{Org: "eve"}, Amount: money.FromCents(600), Ref: "carry:eve"})
	if !errors.Is(err, ErrShortWallet) {
		t.Fatalf("a transfer past the credit = %v, want ErrShortWallet", err)
	}
	mustBalance(t, f, "hanzo", "hanzo/eve", 9500) // untouched, cash included
	mustBalance(t, f, "eve", "", 0)
	if net := transit(t, f, "hanzo"); net.Sign() != 0 {
		t.Fatalf("a refused transfer left %s in transit", net)
	}

	for what, in := range map[string]TransferInput{
		"no ref":     {From: Party{"hanzo", "hanzo/eve"}, To: Party{Org: "eve"}, Amount: money.FromCents(1)},
		"no amount":  {From: Party{"hanzo", "hanzo/eve"}, To: Party{Org: "eve"}, Ref: "r"},
		"one wallet": {From: Party{"hanzo", "hanzo/eve"}, To: Party{"hanzo", "hanzo/eve"}, Amount: money.FromCents(1), Ref: "r"},
		"no books":   {From: Party{Subject: "hanzo/eve"}, To: Party{Org: "eve"}, Amount: money.FromCents(1), Ref: "r"},
	} {
		if _, err := f.Transfer(ctx, in); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
}

// A transfer that stopped after the source was debited is finished by asking it
// again: the amount is not debited twice and arrives once.
func TestTransferInFlightIsFinishedByAskingAgain(t *testing.T) {
	ctx := context.Background()
	f := New(Local(t.TempDir(), testMaster))
	defer func() { _ = f.Close() }()
	if _, err := f.Deposit(ctx, money.DepositInput{Org: "hanzo", Subject: "hanzo/kim", Amount: money.FromCents(1250), Ref: "g"}); err != nil {
		t.Fatal(err)
	}
	in := TransferInput{From: Party{"hanzo", "hanzo/kim"}, To: Party{Org: "kim"}, Amount: money.FromCents(1250), Ref: "carry:kim"}

	// Stop after the first leg, as a crash would.
	if _, _, err := f.sendOut(ctx, in, walletAcct("hanzo/kim"), walletAcct("")); err != nil {
		t.Fatal(err)
	}
	mustBalance(t, f, "hanzo", "hanzo/kim", 0)
	mustBalance(t, f, "kim", "", 0)
	if inflight := transit(t, f, "hanzo"); inflight.Cents() != 1250 {
		t.Fatalf("in flight = %s, want 12.50 visible in the source's transit", inflight)
	}

	done, err := f.Transfer(ctx, in)
	if err != nil || done.Out == "" || done.In == "" {
		t.Fatalf("finishing = %+v, %v", done, err)
	}
	mustBalance(t, f, "hanzo", "hanzo/kim", 0)
	mustBalance(t, f, "kim", "", 1250)
	if net := transit(t, f, "hanzo").Add(transit(t, f, "kim")); net.Sign() != 0 {
		t.Fatalf("transit nets to %s across the two books, want zero", net)
	}
}
