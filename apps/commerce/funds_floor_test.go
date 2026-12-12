// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"testing"

	"hanzo.ai/cloud/finance"
	"hanzo.ai/cloud/money"
	"hanzo.ai/commerce/billing/creditledger"
)

// TestLedgerAdapter_FundsFloorAndCashCreditSeparation proves the host adapter
// over cloud's real SQLite finance ledger:
//  1. Floors fractional balances via CentsDown (FloorMinor) so $62.596421
//     answers 6259 cents — never 6260 — matching /v1/billing/balance and
//     /v1/billing/credit-balance/breakdown.
//  2. Separates paid cash (Cash + Line) from granted credit so promotional
//     grants never leak into CashCents / prepaidAvailable.
func TestLedgerAdapter_FundsFloorAndCashCreditSeparation(t *testing.T) {
	ctx := context.Background()
	fin := finance.New(finance.Local(t.TempDir(), testMaster))
	prev := finance.Current()
	finance.Publish(fin)
	t.Cleanup(func() { finance.Publish(prev) })

	// 1. Granted-only wallet: $65.00 granted minus $2.403579 usage = $62.596421.
	const grantedOrg = "jperlow-org"
	if _, err := fin.Deposit(ctx, money.DepositInput{
		Org: grantedOrg, Subject: grantedOrg, Amount: money.FromCents(1500), Currency: "usd",
		Notes: "starter grant", Tags: "starter-credit", Ref: "grant-15", Cash: false,
	}); err != nil {
		t.Fatalf("deposit $15 grant: %v", err)
	}
	if _, err := fin.Deposit(ctx, money.DepositInput{
		Org: grantedOrg, Subject: grantedOrg, Amount: money.FromCents(5000), Currency: "usd",
		Notes: "admin grant", Tags: "grant:admin", Ref: "grant-50", Cash: false,
	}); err != nil {
		t.Fatalf("deposit $50 grant: %v", err)
	}
	spend, err := money.ParseUSD("2.403579")
	if err != nil {
		t.Fatalf("ParseUSD: %v", err)
	}
	if err := fin.RecordUsage(ctx, money.UsageInput{
		Org: grantedOrg, Subject: grantedOrg, Amount: spend, Currency: "usd",
		Model: "zen6", Ref: "use-batch",
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	balCents, err := book.Balance(ctx, grantedOrg, grantedOrg, "usd", false)
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if balCents != 6259 {
		t.Fatalf("Balance = %d, want 6259 (FloorMinor, never 6260)", balCents)
	}

	var fr creditledger.FundsReader = book
	got, err := fr.Funds(ctx, grantedOrg, grantedOrg, "usd", false)
	if err != nil {
		t.Fatalf("Funds: %v", err)
	}
	if got.CashCents != 0 {
		t.Fatalf("CashCents = %d, want 0 (granted credit must never be reported as cash)", got.CashCents)
	}
	if got.CreditCents != 6259 || got.TotalCents != 6259 {
		t.Fatalf("CreditCents=%d TotalCents=%d, want 6259", got.CreditCents, got.TotalCents)
	}
	if got.CashUSD != "0" || got.CreditUSD != "62.596421" || got.TotalUSD != "62.596421" {
		t.Fatalf("USD = (cash=%q credit=%q total=%q), want (0, 62.596421, 62.596421)",
			got.CashUSD, got.CreditUSD, got.TotalUSD)
	}

	// 2. Mixed cash + granted credit wallet: $30.00 cash + $10.00 granted minus $1.234567 usage.
	// Finance draws cash first, so cash = $28.765433 (2876 floored), credit = $10.00 (1000),
	// total = $38.765433 (3876 floored).
	const mixedOrg = "mixed-org"
	if _, err := fin.Deposit(ctx, money.DepositInput{
		Org: mixedOrg, Subject: mixedOrg, Amount: money.FromCents(3000), Currency: "usd",
		Notes: "card top-up", Tags: "topup", Ref: "cash-30", Cash: true,
	}); err != nil {
		t.Fatalf("deposit cash: %v", err)
	}
	if _, err := fin.Deposit(ctx, money.DepositInput{
		Org: mixedOrg, Subject: mixedOrg, Amount: money.FromCents(1000), Currency: "usd",
		Notes: "promo", Tags: "grant:promo", Ref: "promo-10", Cash: false,
	}); err != nil {
		t.Fatalf("deposit promo: %v", err)
	}
	mixedSpend, _ := money.ParseUSD("1.234567")
	if err := fin.RecordUsage(ctx, money.UsageInput{
		Org: mixedOrg, Subject: mixedOrg, Amount: mixedSpend, Currency: "usd",
		Model: "zen6-coder", Ref: "use-mixed",
	}); err != nil {
		t.Fatalf("RecordUsage mixed: %v", err)
	}

	mf, err := fr.Funds(ctx, mixedOrg, mixedOrg, "usd", false)
	if err != nil {
		t.Fatalf("Funds mixed: %v", err)
	}
	if mf.CashCents != 2876 || mf.CreditCents != 1000 || mf.TotalCents != 3876 {
		t.Fatalf("mixed Funds cents = (cash=%d credit=%d total=%d), want (2876, 1000, 3876)",
			mf.CashCents, mf.CreditCents, mf.TotalCents)
	}
	if mf.CashUSD != "28.765433" || mf.CreditUSD != "10" || mf.TotalUSD != "38.765433" {
		t.Fatalf("mixed Funds USD = (cash=%q credit=%q total=%q), want (28.765433, 10, 38.765433)",
			mf.CashUSD, mf.CreditUSD, mf.TotalUSD)
	}
}
