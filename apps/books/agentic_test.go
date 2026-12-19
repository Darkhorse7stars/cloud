package books

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestExtendedStartupChartAndContraAssetBalanceSheet(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)

		// Verify all 8 new startup GAAP accounts are seeded alongside existing ones.
		code, _, body := hit(t, app, http.MethodGet, "/v1/finance/accounts", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /accounts: %d (%s)", code, body)
		}
		var accts []Account
		if err := json.Unmarshal(body, &accts); err != nil {
			t.Fatalf("decode accounts: %v", err)
		}
		byNum := map[string]Account{}
		for _, a := range accts {
			byNum[a.Number] = a
		}
		for _, want := range []struct {
			num   string
			typ   AccountType
			party PartyType
		}{
			{PrepaidExpenses, Asset, NoParty},
			{FixedAssets, Asset, NoParty},
			{AccumDepreciation, Asset, NoParty},
			{NotesPayable, Liability, Payable},
			{SAFELiabilities, Liability, NoParty},
			{AdditionalPaidInCapital, Equity, NoParty},
			{PayrollExpense, Expense, NoParty},
			{DepreciationExpense, Expense, NoParty},
			// Original accounts untouched:
			{Bank, Asset, NoParty},
			{CustomerWallet, Liability, NoParty},
			{OwnerEquity, Equity, NoParty},
			{UsageRevenue, Income, NoParty},
			{UncategorizedExpense, Expense, NoParty},
		} {
			got, ok := byNum[want.num]
			if !ok {
				t.Fatalf("missing account %s in seeded chart", want.num)
			}
			if got.Type != want.typ || got.Party != want.party {
				t.Errorf("account %s = (%s,%s), want (%s,%s)", want.num, got.Type, got.Party, want.typ, want.party)
			}
		}

		// Seed equity ($100k), SAFE ($250k), Note Payable ($50k), Laptop ($3,600), 1mo Depreciation ($100).
		entries := []string{
			`{"sourceId":"cap-1","effectiveAt":"2026-01-01T00:00:00Z","memo":"Founder equity + APIC","lines":[{"account":"1000","debit":10000000},{"account":"3000","credit":100000},{"account":"3100","credit":9900000}]}`,
			`{"sourceId":"safe-1","effectiveAt":"2026-01-10T00:00:00Z","memo":"Seed SAFE","lines":[{"account":"1000","debit":25000000},{"account":"2500","credit":25000000}]}`,
			`{"sourceId":"note-1","effectiveAt":"2026-01-15T00:00:00Z","memo":"Equipment loan","lines":[{"account":"1000","debit":5000000},{"account":"2400","credit":5000000,"party":"Silicon Valley Bank"}]}`,
			`{"sourceId":"capex-1","effectiveAt":"2026-01-20T00:00:00Z","memo":"MacBook Pro","lines":[{"account":"1500","debit":360000},{"account":"1000","credit":360000}]}`,
			`{"sourceId":"depr-1","effectiveAt":"2026-01-31T23:59:59Z","memo":"Jan depreciation","lines":[{"account":"5860","debit":10000},{"account":"1510","credit":10000}]}`,
		}
		for _, payload := range entries {
			if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme", []byte(payload)); code != http.StatusOK {
				t.Fatalf("POST /entries (%s): %d (%s)", payload, code, out)
			}
		}

		// Verify Balance Sheet: contra-asset 1510 reduces net assets cleanly and equation balances.
		_, _, bsBody := hit(t, app, http.MethodGet, "/v1/finance/position", "acme", nil)
		var bs BalanceSheet
		if err := json.Unmarshal(bsBody, &bs); err != nil {
			t.Fatalf("decode position: %v", err)
		}
		if !bs.Balanced {
			t.Fatalf("balance sheet must balance with contra-asset 1510: %s", bsBody)
		}
		// Cash = 100k + 250k + 50k - 3.6k = $396,400 (39640000)
		// FixedAssets = +360000, AccumDepreciation = -10000 => Net Assets = 39990000 ($399,900)
		if bs.TotalAssets != 39990000 {
			t.Errorf("totalAssets = %d, want 39990000 (contra-asset 1510 must reduce net assets)", bs.TotalAssets)
		}
		if bs.TotalLiabilities != 30000000 {
			t.Errorf("totalLiabilities = %d, want 30000000 (SAFE 250k + Note 50k)", bs.TotalLiabilities)
		}
		// Equity = 100k (3000 + 3100) - 100 (depreciation retained earnings) = 9990000
		if bs.TotalEquity != 9990000 {
			t.Errorf("totalEquity = %d, want 9990000", bs.TotalEquity)
		}
		var sawContra bool
		for _, l := range bs.Assets {
			if l.Account == AccumDepreciation {
				sawContra = true
				if l.Amount != -10000 {
					t.Errorf("contra-asset 1510 amount = %d, want -10000", l.Amount)
				}
			}
		}
		if !sawContra {
			t.Errorf("expected contra-asset 1510 on Balance Sheet assets: %+v", bs.Assets)
		}

		// Verify Trial Balance places 1510 on credit side and balances.
		_, _, tbBody := hit(t, app, http.MethodGet, "/v1/finance/trial", "acme", nil)
		var tb TrialBalance
		if err := json.Unmarshal(tbBody, &tb); err != nil {
			t.Fatalf("decode trial: %v", err)
		}
		if !tb.Balanced {
			t.Fatalf("trial balance must balance: %s", tbBody)
		}
		if d, c := closingOf(tb, AccumDepreciation); d != 0 || c != 10000 {
			t.Errorf("trial 1510 = (debit=%d, credit=%d), want (0, 10000)", d, c)
		}

		// Verify NotesPayable (2400, Party: Payable) wrote a payment_ledger_entry subledger row.
		st, err := mounted.storeFor("acme", false)
		if err != nil {
			t.Fatalf("storeFor: %v", err)
		}
		var pleCount int
		if err := st.db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM payment_ledger_entry WHERE account = $1 AND party_type = 'payable'`, NotesPayable).Scan(&pleCount); err != nil {
			t.Fatalf("query payment_ledger_entry: %v", err)
		}
		if pleCount != 1 {
			t.Errorf("expected 1 payment_ledger_entry for NotesPayable 2400, got %d", pleCount)
		}
	})
}

func TestManualJournalEntryValidationIdempotencyAndIsolation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)

		// Invalid payloads must fail 400 and write zero GL rows.
		badPayloads := []struct {
			name string
			body string
		}{
			{"missing sourceId", `{"lines":[{"account":"1000","debit":100},{"account":"3000","credit":100}]}`},
			{"bad effectiveAt", `{"sourceId":"e1","effectiveAt":"not-a-date","lines":[{"account":"1000","debit":100},{"account":"3000","credit":100}]}`},
			{"single leg", `{"sourceId":"e2","lines":[{"account":"1000","debit":100}]}`},
			{"unknown account", `{"sourceId":"e3","lines":[{"account":"9999","debit":100},{"account":"3000","credit":100}]}`},
			{"negative cents", `{"sourceId":"e4","lines":[{"account":"1000","debit":-100},{"account":"3000","credit":-100}]}`},
			{"both debit and credit", `{"sourceId":"e5","lines":[{"account":"1000","debit":100,"credit":50},{"account":"3000","credit":50}]}`},
			{"zero line", `{"sourceId":"e6","lines":[{"account":"1000","debit":0},{"account":"3000","credit":0}]}`},
			{"unbalanced 1 cent", `{"sourceId":"e7","lines":[{"account":"1000","debit":100},{"account":"3000","credit":99}]}`},
			{"self-canceling same account", `{"sourceId":"e8","lines":[{"account":"1000","debit":100},{"account":"1000","credit":100}]}`},
		}
		for _, tc := range badPayloads {
			code, cache, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme", []byte(tc.body))
			if code != http.StatusBadRequest {
				t.Errorf("%s: status %d, want 400 (%s)", tc.name, code, out)
			}
			if cache != "" {
				t.Errorf("%s: refusal must not set Cache-Control, got %q", tc.name, cache)
			}
		}

		// Valid entry with YYYY-MM-DD effectiveAt normalizes to RFC3339 and posts once.
		valid := `{"sourceId":"je-payroll-1","effectiveAt":"2026-03-15","memo":"Mid-March payroll","lines":[{"account":"5850","debit":1500000},{"account":"1000","credit":1500000}]}`
		code, cache, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme", []byte(valid))
		if code != http.StatusOK || cache != "no-store" {
			t.Fatalf("valid POST /entries: status=%d cache=%q body=%s", code, cache, out)
		}
		var resp ManualEntryResponse
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("decode entry resp: %v", err)
		}
		if !resp.Posted || resp.SourceKind != "manual" || resp.SourceID != "je-payroll-1" || resp.TotalCents != 1500000 || resp.EffectiveAt != "2026-03-15T00:00:00Z" || resp.LineCount != 2 {
			t.Fatalf("unexpected first post response: %+v", resp)
		}

		// Idempotent replay: posted=false and GL count remains 2.
		code, _, out = hit(t, app, http.MethodPost, "/v1/finance/entries", "acme", []byte(valid))
		if code != http.StatusOK {
			t.Fatalf("replay POST /entries: %d (%s)", code, out)
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("decode replay resp: %v", err)
		}
		if resp.Posted {
			t.Errorf("replay must be idempotent (posted=false), got %+v", resp)
		}
		_, _, glBody := hit(t, app, http.MethodGet, "/v1/finance/gl", "acme", nil)
		var gl []GLRow
		_ = json.Unmarshal(glBody, &gl)
		if len(gl) != 2 {
			t.Errorf("expected exactly 2 GL rows after replay, got %d", len(gl))
		}

		// Sandbox body flag isolates from live ledger.
		sb := `{"sandbox":true,"sourceId":"je-sb-1","effectiveAt":"2026-03-15T00:00:00Z","memo":"Sandbox only","lines":[{"account":"1000","debit":5000},{"account":"3000","credit":5000}]}`
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme", []byte(sb)); code != http.StatusOK {
			t.Fatalf("sandbox POST /entries: %d (%s)", code, out)
		}
		_, _, liveGL := hit(t, app, http.MethodGet, "/v1/finance/gl", "acme", nil)
		if strings.Contains(string(liveGL), "je-sb-1") {
			t.Errorf("sandbox entry leaked into live GL: %s", liveGL)
		}
		_, _, sbGL := hit(t, app, http.MethodGet, "/v1/finance/gl?sandbox=true", "acme", nil)
		if !strings.Contains(string(sbGL), "je-sb-1") {
			t.Errorf("sandbox entry missing from sandbox GL: %s", sbGL)
		}
	})
}

func TestSchedulesPrepaidDepreciationRemainderAndIdempotency(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)

		// Validation rejections.
		for _, bad := range []string{
			`{"name":"","kind":"prepaid","debitAccount":"5800","creditAccount":"1300","totalCents":1000,"startMonth":"2026-01","months":3}`,
			`{"name":"Bad kind","kind":"magic","debitAccount":"5800","creditAccount":"1300","totalCents":1000,"startMonth":"2026-01","months":3}`,
			`{"name":"Same acct","kind":"prepaid","debitAccount":"1300","creditAccount":"1300","totalCents":1000,"startMonth":"2026-01","months":3}`,
			`{"name":"Bad month","kind":"prepaid","debitAccount":"5800","creditAccount":"1300","totalCents":1000,"startMonth":"2026-13","months":3}`,
			`{"name":"Zero months","kind":"prepaid","debitAccount":"5800","creditAccount":"1300","totalCents":1000,"startMonth":"2026-01","months":0}`,
			`{"name":"Zero amount","kind":"prepaid","debitAccount":"5800","creditAccount":"1300","totalCents":0,"startMonth":"2026-01","months":3}`,
		} {
			if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/schedules", "acme", []byte(bad)); code != http.StatusBadRequest {
				t.Errorf("bad schedule %s: status %d, want 400 (%s)", bad, code, out)
			}
		}

		// Fund Prepaid asset ($1,000.00 = 100000 cents) and Fixed Asset ($3,600.00 = 360000 cents).
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme",
			[]byte(`{"sourceId":"init-prepaid","effectiveAt":"2026-01-01T00:00:00Z","memo":"Prepaid insurance + laptop","lines":[{"account":"1300","debit":100000},{"account":"1500","debit":360000},{"account":"3000","credit":460000}]}`)); code != http.StatusOK {
			t.Fatalf("seed prepaid: %d (%s)", code, out)
		}

		// Create 3-month prepaid schedule for $1,000 (100000 / 3 => 33333, 33333, 33334).
		schedReq := `{"id":"ins-2026","name":"Q1 Insurance","kind":"prepaid","debitAccount":"5800","creditAccount":"1300","totalCents":100000,"startMonth":"2026-01","months":3}`
		code, _, out := hit(t, app, http.MethodPost, "/v1/finance/schedules", "acme", []byte(schedReq))
		if code != http.StatusOK {
			t.Fatalf("create schedule: %d (%s)", code, out)
		}
		var sc Schedule
		_ = json.Unmarshal(out, &sc)
		if sc.ID != "ins-2026" || sc.MonthlyCents != 33333 || !sc.Active || sc.PostedMonths != 0 {
			t.Fatalf("unexpected schedule: %+v", sc)
		}

		// Duplicate schedule ID must refuse 409.
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/schedules", "acme", []byte(schedReq)); code != http.StatusConflict {
			t.Fatalf("duplicate schedule: status %d, want 409 (%s)", code, out)
		}

		// Also create a 36-month depreciation schedule ($100/mo).
		depReq := `{"id":"dep-laptop","name":"Laptop Depreciation","kind":"depreciation","debitAccount":"5860","creditAccount":"1510","monthlyCents":10000,"startMonth":"2026-01","months":36}`
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/schedules", "acme", []byte(depReq)); code != http.StatusOK {
			t.Fatalf("create depreciation schedule: %d (%s)", code, out)
		}

		// Run 2026-01: both schedules post.
		code, _, out = hit(t, app, http.MethodPost, "/v1/finance/schedules/run", "acme", []byte(`{"month":"2026-01"}`))
		if code != http.StatusOK {
			t.Fatalf("run 2026-01: %d (%s)", code, out)
		}
		var run1 RunSchedulesResponse
		_ = json.Unmarshal(out, &run1)
		if run1.Posted != 2 || run1.Skipped != 0 || run1.TotalCents != 43333 {
			t.Fatalf("run 2026-01 = %+v, want posted=2 skipped=0 total=43333", run1)
		}

		// Re-run 2026-01: idempotent — 0 posted, 2 skipped.
		code, _, out = hit(t, app, http.MethodPost, "/v1/finance/schedules/run", "acme", []byte(`{"month":"2026-01"}`))
		if code != http.StatusOK {
			t.Fatalf("re-run 2026-01: %d (%s)", code, out)
		}
		var run1Again RunSchedulesResponse
		_ = json.Unmarshal(out, &run1Again)
		if run1Again.Posted != 0 || run1Again.Skipped != 2 || run1Again.TotalCents != 0 {
			t.Fatalf("re-run 2026-01 must be idempotent, got %+v", run1Again)
		}

		// Run 2026-02 and 2026-03.
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/schedules/run", "acme", []byte(`{"month":"2026-02"}`)); code != http.StatusOK {
			t.Fatalf("run 2026-02: %d (%s)", code, out)
		}
		code, _, out = hit(t, app, http.MethodPost, "/v1/finance/schedules/run", "acme", []byte(`{"month":"2026-03"}`))
		if code != http.StatusOK {
			t.Fatalf("run 2026-03: %d (%s)", code, out)
		}
		var run3 RunSchedulesResponse
		_ = json.Unmarshal(out, &run3)
		// Month 3 prepaid absorbs the 1-cent remainder (33334) + depreciation (10000) = 43334.
		if run3.Posted != 2 || run3.TotalCents != 43334 {
			t.Fatalf("run 2026-03 = %+v, want posted=2 total=43334 (exact remainder)", run3)
		}

		// Verify ins-2026 is now completed (postedMonths=3, active=false) and dep-laptop is still active (postedMonths=3).
		_, _, listOut := hit(t, app, http.MethodGet, "/v1/finance/schedules", "acme", nil)
		var listResp ScheduleListResponse
		_ = json.Unmarshal(listOut, &listResp)
		if len(listResp.Schedules) != 2 {
			t.Fatalf("expected 2 schedules, got %d", len(listResp.Schedules))
		}
		byID := map[string]Schedule{}
		for _, s := range listResp.Schedules {
			byID[s.ID] = s
		}
		if byID["ins-2026"].PostedMonths != 3 || byID["ins-2026"].Active {
			t.Errorf("ins-2026 must be complete and inactive, got %+v", byID["ins-2026"])
		}
		if byID["dep-laptop"].PostedMonths != 3 || !byID["dep-laptop"].Active {
			t.Errorf("dep-laptop must have postedMonths=3 and active=true, got %+v", byID["dep-laptop"])
		}

		// Verify Prepaid (1300) is fully amortized to 0 and ServicesExpense (5800) == 100000 EXACTLY.
		_, _, tbBody := hit(t, app, http.MethodGet, "/v1/finance/trial", "acme", nil)
		var tb TrialBalance
		_ = json.Unmarshal(tbBody, &tb)
		if !tb.Balanced {
			t.Fatalf("trial balance not balanced after schedules")
		}
		if d, c := closingOf(tb, PrepaidExpenses); d != 0 || c != 0 {
			t.Errorf("PrepaidExpenses (1300) must net to 0 after 3/3 months, got debit=%d credit=%d", d, c)
		}
		if d, c := closingOf(tb, ServicesExpense); d != 100000 || c != 0 {
			t.Errorf("ServicesExpense (5800) = (debit=%d, credit=%d), want (100000, 0)", d, c)
		}
	})
}

func TestAgenticMonthEndCloseBlockersLockAndCertificate(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)

		// 1. Seed capital, an uncategorized 5900 expense, and a due schedule for 2026-03.
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme",
			[]byte(`{"sourceId":"seed-1","effectiveAt":"2026-03-01T00:00:00Z","memo":"Equity + uncategorized","lines":[{"account":"1000","debit":5000000},{"account":"3000","credit":5000000}]}`)); code != http.StatusOK {
			t.Fatalf("seed capital: %d (%s)", code, out)
		}
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme",
			[]byte(`{"sourceId":"uncat-1","effectiveAt":"2026-03-10T00:00:00Z","memo":"Mystery vendor","lines":[{"account":"5900","debit":25000},{"account":"1000","credit":25000}]}`)); code != http.StatusOK {
			t.Fatalf("seed uncategorized: %d (%s)", code, out)
		}
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/schedules", "acme",
			[]byte(`{"id":"accr-hosting","name":"Accrued Hosting","kind":"accrual","debitAccount":"5000","creditAccount":"2300","monthlyCents":50000,"startMonth":"2026-03","months":6}`)); code != http.StatusOK {
			t.Fatalf("seed schedule: %d (%s)", code, out)
		}
		// Upload an open inbox doc & insert an unmatched bank inflow.
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/inbox", "acme", []byte("pending invoice pdf")); code != http.StatusOK {
			t.Fatalf("upload inbox: %d (%s)", code, out)
		}
		st, err := mounted.storeFor("acme", false)
		if err != nil {
			t.Fatalf("storeFor: %v", err)
		}
		if err := st.insertBankTxn(context.Background(), BankTxn{
			Connector: "plaid", ExternalID: "inflow-1", PostedAt: "2026-03-12", AmountCents: 99900,
			Currency: "usd", Direction: Inflow, Description: "UNKNOWN WIRE",
		}, `{}`, "", statusUnmatched); err != nil {
			t.Fatalf("insertBankTxn: %v", err)
		}

		// 2. GET /v1/finance/close?period=2026-03 must surface all 4 blockers.
		code, cache, body := hit(t, app, http.MethodGet, "/v1/finance/close?period=2026-03", "acme", nil)
		if code != http.StatusOK || cache != "no-store" {
			t.Fatalf("GET /close: %d cache=%q (%s)", code, cache, body)
		}
		var r CloseReadiness
		if err := json.Unmarshal(body, &r); err != nil {
			t.Fatalf("decode close readiness: %v", err)
		}
		if !r.TrialBalanced || !r.EquationBalanced || r.Ready || r.Locked {
			t.Fatalf("unexpected readiness flags: %+v", r)
		}
		if r.UncategorizedCount != 1 || r.UncategorizedCents != 25000 || r.UnreconciledCount != 1 || r.OpenInboxCount != 1 || r.SchedulesDue != 1 {
			t.Fatalf("unexpected blocker counts: %+v", r)
		}
		if len(r.Blockers) != 4 {
			t.Errorf("expected 4 blockers, got %d: %v", len(r.Blockers), r.Blockers)
		}

		// 3. Strict close refuses 409 close_blocked.
		code, _, out := hit(t, app, http.MethodPost, "/v1/finance/close", "acme", []byte(`{"period":"2026-03","strict":true}`))
		if code != http.StatusConflict || !strings.Contains(string(out), "close_blocked") {
			t.Fatalf("strict close with blockers: status=%d body=%s, want 409 close_blocked", code, out)
		}

		// 4. Resolve blockers: reclassify 5900 -> 5300, resolve bank txn, book inbox doc.
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme",
			[]byte(`{"sourceId":"reclass-1","effectiveAt":"2026-03-20T00:00:00Z","memo":"Reclass mystery vendor to SaaS","lines":[{"account":"5300","debit":25000},{"account":"5900","credit":25000}]}`)); code != http.StatusOK {
			t.Fatalf("reclassify 5900: %d (%s)", code, out)
		}
		if _, err := st.db.ExecContext(context.Background(), `UPDATE bank_txn SET status = $1 WHERE external_id = 'inflow-1'`, statusReconciled); err != nil {
			t.Fatalf("reconcile bank txn: %v", err)
		}
		if _, err := st.db.ExecContext(context.Background(), `UPDATE books_inbox SET status = $1`, inboxBooked); err != nil {
			t.Fatalf("mark inbox booked: %v", err)
		}

		// 5. Close with runSchedules:true and strict:true — auto-posts due schedule and locks period!
		code, cache, out = hit(t, app, http.MethodPost, "/v1/finance/close", "acme", []byte(`{"period":"2026-03","runSchedules":true,"strict":true}`))
		if code != http.StatusOK || cache != "no-store" {
			t.Fatalf("POST /close: status=%d cache=%q body=%s", code, cache, out)
		}
		var closed ClosePeriodResponse
		if err := json.Unmarshal(out, &closed); err != nil {
			t.Fatalf("decode close resp: %v", err)
		}
		if closed.SchedulesPosted != 1 {
			t.Errorf("schedulesPosted = %d, want 1", closed.SchedulesPosted)
		}
		if len(closed.Certificate.CertificateHash) != 64 {
			t.Errorf("expected 64-char SHA-256 certificateHash, got %q", closed.Certificate.CertificateHash)
		}
		wantHash := closeCertificateHash("2026-03", closed.TrialBalance, closed.PnL, closed.BalanceSheet)
		if closed.Certificate.CertificateHash != wantHash {
			t.Errorf("certificateHash mismatch: got %s, want %s", closed.Certificate.CertificateHash, wantHash)
		}
		if !closed.Certificate.TrialBalanced || !closed.Certificate.EquationBalanced || closed.Certificate.UncategorizedCount != 0 {
			t.Errorf("unexpected certificate flags: %+v", closed.Certificate)
		}

		// 6. Re-closing 2026-03 refuses 409 period_already_closed.
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/close", "acme", []byte(`{"period":"2026-03"}`)); code != http.StatusConflict || !strings.Contains(string(out), "period_already_closed") {
			t.Errorf("re-close 2026-03: status=%d body=%s, want 409 period_already_closed", code, out)
		}

		// 7. Posting a manual entry ON (2026-03) or BEFORE (2026-02) locked period refuses 409 period_closed.
		for _, dt := range []string{"2026-03-15T12:00:00Z", "2026-02-28T23:59:59Z"} {
			payload := `{"sourceId":"backdated-` + dt[:7] + `","effectiveAt":"` + dt + `","lines":[{"account":"5300","debit":100},{"account":"1000","credit":100}]}`
			code, _, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme", []byte(payload))
			if code != http.StatusConflict || !strings.Contains(string(out), "period_closed") {
				t.Errorf("backdated entry %s: status=%d body=%s, want 409 period_closed", dt, code, out)
			}
		}

		// 8. Running schedules on locked period refuses 409 period_closed.
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/schedules/run", "acme", []byte(`{"month":"2026-03"}`)); code != http.StatusConflict || !strings.Contains(string(out), "period_closed") {
			t.Errorf("schedule run on locked period: status=%d body=%s, want 409 period_closed", code, out)
		}

		// 9. Posting in the next open period (2026-04) succeeds cleanly.
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme",
			[]byte(`{"sourceId":"apr-1","effectiveAt":"2026-04-01T00:00:00Z","memo":"April SaaS","lines":[{"account":"5300","debit":10000},{"account":"1000","credit":10000}]}`)); code != http.StatusOK {
			t.Fatalf("open period 2026-04 entry: status=%d body=%s", code, out)
		}
	})
}

func TestCloseFailsClosedOnUnbalancedLedger(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)
		st, err := mounted.storeFor("acme", false)
		if err != nil {
			t.Fatalf("storeFor: %v", err)
		}
		// Inject a corrupt lone debit straight into gl_entry.
		if _, err := st.db.ExecContext(context.Background(),
			`INSERT INTO voucher (source_kind, source_id, posting_at, description) VALUES ('corrupt','bad-1','2026-03-10T00:00:00Z','')`); err != nil {
			t.Fatalf("inject voucher: %v", err)
		}
		if _, err := st.db.ExecContext(context.Background(),
			`INSERT INTO gl_entry (voucher_id, posting_at, account, debit, credit, source_kind, source_id, remarks) VALUES (1,'2026-03-10T00:00:00Z',$1,50000,0,'corrupt','bad-1','')`, Bank); err != nil {
			t.Fatalf("inject gl_entry: %v", err)
		}
		// Even with strict=false, an unbalanced ledger MUST fail closed 409 ledger_unbalanced.
		code, _, out := hit(t, app, http.MethodPost, "/v1/finance/close", "acme", []byte(`{"period":"2026-03","strict":false}`))
		if code != http.StatusConflict || !strings.Contains(string(out), "ledger_unbalanced") {
			t.Fatalf("unbalanced close: status=%d body=%s, want 409 ledger_unbalanced", code, out)
		}
	})
}

func TestRepublicRegCFDiligencePackage(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountBooks(t)

		// Build a realistic startup financial state for Q1 2026.
		for _, payload := range []string{
			`{"sourceId":"eq-1","effectiveAt":"2026-03-01T00:00:00Z","memo":"Founder common + APIC","lines":[{"account":"1000","debit":10000000},{"account":"3000","credit":100000},{"account":"3100","credit":9900000}]}`,
			`{"sourceId":"safe-1","effectiveAt":"2026-03-02T00:00:00Z","memo":"Republic Reg CF SAFE","lines":[{"account":"1000","debit":50000000},{"account":"2500","credit":50000000}]}`,
			`{"sourceId":"note-1","effectiveAt":"2026-03-03T00:00:00Z","memo":"Bridge Note","lines":[{"account":"1000","debit":10000000},{"account":"2400","credit":10000000}]}`,
			`{"sourceId":"capex-1","effectiveAt":"2026-03-04T00:00:00Z","memo":"GPU workstation","lines":[{"account":"1500","debit":1200000},{"account":"1000","credit":1200000}]}`,
			`{"sourceId":"wallet-1","effectiveAt":"2026-03-05T00:00:00Z","memo":"Customer prepaid credits","lines":[{"account":"1000","debit":500000},{"account":"2000","credit":500000}]}`,
			`{"sourceId":"mrr-1","effectiveAt":"2026-03-10T00:00:00Z","memo":"March MRR recognized","lines":[{"account":"2000","debit":200000},{"account":"4100","credit":200000}]}`,
			`{"sourceId":"payroll-1","effectiveAt":"2026-03-15T00:00:00Z","memo":"March payroll","lines":[{"account":"5850","debit":3000000},{"account":"1000","credit":3000000}]}`,
		} {
			if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/entries", "acme", []byte(payload)); code != http.StatusOK {
				t.Fatalf("seed entry: %d (%s)", code, out)
			}
		}
		if code, _, out := hit(t, app, http.MethodPost, "/v1/finance/schedules", "acme",
			[]byte(`{"id":"dep-gpu","name":"GPU Workstation Depreciation","kind":"depreciation","debitAccount":"5860","creditAccount":"1510","totalCents":1200000,"startMonth":"2026-03","months":36}`)); code != http.StatusOK {
			t.Fatalf("create depreciation schedule: %d (%s)", code, out)
		}
		// Close 2026-03 cleanly (auto-running depreciation schedule).
		code, _, closeOut := hit(t, app, http.MethodPost, "/v1/finance/close", "acme", []byte(`{"period":"2026-03","runSchedules":true,"strict":true}`))
		if code != http.StatusOK {
			t.Fatalf("close 2026-03: %d (%s)", code, closeOut)
		}
		var closeResp ClosePeriodResponse
		_ = json.Unmarshal(closeOut, &closeResp)

		// Fetch Diligence Package.
		path := "/v1/finance/diligence?from=2026-02-28T23:59:59Z&to=2026-03-31T23:59:59Z"
		code, cache, body := hit(t, app, http.MethodGet, path, "acme", nil)
		if code != http.StatusOK || cache != "no-store" {
			t.Fatalf("GET /diligence: status=%d cache=%q body=%s", code, cache, body)
		}
		var pkg DiligencePackage
		if err := json.Unmarshal(body, &pkg); err != nil {
			t.Fatalf("decode diligence package: %v", err)
		}
		if pkg.Org != "acme" || len(pkg.PackageHash) != 64 || len(pkg.GLHash) != 64 || pkg.GLCount == 0 {
			t.Fatalf("unexpected diligence header/digests: org=%q pkgHash=%q glHash=%q glCount=%d", pkg.Org, pkg.PackageHash, pkg.GLHash, pkg.GLCount)
		}
		if !pkg.TrialBalance.Balanced || !pkg.BalanceSheet.Balanced {
			t.Fatalf("diligence statements must balance")
		}
		if pkg.Metrics.MRR != 200000 || pkg.Metrics.ARR != 2400000 || pkg.Metrics.DeferredRevenue != 300000 {
			t.Errorf("unexpected diligence metrics: mrr=%d arr=%d defRev=%d", pkg.Metrics.MRR, pkg.Metrics.ARR, pkg.Metrics.DeferredRevenue)
		}
		if len(pkg.AssetRegister) < 3 || len(pkg.LiabilityRegister) < 3 || len(pkg.EquityRegister) < 3 {
			t.Errorf("registers missing expected lines: assets=%d liab=%d eq=%d", len(pkg.AssetRegister), len(pkg.LiabilityRegister), len(pkg.EquityRegister))
		}
		if pkg.CloseStatus.LatestCertificate == nil || pkg.CloseStatus.LatestCertificate.CertificateHash != closeResp.Certificate.CertificateHash {
			t.Errorf("closeStatus.latestCertificate mismatch: got %+v, want %s", pkg.CloseStatus.LatestCertificate, closeResp.Certificate.CertificateHash)
		}
		if !pkg.CloseStatus.Readiness.Locked {
			t.Errorf("expected diligence closeStatus.readiness.locked=true for 2026-03")
		}

		// Verify crossChecks tie out to /v1/captable, /v1/dataroom, and /v1/esign with exact balances.
		domains := map[string]bool{}
		var sawSafeTieOut, sawEquityTieOut bool
		for _, cc := range pkg.CrossChecks {
			domains[cc.Domain] = true
			if cc.Domain == "captable" && strings.Contains(cc.Title, "SAFE") {
				sawSafeTieOut = true
				if cc.LedgerAmountCents != 60000000 {
					t.Errorf("SAFE+Notes cross-check = %d, want 60000000", cc.LedgerAmountCents)
				}
			}
			if cc.Domain == "captable" && strings.Contains(cc.Title, "Equity") {
				sawEquityTieOut = true
				if cc.LedgerAmountCents != 10000000 {
					t.Errorf("Equity+APIC cross-check = %d, want 10000000", cc.LedgerAmountCents)
				}
			}
			if len(cc.Endpoints) == 0 || cc.Guidance == "" {
				t.Errorf("crossCheck %q missing endpoints or guidance", cc.Title)
			}
		}
		for _, wantDomain := range []string{"captable", "dataroom", "esign"} {
			if !domains[wantDomain] {
				t.Errorf("diligence crossChecks missing %q", wantDomain)
			}
		}
		if !sawSafeTieOut || !sawEquityTieOut {
			t.Errorf("expected both SAFE/Notes and Equity/APIC captable tie-outs")
		}

		// Second read over unchanged ledger produces identical deterministic packageHash & glHash.
		_, _, body2 := hit(t, app, http.MethodGet, path, "acme", nil)
		var pkg2 DiligencePackage
		_ = json.Unmarshal(body2, &pkg2)
		if pkg2.PackageHash != pkg.PackageHash || pkg2.GLHash != pkg.GLHash {
			t.Errorf("diligence hashes must be deterministic across reads: (%s,%s) vs (%s,%s)", pkg.PackageHash, pkg.GLHash, pkg2.PackageHash, pkg2.GLHash)
		}
	})
}
