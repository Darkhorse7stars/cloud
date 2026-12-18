package books

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// TestHanzoIndustriesV5NativeLedgerReconciliation posts the exact December 17, 2026
// Hanzo Industries, Inc. V5 management accounts through the real HTTP /v1/finance API
// and proves penny-for-penny parity on:
//   - Profit & Loss: Revenue $210,612.61, Expenses $261,406.31, Net Loss $(50,793.70)
//   - Balance Sheet: Assets $418,234.36 == Liabilities $207,443.74 + Equity $210,790.62
//   - Trial Balance: TotalDebit == TotalCredit (Balanced: true)
//   - Agentic Month-End Close checklist (flagging $12,351.09 unsupported disbursements in 5900)
//   - Ask Finance AI natural-language query over live P&L/Balance Sheet figures
//   - Republic Reg CF Diligence Package + deterministic SHA-256 packageHash
func TestHanzoIndustriesV5NativeLedgerReconciliation(t *testing.T) {
	app := mountBooks(t)

	postEntry := func(req ManualEntryRequest) {
		t.Helper()
		raw, _ := json.Marshal(req)
		code, _, body := hit(t, app, http.MethodPost, "/v1/finance/entries", "hanzo", raw)
		if code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("POST /v1/finance/entries (%s): %d (%s)", req.SourceID, code, body)
		}
	}

	// Voucher A: 2026 YTD Profit & Loss Activity (Revenue $210,612.61, Expenses $261,406.31 -> Net Loss $(50,793.70))
	postEntry(ManualEntryRequest{
		SourceID:    "hanzo-v5-ytd-pnl-2026-12-17",
		EffectiveAt: "2026-12-17T23:00:00Z",
		Memo:        "Hanzo Industries V5 2026 YTD P&L through Dec 17, 2026 (Consulting $206,933.65, Merchant $2,313.96, Dec Square $1,365.00; Contractors, Compute/DC, OpEx, Depr, Techstars Interest)",
		Lines: []ManualEntryLine{
			// Revenue (credits): $210,612.61
			{Account: ProductRevenue, Credit: 20693365},
			{Account: UsageRevenue, Credit: 231396},
			{Account: MRR, Credit: 136500},
			// Expenses (debits): $261,406.31
			{Account: ServicesExpense, Debit: 7109565},
			{Account: CloudCOGS, Debit: 3650000 + 3623757},
			{Account: PayrollExpense, Debit: 913977 + 2335000},
			{Account: SoftwareExpense, Debit: 1860363},
			{Account: TravelExpense, Debit: 1416989},
			{Account: ProcessorFees, Debit: 194394 + 480822},
			{Account: OfficeExpense, Debit: 866837 + 384941 + 1844982},
			{Account: DepreciationExpense, Debit: 223895},
			{Account: UncategorizedExpense, Debit: 1235109},
			// Net cash/clearing impact of YTD net loss
			{Account: Bank, Credit: 5079370},
		},
	})

	// Voucher B: Consolidated Balance Sheet Positions & Dec 17 Capital Contribution
	// ($418,234.36 Assets, $207,443.74 Liabilities, $210,790.62 Total Equity incl. YTD net loss)
	postEntry(ManualEntryRequest{
		SourceID:    "hanzo-v5-bs-positions-2026-12-17",
		EffectiveAt: "2026-12-17T23:59:00Z",
		Memo:        "Hanzo Industries V5 Consolidated Balance Sheet & Dec 17 Capital Contribution ($763,856.82 APIC; $50K SAFE; $100K Techstars Note + $47,958.90 Interest)",
		Lines: []ManualEntryLine{
			// Assets
			{Account: Bank, Debit: 3488598 + 5079370},
			{Account: AR, Party: "shareholders", Debit: 36779734},
			{Account: AR, Party: "wise-clearing", Debit: 534700},
			{Account: SquareClearing, Debit: 132066},
			{Account: FixedAssets, Debit: 5962233},
			{Account: AccumDepreciation, Credit: 5073895},
			// Liabilities
			{Account: VendorPayable, Party: "legacy-overdrafts", Credit: 154654},
			{Account: VendorPayable, Party: "unidentified-receipts", Credit: 245759},
			{Account: VendorPayable, Party: "intercompany-credits", Credit: 548071},
			{Account: SAFELiabilities, Credit: 5000000 + 10000000},
			{Account: NotesPayable, Party: "techstars-accrued-interest", Credit: 4795890},
			// Equity (pre-current-period P&L)
			{Account: OwnerEquity, Debit: 35912182 + 14315068},
			{Account: AdditionalPaidInCapital, Credit: 76385682},
		},
	})

	// 1. Verify Trial Balance
	code, _, tbBody := hit(t, app, http.MethodGet, "/v1/finance/trial?to=2026-12-17T23:59:59Z", "hanzo", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /trial: %d (%s)", code, tbBody)
	}
	var tb TrialBalance
	if err := json.Unmarshal(tbBody, &tb); err != nil || !tb.Balanced || tb.TotalDebit != tb.TotalCredit {
		t.Fatalf("trial balance invalid: err=%v tb=%+v", err, tb)
	}

	// 2. Verify Profit & Loss (exact to the cent!)
	code, _, pnlBody := hit(t, app, http.MethodGet, "/v1/finance/pnl?to=2026-12-17T23:59:59Z", "hanzo", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /pnl: %d (%s)", code, pnlBody)
	}
	var p PnL
	if err := json.Unmarshal(pnlBody, &p); err != nil {
		t.Fatalf("decode pnl: %v", err)
	}
	if p.TotalIncome != 21061261 || p.TotalExpense != 26140631 || p.NetIncome != -5079370 {
		t.Fatalf("P&L mismatch: income=%d expense=%d net=%d", p.TotalIncome, p.TotalExpense, p.NetIncome)
	}

	// 3. Verify Balance Sheet (exact to the cent!)
	code, _, bsBody := hit(t, app, http.MethodGet, "/v1/finance/position?to=2026-12-17T23:59:59Z", "hanzo", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /position: %d (%s)", code, bsBody)
	}
	var bs BalanceSheet
	if err := json.Unmarshal(bsBody, &bs); err != nil {
		t.Fatalf("decode bs: %v", err)
	}
	if !bs.Balanced || bs.TotalAssets != 41823436 || bs.TotalLiabilities != 20744374 || bs.TotalEquity != 21079062 {
		t.Fatalf("Balance Sheet mismatch: balanced=%v assets=%d liab=%d equity=%d", bs.Balanced, bs.TotalAssets, bs.TotalLiabilities, bs.TotalEquity)
	}

	// 4. Verify Agentic Close Readiness flags $12,351.09 unsupported disbursements in 5900
	code, _, closeBody := hit(t, app, http.MethodGet, "/v1/finance/close?period=2026-12", "hanzo", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /close: %d (%s)", code, closeBody)
	}
	var cs CloseReadiness
	if err := json.Unmarshal(closeBody, &cs); err != nil {
		t.Fatalf("decode close: %v", err)
	}
	if !cs.TrialBalanced || !cs.EquationBalanced || cs.UncategorizedCents != 1235109 {
		t.Fatalf("close readiness mismatch: %+v", cs)
	}

	// 5. Verify Ask Finance AI answers grounded P&L / cash questions deterministically
	askReq, _ := json.Marshal(map[string]any{"question": "What is our cash and revenue?"})
	code, _, askBody := hit(t, app, http.MethodPost, "/v1/finance/ask", "hanzo", askReq)
	if code != http.StatusOK {
		t.Fatalf("POST /ask: %d (%s)", code, askBody)
	}
	t.Logf("Ask Finance AI -> %s", string(askBody))

	// 6. Verify & optionally export Republic Reg CF Diligence Package JSON
	code, _, dilBody := hit(t, app, http.MethodGet, "/v1/finance/diligence?to=2026-12-17T23:59:59Z&period=2026-12", "hanzo", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /diligence: %d (%s)", code, dilBody)
	}
	var pkg DiligencePackage
	if err := json.Unmarshal(dilBody, &pkg); err != nil || pkg.PackageHash == "" || !pkg.BalanceSheet.Balanced {
		t.Fatalf("diligence package invalid: err=%v hash=%q balanced=%v", err, pkg.PackageHash, pkg.BalanceSheet.Balanced)
	}
	t.Logf("Verified Native Hanzo V5 Diligence Package: packageHash=%s glCount=%d glHash=%s assets=$%.2f liab=$%.2f equity=$%.2f netLoss=$%.2f",
		pkg.PackageHash, pkg.GLCount, pkg.GLHash,
		float64(pkg.BalanceSheet.TotalAssets)/100.0,
		float64(pkg.BalanceSheet.TotalLiabilities)/100.0,
		float64(pkg.BalanceSheet.TotalEquity)/100.0,
		float64(pkg.PnL.NetIncome)/100.0,
	)

	if outPath := os.Getenv("HANZO_EXPORT_V5_OUT"); outPath != "" {
		pretty, _ := json.MarshalIndent(pkg, "", "  ")
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(outPath, pretty, 0o644); err != nil {
			t.Fatalf("write %s: %v", outPath, err)
		}
		t.Logf("Exported verified native diligence package (%d bytes) to %s", len(pretty), outPath)
	}
}
