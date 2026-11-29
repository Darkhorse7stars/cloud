package books

import (
	"context"
	"database/sql"
	"testing"

	"github.com/hanzoai/cloud/finance"
	"github.com/hanzoai/cloud/internal/sqltest"
)

// Second review, finding 1. A usage entry and its cost accrual posted before references
// existed; a later delivery links the entry but the accrual never reaches it (the cost
// client no longer answers). The read must not show revenue with no COGS.
func TestAnUnlinkedCostAccrualMakesTheReadIncomplete(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		use := commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-01T00:00:00Z"}
		rv, _ := ruleFor(use)
		cv, ok := cogsVoucher(use, 2500)
		if !ok {
			t.Fatal("cogs")
		}
		for _, v := range []Voucher{rv, cv} {
			if posted, err := st.post(ctx, v, RoundOffAllowance); err != nil || !posted {
				t.Fatalf("seed: %v %v", posted, err)
			}
		}
		// A delivery with no cost figure links the entry and not its accrual.
		ingestAll(t, st, nil, use)
		if c, err := contributionOf(ctx, st, "ord-1"); err == nil {
			t.Fatalf("revenue with its cost accrual unlinked must be refused, got contribution=%d cogs=%d", c.ContributionCents, c.COGS.Cents)
		}
	})
}

// Second review, finding 2. Only a payment's ref carries a #<n> attempt suffix
// (finance/draw.go). Two usage acts "job#1" and "job#2" are two acts, not one.
func TestUsageRefsWithAHashAreNotCollapsed(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		ingestAll(t, st, nil,
			commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 100, Tags: "job#1", CreatedAt: "2026-07-01T00:00:00Z"},
			commerceTxn{ID: "use-2", Kind: finance.KindUsage, Amount: 200, Tags: "job#2", CreatedAt: "2026-07-02T00:00:00Z"},
		)
		c, err := contributionOf(ctx, st, "job#1")
		if err != nil || c.Revenue.Cents != 100 || len(c.Vouchers) != 1 {
			t.Fatalf("job#1 is its own act: %+v err=%v", c, err)
		}
		c, err = contributionOf(ctx, st, "job#2")
		if err != nil || c.Revenue.Cents != 200 {
			t.Fatalf("job#2 is its own act: %+v err=%v", c, err)
		}
	})
}

// Second review, finding 5. A store whose voucher_ref has the first commit's three columns
// is migrated in place: the columns are added, the old rows (which cannot be placed) are
// dropped so the read reports them unlinked, and linking and reading then work.
func TestAnOldVoucherRefTableIsMigrated(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		ingestAll(t, st, nil, commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-01T00:00:00Z"})
		for _, q := range []string{
			`DROP TABLE voucher_ref`,
			`CREATE TABLE voucher_ref (source_kind TEXT NOT NULL, source_id TEXT NOT NULL, ref TEXT NOT NULL, PRIMARY KEY (source_kind, source_id))`,
			`INSERT INTO voucher_ref VALUES ('commerce_txn','use-1','ord-1')`,
		} {
			if _, err := st.db.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := st.d.Migrate(ctx, st.db, func(tx *sql.Tx) error { return st.migrate(ctx, tx) }); err != nil {
			t.Fatalf("migrate the old shape: %v", err)
		}
		if c, err := contributionOf(ctx, st, "ord-1"); err == nil {
			t.Fatalf("old rows cannot be placed, so the read must report incomplete, got %+v", c)
		}
		// The next delivery of that entry links it under the new shape.
		ingestAll(t, st, nil, commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-01T00:00:00Z"})
		c, err := contributionOf(ctx, st, "ord-1")
		if err != nil || c.Revenue.Cents != 4000 {
			t.Fatalf("after relinking: %+v err=%v", c, err)
		}
	})
}

// Second review, finding 4. A link that cannot be written does not fail the delivery, and
// it is told to the caller's log instead of vanishing.
func TestALinkFailureIsToldNotSwallowed(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		if _, err := st.db.ExecContext(ctx, `DROP TABLE voucher_ref`); err != nil {
			t.Fatal(err)
		}
		var told []error
		src := &fakeSource{live: []commerceTxn{{ID: "use-1", Kind: finance.KindUsage, Amount: 4000, Tags: "ord-1", CreatedAt: "2026-07-01T00:00:00Z"}}}
		n, err := ingestOrgWith(ctx, src, nil, st, "acme", false, func(err error) { told = append(told, err) })
		if err != nil || n != 1 {
			t.Fatalf("a link failure must not fail the delivery: posted=%d err=%v", n, err)
		}
		if len(told) != 1 {
			t.Fatalf("the failure must be told once, got %v", told)
		}
	})
}

// Third check. The retry reading (suffix stripped) is for payments only. Usage "job" and
// usage "job#2" are two acts: asking for either gives that act alone, never the sum.
func TestAStrippedBaseOnlyReadsPaymentEntries(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		st := newBookStore(t, "books")
		ingestAll(t, st, nil,
			commerceTxn{ID: "use-1", Kind: finance.KindUsage, Amount: 100, Tags: "job", CreatedAt: "2026-07-01T00:00:00Z"},
			commerceTxn{ID: "use-2", Kind: finance.KindUsage, Amount: 200, Tags: "job#2", CreatedAt: "2026-07-02T00:00:00Z"},
		)
		for ask, want := range map[string]int64{"job": 100, "job#2": 200} {
			c, err := contributionOf(ctx, st, ask)
			if err != nil || c.Revenue.Cents != want || len(c.Vouchers) != 1 {
				t.Fatalf("%s must read its own act (%d) alone: %+v err=%v", ask, want, c, err)
			}
		}
	})
}
