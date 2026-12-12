package billing_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/allowance"
	"hanzo.ai/cloud/apps/billing"
	"hanzo.ai/cloud/client"
	allowancepeer "hanzo.ai/cloud/client/allowance"
	"hanzo.ai/cloud/finance"
	"hanzo.ai/cloud/money"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/meter"
	"hanzo.ai/cloud/sdk/plane"
	commercebilling "hanzo.ai/commerce/api/billing"
	"hanzo.ai/commerce/billing/creditledger"
	commerceds "hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/organization"
	"hanzo.ai/commerce/models/subscription"
	"hanzo.ai/commerce/util/test/ae"
	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"
)

// financeCreditLedger adapts cloud's real SQLite finance ledger to commerce's
// creditledger.CreditLedger + creditledger.FundsReader — identical to
// apps/commerce/ledger.go so ReadTier exercises the exact production code path.
type ledgerBook interface {
	money.FinanceClient
	finance.Funder
	ListEntries(ctx context.Context, org, subject string, test bool, limit int) ([]finance.TxnRow, error)
}

type financeCreditLedger struct {
	fin ledgerBook
}

var (
	_ creditledger.CreditLedger = (*financeCreditLedger)(nil)
	_ creditledger.FundsReader  = (*financeCreditLedger)(nil)
)

func (l *financeCreditLedger) Credit(ctx context.Context, in creditledger.CreditInput) (string, int64, error) {
	subj := in.Subject
	if subj == "" {
		subj = in.Org
	}
	id, err := l.fin.Deposit(ctx, money.DepositInput{
		Org: in.Org, Subject: subj, Amount: money.FromCents(in.AmountCents),
		Currency: "usd", Notes: in.Reason, Tags: in.Tag, Ref: in.IdempotencyKey, Test: in.Test, Cash: in.Cash,
	})
	if err != nil {
		return "", 0, err
	}
	bal, err := l.fin.Balance(ctx, in.Org, subj, "usd", in.Test)
	if err != nil {
		return id, 0, err
	}
	return id, bal.CentsDown(), nil
}

func (l *financeCreditLedger) Balance(ctx context.Context, org, subject, currency string, test bool) (int64, error) {
	if subject == "" {
		subject = org
	}
	bal, err := l.fin.Balance(ctx, org, subject, currency, test)
	if err != nil {
		return 0, err
	}
	return bal.CentsDown(), nil
}

func (l *financeCreditLedger) Funds(ctx context.Context, org, subject, _ string, test bool) (creditledger.Funds, error) {
	if subject == "" {
		subject = org
	}
	f, err := l.fin.Funds(ctx, org, subject, test)
	if err != nil {
		return creditledger.Funds{}, err
	}
	own := f.Own()
	total := f.Total()
	return creditledger.Funds{
		CashCents:   own.CentsDown(),
		CreditCents: f.Credit.CentsDown(),
		TotalCents:  total.CentsDown(),
		CashUSD:     own.String(),
		CreditUSD:   f.Credit.String(),
		TotalUSD:    total.String(),
	}, nil
}

func (l *financeCreditLedger) Debit(context.Context, creditledger.DebitInput) (string, int64, error) {
	return "", 0, nil
}
func (l *financeCreditLedger) Refund(context.Context, creditledger.RefundInput) (string, error) {
	return "", nil
}
func (l *financeCreditLedger) Clawback(context.Context, creditledger.ClawbackInput) (string, error) {
	return "", nil
}
func (l *financeCreditLedger) Restore(context.Context, creditledger.ClawbackInput) (string, error) {
	return "", nil
}

func newTestOrg(name string) *organization.Organization {
	o := &organization.Organization{}
	o.Name = name
	o.Live = true
	return o
}

func seedSubscription(t *testing.T, org *organization.Organization, subject, slug string) {
	t.Helper()
	db := commerceds.New(org.Namespaced(context.Background()))
	sub := subscription.New(db)
	sub.UserId = subject
	sub.PlanId = slug
	sub.Plan.Slug = slug
	sub.Plan.Name = slug
	sub.Status = subscription.Active
	sub.ProviderType = "stripe"
	sub.PeriodStart = time.Now().Add(-time.Hour)
	sub.PeriodEnd = time.Now().Add(30 * 24 * time.Hour)
	sub.MustCreate()
}

type meteringHarness struct {
	fin  ledgerBook
	app  *zip.App
	orgs map[string]*organization.Organization
}

func newMeteringHarness(t *testing.T, orgNames ...string) *meteringHarness {
	t.Helper()
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("CLOUD_BRAND", "hanzo")
	plane.Unbind()
	cloud.ResetPlane()
	t.Cleanup(cloud.ResetPlane)

	master := make([]byte, 32)
	for i := range master {
		master[i] = byte(i + 1)
	}
	fin := finance.New(finance.Local(t.TempDir(), master))
	prevFin := finance.Current()
	finance.Publish(fin)
	t.Cleanup(func() { finance.Publish(prevFin) })

	prevLed := creditledger.Get()
	creditledger.Set(&financeCreditLedger{fin: fin})
	t.Cleanup(func() { creditledger.Set(prevLed) })

	orgs := make(map[string]*organization.Organization, len(orgNames))
	for _, n := range orgNames {
		orgs[n] = newTestOrg(n)
	}

	// Publish commerce plane ops backed by the REAL finance SQLite ledger and
	// REAL commercebilling.ReadTier.
	cloud.Plane().Post("/finance/txns", func(ctx context.Context, in *client.TxnsIn) (*client.Txns, error) {
		org := cloud.Who(ctx).Org
		rows, err := fin.ListEntries(ctx, org, in.Subject, in.Test, 2000)
		if err != nil {
			return nil, err
		}
		out := make([]client.Txn, 0, len(rows))
		for _, r := range rows {
			out = append(out, client.Txn{
				ID: r.ID, Kind: string(r.Kind), Ref: r.Ref, Memo: r.Memo,
				Amount:    client.Amount(r.Amount.Unwrap()),
				CreatedAt: r.CreatedAt,
			})
		}
		return &client.Txns{Rows: out}, nil
	}, zip.WithOperationID(client.FinanceTxns))

	cloud.Plane().Post("/finance/balance", func(ctx context.Context, in *client.BalanceIn) (*client.Balance, error) {
		org := cloud.Who(ctx).Org
		subj := in.Subject
		if subj == "" {
			subj = org
		}
		f, err := fin.Funds(ctx, org, subj, false)
		if err != nil {
			return nil, err
		}
		return &client.Balance{
			Amount: client.Amount(f.Total().Unwrap()),
			Cash:   client.Amount(f.Cash.Unwrap()),
			Credit: client.Amount(f.Credit.Unwrap()),
			Line:   client.Amount(f.Line.Unwrap()),
			Owed:   client.Amount(f.Owed.Unwrap()),
			Limit:  client.Amount(f.Limit.Unwrap()),
		}, nil
	}, zip.WithOperationID(client.FinanceBalance))

	cloud.Plane().Post("/billing/credit-balance/breakdown", func(ctx context.Context, in *client.SubjectIn) (*client.CreditBreakdown, error) {
		// Mirror embedded mode where starter/admin grants live on the finance
		// ledger (no separate commerce credit_grants rows).
		return &client.CreditBreakdown{UserID: in.Subject}, nil
	}, zip.WithOperationID(client.BillingCreditBreakdown))

	cloud.Plane().Post("/billing/cap/authorize", func(ctx context.Context, in *client.CapIn) (*client.CapVerdict, error) {
		return &client.CapVerdict{Allow: true}, nil
	}, zip.WithOperationID(client.BillingCapAuthorize))

	cloud.Plane().Post("/finance/authorize", func(ctx context.Context, in *client.AuthorizeIn) (*client.Verdict, error) {
		org := cloud.Who(ctx).Org
		subj := in.Subject
		if subj == "" {
			subj = org
		}
		bal, err := fin.Balance(ctx, org, subj, "usd", false)
		if err != nil {
			return nil, err
		}
		if bal.Sign() <= 0 {
			return &client.Verdict{NoFunds: true}, nil
		}
		return &client.Verdict{OK: true}, nil
	}, zip.WithOperationID(client.FinanceAuthorize))

	cloud.Plane().Post("/billing/tier", func(ctx context.Context, in *client.TierIn) (*client.Tier, error) {
		orgName := cloud.Who(ctx).Org
		o := orgs[orgName]
		if o == nil {
			o = newTestOrg(orgName)
		}
		v, err := commercebilling.ReadTier(ctx, o, in.Subject)
		if err != nil {
			return nil, err
		}
		return &client.Tier{
			User:         v.User,
			Plan:         v.Plan,
			PlanName:     v.PlanName,
			Subscription: v.Subscription,
			Tier: client.TierLimits{
				Name:              string(v.Tier.Name),
				DisplayName:       v.Tier.DisplayName,
				MaxAgents:         v.Tier.MaxAgents,
				DailyCreditsCents: v.Tier.DailyCreditsCents,
				AllowedModels:     v.Tier.AllowedModels,
				UnlimitedAgents:   v.Tier.UnlimitedAgents,
			},
			Balance: client.TierBalance{
				Currency:            string(v.Balance.Currency),
				PrepaidAvailable:    int64(v.Balance.PrepaidAvailable),
				CreditsRemaining:    int64(v.Balance.CreditsRemaining),
				DailyRemaining:      v.Balance.DailyRemaining,
				EffectiveAvailable:  v.Balance.EffectiveAvailable,
				GrantedAvailable:    int64(v.Balance.GrantedAvailable),
				TotalAvailable:      int64(v.Balance.TotalAvailable),
				PrepaidAvailableUsd: v.Balance.PrepaidAvailableUsd,
				GrantedAvailableUsd: v.Balance.GrantedAvailableUsd,
				TotalAvailableUsd:   v.Balance.TotalAvailableUsd,
			},
		}, nil
	}, zip.WithOperationID(client.BillingTier))

	// Mount REAL billing + allowance HTTP surfaces on one app, with in-memory
	// coord KV and real meter client pointing at fin. Mount allowance BEFORE
	// serving the plane so allowance's plane ops register before zip freezes
	// the plane app.
	coordtest.Default(t, coord.Alone())

	app := zip.New(zip.Config{Logger: luxlog.New("metering-test")})
	app.Use(cloud.Bridge())

	mc, err := meter.New(meter.Config{})
	if err != nil {
		t.Fatalf("meter.New: %v", err)
	}
	if err := billing.Use(app, cloud.Deps{Metering: mc}); err != nil {
		t.Fatalf("billing.Use: %v", err)
	}
	if err := allowance.Use(app, cloud.Deps{Metering: mc}); err != nil {
		t.Fatalf("allowance.Use: %v", err)
	}
	t.Cleanup(func() { _ = allowance.Shutdown(context.Background()) })

	stopCommerce, err := cloud.ServePlane("commerce", nil)
	if err != nil {
		t.Fatalf("ServePlane(commerce): %v", err)
	}
	t.Cleanup(func() { _ = stopCommerce() })

	stopAllowance, err := cloud.ServePlane("allowance", nil)
	if err != nil {
		t.Fatalf("ServePlane(allowance): %v", err)
	}
	t.Cleanup(func() { _ = stopAllowance() })

	return &meteringHarness{fin: fin, app: app, orgs: orgs}
}

func (h *meteringHarness) getJSON(t *testing.T, path, org, user string, out any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Org-Id", org)
	req.Header.Set("X-User-Owner", org)
	req.Header.Set("X-User-Id", org+"/"+user)
	req.Header.Set("X-User-Name", user)
	resp, err := h.app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", path, resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		t.Fatalf("decode %s: %v (%s)", path, err, body)
	}
}

// TestOSSMeteringAccuracy_JasonBatch_ZeroDriftAndConsistentFloor reproduces
// Jason Perlow's exact batch against the real double-entry SQLite ledger:
//   - $65.00 granted credit ($15 starter + $50 admin grant, Cash: false)
//   - 14 zen6-flash sub-cent calls ($0.15/$0.60 per 1M tokens)
//   - 13 zen6 calls ($0.60/$2.40 per 1M tokens)
//   - zen6-coder and zen6-max calls leaving exactly $62.596421
//
// Proves:
//  1. sum(ledger.rows[].amountUsd) == exact 18-dp balance to the atto-USD (ZERO drift)
//  2. Every sub-cent zen6-flash row exposes exact negative amountUsd (never 0)
//  3. /v1/billing/balance == /v1/billing/credit-balance/breakdown == /v1/billing/tier
//     all floor identically to 6259 cents (ZERO 1-cent mismatch)
//  4. /v1/billing/tier reports prepaidAvailable == 0, grantedAvailable == 6259
//     for granted-only account, and prepaidAvailable > 0 for cash-funded account.
func TestOSSMeteringAccuracy_JasonBatch_ZeroDriftAndConsistentFloor(t *testing.T) {
	tc := ae.NewContext()
	defer tc.Close()

	const grantedOrg = "jperlow"
	const cashOrg = "cashco"
	h := newMeteringHarness(t, grantedOrg, cashOrg)
	ctx := context.Background()

	// Seed $65.00 granted credit ($15 + $50), non-cash.
	if _, err := h.fin.Deposit(ctx, money.DepositInput{
		Org: grantedOrg, Subject: grantedOrg, Amount: money.FromCents(1500), Currency: "usd",
		Notes: "Starter grant", Tags: "starter-credit", Ref: "grant-15", Cash: false,
	}); err != nil {
		t.Fatalf("deposit $15: %v", err)
	}
	if _, err := h.fin.Deposit(ctx, money.DepositInput{
		Org: grantedOrg, Subject: grantedOrg, Amount: money.FromCents(5000), Currency: "usd",
		Notes: "Admin grant", Tags: "grant:admin", Ref: "grant-50", Cash: false,
	}); err != nil {
		t.Fatalf("deposit $50: %v", err)
	}

	// Exact token pricing helper (per 1M tokens).
	mustPrice := func(s string) money.Amount {
		a, err := money.ParseUSD(s)
		if err != nil {
			t.Fatalf("ParseUSD(%q): %v", s, err)
		}
		return a
	}
	totalDebited := money.Zero()
	record := func(ref, model string, amt money.Amount) {
		t.Helper()
		if err := h.fin.RecordUsage(ctx, money.UsageInput{
			Org: grantedOrg, Subject: grantedOrg, Amount: amt, Currency: "usd", Model: model, Ref: ref,
		}); err != nil {
			t.Fatalf("RecordUsage(%s): %v", ref, err)
		}
		totalDebited = totalDebited.Add(amt)
	}

	// 14 zen6-flash sub-cent calls at $0.15/1M in, $0.60/1M out:
	// 3,100 in ($0.000465) + 2,000 out ($0.001200) = $0.001665 per call (Cents() == 0).
	flashIn, flashOut := mustPrice("0.15"), mustPrice("0.60")
	flashPerCall := money.TokenCost(3100, flashIn).Add(money.TokenCost(2000, flashOut))
	if flashPerCall.String() != "0.001665" || flashPerCall.Cents() != 0 {
		t.Fatalf("precondition: flash call = %s (cents=%d), want 0.001665 (cents=0)", flashPerCall, flashPerCall.Cents())
	}
	for i := 1; i <= 14; i++ {
		record(fmt.Sprintf("flash-%02d", i), "zen6-flash", flashPerCall)
	}

	// 13 zen6 calls at $0.60/1M in, $2.40/1M out:
	// 15,000 in ($0.009000) + 4,000 out ($0.009600) = $0.018600 per call.
	zenIn, zenOut := mustPrice("0.60"), mustPrice("2.40")
	zenPerCall := money.TokenCost(15000, zenIn).Add(money.TokenCost(4000, zenOut))
	for i := 1; i <= 13; i++ {
		record(fmt.Sprintf("zen6-%02d", i), "zen6", zenPerCall)
	}

	// zen6-coder ($1.00 / $3.00) + zen6-max ($2.50 / $10.00) bringing total debits
	// to exactly $2.403579 -> remaining balance = $62.596421 (6259.6421 cents!).
	record("coder-01", "zen6-coder", mustPrice("0.738469"))
	record("max-01", "zen6-max", mustPrice("1.400000"))

	wantRemaining := money.FromCents(6500).Sub(totalDebited)
	if wantRemaining.String() != "62.596421" {
		t.Fatalf("fixture remaining = %s, want 62.596421", wantRemaining)
	}

	// 1. Read /v1/billing/ledger and prove ZERO atto-USD drift across every row.
	var ledgerRows []struct {
		ID        string `json:"id"`
		Account   string `json:"account"`
		Cents     int64  `json:"cents"`
		AmountUsd string `json:"amountUsd"`
	}
	h.getJSON(t, "/v1/billing/ledger?range=30d", grantedOrg, "jason", &ledgerRows)
	if len(ledgerRows) != 31 { // 2 deposits + 14 flash + 13 zen6 + 1 coder + 1 max
		t.Fatalf("ledger row count = %d, want 31", len(ledgerRows))
	}
	reconciled := money.Zero()
	subCentRows := 0
	for _, row := range ledgerRows {
		if row.AmountUsd == "" {
			t.Fatalf("ledger row %s missing exact amountUsd", row.ID)
		}
		amt, err := money.ParseUSD(row.AmountUsd)
		if err != nil {
			t.Fatalf("parse ledger row %s amountUsd=%q: %v", row.ID, row.AmountUsd, err)
		}
		reconciled = reconciled.Add(amt)
		if amt.Sign() < 0 && amt.Cmp(money.FromCents(-1)) > 0 {
			if row.AmountUsd != "-0.001665" {
				t.Fatalf("sub-cent row %s amountUsd = %q, want -0.001665", row.ID, row.AmountUsd)
			}
			subCentRows++
		}
	}
	if subCentRows != 14 {
		t.Fatalf("sub-cent zen6-flash rows with exact negative amountUsd = %d, want 14", subCentRows)
	}
	if reconciled.Atto().Cmp(wantRemaining.Atto()) != 0 {
		t.Fatalf("sum(ledger.rows[].amountUsd) = %s (%s atto), want %s (%s atto) — NON-ZERO DRIFT",
			reconciled, reconciled.Atto(), wantRemaining, wantRemaining.Atto())
	}

	// 2. Read /v1/billing/balance, /v1/billing/credit-balance/breakdown, and /v1/billing/tier.
	var bal struct {
		Balance    int64  `json:"balance"`
		Available  int64  `json:"available"`
		Cash       int64  `json:"cash"`
		Credit     int64  `json:"credit"`
		Prepaid    int64  `json:"prepaid"`
		BalanceUsd string `json:"balanceUsd"`
		CashUsd    string `json:"cashUsd"`
		CreditUsd  string `json:"creditUsd"`
	}
	h.getJSON(t, "/v1/billing/balance", grantedOrg, "jason", &bal)

	var breakdown client.CreditBreakdown
	h.getJSON(t, "/v1/billing/credit-balance/breakdown", grantedOrg, "jason", &breakdown)

	var tierResp client.Tier
	h.getJSON(t, "/v1/billing/tier", grantedOrg, "jason", &tierResp)

	// Assert ALL THREE endpoints agree to 6259 cents (FloorMinor, ZERO 1-cent mismatch!).
	if bal.Available != 6259 || bal.Balance != 6259 || bal.Cash != 0 || bal.Credit != 6259 || bal.Prepaid != 0 {
		t.Fatalf("/v1/billing/balance = %+v, want available=6259 cash=0 credit=6259 prepaid=0", bal)
	}
	if bal.BalanceUsd != "62.596421" || bal.CashUsd != "0" || bal.CreditUsd != "62.596421" {
		t.Fatalf("/v1/billing/balance USD = (bal=%q cash=%q credit=%q), want (62.596421, 0, 62.596421)",
			bal.BalanceUsd, bal.CashUsd, bal.CreditUsd)
	}
	if breakdown.Total.Cents != 6259 {
		t.Fatalf("/v1/billing/credit-balance/breakdown total.cents = %d, want 6259", breakdown.Total.Cents)
	}
	tb := tierResp.Balance
	if tb.PrepaidAvailable != 0 {
		t.Fatalf("/v1/billing/tier prepaidAvailable = %d, want 0 (granted credit is NOT prepaid cash)", tb.PrepaidAvailable)
	}
	if tb.CreditsRemaining != 6259 || tb.GrantedAvailable != 6259 {
		t.Fatalf("/v1/billing/tier creditsRemaining=%d grantedAvailable=%d, want 6259", tb.CreditsRemaining, tb.GrantedAvailable)
	}
	if tb.TotalAvailable != 6259 || tb.EffectiveAvailable != 6259 {
		t.Fatalf("/v1/billing/tier totalAvailable=%d effectiveAvailable=%d, want 6259", tb.TotalAvailable, tb.EffectiveAvailable)
	}
	if tb.PrepaidAvailableUsd != "0" || tb.GrantedAvailableUsd != "62.596421" || tb.TotalAvailableUsd != "62.596421" {
		t.Fatalf("/v1/billing/tier USD = (prepaid=%q granted=%q total=%q), want (0, 62.596421, 62.596421)",
			tb.PrepaidAvailableUsd, tb.GrantedAvailableUsd, tb.TotalAvailableUsd)
	}

	// 3. Cash-funded org: $50.00 paid cash minus $1.234567 usage = $48.765433 -> prepaidAvailable == 4876.
	if _, err := h.fin.Deposit(ctx, money.DepositInput{
		Org: cashOrg, Subject: cashOrg, Amount: money.FromCents(5000), Currency: "usd",
		Notes: "Card top-up", Tags: "topup", Ref: "stripe-ch-1", Cash: true,
	}); err != nil {
		t.Fatalf("deposit cash: %v", err)
	}
	if err := h.fin.RecordUsage(ctx, money.UsageInput{
		Org: cashOrg, Subject: cashOrg, Amount: mustPrice("1.234567"), Currency: "usd",
		Model: "zen6-max", Ref: "cash-use-1",
	}); err != nil {
		t.Fatalf("record cash usage: %v", err)
	}
	var cashTier client.Tier
	h.getJSON(t, "/v1/billing/tier", cashOrg, "buyer", &cashTier)
	if cashTier.Balance.PrepaidAvailable != 4876 || cashTier.Balance.GrantedAvailable != 0 || cashTier.Balance.TotalAvailable != 4876 {
		t.Fatalf("cash org tier balance = %+v, want prepaid=4876 granted=0 total=4876", cashTier.Balance)
	}
	if cashTier.Balance.PrepaidAvailableUsd != "48.765433" {
		t.Fatalf("cash org prepaidAvailableUsd = %q, want 48.765433", cashTier.Balance.PrepaidAvailableUsd)
	}
}

// TestOSSAllowanceAndMonthlyPlanPAYGMetering proves all three billing planes:
//  1. Free plan (no credit) -> bounded /v1/allowance (limit=50), decrements
//     accurately call-by-call and refuses call 51.
//  2. Free plan + granted credit -> unbounded /v1/allowance (limit=0) and
//     exact atto-USD debiting from granted credit.
//  3. Paid monthly plan (Pro / Enterprise) + prepaid cash -> tier resolves to
//     Pro/Enterprise, /v1/allowance is unbounded (limit=0), and pay-as-you-go
//     overage debits are exact to the atto-USD with zero ledger drift.
func TestOSSAllowanceAndMonthlyPlanPAYGMetering(t *testing.T) {
	tc := ae.NewContext()
	defer tc.Close()

	const (
		freeNoCreditOrg = "free-broke"
		freeFundedOrg   = "free-funded"
		proOrg          = "pro-monthly"
		entOrg          = "ent-monthly"
	)
	h := newMeteringHarness(t, freeNoCreditOrg, freeFundedOrg, proOrg, entOrg)
	ctx := context.Background()

	// Seed subscriptions for paid monthly plan orgs.
	seedSubscription(t, h.orgs[proOrg], proOrg, "dev")
	seedSubscription(t, h.orgs[entOrg], entOrg, "enterprise")

	// 1. Free plan (no credit): /v1/allowance is bounded at limit=50 and decrements accurately.
	var freeAllow client.Allowance
	h.getJSON(t, "/v1/allowance", freeNoCreditOrg, "u1", &freeAllow)
	if freeAllow.Limit != 50 || freeAllow.Used != 0 {
		t.Fatalf("free no-credit allowance = %+v, want limit=50 used=0", freeAllow)
	}
	for i := int64(1); i <= 50; i++ {
		out, err := allowancepeer.AllowanceTake(cloud.For(ctx, freeNoCreditOrg), &client.AllowanceIn{
			Subject: freeNoCreditOrg + "/u1", Payer: freeNoCreditOrg,
		})
		if err != nil {
			t.Fatalf("AllowanceTake %d: %v", i, err)
		}
		if out.Spent || out.Used != i || out.Limit != 50 {
			t.Fatalf("call %d: got %+v, want admitted used=%d limit=50", i, out, i)
		}
	}
	over, err := allowancepeer.AllowanceTake(cloud.For(ctx, freeNoCreditOrg), &client.AllowanceIn{
		Subject: freeNoCreditOrg + "/u1", Payer: freeNoCreditOrg,
	})
	if err != nil {
		t.Fatalf("AllowanceTake 51: %v", err)
	}
	if !over.Spent || over.Used != 50 || over.Limit != 50 {
		t.Fatalf("call 51: got %+v, want spent=true used=50 limit=50", over)
	}

	// 2. Free plan + granted credit: /v1/allowance becomes unbounded (limit=0) and debits exact atto-USD.
	if _, err := h.fin.Deposit(ctx, money.DepositInput{
		Org: freeFundedOrg, Subject: freeFundedOrg, Amount: money.FromCents(1000), Currency: "usd",
		Notes: "Starter credit", Tags: "starter-credit", Ref: "free-grant-1", Cash: false,
	}); err != nil {
		t.Fatalf("deposit freeFundedOrg: %v", err)
	}
	var fundedAllow client.Allowance
	h.getJSON(t, "/v1/allowance", freeFundedOrg, "u2", &fundedAllow)
	if fundedAllow.Limit != 0 {
		t.Fatalf("free+credit allowance limit = %d, want 0 (unbounded)", fundedAllow.Limit)
	}
	debit, _ := money.ParseUSD("0.003456")
	if err := h.fin.RecordUsage(ctx, money.UsageInput{
		Org: freeFundedOrg, Subject: freeFundedOrg, Amount: debit, Currency: "usd",
		Model: "zen6-flash", Ref: "free-funded-use-1",
	}); err != nil {
		t.Fatalf("RecordUsage freeFundedOrg: %v", err)
	}
	var fundedTier client.Tier
	h.getJSON(t, "/v1/billing/tier", freeFundedOrg, "u2", &fundedTier)
	if fundedTier.Tier.Name != "free" || fundedTier.Balance.PrepaidAvailable != 0 || fundedTier.Balance.GrantedAvailable != 999 || fundedTier.Balance.GrantedAvailableUsd != "9.996544" {
		t.Fatalf("free+credit tier = %+v, want tier=free prepaid=0 granted=999 (9.996544)", fundedTier)
	}

	// 3. Paid monthly plans (Pro & Enterprise) + PAYG overage metering exact to atto-USD.
	for _, tc := range []struct {
		org, wantTier string
		cashCents     int64
		overageUSD    string
		wantFloor     int64
		wantUSD       string
	}{
		{proOrg, "pro", 10000, "12.345678", 8765, "87.654322"},
		{entOrg, "enterprise", 50000, "0.000999", 49999, "499.999001"},
	} {
		if _, err := h.fin.Deposit(ctx, money.DepositInput{
			Org: tc.org, Subject: tc.org, Amount: money.FromCents(tc.cashCents), Currency: "usd",
			Notes: "Prepaid top-up", Tags: "topup", Ref: "topup-" + tc.org, Cash: true,
		}); err != nil {
			t.Fatalf("deposit %s: %v", tc.org, err)
		}
		ov, _ := money.ParseUSD(tc.overageUSD)
		if err := h.fin.RecordUsage(ctx, money.UsageInput{
			Org: tc.org, Subject: tc.org, Amount: ov, Currency: "usd",
			Model: "zen6-max", Ref: "payg-overage-" + tc.org,
		}); err != nil {
			t.Fatalf("overage %s: %v", tc.org, err)
		}

		var allow client.Allowance
		h.getJSON(t, "/v1/allowance", tc.org, "member", &allow)
		if allow.Limit != 0 {
			t.Fatalf("%s allowance limit = %d, want 0 (unbounded)", tc.org, allow.Limit)
		}

		var tier client.Tier
		h.getJSON(t, "/v1/billing/tier", tc.org, "member", &tier)
		if tier.Tier.Name != tc.wantTier {
			t.Fatalf("%s tier = %q, want %q", tc.org, tier.Tier.Name, tc.wantTier)
		}
		if tier.Balance.PrepaidAvailable != tc.wantFloor || tier.Balance.GrantedAvailable != 0 || tier.Balance.TotalAvailable != tc.wantFloor {
			t.Fatalf("%s balance = %+v, want prepaid=%d granted=0 total=%d", tc.org, tier.Balance, tc.wantFloor, tc.wantFloor)
		}
		if tier.Balance.PrepaidAvailableUsd != tc.wantUSD {
			t.Fatalf("%s prepaidAvailableUsd = %q, want %q", tc.org, tier.Balance.PrepaidAvailableUsd, tc.wantUSD)
		}

		// Reconcile ledger rows exact to the atto-USD.
		var rows []struct {
			AmountUsd string `json:"amountUsd"`
		}
		h.getJSON(t, "/v1/billing/ledger?range=30d", tc.org, "member", &rows)
		sum := money.Zero()
		for _, r := range rows {
			a, err := money.ParseUSD(r.AmountUsd)
			if err != nil {
				t.Fatalf("%s parse amountUsd %q: %v", tc.org, r.AmountUsd, err)
			}
			sum = sum.Add(a)
		}
		wantExact, _ := money.ParseUSD(tc.wantUSD)
		if sum.Atto().Cmp(wantExact.Atto()) != 0 {
			t.Fatalf("%s ledger sum = %s, want %s", tc.org, sum, wantExact)
		}
	}
}
