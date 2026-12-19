package books

import (
	"encoding/json"
	"math"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestConsolidationHoldingCompanyFullASC810(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)
		const org = "hanzo-holdco"

		// 1. Register the holding company hierarchy:
		//    - Hanzo Industries, Inc. (parent, 100%)
		//    - Hanzo AI, Inc. (subsidiary, 51% -> 49% NCI)
		//    - Yadota Inc. (subsidiary, 100%)
		//    - 7 Stars Dev Inc. (subsidiary, 100%)
		//    - Minority Ventures LLC (affiliate, 30% -> excluded from consolidation)
		entitiesToRegister := []UpsertEntityRequest{
			{ID: "hanzo-industries", Name: "Hanzo Industries, Inc.", Role: EntityRoleParent, OwnershipBps: 10000, Source: "manual"},
			{ID: "hanzo-ai", Name: "Hanzo AI, Inc.", Role: EntityRoleSubsidiary, OwnershipBps: 5100, Source: "quickbooks:z@hanzo.ai"},
			{ID: "yadota", Name: "Yadota Inc.", Role: EntityRoleSubsidiary, OwnershipBps: 10000, Source: "bank-statements"},
			{ID: "7-stars-dev", Name: "7 Stars Dev Inc.", Role: EntityRoleSubsidiary, OwnershipBps: 10000, Source: "manual"},
			{ID: "minority-ventures", Name: "Minority Ventures LLC", Role: EntityRoleAffiliate, OwnershipBps: 3000, Source: "manual"},
		}
		for _, req := range entitiesToRegister {
			raw, _ := json.Marshal(req)
			code, cache, out := hit(t, app, http.MethodPost, "/v1/finance/entities", org, raw)
			if code != http.StatusOK || cache != "no-store" {
				t.Fatalf("POST /v1/finance/entities (%s): status=%d cache=%q body=%s", req.ID, code, cache, out)
			}
			var got Entity
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("decode entity %s: %v", req.ID, err)
			}
			wantCons := req.Role == EntityRoleParent || req.OwnershipBps >= 5100
			if got.Consolidate != wantCons {
				t.Errorf("entity %s: consolidate=%v, want %v", req.ID, got.Consolidate, wantCons)
			}
		}

		// Verify GET /v1/finance/entities lists all 5 with parent first and exact pct strings.
		code, _, out := hit(t, app, http.MethodGet, "/v1/finance/entities", org, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/finance/entities: status=%d body=%s", code, out)
		}
		var listResp EntitiesResponse
		if err := json.Unmarshal(out, &listResp); err != nil {
			t.Fatalf("decode entities list: %v", err)
		}
		if len(listResp.Entities) != 5 {
			t.Fatalf("got %d entities, want 5", len(listResp.Entities))
		}
		if listResp.Entities[0].ID != "hanzo-industries" || listResp.Entities[0].OwnershipPct != "100.00%" {
			t.Errorf("first entity = %+v, want hanzo-industries at 100.00%%", listResp.Entities[0])
		}
		for _, e := range listResp.Entities {
			if e.ID == "hanzo-ai" && (e.OwnershipPct != "51.00%" || !e.Consolidate || e.Source != "quickbooks:z@hanzo.ai") {
				t.Errorf("hanzo-ai metadata mismatch: %+v", e)
			}
			if e.ID == "minority-ventures" && (e.OwnershipPct != "30.00%" || e.Consolidate) {
				t.Errorf("minority-ventures metadata mismatch: %+v", e)
			}
		}

		postManual := func(req ManualEntryRequest) {
			t.Helper()
			raw, _ := json.Marshal(req)
			c, _, b := hit(t, app, http.MethodPost, "/v1/finance/entries", org, raw)
			if c != http.StatusOK {
				t.Fatalf("POST /v1/finance/entries (%s/%s): status=%d body=%s", req.Entity, req.SourceID, c, b)
			}
		}

		// 2. Post standalone journal entries to each entity's isolated ledger.
		// Parent: Hanzo Industries, Inc.
		postManual(ManualEntryRequest{
			Entity: "hanzo-industries", SourceID: "hi-cap-1", EffectiveAt: "2026-01-10T00:00:00Z", Memo: "Parent paid-in capital",
			Lines: []ManualEntryLine{
				{Account: Bank, Debit: 100_000_000},
				{Account: OwnerEquity, Credit: 100_000_000},
			},
		})
		postManual(ManualEntryRequest{
			Entity: "hanzo-industries", SourceID: "hi-ic-fee-1", EffectiveAt: "2026-02-15T00:00:00Z", Memo: "Management fee to Hanzo AI",
			Lines: []ManualEntryLine{
				{Account: AR, Debit: 5_000_000, Party: "intercompany:hanzo-ai"},
				{Account: MRR, Credit: 5_000_000, Party: "intercompany:hanzo-ai"},
			},
		})
		postManual(ManualEntryRequest{
			Entity: "hanzo-industries", SourceID: "hi-ic-loan-1", EffectiveAt: "2026-02-20T00:00:00Z", Memo: "Intercompany note to Yadota",
			Lines: []ManualEntryLine{
				{Account: AR, Debit: 10_000_000, Party: "ic:yadota"},
				{Account: Bank, Credit: 10_000_000},
			},
		})
		// Receivable from excluded 30% affiliate — MUST NOT be eliminated!
		postManual(ManualEntryRequest{
			Entity: "hanzo-industries", SourceID: "hi-aff-fee-1", EffectiveAt: "2026-02-25T00:00:00Z", Memo: "Advisory fee to Minority Ventures",
			Lines: []ManualEntryLine{
				{Account: AR, Debit: 1_000_000, Party: "intercompany:minority-ventures"},
				{Account: MRR, Credit: 1_000_000, Party: "intercompany:minority-ventures"},
			},
		})

		// Subsidiary 1: Hanzo AI, Inc. (51% parent / 49% NCI)
		postManual(ManualEntryRequest{
			Entity: "hanzo-ai", SourceID: "hai-apic-1", EffectiveAt: "2026-01-12T00:00:00Z", Memo: "Hanzo AI APIC",
			Lines: []ManualEntryLine{
				{Account: Bank, Debit: 20_000_000},
				{Account: AdditionalPaidInCapital, Credit: 20_000_000},
			},
		})
		// Import external revenue via POST /v1/finance/import/quickbooks targeting entity="hanzo-ai"
		qboReq := QuickBooksImportRequest{
			Entity: "hanzo-ai",
			Format: "json",
			Entries: []QuickBooksImportEntry{
				{
					ID: "qbo-rev-1", EffectiveAt: "2026-02-10T00:00:00Z", Memo: "External AI API usage revenue",
					Lines: []QuickBooksImportLine{
						{Account: Bank, Debit: 30_000_001}, // odd cent tests exact NCI penny conservation
						{Account: UsageRevenue, Credit: 30_000_001},
					},
				},
			},
		}
		qboRaw, _ := json.Marshal(qboReq)
		if c, _, b := hit(t, app, http.MethodPost, "/v1/finance/import/quickbooks", org, qboRaw); c != http.StatusOK {
			t.Fatalf("POST /v1/finance/import/quickbooks (hanzo-ai): status=%d body=%s", c, b)
		}
		// Intercompany management fee bill (party tagged on payable leg; propagates onto ServicesExpense!)
		postManual(ManualEntryRequest{
			Entity: "hanzo-ai", SourceID: "hai-ic-bill-1", EffectiveAt: "2026-02-15T00:00:00Z", Memo: "Management fee from Hanzo Industries",
			Lines: []ManualEntryLine{
				{Account: ServicesExpense, Debit: 5_000_000},
				{Account: VendorPayable, Credit: 5_000_000, Party: "intercompany:hanzo-industries"},
			},
		})
		postManual(ManualEntryRequest{
			Entity: "hanzo-ai", SourceID: "hai-cogs-1", EffectiveAt: "2026-02-18T00:00:00Z", Memo: "External GPU cloud COGS",
			Lines: []ManualEntryLine{
				{Account: CloudCOGS, Debit: 10_000_000},
				{Account: Bank, Credit: 10_000_000},
			},
		})

		// Subsidiary 2: Yadota Inc. (100%)
		postManual(ManualEntryRequest{
			Entity: "yadota", SourceID: "yad-ic-note-1", EffectiveAt: "2026-02-20T00:00:00Z", Memo: "Intercompany note from Hanzo Industries",
			Lines: []ManualEntryLine{
				{Account: Bank, Debit: 10_000_000},
				{Account: NotesPayable, Credit: 10_000_000, Party: "ic:hanzo-industries"},
			},
		})
		postManual(ManualEntryRequest{
			Entity: "yadota", SourceID: "yad-rev-1", EffectiveAt: "2026-02-22T00:00:00Z", Memo: "Product sales",
			Lines: []ManualEntryLine{
				{Account: Bank, Debit: 8_000_000},
				{Account: ProductRevenue, Credit: 8_000_000},
			},
		})
		postManual(ManualEntryRequest{
			Entity: "yadota", SourceID: "yad-exp-1", EffectiveAt: "2026-02-24T00:00:00Z", Memo: "SaaS tooling",
			Lines: []ManualEntryLine{
				{Account: SoftwareExpense, Debit: 2_000_000},
				{Account: Bank, Credit: 2_000_000},
			},
		})

		// Subsidiary 3: 7 Stars Dev Inc. (100%)
		postManual(ManualEntryRequest{
			Entity: "7-stars-dev", SourceID: "7sd-rev-1", EffectiveAt: "2026-02-26T00:00:00Z", Memo: "Engineering retainers",
			Lines: []ManualEntryLine{
				{Account: Bank, Debit: 4_000_000},
				{Account: MRR, Credit: 4_000_000},
			},
		})
		postManual(ManualEntryRequest{
			Entity: "7-stars-dev", SourceID: "7sd-pay-1", EffectiveAt: "2026-02-28T00:00:00Z", Memo: "Engineering payroll",
			Lines: []ManualEntryLine{
				{Account: PayrollExpense, Debit: 2_500_000},
				{Account: Bank, Credit: 2_500_000},
			},
		})

		// Excluded Affiliate: Minority Ventures LLC (30%)
		postManual(ManualEntryRequest{
			Entity: "minority-ventures", SourceID: "mv-rev-1", EffectiveAt: "2026-02-25T00:00:00Z", Memo: "Affiliate revenue (must not roll up)",
			Lines: []ManualEntryLine{
				{Account: Bank, Debit: 50_000_000},
				{Account: ProductRevenue, Credit: 50_000_000},
			},
		})
		postManual(ManualEntryRequest{
			Entity: "minority-ventures", SourceID: "mv-ap-1", EffectiveAt: "2026-02-25T00:00:00Z", Memo: "Payable to Hanzo Industries (excluded affiliate)",
			Lines: []ManualEntryLine{
				{Account: ServicesExpense, Debit: 1_000_000},
				{Account: VendorPayable, Credit: 1_000_000, Party: "intercompany:hanzo-industries"},
			},
		})

		// 3. Verify strict standalone ledger isolation:
		//    - Org default ledger (entity="") is completely untouched ($0).
		//    - Each entity's standalone P&L, Balance Sheet, Trial Balance, and GL read only its own books.
		_, _, defaultPnLBytes := hit(t, app, http.MethodGet, "/v1/finance/pnl", org, nil)
		var defaultPnL PnL
		if err := json.Unmarshal(defaultPnLBytes, &defaultPnL); err != nil {
			t.Fatalf("decode default pnl: %v", err)
		}
		if defaultPnL.TotalIncome != 0 || defaultPnL.TotalExpense != 0 {
			t.Errorf("default org ledger leaked entity postings: %+v", defaultPnL)
		}

		_, _, haiPnLBytes := hit(t, app, http.MethodGet, "/v1/finance/pnl?entity=hanzo-ai", org, nil)
		var haiPnL PnL
		if err := json.Unmarshal(haiPnLBytes, &haiPnL); err != nil {
			t.Fatalf("decode hanzo-ai pnl: %v", err)
		}
		if haiPnL.TotalIncome != 30_000_001 || haiPnL.TotalExpense != 15_000_000 || haiPnL.NetIncome != 15_000_001 {
			t.Errorf("hanzo-ai standalone P&L = %+v, want income=30000001 expense=15000000 net=15000001", haiPnL)
		}

		_, _, hiBSBytes := hit(t, app, http.MethodGet, "/v1/finance/position?entity=hanzo-industries", org, nil)
		var hiBS BalanceSheet
		if err := json.Unmarshal(hiBSBytes, &hiBS); err != nil {
			t.Fatalf("decode hanzo-industries bs: %v", err)
		}
		if !hiBS.Balanced || hiBS.TotalAssets != 106_000_000 || hiBS.TotalEquity != 106_000_000 {
			t.Errorf("hanzo-industries standalone BS = %+v, want assets=equity=106000000", hiBS)
		}

		_, _, yadTBBytes := hit(t, app, http.MethodGet, "/v1/finance/trial?entity=yadota", org, nil)
		var yadTB TrialBalance
		if err := json.Unmarshal(yadTBBytes, &yadTB); err != nil {
			t.Fatalf("decode yadota tb: %v", err)
		}
		if !yadTB.Balanced || yadTB.TotalDebit != 18_000_000 {
			t.Errorf("yadota standalone TB = %+v, want balanced debit=18000000", yadTB)
		}

		_, _, haiGLBytes := hit(t, app, http.MethodGet, "/v1/finance/gl?entity=hanzo-ai", org, nil)
		var haiGL []GLRow
		if err := json.Unmarshal(haiGLBytes, &haiGL); err != nil {
			t.Fatalf("decode hanzo-ai gl: %v", err)
		}
		if len(haiGL) != 8 {
			t.Errorf("hanzo-ai standalone GL count = %d, want 8", len(haiGL))
		}

		// 4. Execute ASC 810 Consolidation via GET /v1/finance/consolidated.
		code, cache, consBytes := hit(t, app, http.MethodGet, "/v1/finance/consolidated", org, nil)
		if code != http.StatusOK || cache != "no-store" {
			t.Fatalf("GET /v1/finance/consolidated: status=%d cache=%q body=%s", code, cache, consBytes)
		}
		var rep ConsolidatedReport
		if err := json.Unmarshal(consBytes, &rep); err != nil {
			t.Fatalf("decode consolidated report: %v", err)
		}

		if rep.Org != org {
			t.Errorf("org = %q, want %q", rep.Org, org)
		}
		if len(rep.Entities) != 4 {
			t.Fatalf("consolidated entities = %d, want 4", len(rep.Entities))
		}
		if len(rep.ExcludedEntities) != 1 || rep.ExcludedEntities[0].ID != "minority-ventures" {
			t.Fatalf("excludedEntities = %+v, want [minority-ventures]", rep.ExcludedEntities)
		}

		// Intercompany eliminations:
		//  - BS: $50,000 AR/AP (hanzo-industries <-> hanzo-ai) + $100,000 AR/NotesPayable (hanzo-industries <-> yadota) = $150,000
		//  - P&L: $50,000 MRR/ServicesExpense (hanzo-industries <-> hanzo-ai)
		//  - Excluded affiliate ($10,000) MUST NOT be eliminated.
		if rep.TotalEliminatedAssets != 15_000_000 || rep.TotalEliminatedLiabilities != 15_000_000 {
			t.Errorf("BS eliminations = assets:%d liab:%d, want 15000000/15000000 (elims=%+v)",
				rep.TotalEliminatedAssets, rep.TotalEliminatedLiabilities, rep.Eliminations)
		}
		if rep.TotalEliminatedRevenue != 5_000_000 || rep.TotalEliminatedExpense != 5_000_000 {
			t.Errorf("P&L eliminations = rev:%d exp:%d, want 5000000/5000000 (elims=%+v)",
				rep.TotalEliminatedRevenue, rep.TotalEliminatedExpense, rep.Eliminations)
		}
		if len(rep.Eliminations) != 3 {
			t.Errorf("len(eliminations) = %d, want 3: %+v", len(rep.Eliminations), rep.Eliminations)
		}

		// Consolidated P&L after eliminations:
		//  Revenue = $480,000.01 - $50,000 = $430,000.01 (43000001)
		//  Expense = $195,000.00 - $50,000 = $145,000.00 (14500000)
		//  NetIncome = $285,000.01 (28500001)
		if rep.ConsolidatedPnL.TotalIncome != 43_000_001 {
			t.Errorf("consolidated TotalIncome = %d, want 43000001", rep.ConsolidatedPnL.TotalIncome)
		}
		if rep.ConsolidatedPnL.TotalExpense != 14_500_000 {
			t.Errorf("consolidated TotalExpense = %d, want 14500000", rep.ConsolidatedPnL.TotalExpense)
		}
		if rep.ConsolidatedPnL.NetIncome != 28_500_001 {
			t.Errorf("consolidated NetIncome = %d, want 28500001", rep.ConsolidatedPnL.NetIncome)
		}

		// Consolidated Balance Sheet after eliminations:
		//  Bank = $900,000 + $400,000.01 + $160,000 + $15,000 = $1,475,000.01
		//  AR   = $10,000 (only the excluded-affiliate receivable remains)
		//  TotalAssets = $1,485,000.01, TotalLiabilities = $0, TotalEquity = $1,485,000.01
		bs := rep.ConsolidatedBalanceSheet
		if bs.TotalAssets != 148_500_001 || bs.TotalLiabilities != 0 || bs.TotalEquity != 148_500_001 {
			t.Errorf("consolidated BS = assets:%d liab:%d eq:%d, want 148500001/0/148500001",
				bs.TotalAssets, bs.TotalLiabilities, bs.TotalEquity)
		}
		if !bs.Balanced || bs.TotalAssets != bs.TotalLiabilities+bs.TotalEquity {
			t.Errorf("consolidated BS must balance: %+v", bs)
		}
		if !rep.ConsolidatedTrialBalance.Balanced || rep.ConsolidatedTrialBalance.TotalDebit != rep.ConsolidatedTrialBalance.TotalCredit {
			t.Errorf("consolidated TB must balance: %+v", rep.ConsolidatedTrialBalance)
		}
		if !rep.Balanced {
			t.Errorf("consolidated report Balanced = false, want true")
		}

		// Exact Noncontrolling Interest (NCI) attribution for Hanzo AI at 51% / 49%:
		//  hanzo-ai NI = 15,000,001 -> controlling = 7,650,001, NCI = 7,350,000
		//  Total controlling NI = 6,000,000 + 7,650,001 + 6,000,000 + 1,500,000 = 21,150,001
		//  Total NCI NI         = 7,350,000
		if rep.ControllingNetIncome != 21_150_001 || rep.NoncontrollingNetIncome != 7_350_000 {
			t.Errorf("NI split = controlling:%d nci:%d, want 21150001/7350000",
				rep.ControllingNetIncome, rep.NoncontrollingNetIncome)
		}
		if rep.ControllingNetIncome+rep.NoncontrollingNetIncome != rep.ConsolidatedPnL.NetIncome {
			t.Errorf("NI split does not sum to consolidated NI: %d + %d != %d",
				rep.ControllingNetIncome, rep.NoncontrollingNetIncome, rep.ConsolidatedPnL.NetIncome)
		}

		//  hanzo-ai Equity = 35,000,001 -> controlling = 17,850,001, NCI = 17,150,000
		//  Total controlling EQ = 106,000,000 + 17,850,001 + 6,000,000 + 1,500,000 = 131,350,001
		//  Total NCI EQ         = 17,150,000
		if rep.ControllingEquity != 131_350_001 || rep.NoncontrollingEquity != 17_150_000 {
			t.Errorf("Equity split = controlling:%d nci:%d, want 131350001/17150000",
				rep.ControllingEquity, rep.NoncontrollingEquity)
		}
		if rep.ControllingEquity+rep.NoncontrollingEquity != rep.ConsolidatedBalanceSheet.TotalEquity {
			t.Errorf("Equity split does not sum to consolidated TotalEquity: %d + %d != %d",
				rep.ControllingEquity, rep.NoncontrollingEquity, rep.ConsolidatedBalanceSheet.TotalEquity)
		}

		// PackageHash must be 64-char SHA-256 hex and deterministic across repeated reads.
		if len(rep.PackageHash) != 64 {
			t.Errorf("packageHash length = %d, want 64 (%q)", len(rep.PackageHash), rep.PackageHash)
		}
		_, _, consBytes2 := hit(t, app, http.MethodGet, "/v1/finance/consolidated", org, nil)
		var rep2 ConsolidatedReport
		if err := json.Unmarshal(consBytes2, &rep2); err != nil {
			t.Fatalf("decode second consolidated report: %v", err)
		}
		if rep2.PackageHash != rep.PackageHash {
			t.Errorf("packageHash not deterministic: %q != %q", rep2.PackageHash, rep.PackageHash)
		}
	})
}

func TestConsolidationPartialEliminationNegativeNCIAndWindowing(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)
		const org = "partial-holdco"

		for _, req := range []UpsertEntityRequest{
			{ID: "parent-co", Name: "Parent Co", Role: EntityRoleParent, OwnershipBps: 10000},
			{ID: "sub-51", Name: "Sub 51 Inc.", Role: EntityRoleSubsidiary, OwnershipBps: 5100},
		} {
			raw, _ := json.Marshal(req)
			if c, _, b := hit(t, app, http.MethodPost, "/v1/finance/entities", org, raw); c != http.StatusOK {
				t.Fatalf("upsert %s: status=%d body=%s", req.ID, c, b)
			}
		}

		post := func(req ManualEntryRequest) {
			t.Helper()
			raw, _ := json.Marshal(req)
			if c, _, b := hit(t, app, http.MethodPost, "/v1/finance/entries", org, raw); c != http.StatusOK {
				t.Fatalf("post %s: status=%d body=%s", req.SourceID, c, b)
			}
		}

		// Q1 (2026-01): Parent books $12,000 AR from sub-51; sub-51 only accrued $10,000 AP (timing mismatch).
		// Must eliminate min(12000, 10000) = $10,000, leaving $2,000 net AR, and STILL balance!
		post(ManualEntryRequest{
			Entity: "parent-co", SourceID: "p-q1-1", EffectiveAt: "2026-01-15T00:00:00Z",
			Lines: []ManualEntryLine{
				{Account: AR, Debit: 1_200_000, Party: "intercompany:sub-51"},
				{Account: MRR, Credit: 1_200_000, Party: "intercompany:sub-51"},
			},
		})
		post(ManualEntryRequest{
			Entity: "sub-51", SourceID: "s-q1-1", EffectiveAt: "2026-01-15T00:00:00Z",
			Lines: []ManualEntryLine{
				{Account: ServicesExpense, Debit: 1_000_000, Party: "intercompany:parent-co"},
				{Account: VendorPayable, Credit: 1_000_000, Party: "intercompany:parent-co"},
			},
		})
		// Q2 (2026-04): Sub incurs an additional $10,000 loss (negative net income -> negative NCI).
		post(ManualEntryRequest{
			Entity: "sub-51", SourceID: "s-q2-loss", EffectiveAt: "2026-04-10T00:00:00Z",
			Lines: []ManualEntryLine{
				{Account: PayrollExpense, Debit: 1_000_000},
				{Account: Bank, Credit: 1_000_000},
			},
		})

		// Full consolidated report as of Q1 end (excludes Q2 loss):
		_, _, q1Bytes := hit(t, app, http.MethodGet, "/v1/finance/consolidated?to=2026-03-31T23:59:59Z", org, nil)
		var q1 ConsolidatedReport
		if err := json.Unmarshal(q1Bytes, &q1); err != nil {
			t.Fatalf("decode q1: %v", err)
		}
		if !q1.Balanced {
			t.Fatalf("q1 consolidated report not balanced: %+v", q1)
		}
		if q1.TotalEliminatedAssets != 1_000_000 || q1.TotalEliminatedLiabilities != 1_000_000 {
			t.Errorf("q1 partial BS elimination = %d/%d, want 1000000/1000000",
				q1.TotalEliminatedAssets, q1.TotalEliminatedLiabilities)
		}
		if q1.TotalEliminatedRevenue != 1_000_000 || q1.TotalEliminatedExpense != 1_000_000 {
			t.Errorf("q1 partial P&L elimination = %d/%d, want 1000000/1000000",
				q1.TotalEliminatedRevenue, q1.TotalEliminatedExpense)
		}
		if q1.ConsolidatedBalanceSheet.TotalAssets != 200_000 || q1.ConsolidatedBalanceSheet.TotalLiabilities != 0 {
			t.Errorf("q1 BS assets/liab = %d/%d, want 200000/0",
				q1.ConsolidatedBalanceSheet.TotalAssets, q1.ConsolidatedBalanceSheet.TotalLiabilities)
		}
		// Sub-51 Q1 NI = -1,000,000 -> controlling = -510,000, NCI = -490,000.
		// Parent Q1 NI = +1,200,000 -> total controlling = +690,000, NCI = -490,000, sum = +200,000.
		if q1.ControllingNetIncome != 690_000 || q1.NoncontrollingNetIncome != -490_000 {
			t.Errorf("q1 NI split = %d/%d, want 690000/-490000", q1.ControllingNetIncome, q1.NoncontrollingNetIncome)
		}

		// Q2-only window (from=2026-03-31T23:59:59Z, to=2026-06-30T23:59:59Z):
		_, _, q2Bytes := hit(t, app, http.MethodGet, "/v1/finance/consolidated?from=2026-03-31T23:59:59Z&to=2026-06-30T23:59:59Z", org, nil)
		var q2 ConsolidatedReport
		if err := json.Unmarshal(q2Bytes, &q2); err != nil {
			t.Fatalf("decode q2: %v", err)
		}
		if !q2.Balanced {
			t.Fatalf("q2 consolidated report not balanced: %+v", q2)
		}
		if q2.ConsolidatedPnL.NetIncome != -1_000_000 {
			t.Errorf("q2 period NetIncome = %d, want -1000000", q2.ConsolidatedPnL.NetIncome)
		}
		if q2.ControllingNetIncome != -510_000 || q2.NoncontrollingNetIncome != -490_000 {
			t.Errorf("q2 negative NI split = %d/%d, want -510000/-490000", q2.ControllingNetIncome, q2.NoncontrollingNetIncome)
		}
		if q2.ControllingNetIncome+q2.NoncontrollingNetIncome != q2.ConsolidatedPnL.NetIncome {
			t.Errorf("q2 NI split conservation violated")
		}
		if q2.ControllingEquity+q2.NoncontrollingEquity != q2.ConsolidatedBalanceSheet.TotalEquity {
			t.Errorf("q2 Equity split conservation violated")
		}
	})
}

func TestConsolidationEntityValidationUpsertAndSandboxIsolation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)
		const org = "val-org"

		// Invalid entity registrations must return 400.
		badPayloads := []string{
			`{"id":"","name":"X","role":"parent","ownershipBps":10000}`,
			`{"id":"../etc","name":"X","role":"subsidiary","ownershipBps":5100}`,
			`{"id":"-bad","name":"X","role":"subsidiary","ownershipBps":5100}`,
			`{"id":"bad slug","name":"X","role":"subsidiary","ownershipBps":5100}`,
			`{"id":"ok-sub","name":"","role":"subsidiary","ownershipBps":5100}`,
			`{"id":"ok-sub","name":"X","role":"owner","ownershipBps":5100}`,
			`{"id":"ok-sub","name":"X","role":"subsidiary","ownershipBps":-1}`,
			`{"id":"ok-sub","name":"X","role":"subsidiary","ownershipBps":10001}`,
		}
		for _, body := range badPayloads {
			if c, _, out := hit(t, app, http.MethodPost, "/v1/finance/entities", org, []byte(body)); c != http.StatusBadRequest {
				t.Errorf("POST /v1/finance/entities %s: status=%d, want 400 (%s)", body, c, out)
			}
		}

		// Invalid entity query parameter must return 400 on authenticated read.
		if c, _, out := hit(t, app, http.MethodGet, "/v1/finance/pnl?entity=../escape", org, nil); c != http.StatusBadRequest {
			t.Errorf("GET /v1/finance/pnl?entity=../escape: status=%d, want 400 (%s)", c, out)
		}
		// Unauthenticated request with invalid entity still returns 401 first.
		if c, _, out := hit(t, app, http.MethodGet, "/v1/finance/pnl?entity=../escape", "", nil); c != http.StatusUnauthorized {
			t.Errorf("anonymous GET /v1/finance/pnl?entity=../escape: status=%d, want 401 (%s)", c, out)
		}

		// Upsert affiliate at 40% (consolidate=false), then upgrade stake to 51% (consolidate=true),
		// preserving createdAt.
		c, _, out := hit(t, app, http.MethodPost, "/v1/finance/entities", org,
			[]byte(`{"id":"growth-sub","name":"Growth Sub Inc.","role":"affiliate","ownershipBps":4000,"source":"manual"}`))
		if c != http.StatusOK {
			t.Fatalf("create affiliate: status=%d body=%s", c, out)
		}
		var first Entity
		_ = json.Unmarshal(out, &first)
		if first.Consolidate {
			t.Fatalf("40%% affiliate should not consolidate: %+v", first)
		}

		c, _, out = hit(t, app, http.MethodPost, "/v1/finance/entities", org,
			[]byte(`{"id":"growth-sub","name":"Growth Sub Inc.","role":"subsidiary","ownershipBps":5100,"source":"quickbooks:ops@hanzo.ai"}`))
		if c != http.StatusOK {
			t.Fatalf("upgrade to 51%% subsidiary: status=%d body=%s", c, out)
		}
		var updated Entity
		_ = json.Unmarshal(out, &updated)
		if !updated.Consolidate || updated.OwnershipBps != 5100 || updated.CreatedAt != first.CreatedAt {
			t.Errorf("upgraded entity mismatch: got=%+v first=%+v", updated, first)
		}

		// Sandbox isolation: entity registered in sandbox is invisible from live.
		c, _, out = hit(t, app, http.MethodPost, "/v1/finance/entities?sandbox=true", org,
			[]byte(`{"id":"sandbox-sub","name":"Sandbox Sub","role":"subsidiary","ownershipBps":10000}`))
		if c != http.StatusOK {
			t.Fatalf("create sandbox entity: status=%d body=%s", c, out)
		}
		_, _, liveList := hit(t, app, http.MethodGet, "/v1/finance/entities", org, nil)
		var liveResp EntitiesResponse
		_ = json.Unmarshal(liveList, &liveResp)
		for _, e := range liveResp.Entities {
			if e.ID == "sandbox-sub" {
				t.Errorf("sandbox entity leaked into live registry: %+v", liveResp.Entities)
			}
		}
		_, _, sbList := hit(t, app, http.MethodGet, "/v1/finance/entities?sandbox=true", org, nil)
		var sbResp EntitiesResponse
		_ = json.Unmarshal(sbList, &sbResp)
		if len(sbResp.Entities) != 1 || sbResp.Entities[0].ID != "sandbox-sub" {
			t.Errorf("sandbox registry = %+v, want [sandbox-sub]", sbResp.Entities)
		}
	})
}

func TestSplitByBpsOverflowAndConservation(t *testing.T) {
	cases := []struct {
		amt, bps int64
		wantC    int64
		wantNCI  int64
	}{
		{100_000, 5100, 51_000, 49_000},
		{101, 5100, 52, 49},
		{-101, 5100, -52, -49},
		{15_000_001, 5100, 7_650_001, 7_350_000},
		{0, 5100, 0, 0},
		{12345, 10000, 12345, 0},
		{12345, 0, 0, 12345},
	}
	for _, tc := range cases {
		c, n := splitByBps(tc.amt, tc.bps)
		if c != tc.wantC || n != tc.wantNCI || c+n != tc.amt {
			t.Errorf("splitByBps(%d, %d) = (%d, %d), want (%d, %d)", tc.amt, tc.bps, c, n, tc.wantC, tc.wantNCI)
		}
	}
	// Overflow safety check on huge int64 values.
	big := int64(math.MaxInt64 / 2)
	c, n := splitByBps(big, 5100)
	if c+n != big || c <= 0 || n <= 0 {
		t.Errorf("splitByBps overflow on big=%d: got (%d, %d)", big, c, n)
	}
}
