package books

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"hanzo.ai/cloud/apps/provider"
)

type stubQBOSource struct {
	companies map[string][]provider.QuickBooksCompany
	accounts  map[string]map[string]any
	journals  map[string]map[string]any
	reports   map[string]map[string]any
}

func (s *stubQBOSource) Companies(org string) []provider.QuickBooksCompany {
	return s.companies[org]
}

func (s *stubQBOSource) Query(_ context.Context, _ string, realmID, query string) (map[string]any, error) {
	switch {
	case strings.Contains(query, "FROM Account"):
		if p, ok := s.accounts[realmID]; ok {
			return p, nil
		}
	case strings.Contains(query, "FROM JournalEntry"):
		if p, ok := s.journals[realmID]; ok {
			return p, nil
		}
	}
	return nil, fmt.Errorf("unexpected query %q for realm %s", query, realmID)
}

func (s *stubQBOSource) Report(_ context.Context, _ string, realmID, report string, _ url.Values) (map[string]any, error) {
	if report != "TrialBalance" {
		return nil, fmt.Errorf("unexpected report %q", report)
	}
	if p, ok := s.reports[realmID]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("missing report for realm %s", realmID)
}

func multiCompanyStubQBO() *stubQBOSource {
	return &stubQBOSource{
		companies: map[string][]provider.QuickBooksCompany{
			"hanzo": {
				{RealmID: "934145001", Label: "Hanzo Industries, Inc."},
				{RealmID: "934145002", Label: "Hanzo AI, Inc."},
			},
		},
		accounts: map[string]map[string]any{
			"934145001": {
				"QueryResponse": map[string]any{
					"Account": []map[string]any{
						{"Id": "1", "Name": "Mercury Checking", "AccountType": "Bank", "Classification": "Asset"},
						{"Id": "2", "Name": "Accounts Receivable", "AccountType": "Accounts Receivable", "Classification": "Asset"},
						{"Id": "3", "Name": "Consulting Revenue", "AccountType": "Income", "Classification": "Revenue"},
						{"Id": "4", "Name": "Software & SaaS", "AccountType": "Expense", "Classification": "Expense"},
						{"Id": "5", "Name": "Owner Equity", "AccountType": "Equity", "Classification": "Equity"},
					},
				},
			},
			"934145002": {
				"QueryResponse": map[string]any{
					"Account": []map[string]any{
						{"Id": "10", "Name": "Chase Checking", "AccountType": "Bank", "Classification": "Asset"},
						{"Id": "11", "Name": "Accounts Payable", "AccountType": "Accounts Payable", "Classification": "Liability"},
						{"Id": "12", "Name": "AI Usage Revenue", "AccountType": "Income", "Classification": "Revenue"},
						{"Id": "13", "Name": "Professional Services", "AccountType": "Expense", "Classification": "Expense"},
						{"Id": "14", "Name": "Cloud / GPU COGS", "AccountType": "Cost of Goods Sold", "Classification": "Expense"},
						{"Id": "15", "Name": "Retained Earnings", "AccountType": "Equity", "Classification": "Equity"},
					},
				},
			},
		},
		journals: map[string]map[string]any{
			"934145001": {
				"QueryResponse": map[string]any{
					"JournalEntry": []map[string]any{
						{
							"Id":          "je-ind-ic-1",
							"DocNumber":   "IC-100",
							"TxnDate":     "2026-06-15",
							"PrivateNote": "Intercompany management fee to Hanzo AI",
							"Line": []map[string]any{
								{
									"Amount":     20000.00,
									"DetailType": "JournalEntryLineDetail",
									"JournalEntryLineDetail": map[string]any{
										"PostingType": "Debit",
										"AccountRef":  map[string]any{"value": "2", "name": "Accounts Receivable"},
										"Entity":      map[string]any{"EntityRef": map[string]any{"name": "intercompany:hanzo-ai"}},
									},
								},
								{
									"Amount":     20000.00,
									"DetailType": "JournalEntryLineDetail",
									"JournalEntryLineDetail": map[string]any{
										"PostingType": "Credit",
										"AccountRef":  map[string]any{"value": "3", "name": "Consulting Revenue"},
										"Entity":      map[string]any{"EntityRef": map[string]any{"name": "intercompany:hanzo-ai"}},
									},
								},
							},
						},
					},
				},
			},
			"934145002": {
				"QueryResponse": map[string]any{
					"JournalEntry": []map[string]any{
						{
							"Id":          "je-ai-ic-1",
							"DocNumber":   "IC-200",
							"TxnDate":     "2026-06-15",
							"PrivateNote": "Intercompany management fee from Hanzo Industries",
							"Line": []map[string]any{
								{
									"Amount":     20000.00,
									"DetailType": "JournalEntryLineDetail",
									"JournalEntryLineDetail": map[string]any{
										"PostingType": "Debit",
										"AccountRef":  map[string]any{"value": "13", "name": "Professional Services"},
										"Entity":      map[string]any{"EntityRef": map[string]any{"name": "intercompany:hanzo-industries"}},
									},
								},
								{
									"Amount":     20000.00,
									"DetailType": "JournalEntryLineDetail",
									"JournalEntryLineDetail": map[string]any{
										"PostingType": "Credit",
										"AccountRef":  map[string]any{"value": "11", "name": "Accounts Payable"},
										"Entity":      map[string]any{"EntityRef": map[string]any{"name": "intercompany:hanzo-industries"}},
									},
								},
							},
						},
					},
				},
			},
		},
		reports: map[string]map[string]any{
			"934145001": {
				"Header": map[string]any{
					"ReportName":  "TrialBalance",
					"StartPeriod": "2026-01-01",
					"EndPeriod":   "2026-12-31",
				},
				"Rows": map[string]any{
					"Row": []map[string]any{
						{"type": "Data", "ColData": []map[string]any{{"value": "Mercury Checking", "id": "1"}, {"value": "150000.00"}, {"value": ""}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "Accounts Receivable", "id": "2"}, {"value": "20000.00"}, {"value": ""}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "Software & SaaS", "id": "4"}, {"value": "10000.00"}, {"value": ""}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "Consulting Revenue", "id": "3"}, {"value": ""}, {"value": "80000.00"}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "Owner Equity", "id": "5"}, {"value": ""}, {"value": "100000.00"}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "TOTAL"}, {"value": "180000.00"}, {"value": "180000.00"}}},
					},
				},
			},
			"934145002": {
				"Header": map[string]any{
					"ReportName":  "TrialBalance",
					"StartPeriod": "2026-01-01",
					"EndPeriod":   "2026-12-31",
				},
				"Rows": map[string]any{
					"Row": []map[string]any{
						{"type": "Data", "ColData": []map[string]any{{"value": "Chase Checking", "id": "10"}, {"value": "180000.00"}, {"value": ""}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "Cloud / GPU COGS", "id": "14"}, {"value": "40000.00"}, {"value": ""}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "Professional Services", "id": "13"}, {"value": "20000.00"}, {"value": ""}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "Accounts Payable", "id": "11"}, {"value": ""}, {"value": "20000.00"}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "AI Usage Revenue", "id": "12"}, {"value": ""}, {"value": "120000.00"}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "Retained Earnings", "id": "15"}, {"value": ""}, {"value": "100000.00"}}},
						{"type": "Data", "ColData": []map[string]any{{"value": "TOTAL"}, {"value": "240000.00"}, {"value": "240000.00"}}},
					},
				},
			},
		},
	}
}

func TestSyncQuickBooksMultiCompanyIdempotentAndASC810Consolidated(t *testing.T) {
	app := mountBooks(t)
	mounted.qbo = multiCompanyStubQBO()

	// 1. Unconnected org fails cleanly with 424 Failed Dependency.
	code, _, body := hit(t, app, http.MethodPost, "/v1/finance/sync/quickbooks", "globex", []byte(`{"syncAll":true}`))
	if code != http.StatusFailedDependency {
		t.Fatalf("unconnected org want 424, got %d (%s)", code, body)
	}

	// 2. First sync pulls BOTH Hanzo Industries, Inc. and Hanzo AI, Inc.
	reqBody := []byte(`{"syncAll":true,"from":"2026-01-01","to":"2026-12-31"}`)
	code, cache, body := hit(t, app, http.MethodPost, "/v1/finance/sync/quickbooks", "hanzo", reqBody)
	if code != http.StatusOK {
		t.Fatalf("sync run 1 want 200, got %d (%s)", code, body)
	}
	if cache != "no-store" {
		t.Fatalf("sync must carry Cache-Control: no-store, got %q", cache)
	}

	var run1 SyncQuickBooksResponse
	if err := json.Unmarshal(body, &run1); err != nil {
		t.Fatalf("decode run 1: %v (%s)", err, body)
	}
	if len(run1.SyncedCompanies) != 2 {
		t.Fatalf("want 2 syncedCompanies, got %+v", run1.SyncedCompanies)
	}
	if run1.AccountsSynced != 11 { // 5 + 6
		t.Fatalf("want 11 accountsSynced, got %d", run1.AccountsSynced)
	}
	if run1.VouchersPosted != 4 { // 2 per company (TB residual + 1 IC JE)
		t.Fatalf("want 4 vouchersPosted, got %d (%+v)", run1.VouchersPosted, run1.SyncedCompanies)
	}
	if run1.SkippedDuplicates != 0 {
		t.Fatalf("want 0 skippedDuplicates on first sync, got %d", run1.SkippedDuplicates)
	}

	// Verify auto-registered ASC 810 entity hierarchy.
	if len(run1.Entities) != 2 {
		t.Fatalf("want 2 registered entities, got %+v", run1.Entities)
	}
	if run1.Entities[0].ID != "hanzo-industries" || run1.Entities[0].Role != EntityRoleParent || run1.Entities[0].OwnershipBps != 10000 {
		t.Fatalf("parent entity mismatch: %+v", run1.Entities[0])
	}
	if run1.Entities[1].ID != "hanzo-ai" || run1.Entities[1].Role != EntityRoleSubsidiary || run1.Entities[1].OwnershipBps != 5100 {
		t.Fatalf("subsidiary entity mismatch: %+v", run1.Entities[1])
	}

	// Verify ASC 810 consolidation math:
	// - Consolidated Revenue = $80k + $120k - $20k IC = $180,000.00 (18_000_000 cents)
	// - Consolidated Expense = $10k + $60k - $20k IC = $50,000.00 (5_000_000 cents)
	// - Consolidated Net Income = $130,000.00 (13_000_000 cents)
	// - NCI = 49% of Hanzo AI $60k = $29,400.00 (2_940_000 cents)
	// - Controlling NI = $70k + 51% of $60k = $100,600.00 (10_060_000 cents)
	cons := run1.Consolidated
	if !cons.Balanced {
		t.Fatalf("consolidated report must be balanced: %+v", cons)
	}
	if cons.TotalEliminatedRevenue != 2_000_000 || cons.TotalEliminatedExpense != 2_000_000 {
		t.Fatalf("want 2,000,000 cents IC rev/exp eliminated, got rev=%d exp=%d", cons.TotalEliminatedRevenue, cons.TotalEliminatedExpense)
	}
	if cons.TotalEliminatedAssets != 2_000_000 || cons.TotalEliminatedLiabilities != 2_000_000 {
		t.Fatalf("want 2,000,000 cents IC AR/AP eliminated, got assets=%d liab=%d", cons.TotalEliminatedAssets, cons.TotalEliminatedLiabilities)
	}
	if cons.ConsolidatedPnL.TotalIncome != 18_000_000 {
		t.Fatalf("consolidated revenue = %d, want 18000000", cons.ConsolidatedPnL.TotalIncome)
	}
	if cons.ConsolidatedPnL.TotalExpense != 5_000_000 {
		t.Fatalf("consolidated expense = %d, want 5000000", cons.ConsolidatedPnL.TotalExpense)
	}
	if cons.ConsolidatedPnL.NetIncome != 13_000_000 {
		t.Fatalf("consolidated net income = %d, want 13000000", cons.ConsolidatedPnL.NetIncome)
	}
	if cons.NoncontrollingNetIncome != 2_940_000 || cons.ControllingNetIncome != 10_060_000 {
		t.Fatalf("NCI split mismatch: controlling=%d nci=%d", cons.ControllingNetIncome, cons.NoncontrollingNetIncome)
	}

	// 3. Second sync MUST be 100% idempotent: 0 new vouchers posted, 4 skipped, identical PackageHash!
	code, _, body2 := hit(t, app, http.MethodPost, "/v1/finance/sync/quickbooks", "hanzo", reqBody)
	if code != http.StatusOK {
		t.Fatalf("sync run 2 want 200, got %d (%s)", code, body2)
	}
	var run2 SyncQuickBooksResponse
	if err := json.Unmarshal(body2, &run2); err != nil {
		t.Fatalf("decode run 2: %v", err)
	}
	if run2.VouchersPosted != 0 {
		t.Fatalf("idempotency violated: run 2 posted %d vouchers, want 0", run2.VouchersPosted)
	}
	if run2.SkippedDuplicates != 4 {
		t.Fatalf("run 2 skippedDuplicates = %d, want 4", run2.SkippedDuplicates)
	}
	if run2.Consolidated.PackageHash != run1.Consolidated.PackageHash {
		t.Fatalf("consolidated packageHash drifted on idempotent rerun: %s vs %s", run2.Consolidated.PackageHash, run1.Consolidated.PackageHash)
	}
	if run2.Consolidated.ConsolidatedPnL.NetIncome != 13_000_000 {
		t.Fatalf("consolidated net income drifted on rerun: %d", run2.Consolidated.ConsolidatedPnL.NetIncome)
	}
}

func TestSyncQuickBooksSingleCompanyExplicitEntity(t *testing.T) {
	app := mountBooks(t)
	mounted.qbo = multiCompanyStubQBO()

	// Reject entityId when syncing multiple companies.
	code, _, body := hit(t, app, http.MethodPost, "/v1/finance/sync/quickbooks", "hanzo", []byte(`{"syncAll":true,"entityId":"custom-sub"}`))
	if code != http.StatusBadRequest {
		t.Fatalf("entityId with multi-company sync want 400, got %d (%s)", code, body)
	}

	// Sync a single company by realmId into an explicit entityId.
	code, _, body = hit(t, app, http.MethodPost, "/v1/finance/sync/quickbooks", "hanzo",
		[]byte(`{"realmId":"934145002","entityId":"hanzo-ai-custom","from":"2026-01-01","to":"2026-12-31"}`))
	if code != http.StatusOK {
		t.Fatalf("single-company sync want 200, got %d (%s)", code, body)
	}
	var res SyncQuickBooksResponse
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(res.SyncedCompanies) != 1 || res.SyncedCompanies[0].EntityID != "hanzo-ai-custom" {
		t.Fatalf("unexpected single-company result: %+v", res.SyncedCompanies)
	}
	if res.VouchersPosted != 2 || !res.Consolidated.Balanced {
		t.Fatalf("unexpected tally/balance: posted=%d balanced=%v", res.VouchersPosted, res.Consolidated.Balanced)
	}
}
