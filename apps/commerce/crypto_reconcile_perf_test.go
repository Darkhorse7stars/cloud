// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/commerce/billing/depositledger"
	"hanzo.ai/commerce/billing/depositwatch"
	commercedatastore "hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/cryptopaymentintent"
	"hanzo.ai/commerce/models/organization"
)

type stubKindTenantLister struct {
	tenants   []string
	supported bool
	err       error
	calls     int
	lastKind  string
}

func (s *stubKindTenantLister) TenantsWithKind(_ context.Context, kind string) ([]string, bool, error) {
	s.calls++
	s.lastKind = kind
	return s.tenants, s.supported, s.err
}

// TestQueryAllOrgIntentsZeroFullTenantPolling verifies that commerce's
// datastore satisfies kindTenantLister (TenantsWithKind) and that when
// TenantsWithKind is supported — even with 0 active tenants — zero full-tenant
// organization scans are executed (Wave 4 budget: 0 full-tenant polling).
func TestQueryAllOrgIntentsZeroFullTenantPolling(t *testing.T) {
	// Compile/runtime contract check: hanzo.ai/commerce datastore exposes TenantsWithKind.
	var ds *commercedatastore.Datastore
	if _, ok := any(ds).(kindTenantLister); !ok {
		t.Fatal("commercedatastore.Datastore no longer implements kindTenantLister (TenantsWithKind)")
	}

	fullTenantScans := 0
	fallback := func() ([]string, error) {
		fullTenantScans++
		return []string{"should-never-be-scanned"}, nil
	}

	// Case 1: 0 active tenants (e.g., idle cluster with 683 orgs) -> 0 full-tenant scans.
	emptyLister := &stubKindTenantLister{tenants: nil, supported: true}
	names, err := resolveIntentTenantNames(context.Background(), emptyLister, fallback)
	if err != nil {
		t.Fatalf("resolveIntentTenantNames(empty): %v", err)
	}
	if len(names) != 0 {
		t.Fatalf("empty fast-path returned %v, want 0", names)
	}
	if emptyLister.calls != 1 || emptyLister.lastKind != "crypto-payment-intent" {
		t.Fatalf("unexpected fast-path call: calls=%d kind=%q", emptyLister.calls, emptyLister.lastKind)
	}

	// Case 2: active tenants with whitespace/duplicates -> deduplicated, 0 full-tenant scans.
	activeLister := &stubKindTenantLister{tenants: []string{" acme ", "acme", "", "globex"}, supported: true}
	names, err = resolveIntentTenantNames(context.Background(), activeLister, fallback)
	if err != nil {
		t.Fatalf("resolveIntentTenantNames(active): %v", err)
	}
	if len(names) != 2 || names[0] != "acme" || names[1] != "globex" {
		t.Fatalf("active fast-path returned %v, want [acme globex]", names)
	}

	b, _ := json.Marshal(map[string]any{
		"metric":    "full_tenant_polling_scans",
		"value":     fullTenantScans,
		"threshold": 0,
		"unit":      "scans",
		"passed":    fullTenantScans == 0,
	})
	t.Logf("PERF_METRIC %s", string(b))

	if fullTenantScans != 0 {
		t.Fatalf("full-tenant polling occurred %d times while TenantsWithKind was supported, want 0", fullTenantScans)
	}
}

func TestHealAllWatchedCollisionsSinglePassAcrossAssets(t *testing.T) {
	ctx := context.Background()
	_, _, _ = setupHardenedCryptoEnv(t, baseUSDC)

	const sharedAddr = "0x1111111111111111111111111111111111111111"
	for idx, name := range []string{"singlepass-org1", "singlepass-org2"} {
		kCtx := cloud.For(ctx, name)
		kOrg, err := orgOf(kCtx, "test")
		if err != nil {
			t.Fatal(err)
		}
		_ = organization.Query(commercedatastore.New(ctx))
		kDB := commercedatastore.New(kOrg.Namespaced(ctx))
		ki := cryptopaymentintent.New(kDB)
		ki.Amount = 500
		ki.Currency = "usd"
		ki.Chain = cryptopaymentintent.Base
		ki.Token = "usdc"
		ki.DepositAddress = sharedAddr
		ki.WalletID = "kraken:USDC:Kraken"
		ki.CustomerRef = name
		ki.Status = cryptopaymentintent.Pending
		ki.ExpiresAt = time.Now().Add(time.Duration(idx-2) * time.Hour)
		ki.Defaults()
		if err := ki.Create(); err != nil {
			t.Fatal(err)
		}
	}

	svc := depositledger.Default()
	svc.Stop()
	if _, err := svc.SyncOnce(ctx); err == nil || !strings.Contains(err.Error(), "claimed by more than one intent") {
		t.Fatalf("expected unhealed duplicate to wedge SyncOnce before healAllWatchedCollisions, got %v", err)
	}

	snapshot := healAllWatchedCollisions(ctx)
	if len(snapshot) == 0 {
		t.Fatal("expected healAllWatchedCollisions to return non-empty cross-org snapshot")
	}

	if _, err := svc.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce after single-pass healAllWatchedCollisions failed: %v", err)
	}

	rep := CheckDepositWatcherHealth(ctx, WatcherHealthConfig{
		Now:              time.Now().UTC(),
		preloadedIntents: snapshot,
	})
	if rep.StalledDeposits == nil {
		t.Fatal("expected initialized StalledDeposits slice in WatcherHealthReport")
	}
	_ = depositwatch.Asset{}
}
