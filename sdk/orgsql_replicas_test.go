package cloud

import (
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/principal"
)

// Two instances serve one org at the same time from hanzo-sql, with no owner between
// them: every write either made is there for both to read.
func TestTwoInstancesServeTheSameOrgConcurrently(t *testing.T) {
	sqltest.Server(t)
	var runsA, runsB atomic.Int32
	a := NewOrgStore(Base{DataDir: t.TempDir()}, "flags", openCounted(&runsA))
	b := NewOrgStore(Base{DataDir: t.TempDir()}, "flags", openCounted(&runsB))
	t.Cleanup(func() { _ = a.CloseAll(); _ = b.CloseAll() })

	ns := principal.MustOrgNamespace("acme", "")
	const writers, each = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, 2*writers)
	for w := range writers {
		for _, inst := range []*OrgStore[*sql.DB]{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range each {
					st, err := inst.For(ns)
					if err != nil {
						errs <- err
						return
					}
					if _, err := st.Exec(`INSERT INTO rows (v) VALUES ($1)`, w*1000+i); err != nil {
						errs <- fmt.Errorf("writer %d: %w", w, err)
						return
					}
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	for name, inst := range map[string]*OrgStore[*sql.DB]{"a": a, "b": b} {
		st, err := inst.For(ns)
		if err != nil {
			t.Fatal(err)
		}
		var n, distinct int
		if err := st.QueryRow(`SELECT count(*), count(DISTINCT v) FROM rows`).Scan(&n, &distinct); err != nil {
			t.Fatal(err)
		}
		if want := 2 * writers * each; n != want || distinct != writers*each {
			t.Fatalf("instance %s reads %d rows (%d distinct), want %d (%d distinct)", name, n, distinct, want, writers*each)
		}
	}
}
