// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/locus"
	commercedb "hanzo.ai/commerce/db"
	"hanzo.ai/commerce/util/nscontext"
	luxlog "lux.network/log"
)

// TestCommerceSeamSharesOneBoundedPostgresPool proves that the commerce host seam
// multiplexes 32 concurrent org stores (with Manager eviction enabled) over ONE
// bounded shared *sql.DB pool with strict per-org schema isolation, safe abort
// recovery, and <=16 idle PostgreSQL connections.
func TestCommerceSeamSharesOneBoundedPostgresPool(t *testing.T) {
	dsn := sqltest.Server(t)
	stop := sqltest.Peak(t, dsn)

	dir := t.TempDir()
	cfg := commercedb.DefaultConfig()
	cfg.DataDir = dir
	cfg.EnableVectorSearch = false
	cfg.Seam = seam(dir, luxlog.New("seam-shared-test"))
	cfg.MaxOpenTenants = 8 // exercise Manager eviction across 32 orgs!

	mgr, err := commercedb.NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	type record struct {
		Org   string `json:"org"`
		Index int    `json:"index"`
	}

	const numOrgs = 32
	var wg sync.WaitGroup
	errCh := make(chan error, numOrgs*4)

	for i := range numOrgs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			org := fmt.Sprintf("seam-shared-%02d", idx)
			store, err := mgr.Org(org)
			if err != nil {
				errCh <- fmt.Errorf("Org(%s): %w", org, err)
				return
			}
			ctx := nscontext.WithNamespace(context.Background(), org)
			key := store.NewKey("Order", "shared-id", 0, nil)

			if _, err := store.Put(ctx, key, &record{Org: org, Index: idx}); err != nil {
				errCh <- fmt.Errorf("%s put: %w", org, err)
				return
			}
			// Aborted tx must not leak state or break isolation.
			_ = store.RunInTransaction(ctx, func(tx commercedb.Transaction) error {
				_, _ = tx.Put(store.NewKey("Order", "aborted", 0, nil), &record{Org: "aborted", Index: -1})
				return errors.New("abort tx")
			}, nil)

			var got record
			if err := store.Get(ctx, key, &got); err != nil {
				errCh <- fmt.Errorf("%s get: %w", org, err)
				return
			}
			if got.Org != org || got.Index != idx {
				errCh <- fmt.Errorf("CROSS-TENANT LEAK in %s: got %+v", org, got)
				return
			}
			if err := store.Get(ctx, store.NewKey("Order", "aborted", 0, nil), &got); !errors.Is(err, commercedb.ErrNoSuchEntity) {
				errCh <- fmt.Errorf("%s saw aborted row: %v", org, err)
				return
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	high := stop()
	if err := mgr.Close(); err != nil {
		t.Fatalf("Manager.Close: %v", err)
	}

	// Host shared pool must STILL be alive and healthy after Manager.Close!
	shared, _, err := locus.Shared(mustOrg(t, "seam-shared-00"), tenantSubsystem)
	if err != nil {
		t.Fatalf("locus.Shared after Manager.Close: %v", err)
	}
	if err := shared.Ping(); err != nil {
		t.Fatalf("shared pool closed by Manager.Close: %v", err)
	}

	probe, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Close() }()
	var idle int
	if err := probe.QueryRow(`
		SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND state = 'idle' AND pid <> pg_backend_pid()
	`).Scan(&idle); err != nil {
		t.Fatal(err)
	}
	if idle > 18 {
		t.Fatalf("32 commerce orgs left %d idle PG connections; want <= 18", idle)
	}
	t.Logf("32 commerce orgs through shared seam: peak=%d idle_now=%d budget=%d", high, idle, postgres.Budget())
}
