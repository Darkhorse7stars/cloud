package cloud

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/principal"
)

// A PostgreSQL store is a facade on the shared pool: closing it frees nothing and
// breaks every module that keeps the handle. A store held across a reclaim sweep,
// with the bound and the idle deadline forced as low as they go, stays usable.
func TestSQLStoreHeldAcrossReclaimStaysUsable(t *testing.T) {
	sqltest.Server(t)
	var runs atomic.Int32
	stores := NewOrgStore(Base{DataDir: t.TempDir()}, "flags", openCounted(&runs))
	stores.maxOpen = 1
	stores.idleAfter = time.Nanosecond
	t.Cleanup(func() { _ = stores.CloseAll() })

	held, err := stores.For(principal.MustOrgNamespace("held", ""))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		if _, err := stores.For(principal.MustOrgNamespace(fmt.Sprintf("other%d", i), "")); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(10 * time.Millisecond)
	stores.reclaim()
	if _, err := held.Exec(`INSERT INTO rows (v) VALUES (1)`); err != nil {
		t.Fatalf("held store after reclaim: %v", err)
	}
	again, err := stores.For(principal.MustOrgNamespace("held", ""))
	if err != nil || again != held {
		t.Fatalf("For returned a different handle after reclaim: %v", err)
	}
	if n := stores.evictions.Load(); n != 0 {
		t.Fatalf("evictions = %d, want 0 in PostgreSQL mode", n)
	}
}

// Stores for many orgs share one bounded pool: the backends the pool holds do not
// grow with the number of orgs.
func TestSQLStoreBackendsDoNotGrowWithOrgs(t *testing.T) {
	sqltest.Server(t)
	var runs atomic.Int32
	stores := NewOrgStore(Base{DataDir: t.TempDir()}, "flags", openCounted(&runs))
	t.Cleanup(func() { _ = stores.CloseAll() })

	touch := func(from, to int) {
		for i := from; i < to; i++ {
			st, err := stores.For(principal.MustOrgNamespace(fmt.Sprintf("org%d", i), ""))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Exec(`INSERT INTO rows (v) VALUES ($1)`, i); err != nil {
				t.Fatal(err)
			}
		}
	}
	touch(0, 5)
	few := postgres.SharedMetrics()
	touch(5, 60)
	many := postgres.SharedMetrics()
	t.Logf("5 orgs: %+v\n60 orgs: %+v", few, many)
	if many.TotalOpenConns > few.TotalOpenConns+1 { // sequential use: one in-flight checkout at most more
		t.Fatalf("shared pool open connections grew with orgs: %d at 5 orgs, %d at 60", few.TotalOpenConns, many.TotalOpenConns)
	}
}
