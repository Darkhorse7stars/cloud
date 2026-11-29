package books

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/hanzoai/cloud/finance"
	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/hanzoai/cloud/sdk/principal"
)

func ingestAll(t *testing.T, st *store, cost costSource, txns ...commerceTxn) {
	t.Helper()
	if _, err := ingestOrg(context.Background(), &fakeSource{live: txns}, cost, st, "acme", false); err != nil {
		t.Fatalf("ingest: %v", err)
	}
}

func sumComponents(c Contribution) int64 {
	return c.Revenue.Cents - c.Refunds.Cents - c.COGS.Cents - c.OtherCosts.Cents
}

// A usage sale and its refund are two ledger entries under ONE reference
// (the refund's ref is "refund:<ref>"). Booked, the trial balance stays balanced and
// the order's contribution nets to zero revenue.
func TestPaidThenRefundedOrderNetsToZero(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		ingestAll(t, st, nil,
			commerceTxn{ID: "dep-1", Kind: finance.KindDeposit, Amount: 9000, Tags: "pay-1", CreatedAt: "2026-07-01T00:00:00Z"},
			commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-02T00:00:00Z"},
			commerceTxn{ID: "use-2", Kind: finance.KindUsage, Amount: -4000, Tags: "refund:ord-1", CreatedAt: "2026-07-03T00:00:00Z"},
		)
		tb, err := trialBalance(ctx, st, "", "")
		if err != nil || !tb.Balanced {
			t.Fatalf("trial balance must stay balanced: err=%v tb=%+v", err, tb)
		}
		c, err := contributionOf(ctx, st, "ord-1")
		if err != nil {
			t.Fatalf("contribution: %v", err)
		}
		if c.Revenue.Cents != 4000 || c.Refunds.Cents != 4000 {
			t.Fatalf("want revenue 4000 and refunds 4000, got %d / %d", c.Revenue.Cents, c.Refunds.Cents)
		}
		if c.ContributionCents != 0 {
			t.Fatalf("a refunded order must net to zero, got %d", c.ContributionCents)
		}
		// Asking by the refund's own spelling reads the same order.
		c2, err := contributionOf(ctx, st, "refund:ord-1")
		if err != nil || c2.Ref != "ord-1" || c2.ContributionCents != 0 {
			t.Fatalf("refund spelling must resolve to the order: %+v %v", c2, err)
		}
	})
}

// A top-up refunded by reversal ("reverse:<entry id>") books no revenue at all and
// the trial balance stays balanced.
func TestToppedUpThenReversedKeepsBooksBalanced(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		ingestAll(t, st, nil,
			commerceTxn{ID: "dep-1", Kind: finance.KindDeposit, Amount: 5000, Tags: "pay-1", CreatedAt: "2026-07-01T00:00:00Z"},
			commerceTxn{ID: "dep-2", Kind: finance.KindDeposit, Amount: -5000, Tags: "reverse:dep-1", CreatedAt: "2026-07-02T00:00:00Z"},
		)
		tb, _ := trialBalance(ctx, st, "", "")
		if !tb.Balanced {
			t.Fatalf("unbalanced after reversal")
		}
		c, err := contributionOf(ctx, st, "pay-1")
		if err != nil {
			t.Fatalf("contribution: %v", err)
		}
		if c.Revenue.Cents != 0 || c.Refunds.Cents != 0 || c.ContributionCents != 0 {
			t.Fatalf("a reversed top-up recognizes nothing: %+v", c)
		}
		if len(c.Vouchers) != 2 {
			t.Fatalf("both the deposit and its reversal must trace, got %d", len(c.Vouchers))
		}
	})
}

// The same source delivered twice posts once, and the reference link is idempotent.
func TestSameSourceDeliveredTwicePostsOnce(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		src := &fakeSource{live: []commerceTxn{
			{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-02T00:00:00Z"},
		}}
		first, err := ingestOrg(ctx, src, nil, st, "acme", false)
		if err != nil || first != 1 {
			t.Fatalf("first delivery: posted=%d err=%v", first, err)
		}
		second, err := ingestOrg(ctx, src, nil, st, "acme", false)
		if err != nil || second != 0 {
			t.Fatalf("second delivery must post nothing: posted=%d err=%v", second, err)
		}
		c, err := contributionOf(ctx, st, "ord-1")
		if err != nil || c.Revenue.Cents != 4000 || len(c.Revenue.Vouchers) != 1 {
			t.Fatalf("revenue counted once: %+v err=%v", c, err)
		}
	})
}

// Components sum exactly in integer cents, each lists the vouchers it came from,
// and the matched cost accrual under the same reference is the order's COGS.
func TestContributionComponentsSumAndTrace(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		ingestAll(t, st, &fakeCost{perTxn: map[string]int64{"use-1": 2501}},
			commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4001, Tags: "ord-1", CreatedAt: "2026-07-02T00:00:00Z"},
			commerceTxn{ID: "use-9", Kind: finance.KindUsage, Amount: 777, Tags: "ord-other", CreatedAt: "2026-07-02T02:00:00Z"},
		)
		c, err := contributionOf(ctx, st, "ord-1")
		if err != nil {
			t.Fatalf("contribution: %v", err)
		}
		if c.Revenue.Cents != 4001 || c.COGS.Cents != 2501 || c.OtherCosts.Cents != 0 {
			t.Fatalf("components: %+v", c)
		}
		if c.ContributionCents != 1500 || c.ContributionCents != sumComponents(c) {
			t.Fatalf("contribution %d must equal the exact sum of components %d", c.ContributionCents, sumComponents(c))
		}
		for name, comp := range map[string]Component{"revenue": c.Revenue, "cogs": c.COGS} {
			if len(comp.Vouchers) != 1 || comp.Vouchers[0].ID == 0 || comp.Vouchers[0].SourceID == "" {
				t.Fatalf("%s must list its source voucher: %+v", name, comp.Vouchers)
			}
		}
		if c.COGS.Vouchers[0].SourceKind != "cogs_accrual" || c.Revenue.Vouchers[0].SourceKind != "commerce_txn" {
			t.Fatalf("voucher kinds: %+v %+v", c.Revenue.Vouchers, c.COGS.Vouchers)
		}
		if c.Attribution.Confidence != "unknown" {
			t.Fatalf("attribution must be unknown without a real input, got %q", c.Attribution.Confidence)
		}
	})
}

// A promotional grant is a cost actually posted under the reference, so it is listed.
func TestPromoGrantIsAnOtherCost(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		st := newBookStore(t, "books")
		ingestAll(t, st, nil,
			commerceTxn{ID: "g-1", Kind: finance.KindDeposit, Amount: 500, Tags: "grant:starter", CreatedAt: "2026-07-01T00:00:00Z"},
		)
		c, err := contributionOf(context.Background(), st, "grant:starter")
		if err != nil || c.OtherCosts.Cents != 500 || c.ContributionCents != -500 {
			t.Fatalf("grant cost: %+v err=%v", c, err)
		}
	})
}

// An unknown reference is 404, and one org's books never answer for another's.
func TestContributionIsPerOrgAndUnknownIsNotFound(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)
		st, err := mounted.live.For(principal.MustOrgNamespace("acme", ""))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		ingestAll(t, st, nil,
			commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-02T00:00:00Z"})

		code, cache, body := hit(t, app, http.MethodGet, "/v1/finance/contribution?ref=ord-1", "acme", nil)
		if code != http.StatusOK || cache != "no-store" {
			t.Fatalf("owner read: %d %q %s", code, cache, body)
		}
		var got Contribution
		if err := json.Unmarshal(body, &got); err != nil || got.Revenue.Cents != 4000 || got.Attribution.Confidence != "unknown" {
			t.Fatalf("owner body: %s err=%v", body, err)
		}
		if code, _, body := hit(t, app, http.MethodGet, "/v1/finance/contribution?ref=ord-1", "other", nil); code != http.StatusNotFound {
			t.Fatalf("other org must get 404, got %d %s", code, body)
		}
		if code, _, _ := hit(t, app, http.MethodGet, "/v1/finance/contribution?ref=ord-1", "", nil); code != http.StatusUnauthorized {
			t.Fatalf("no principal must be 401, got %d", code)
		}
		if code, _, _ := hit(t, app, http.MethodGet, "/v1/finance/contribution", "acme", nil); code != http.StatusBadRequest {
			t.Fatalf("missing ref must be 400, got %d", code)
		}
	})
}
