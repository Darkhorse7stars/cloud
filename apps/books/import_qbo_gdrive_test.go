package books

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestMapQBOAccountCoverage(t *testing.T) {
	cases := []struct {
		in    string
		want  string
		exact bool
	}{
		{"1000", Bank, true},
		{"5300 Software & SaaS", SoftwareExpense, true},
		{"Operating Checking", Bank, true},
		{"Mercury Bank", Bank, true},
		{"Square Clearing", SquareClearing, true},
		{"Square", SquareClearing, true},
		{"Accounts Receivable (A/R)", AR, true},
		{"Prepaid Insurance", PrepaidExpenses, true},
		{"Prepaid Rent", PrepaidExpenses, true},
		{"Computer Equipment", FixedAssets, true},
		{"Fixed Assets", FixedAssets, true},
		{"Accumulated Depreciation", AccumDepreciation, true},
		{"Accounts Payable (A/P)", VendorPayable, true},
		{"YC SAFE", SAFELiabilities, true},
		{"Convertible Note - 2026", SAFELiabilities, true},
		{"Notes Payable - Techstars", NotesPayable, true},
		{"Sales Tax Payable", SalesTaxPayable, true},
		{"Deferred Revenue", CustomerWallet, true},
		{"Owner's Equity", OwnerEquity, true},
		{"Retained Earnings", OwnerEquity, true},
		{"Additional Paid-In Capital", AdditionalPaidInCapital, true},
		{"Founder Capital Contribution", AdditionalPaidInCapital, true},
		{"Consulting Revenue", ProductRevenue, true},
		{"Consulting", ProductRevenue, true},
		{"Sales", ProductRevenue, true},
		{"Recurring Subscription Revenue", MRR, true},
		{"AI Usage Revenue", UsageRevenue, true},
		{"Independent Contractors", ServicesExpense, true},
		{"Cost of Goods Sold (COGS)", CloudCOGS, true},
		{"Cost of Sales", CloudCOGS, true},
		{"AWS Cloud Hosting", CloudCOGS, true},
		{"AI Compute & GPUs", CloudCOGS, true},
		{"Office Rent", OfficeExpense, true},
		{"Rent", OfficeExpense, true},
		{"Software & Subscriptions", SoftwareExpense, true},
		{"Business Travel", TravelExpense, true},
		{"Meals & Entertainment", MealsExpense, true},
		{"Digital Marketing & Ads", MarketingExpense, true},
		{"Payroll & Officer Compensation", PayrollExpense, true},
		{"Depreciation Expense", DepreciationExpense, true},
		{"Bank Fees & Charges", ProcessorFees, true},
		{"Techstars Interest Expense", ProcessorFees, true},
		{"Mystery Unclassified Spend", UncategorizedExpense, false},
	}
	for _, tc := range cases {
		got, exact := mapQBOAccount(tc.in)
		if got != tc.want || exact != tc.exact {
			t.Errorf("mapQBOAccount(%q) = (%s, %v), want (%s, %v)", tc.in, got, exact, tc.want, tc.exact)
		}
	}
}

func TestImportQuickBooksCSVBalancedAndSingleSided(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)

		// 1. Multi-line balanced QuickBooks Journal CSV with preamble, blank-date
		// continuation lines, Date+Num grouping, and a trailing Total row.
		journalCSV := strings.Join([]string{
			"Hanzo Industries Inc.",
			"Journal",
			"January - March 2026",
			"",
			"Date,Transaction Type,Num,Name,Memo/Description,Account,Debit,Credit",
			"01/15/2026,Journal Entry,JE-100,Investor A,Seed SAFE proceeds,Operating Checking,25000.00,",
			",,,Investor A,Seed SAFE proceeds,YC SAFE,,25000.00",
			"02/01/2026,Journal Entry,JE-101,Client Corp,Feb consulting retainer,Operating Checking,10000.00,",
			"02/01/2026,Journal Entry,JE-101,Client Corp,Feb consulting retainer,Consulting Revenue,,10000.00",
			"02/10/2026,Expense,EXP-201,AWS,GPU cluster hosting,AWS Cloud Hosting,3200.50,",
			"02/10/2026,Expense,EXP-201,AWS,GPU cluster hosting,Operating Checking,,3200.50",
			"TOTAL,,,,,,38200.50,38200.50",
		}, "\n")

		payload, _ := json.Marshal(QuickBooksImportRequest{
			Format:       "csv",
			CSV:          journalCSV,
			SourcePrefix: "qbo-q1",
		})
		code, cache, body := hit(t, app, http.MethodPost, "/v1/finance/import/quickbooks", "acme", payload)
		if code != http.StatusOK || cache != "no-store" {
			t.Fatalf("POST /import/quickbooks csv: status=%d cache=%q body=%s", code, cache, body)
		}
		var res QuickBooksImportResponse
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("decode response: %v (%s)", err, body)
		}
		if res.Posted != 3 || res.Skipped != 0 {
			t.Fatalf("posted=%d skipped=%d, want 3/0 (%+v)", res.Posted, res.Skipped, res)
		}
		wantTotal := int64(2500000 + 1000000 + 320050)
		if res.TotalDebit != wantTotal || res.TotalCredit != wantTotal {
			t.Fatalf("totals=(%d, %d), want (%d, %d)", res.TotalDebit, res.TotalCredit, wantTotal, wantTotal)
		}
		if len(res.Warnings) != 0 {
			t.Errorf("unexpected warnings for exact QBO accounts: %v", res.Warnings)
		}

		// Re-importing the exact same CSV is 100% idempotent (0 posted, 3 skipped).
		code, _, body = hit(t, app, http.MethodPost, "/v1/finance/import/quickbooks", "acme", payload)
		if code != http.StatusOK {
			t.Fatalf("re-import status=%d (%s)", code, body)
		}
		var res2 QuickBooksImportResponse
		if err := json.Unmarshal(body, &res2); err != nil {
			t.Fatalf("decode re-import: %v", err)
		}
		if res2.Posted != 0 || res2.Skipped != 3 || res2.TotalDebit != 0 || res2.TotalCredit != 0 {
			t.Fatalf("re-import = %+v, want posted=0 skipped=3 totals=0", res2)
		}

		// 2. Single-sided CSV with Amount column, unknown expense fallback to 5900, and
		// auto-offset to 1000 Bank when Split is absent.
		singleSidedCSV := strings.Join([]string{
			"Date,Account,Split,Name,Memo/Description,Amount",
			"02/15/2026,Software & Subscriptions,,GitHub,Team plan,49.00",
			"02/16/2026,Mystery Widget Club,,Unknown Vendor,Odd charge,125.00",
		}, "\n")
		singlePayload, _ := json.Marshal(QuickBooksImportRequest{
			Format: "csv",
			CSV:    singleSidedCSV,
		})
		code, _, body = hit(t, app, http.MethodPost, "/v1/finance/import/quickbooks", "acme", singlePayload)
		if code != http.StatusOK {
			t.Fatalf("single-sided CSV: status=%d (%s)", code, body)
		}
		var resSingle QuickBooksImportResponse
		if err := json.Unmarshal(body, &resSingle); err != nil {
			t.Fatalf("decode single-sided: %v", err)
		}
		if resSingle.Posted != 2 || resSingle.TotalDebit != 17400 || resSingle.TotalCredit != 17400 {
			t.Fatalf("single-sided = %+v, want posted=2 total=17400", resSingle)
		}
		if len(resSingle.Warnings) < 2 {
			t.Errorf("expected fallback & Bank offset warnings, got %v", resSingle.Warnings)
		}

		// Verify P&L and Balance Sheet remain strictly balanced.
		_, _, tbBody := hit(t, app, http.MethodGet, "/v1/finance/trial", "acme", nil)
		var tb TrialBalance
		if err := json.Unmarshal(tbBody, &tb); err != nil || !tb.Balanced {
			t.Fatalf("trial balance invalid: err=%v tb=%+v", err, tb)
		}
		_, _, pnlBody := hit(t, app, http.MethodGet, "/v1/finance/pnl", "acme", nil)
		var pnl PnL
		if err := json.Unmarshal(pnlBody, &pnl); err != nil {
			t.Fatalf("decode pnl: %v", err)
		}
		// Income: $10,000.00; Expenses: $3,200.50 (CloudCOGS) + $49.00 (Software) + $125.00 (5900) = $3,374.50
		if pnl.TotalIncome != 1000000 || pnl.TotalExpense != 337450 {
			t.Errorf("P&L income=%d expense=%d, want 1000000 / 337450", pnl.TotalIncome, pnl.TotalExpense)
		}
		_, _, bsBody := hit(t, app, http.MethodGet, "/v1/finance/position", "acme", nil)
		var bs BalanceSheet
		if err := json.Unmarshal(bsBody, &bs); err != nil || !bs.Balanced {
			t.Fatalf("balance sheet invalid: err=%v bs=%+v", err, bs)
		}
	})
}

func TestImportQuickBooksJSONAutoMapValidationAndPeriodLock(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)

		// 1. Valid JSON entries mixing accountName auto-mapping and explicit account numbers.
		reqBody, _ := json.Marshal(QuickBooksImportRequest{
			Format:       "json",
			SourcePrefix: "qbo-sync",
			Entries: []QuickBooksImportEntry{
				{
					ID:          "je-001",
					EffectiveAt: "2026-01-20",
					Memo:        "MacBook purchase & capital contribution",
					Lines: []QuickBooksImportLine{
						{AccountName: "Equipment", Debit: 300000},
						{AccountName: "Checking", Debit: 700000},
						{AccountName: "Additional Paid-In Capital", Credit: 1000000},
					},
				},
				{
					ID:          "je-002",
					EffectiveAt: "2026-01-31T23:00:00Z",
					Memo:        "Monthly depreciation + unknown spend",
					Lines: []QuickBooksImportLine{
						{AccountName: "Depreciation", Debit: 10000},
						{AccountName: "Accumulated Depreciation", Credit: 10000},
						{AccountName: "Unusual Snack Box", Debit: 2500},
						{Account: Bank, Credit: 2500},
					},
				},
			},
		})
		code, _, body := hit(t, app, http.MethodPost, "/v1/finance/import/quickbooks", "acme", reqBody)
		if code != http.StatusOK {
			t.Fatalf("POST /import/quickbooks json: %d (%s)", code, body)
		}
		var res QuickBooksImportResponse
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if res.Posted != 2 || res.Skipped != 0 || res.TotalDebit != 1012500 || res.TotalCredit != 1012500 {
			t.Fatalf("got %+v, want posted=2 skipped=0 total=1012500", res)
		}
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], UncategorizedExpense) {
			t.Errorf("expected 1 warning for Unusual Snack Box -> 5900, got %v", res.Warnings)
		}

		// 2. Unbalanced JSON entry must be rejected with 400.
		badBody, _ := json.Marshal(QuickBooksImportRequest{
			Format: "json",
			Entries: []QuickBooksImportEntry{
				{
					ID:          "je-bad",
					EffectiveAt: "2026-02-01",
					Lines: []QuickBooksImportLine{
						{AccountName: "Software", Debit: 5000},
						{AccountName: "Checking", Credit: 4000},
					},
				},
			},
		})
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/import/quickbooks", "acme", badBody); code != http.StatusBadRequest {
			t.Errorf("unbalanced JSON entry: status=%d, want 400 (%s)", code, out)
		}

		// 3. Close 2026-01, then verify QuickBooks import into 2026-01 is refused 409 period_closed.
		closeReq := []byte(`{"period":"2026-01","strict":false}`)
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/close", "acme", closeReq); code != http.StatusOK {
			t.Fatalf("POST /close 2026-01: %d (%s)", code, out)
		}
		lockedBody, _ := json.Marshal(QuickBooksImportRequest{
			Format: "json",
			Entries: []QuickBooksImportEntry{
				{
					ID:          "je-locked",
					EffectiveAt: "2026-01-15",
					Lines: []QuickBooksImportLine{
						{AccountName: "Travel", Debit: 15000},
						{AccountName: "Checking", Credit: 15000},
					},
				},
			},
		})
		code, _, out := hit(t, app, http.MethodPost, "/v1/finance/import/quickbooks", "acme", lockedBody)
		if code != http.StatusConflict || !bytes.Contains(out, []byte("period_closed")) {
			t.Errorf("closed period import: status=%d body=%s, want 409 period_closed", code, out)
		}

		// 4. Sandbox isolation: sandbox=true writes to sandbox ledger, invisible to live.
		sbBody, _ := json.Marshal(QuickBooksImportRequest{
			Sandbox: true,
			Format:  "json",
			Entries: []QuickBooksImportEntry{
				{
					ID:          "je-sb-1",
					EffectiveAt: "2026-01-10",
					Memo:        "Sandbox only",
					Lines: []QuickBooksImportLine{
						{AccountName: "Marketing", Debit: 50000},
						{AccountName: "Checking", Credit: 50000},
					},
				},
			},
		})
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/import/quickbooks", "acme", sbBody); code != http.StatusOK {
			t.Fatalf("sandbox import failed (should not see live period lock): %d (%s)", code, out)
		}
		_, _, sbPnl := hit(t, app, http.MethodGet, "/v1/finance/pnl?sandbox=true", "acme", nil)
		if !bytes.Contains(sbPnl, []byte("50000")) {
			t.Errorf("sandbox pnl missing 50000: %s", sbPnl)
		}
	})
}

func TestImportGoogleDriveEndToEndViaProviderHTTP(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)

		qboSheetCSV := strings.Join([]string{
			"Date,Num,Name,Memo/Description,Account,Debit,Credit",
			"03/05/2026,JE-500,Vercel,Pro team hosting,Cloud Hosting,200.00,",
			"03/05/2026,JE-500,Vercel,Pro team hosting,Checking,,200.00",
			"03/10/2026,JE-501,Acme Client,March SaaS ARR,Recurring Subscription Revenue,,5000.00",
			"03/10/2026,JE-501,Acme Client,March SaaS ARR,Checking,5000.00,",
		}, "\n")

		boaCSV := strings.Join([]string{
			"Description,,Summary Amt.",
			"Beginning balance as of 03/01/2026,,1000.00",
			"",
			"Date,Description,Amount,Running Bal.",
			"03/12/2026,AWS CLOUD SERVICES,-450.00,550.00",
			"03/14/2026,STRIPE MERCHANT FEE,-12.50,537.50",
		}, "\n")

		ofxStmt := `OFXHEADER:100
DATA:OFXSGML
<OFX>
<BANKMSGSRSV1><STMTTRNRS><STMTRS><CURDEF>USD
<BANKTRANLIST>
<STMTTRN>
<TRNTYPE>DEBIT
<DTPOSTED>20260318120000
<TRNAMT>-89.00
<FITID>GD-OFX-001
<NAME>GITHUB INC
<MEMO>SUBSCRIPTION
</STMTTRN>
</BANKTRANLIST>
</STMTRS></STMTTRNRS></BANKMSGSRSV1>
</OFX>`

		var (
			gotOrg       string
			gotUser      string
			gotAuth      string
			gotFolder    string
			disconnected bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotOrg = r.Header.Get("X-Org-Id")
			gotUser = r.Header.Get("X-User-Id")
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			if disconnected {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"Google account is not connected; connect Google via POST /v1/provider/google/user/connect"}`))
				return
			}
			switch r.URL.Path {
			case "/v1/provider/google/drive/files":
				gotFolder = r.URL.Query().Get("folderId")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"id": "folder-sub", "name": "Archive", "mimeType": "application/vnd.google-apps.folder"},
						{"id": "img-1", "name": "logo.png", "mimeType": "image/png"},
						{"id": "sheet-qbo", "name": "Q1 QuickBooks Journal", "mimeType": "application/vnd.google-apps.spreadsheet"},
						{"id": "csv-bank", "name": "bofa-march-2026.csv", "mimeType": "text/csv"},
						{"id": "ofx-bank", "name": "chase-march-2026.ofx", "mimeType": "application/x-ofx"},
						{"id": "bad-csv", "name": "broken.csv", "mimeType": "text/csv"},
					},
				})
			case "/v1/provider/google/drive/files/sheet-qbo":
				if r.URL.Query().Get("includeContent") != "true" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"file":            map[string]any{"id": "sheet-qbo", "name": "Q1 QuickBooks Journal", "mimeType": "application/vnd.google-apps.spreadsheet"},
					"content":         qboSheetCSV,
					"contentMimeType": "text/csv",
				})
			case "/v1/provider/google/drive/files/csv-bank":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"file":            map[string]any{"id": "csv-bank", "name": "bofa-march-2026.csv", "mimeType": "text/csv"},
					"content":         boaCSV,
					"contentMimeType": "text/csv",
				})
			case "/v1/provider/google/drive/files/ofx-bank":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"file":            map[string]any{"id": "ofx-bank", "name": "chase-march-2026.ofx", "mimeType": "application/x-ofx"},
					"content":         ofxStmt,
					"contentMimeType": "application/x-ofx",
				})
			case "/v1/provider/google/drive/files/bad-csv":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"file":            map[string]any{"id": "bad-csv", "name": "broken.csv", "mimeType": "text/csv"},
					"content":         "not,a,financial,table\nfoo,bar,baz,qux\n",
					"contentMimeType": "text/csv",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		mounted.drive = newProviderDriveReader(srv.URL, srv.Client())

		// Helper that includes Authorization header to prove auth/org forwarding.
		postDrive := func(payload any) (int, []byte) {
			t.Helper()
			b, _ := json.Marshal(payload)
			req := httptest.NewRequest(http.MethodPost, "/v1/finance/import/gdrive", bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Org-Id", "acme")
			req.Header.Set("X-User-Id", "u-acme")
			req.Header.Set("Authorization", "Bearer test-caller-jwt")
			resp, err := app.Test(req, wireCfg)
			if err != nil {
				t.Fatalf("POST /import/gdrive: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(resp.Body)
			return resp.StatusCode, buf.Bytes()
		}

		// 1. Not connected -> 403 google_not_connected with connect hint.
		disconnected = true
		code, body := postDrive(GoogleDriveImportRequest{FolderID: "fin-folder-1", Kind: "auto"})
		if code != http.StatusForbidden {
			t.Fatalf("disconnected drive: status=%d, want 403 (%s)", code, body)
		}
		if !bytes.Contains(body, []byte("google_not_connected")) || !bytes.Contains(body, []byte("POST /v1/provider/google/user/connect")) {
			t.Errorf("disconnected error missing code/hint: %s", body)
		}

		// 2. Connected -> scans 4 candidate files (skipping folder + png), imports 3 valid
		// files (2 QBO vouchers + 2 BoA CSV bank txns + 1 OFX bank txn), records 1 error for broken.csv.
		disconnected = false
		code, body = postDrive(GoogleDriveImportRequest{FolderID: "fin-folder-1", Kind: "auto"})
		if code != http.StatusOK {
			t.Fatalf("connected drive import: status=%d (%s)", code, body)
		}
		if gotOrg != "acme" || gotUser != "u-acme" || gotAuth != "Bearer test-caller-jwt" || gotFolder != "fin-folder-1" {
			t.Errorf("forwarded context mismatch: org=%q user=%q auth=%q folder=%q", gotOrg, gotUser, gotAuth, gotFolder)
		}
		var res GoogleDriveImportResponse
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("decode drive response: %v (%s)", err, body)
		}
		if res.FilesScanned != 4 || res.FilesImported != 3 || res.VouchersPosted != 5 || res.BankTxnsImported != 3 || len(res.Errors) != 1 {
			t.Fatalf("first drive sync = %+v, want scanned=4 imported=3 vouchers=5 bankTxns=3 errors=1", res)
		}

		// 3. Re-running the exact same folder scan is 100% idempotent (0 new vouchers, 0 new bank txns).
		code, body = postDrive(GoogleDriveImportRequest{FolderID: "fin-folder-1", Kind: "auto"})
		if code != http.StatusOK {
			t.Fatalf("second drive sync: status=%d (%s)", code, body)
		}
		var res2 GoogleDriveImportResponse
		if err := json.Unmarshal(body, &res2); err != nil {
			t.Fatalf("decode second drive response: %v", err)
		}
		if res2.VouchersPosted != 0 || res2.BankTxnsImported != 0 || res2.FilesImported != 3 {
			t.Fatalf("second drive sync not idempotent: %+v", res2)
		}

		// 4. Single-file import mode (fileId) also works cleanly.
		code, body = postDrive(GoogleDriveImportRequest{FileID: "sheet-qbo", Kind: "quickbooks"})
		if code != http.StatusOK {
			t.Fatalf("single fileId drive sync: status=%d (%s)", code, body)
		}
		var res3 GoogleDriveImportResponse
		if err := json.Unmarshal(body, &res3); err != nil {
			t.Fatalf("decode single file response: %v", err)
		}
		if res3.FilesScanned != 1 || res3.FilesImported != 1 || res3.VouchersPosted != 0 || len(res3.Errors) != 0 {
			t.Fatalf("single fileId drive sync = %+v", res3)
		}

		// 5. Verify Trial Balance & P&L reflect all imported QBO + Bank entries accurately.
		_, _, pnlBody := hit(t, app, http.MethodGet, "/v1/finance/pnl", "acme", nil)
		var pnl PnL
		if err := json.Unmarshal(pnlBody, &pnl); err != nil {
			t.Fatalf("decode pnl: %v", err)
		}
		// Income: $5,000.00 (MRR)
		// Expenses: $200.00 (QBO CloudCOGS) + $450.00 (BoA AWS CloudCOGS) + $12.50 (BoA Stripe Fee) + $89.00 (OFX GitHub Uncategorized) = $751.50
		if pnl.TotalIncome != 500000 || pnl.TotalExpense != 75150 {
			t.Errorf("P&L after Drive import: income=%d expense=%d, want 500000 / 75150", pnl.TotalIncome, pnl.TotalExpense)
		}
		_, _, tbBody := hit(t, app, http.MethodGet, "/v1/finance/trial", "acme", nil)
		var tb TrialBalance
		if err := json.Unmarshal(tbBody, &tb); err != nil || !tb.Balanced {
			t.Fatalf("trial balance invalid after Drive import: err=%v tb=%+v", err, tb)
		}
	})
}
