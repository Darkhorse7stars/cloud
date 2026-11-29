package books

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/hanzoai/cloud/finance"
	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/hanzoai/cloud/sdk/principal"
)

// Review finding 1. Commerce sends only its newest page, so a voucher posted before
// references were kept can be older than anything a sync will ever link. The refund is
// new and linked; the sale is old and not. Reading the group as it stands says
// "revenue 0, refunds 4000, contribution -4000" while the GL nets to zero. The read
// must refuse to answer rather than give that figure.
func TestAnOldUnlinkedVoucherMakesTheReadIncomplete(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		// The sale, posted the way it was before references: straight through the choke point.
		old, ok := ruleFor(commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-01-01T00:00:00Z"})
		if !ok {
			t.Fatal("rule")
		}
		if posted, err := st.post(ctx, old, RoundOffAllowance); err != nil || !posted {
			t.Fatalf("seed old voucher: %v %v", posted, err)
		}
		ingestAll(t, st, nil, commerceTxn{ID: "use-2", Kind: finance.KindUsage, Amount: -4000, Tags: "refund:ord-1", CreatedAt: "2026-07-03T00:00:00Z"})

		c, err := contributionOf(ctx, st, "ord-1")
		if err == nil {
			t.Fatalf("answered with a figure over a ledger it cannot see all of: contribution=%d revenue=%d refunds=%d",
				c.ContributionCents, c.Revenue.Cents, c.Refunds.Cents)
		}
	})
}

// Review finding 2. A payment refunded and asked again posts as "<ref>#<n>" and its
// refund as "refund:<ref>#<n>" (finance/draw.go). Paid, refunded, paid again is 4000.
func TestARetryAfterARefundJoinsTheGroup(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		ingestAll(t, st, nil,
			commerceTxn{ID: "use-1", Kind: finance.KindPayment, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-01T00:00:00Z"},
			commerceTxn{ID: "use-2", Kind: finance.KindPayment, Amount: -4000, Tags: "refund:ord-1", CreatedAt: "2026-07-02T00:00:00Z"},
			commerceTxn{ID: "use-3", Kind: finance.KindPayment, Amount: 4000, Tags: "ord-1#1", CreatedAt: "2026-07-03T00:00:00Z"},
		)
		for _, ask := range []string{"ord-1", "ord-1#1", "refund:ord-1"} {
			c, err := contributionOf(ctx, st, ask)
			if err != nil {
				t.Fatalf("%s: %v", ask, err)
			}
			if c.Revenue.Cents != 8000 || c.Refunds.Cents != 4000 || c.ContributionCents != 4000 || len(c.Vouchers) != 3 {
				t.Fatalf("%s: want revenue 8000 refunds 4000 contribution 4000 over 3 vouchers, got %+v", ask, c)
			}
		}
		// The second attempt refunded too: the refund spells "refund:<ref>#<n>".
		ingestAll(t, st, nil, commerceTxn{ID: "use-4", Kind: finance.KindPayment, Amount: -4000, Tags: "refund:ord-1#1", CreatedAt: "2026-07-04T00:00:00Z"})
		c, err := contributionOf(ctx, st, "ord-1")
		if err != nil || c.ContributionCents != 0 || len(c.Vouchers) != 4 {
			t.Fatalf("both attempts refunded must net to zero over 4 vouchers: %+v err=%v", c, err)
		}
	})
}

// Review finding 3. A ref is unique per (kind, wallet), not per org. A usage row and a
// payment row sharing one are two acts and must not be added together, and an entry
// whose id merely equals the ref is not that reference.
func TestASharedRefIsAmbiguousNotSummed(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		ingestAll(t, st, nil,
			commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-01T00:00:00Z"},
			commerceTxn{ID: "pay-1", Kind: finance.KindPayment, Amount: 900, Tags: "ord-1", CreatedAt: "2026-07-01T01:00:00Z"},
		)
		if c, err := contributionOf(ctx, st, "ord-1"); err == nil {
			t.Fatalf("two kinds under one ref must be refused, got %+v", c)
		}
	})
}

func TestTwoEntriesOfOneKindUnderOneRefAreAmbiguous(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		// Two wallets: the same (kind, ref) twice, which the ledger allows.
		ingestAll(t, st, nil,
			commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-01T00:00:00Z"},
			commerceTxn{ID: "use-2", Kind: finance.KindUsage, Amount: 700, Tags: "ord-1", CreatedAt: "2026-07-01T01:00:00Z"},
		)
		if c, err := contributionOf(ctx, st, "ord-1"); err == nil {
			t.Fatalf("one (kind, ref) twice must be refused, got %+v", c)
		}
	})
}

func TestAnEntryIdIsNotAReference(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		st := newBookStore(t, "books")
		ingestAll(t, st, nil, commerceTxn{ID: "ord-1", Kind: finance.KindUsage, Amount: 4000, Tags: "other", CreatedAt: "2026-07-01T00:00:00Z"})
		if c, err := contributionOf(context.Background(), st, "ord-1"); err == nil {
			t.Fatalf("an entry whose id equals the asked ref is not that reference: %+v", c)
		}
	})
}

// Review finding 4. A ref the store will not keep must never fail or stall posting: the
// voucher posts exactly as it did before references existed.
func TestARefTheStoreRefusesStillPosts(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		src := &fakeSource{live: []commerceTxn{
			{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "bad\x00ref", Notes: "memo", CreatedAt: "2026-07-01T00:00:00Z"},
			{ID: "use-2", Kind: finance.KindUsage, Amount: 100, Tags: "ord-2", CreatedAt: "2026-07-02T00:00:00Z"},
		}}
		n, err := ingestOrg(ctx, src, nil, st, "acme", false)
		if err != nil || n != 2 {
			t.Fatalf("a refused ref must not fail posting: posted=%d err=%v", n, err)
		}
		tb, _ := trialBalance(ctx, st, "", "")
		if !tb.Balanced {
			t.Fatalf("unbalanced")
		}
		c, err := contributionOf(ctx, st, "ord-2")
		if err != nil || c.Revenue.Cents != 100 {
			t.Fatalf("the next row must still read: %+v err=%v", c, err)
		}
	})
}

// The wire answers: incomplete and ambiguous are 409 with a code and the facts.
func TestRefusalsAreCodedConflicts(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)
		st, err := mounted.live.For(principal.MustOrgNamespace("acme", ""))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		ingestAll(t, st, nil,
			commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-01T00:00:00Z"},
			commerceTxn{ID: "pay-1", Kind: finance.KindPayment, Amount: 900, Tags: "ord-1", CreatedAt: "2026-07-01T01:00:00Z"},
		)
		code, _, body := hit(t, app, http.MethodGet, "/v1/finance/contribution?ref=ord-1", "acme", nil)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		if code != http.StatusConflict || p["code"] != "ambiguous_ref" || p["owners"] == nil {
			t.Fatalf("ambiguous: %d %s", code, body)
		}

		old, _ := ruleFor(commerceTxn{ID: "use-0", Kind: finance.KindUsage, Amount: 5, Tags: "ord-0", CreatedAt: "2026-01-01T00:00:00Z"})
		if _, err := st.post(context.Background(), old, RoundOffAllowance); err != nil {
			t.Fatal(err)
		}
		code, _, body = hit(t, app, http.MethodGet, "/v1/finance/contribution?ref=ord-1", "acme", nil)
		p = nil
		_ = json.Unmarshal(body, &p)
		if code != http.StatusConflict || p["code"] != "incomplete_references" || p["unlinked"] == nil {
			t.Fatalf("incomplete: %d %s", code, body)
		}
	})
}

// Review finding 5. A group still growing at the round bound is refused, not read short,
// and a group larger than one IN list reads the same as one that fits in it.
func TestAGroupPastTheRoundBoundIsRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		st := newBookStore(t, "books")
		ingestAll(t, st, nil,
			commerceTxn{ID: "dep-1", Kind: finance.KindDeposit, Amount: 5000, Tags: "pay-1", CreatedAt: "2026-07-01T00:00:00Z"},
			commerceTxn{ID: "dep-2", Kind: finance.KindDeposit, Amount: -5000, Tags: "reverse:dep-1", CreatedAt: "2026-07-02T00:00:00Z"},
		)
		old := maxRounds
		t.Cleanup(func() { maxRounds = old })
		maxRounds = 1
		if c, err := contributionOf(context.Background(), st, "pay-1"); !errors.Is(err, errTooLarge) {
			t.Fatalf("a closure cut short must be an error, got %+v err=%v", c, err)
		}
	})
}

func TestALargeGroupReadsTheSameChunked(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		var txns []commerceTxn
		for i := 0; i < 25; i++ {
			at := fmt.Sprintf("2026-07-01T00:%02d:00Z", i)
			txns = append(txns,
				commerceTxn{ID: fmt.Sprintf("u%02d", i), Kind: finance.KindPayment, Amount: 100, Tags: fmt.Sprintf("ord-1#%d", i), CreatedAt: at},
				commerceTxn{ID: fmt.Sprintf("r%02d", i), Kind: finance.KindPayment, Amount: -40, Tags: fmt.Sprintf("refund:ord-1#%d", i), CreatedAt: at})
		}
		ingestAll(t, st, nil, txns...)
		whole, err := contributionOf(ctx, st, "ord-1")
		if err != nil {
			t.Fatal(err)
		}
		old := inChunk
		t.Cleanup(func() { inChunk = old })
		inChunk = 3
		small, err := contributionOf(ctx, st, "ord-1")
		if err != nil {
			t.Fatal(err)
		}
		if whole.ContributionCents != 25*60 || !reflect.DeepEqual(whole, small) || len(small.Vouchers) != 50 {
			t.Fatalf("chunked read differs: whole=%d small=%d vouchers=%d", whole.ContributionCents, small.ContributionCents, len(small.Vouchers))
		}
	})
}
