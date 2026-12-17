// Copyright © 2026 Hanzo AI. MIT License.

package commerce

// transfer_rpc_test.go — a balance carried from where its owner no longer works to where
// they do, through the op the SuperAdmin calls, on the real ledger behind it.

import (
	"context"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/money"
)

// A BALANCE IS CARRIED BY THE SUPERADMIN ALONE, EXACTLY, AND ONCE: a member is refused
// before the ledger is asked; the amount leaves the source and arrives to the last digit;
// asking again posts nothing; the same ref for another amount is 409; a wallet that does
// not hold the amount is 400 and nothing moves.
func TestABalanceIsCarriedOnceBySuperAdmin(t *testing.T) {
	fin := agented(t)
	ctx := context.Background()
	src, dst := fresh("src"), fresh("dst")
	person := src + "/ada"
	exact, err := money.ParseUSD("199.993897001") // a balance with a fraction of a cent
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fin.Deposit(ctx, money.DepositInput{Org: src, Subject: person, Amount: exact, Ref: "grant-" + src}); err != nil {
		t.Fatal(err)
	}
	staff := superAdmin(ctx)
	in := &client.TransferIn{
		FromOrg: src, FromSubject: person, ToOrg: dst,
		Amount: client.Money{Decimal: "199.993897001", Currency: "USD"},
		Ref:    "carry:" + src + "/ada", Notes: "carried to her own org", By: "z@hanzo.ai",
	}

	if _, err := planeTransfer(tenantOf(src), in); !forbidden(err) {
		t.Fatalf("a member carried a balance: %v, want 403", err)
	}
	noBy := *in
	noBy.By = ""
	if _, err := planeTransfer(staff, &noBy); statusOf(err) != 401 {
		t.Fatalf("a transfer naming nobody: %v, want 401", err)
	}
	if b, _ := fin.Balance(ctx, src, person, "usd", false); b.Cmp(exact) != 0 {
		t.Fatalf("a refused transfer moved money: the source holds %s", b)
	}

	first, err := planeTransfer(staff, in)
	if err != nil || !first.Posted || first.Out == "" || first.In == "" {
		t.Fatalf("first transfer: %+v %v", first, err)
	}
	if b, _ := fin.Balance(ctx, src, person, "usd", false); b.Sign() != 0 {
		t.Fatalf("the source still holds %s", b)
	}
	got, err := fin.Balance(ctx, dst, "", "usd", false)
	if err != nil || got.Cmp(exact) != 0 {
		t.Fatalf("the destination holds %s, want exactly %s (%v)", got, exact, err)
	}

	again, err := planeTransfer(staff, in)
	if err != nil || again.Posted || again.Out != first.Out || again.In != first.In {
		t.Fatalf("repeat: %+v %v, want the first's entries and nothing posted", again, err)
	}
	if got, _ := fin.Balance(ctx, dst, "", "usd", false); got.Cmp(exact) != 0 {
		t.Fatalf("a repeat moved money: the destination holds %s", got)
	}

	other := *in
	other.Amount = client.Money{Decimal: "1.00", Currency: "USD"}
	if _, err := planeTransfer(staff, &other); statusOf(err) != 409 {
		t.Fatalf("the same ref for another amount: %v, want 409", err)
	}

	// A wallet that holds nothing cannot carry anything.
	empty := &client.TransferIn{
		FromOrg: src, FromSubject: person, ToOrg: dst,
		Amount: client.Money{Decimal: "5.00", Currency: "USD"}, Ref: "carry:again", By: "z@hanzo.ai",
	}
	if _, err := planeTransfer(staff, empty); statusOf(err) != 400 {
		t.Fatalf("a transfer from an empty wallet: %v, want 400", err)
	}
	if got, _ := fin.Balance(ctx, dst, "", "usd", false); got.Cmp(exact) != 0 {
		t.Fatalf("a refused transfer moved money: the destination holds %s", got)
	}
}

// THE LEDGER HOLDS USD AND NAMES ACCOUNTS. An amount in another currency was read as the
// same digits of dollars, and a subject that was not <org>/<name> read as the org's pool;
// both are 400 before anything moves.
func TestATransferIsUSDBetweenNamedAccounts(t *testing.T) {
	fin := agented(t)
	ctx := context.Background()
	src, dst := fresh("src"), fresh("dst")
	if _, err := fin.Deposit(ctx, money.DepositInput{Org: src, Subject: src + "/ada", Amount: money.FromCents(1000), Ref: "grant-" + src}); err != nil {
		t.Fatal(err)
	}
	staff := superAdmin(ctx)
	for what, in := range map[string]*client.TransferIn{
		"euros":       {FromOrg: src, FromSubject: src + "/ada", ToOrg: dst, Amount: client.Money{Decimal: "5.00", Currency: "EUR"}, Ref: "c:eur", By: "z@hanzo.ai"},
		"a bare name": {FromOrg: src, FromSubject: "ada", ToOrg: dst, Amount: client.Money{Decimal: "5.00", Currency: "USD"}, Ref: "c:bare", By: "z@hanzo.ai"},
		"no name":     {FromOrg: src, FromSubject: src + "/", ToOrg: dst, Amount: client.Money{Decimal: "5.00", Currency: "USD"}, Ref: "c:noname", By: "z@hanzo.ai"},
		"to a stranger's name": {FromOrg: src, FromSubject: src + "/ada", ToOrg: dst, ToSubject: "other/bob",
			Amount: client.Money{Decimal: "5.00", Currency: "USD"}, Ref: "c:other", By: "z@hanzo.ai"},
	} {
		if _, err := planeTransfer(staff, in); statusOf(err) != 400 {
			t.Errorf("%s: %v, want 400", what, err)
		}
	}
	if b, _ := fin.Balance(ctx, src, src+"/ada", "usd", false); b.Cents() != 1000 {
		t.Fatalf("a refused transfer moved money: the source holds %s", b)
	}
	if b, _ := fin.Balance(ctx, dst, "", "usd", false); b.Sign() != 0 {
		t.Fatalf("a refused transfer moved money: the destination holds %s", b)
	}
}
