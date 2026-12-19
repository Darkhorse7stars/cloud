package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestQuickBooksRegisteredProvider(t *testing.T) {
	p, ok := registry["quickbooks"]
	if !ok {
		t.Fatal("quickbooks provider not registered")
	}
	if p.Name != "QuickBooks Online" || p.Category != "Finance" {
		t.Fatalf("unexpected metadata: name=%q category=%q", p.Name, p.Category)
	}
	if p.RedirectPath != callbackPath("quickbooks") {
		t.Fatalf("RedirectPath %q must equal %q", p.RedirectPath, callbackPath("quickbooks"))
	}
	if !p.MultiAccount || !p.PerTarget {
		t.Fatalf("quickbooks must be MultiAccount+PerTarget, got multi=%v perTarget=%v", p.MultiAccount, p.PerTarget)
	}
	if len(p.Secrets) != 3 || p.Secrets[0] != accessSecret || p.Secrets[1] != refreshSecret || p.Secrets[2] != "realm_id" {
		t.Fatalf("quickbooks secrets = %v, want [access_token refresh_token realm_id]", p.Secrets)
	}
	if p.ExchangeQuery == nil || p.Refresh == nil || p.Revoke == nil {
		t.Fatal("quickbooks must declare ExchangeQuery, Refresh, and Revoke")
	}
}

func TestQuickBooksMultiCompanyOAuthRefreshReadAndIsolation(t *testing.T) {
	t.Setenv(intuitClientIDEnv, "intuit-cid-123")
	t.Setenv(intuitClientSecretEnv, "intuit-sec-456")

	var (
		mu             sync.Mutex
		refreshCount   int
		lastAuthHeader string
		lastGrantType  string
	)
	companyNames := map[string]string{
		"934145001": "Hanzo Industries, Inc.",
		"934145002": "Hanzo AI, Inc.",
	}
	validTokens := map[string]string{
		"tok-ind-1":       "934145001",
		"tok-ind-rotated": "934145001",
		"tok-ai-1":        "934145002",
	}

	mockIntuit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth2/v1/tokens/bearer":
			user, pass, ok := r.BasicAuth()
			if !ok || user != "intuit-cid-123" || pass != "intuit-sec-456" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client"})
				return
			}
			_ = r.ParseForm()
			mu.Lock()
			lastGrantType = r.Form.Get("grant_type")
			mu.Unlock()
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				switch r.Form.Get("code") {
				case "code-ind":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token":  "tok-ind-1",
						"refresh_token": "ref-ind-1",
						"expires_in":    3600,
						"token_type":    "bearer",
					})
				case "code-ai":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token":  "tok-ai-1",
						"refresh_token": "ref-ai-1",
						"expires_in":    3600,
						"token_type":    "bearer",
					})
				default:
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
				}
			case "refresh_token":
				if r.Form.Get("refresh_token") != "ref-ind-1" {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
					return
				}
				mu.Lock()
				refreshCount++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok-ind-rotated",
					"refresh_token": "ref-ind-rotated-2",
					"expires_in":    3600,
					"token_type":    "bearer",
				})
			}

		case strings.HasPrefix(r.URL.Path, "/v3/company/"):
			auth := r.Header.Get("Authorization")
			tok := strings.TrimPrefix(auth, "Bearer ")
			mu.Lock()
			lastAuthHeader = auth
			mu.Unlock()
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v3/company/"), "/")
			if len(parts) < 2 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			realm := parts[0]
			if validTokens[tok] != realm {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch parts[1] {
			case "companyinfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"CompanyInfo": map[string]any{
						"CompanyName": companyNames[realm],
					},
				})
			case "query":
				q := r.URL.Query().Get("query")
				if strings.Contains(q, "FROM Account") {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"QueryResponse": map[string]any{
							"Account": []map[string]any{
								{"Id": "1", "Name": "Mercury Checking", "AccountType": "Bank", "Classification": "Asset"},
								{"Id": "2", "Name": "Software & SaaS", "AccountType": "Expense", "Classification": "Expense"},
							},
						},
					})
					return
				}
				if strings.Contains(q, "FROM JournalEntry") {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"QueryResponse": map[string]any{
							"JournalEntry": []map[string]any{
								{"Id": "je-77", "TxnDate": "2026-06-01", "DocNumber": "JE-77"},
							},
						},
					})
					return
				}
				w.WriteHeader(http.StatusBadRequest)
			case "reports":
				report := parts[2]
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Header": map[string]any{
						"ReportName":  report,
						"StartPeriod": r.URL.Query().Get("start_date"),
						"EndPeriod":   r.URL.Query().Get("end_date"),
					},
					"Rows": map[string]any{"Row": []any{}},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}

		case r.URL.Path == "/v2/oauth2/tokens/revoke":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockIntuit.Close()

	oldToken, oldRevoke, oldAPI := quickbooksTokenURL, quickbooksRevokeURL, quickbooksAPIBase
	quickbooksTokenURL = mockIntuit.URL + "/oauth2/v1/tokens/bearer"
	quickbooksRevokeURL = mockIntuit.URL + "/v2/oauth2/tokens/revoke"
	quickbooksAPIBase = mockIntuit.URL + "/v3/company"
	defer func() {
		quickbooksTokenURL, quickbooksRevokeURL, quickbooksAPIBase = oldToken, oldRevoke, oldAPI
	}()

	kc := newKMS(t)
	app := newApp(t, kc)

	// Helper to run connect + callback for one QBO company.
	connectCompany := func(org, code, realmID string) httpResult {
		t.Helper()
		res := req(t, app, http.MethodPost, "/v1/provider/quickbooks/connect", org, nil)
		if res.Code != http.StatusOK {
			t.Fatalf("connect(%s): want 200, got %d (%s)", org, res.Code, res.Body)
		}
		var out connectOut
		if err := json.Unmarshal(res.Body, &out); err != nil {
			t.Fatalf("connect decode: %v", err)
		}
		u, err := url.Parse(out.AuthorizeURL)
		if err != nil {
			t.Fatalf("parse authorizeUrl: %v", err)
		}
		if q := u.Query(); q.Get("client_id") != "intuit-cid-123" || q.Get("scope") != "com.intuit.quickbooks.accounting" {
			t.Fatalf("unexpected authorize URL: %s", out.AuthorizeURL)
		}
		cbQuery := url.Values{"code": {code}, "state": {u.Query().Get("state")}}
		if realmID != "" {
			cbQuery.Set("realmId", realmID)
		}
		return req(t, app, http.MethodGet, "/v1/provider/quickbooks/callback?"+cbQuery.Encode(), "", nil)
	}

	// 1. Missing realmId fails cleanly with error redirect and stores nothing.
	missingRealm := connectCompany("hanzo", "code-ind", "")
	if missingRealm.Code != http.StatusFound || !strings.Contains(missingRealm.Location, "error=quickbooks") {
		t.Fatalf("missing realmId want error redirect, got %d loc=%q", missingRealm.Code, missingRealm.Location)
	}
	if got := QuickBooksCompanies("hanzo"); len(got) != 0 {
		t.Fatalf("missing realmId must store nothing, got %+v", got)
	}

	// 2. Connect TWO QuickBooks companies under the same org ("hanzo").
	cb1 := connectCompany("hanzo", "code-ind", "934145001")
	if cb1.Code != http.StatusFound || !strings.Contains(cb1.Location, "connected=quickbooks") {
		t.Fatalf("connect Hanzo Industries failed: %d loc=%q", cb1.Code, cb1.Location)
	}
	cb2 := connectCompany("hanzo", "code-ai", "934145002")
	if cb2.Code != http.StatusFound || !strings.Contains(cb2.Location, "connected=quickbooks") {
		t.Fatalf("connect Hanzo AI failed: %d loc=%q", cb2.Code, cb2.Location)
	}

	// 3. List connected companies via HTTP and in-process helper.
	listRes := req(t, app, http.MethodGet, "/v1/provider/quickbooks/companies", "hanzo", nil)
	if listRes.Code != http.StatusOK {
		t.Fatalf("GET /quickbooks/companies want 200, got %d (%s)", listRes.Code, listRes.Body)
	}
	var companiesOut quickbooksCompaniesOut
	if err := json.Unmarshal(listRes.Body, &companiesOut); err != nil {
		t.Fatalf("companies decode: %v", err)
	}
	if len(companiesOut.Companies) != 2 {
		t.Fatalf("want 2 connected companies, got %+v", companiesOut.Companies)
	}
	if companiesOut.Companies[0].RealmID != "934145001" || companiesOut.Companies[0].AccountLabel != "Hanzo Industries, Inc." {
		t.Fatalf("company[0] mismatch: %+v", companiesOut.Companies[0])
	}
	if companiesOut.Companies[1].RealmID != "934145002" || companiesOut.Companies[1].AccountLabel != "Hanzo AI, Inc." {
		t.Fatalf("company[1] mismatch: %+v", companiesOut.Companies[1])
	}
	if inProc := QuickBooksCompanies("hanzo"); len(inProc) != 2 || inProc[0].Label != "Hanzo Industries, Inc." || inProc[1].Label != "Hanzo AI, Inc." {
		t.Fatalf("in-process QuickBooksCompanies mismatch: %+v", inProc)
	}

	// Verify per-target KMS custody of realm_id + access_token + refresh_token.
	p := mounted.State.providers["quickbooks"]
	for realm, wantTok := range map[string]string{"934145001": "tok-ind-1", "934145002": "tok-ai-1"} {
		path := custodyPath(p, "hanzo", realm)
		gotTok, err := kmsGet(mounted, path, accessSecret)
		if err != nil || string(gotTok) != wantTok {
			t.Fatalf("kms access_token(%s) = %q, %v; want %q", realm, gotTok, err, wantTok)
		}
		gotRealm, err := kmsGet(mounted, path, "realm_id")
		if err != nil || string(gotRealm) != realm {
			t.Fatalf("kms realm_id(%s) = %q, %v; want %q", realm, gotRealm, err, realm)
		}
	}

	// 4. Live read endpoints: accounts, reports, transactions.
	acctRes := req(t, app, http.MethodGet, "/v1/provider/quickbooks/accounts?realmId=934145001", "hanzo", nil)
	if acctRes.Code != http.StatusOK {
		t.Fatalf("GET /quickbooks/accounts want 200, got %d (%s)", acctRes.Code, acctRes.Body)
	}
	var acctOut quickbooksQueryOut
	if err := json.Unmarshal(acctRes.Body, &acctOut); err != nil {
		t.Fatalf("accounts decode: %v", err)
	}
	if acctOut.RealmID != "934145001" || acctOut.AccountLabel != "Hanzo Industries, Inc." {
		t.Fatalf("accounts meta mismatch: %+v", acctOut)
	}

	// Ambiguous without realmId when 2 companies are connected -> 400.
	ambigRes := req(t, app, http.MethodGet, "/v1/provider/quickbooks/accounts", "hanzo", nil)
	if ambigRes.Code != http.StatusBadRequest {
		t.Fatalf("accounts without realmId when 2 connected want 400, got %d (%s)", ambigRes.Code, ambigRes.Body)
	}

	repRes := req(t, app, http.MethodGet, "/v1/provider/quickbooks/reports/TrialBalance?realmId=934145002&start_date=2026-01-01&end_date=2026-12-31&accounting_method=Accrual", "hanzo", nil)
	if repRes.Code != http.StatusOK {
		t.Fatalf("GET /quickbooks/reports/TrialBalance want 200, got %d (%s)", repRes.Code, repRes.Body)
	}
	var repOut quickbooksReportOut
	if err := json.Unmarshal(repRes.Body, &repOut); err != nil {
		t.Fatalf("report decode: %v", err)
	}
	if repOut.Report != "TrialBalance" || repOut.RealmID != "934145002" {
		t.Fatalf("report meta mismatch: %+v", repOut)
	}

	badRep := req(t, app, http.MethodGet, "/v1/provider/quickbooks/reports/EvilReport?realmId=934145002", "hanzo", nil)
	if badRep.Code != http.StatusBadRequest {
		t.Fatalf("unsupported report want 400, got %d", badRep.Code)
	}

	txnRes := req(t, app, http.MethodGet, "/v1/provider/quickbooks/transactions?realmId=934145002&entity=JournalEntry&max=50", "hanzo", nil)
	if txnRes.Code != http.StatusOK {
		t.Fatalf("GET /quickbooks/transactions want 200, got %d (%s)", txnRes.Code, txnRes.Body)
	}
	var txnOut quickbooksQueryOut
	if err := json.Unmarshal(txnRes.Body, &txnOut); err != nil {
		t.Fatalf("transactions decode: %v", err)
	}
	if txnOut.Query != "SELECT * FROM JournalEntry MAXRESULTS 50" {
		t.Fatalf("unexpected query: %q", txnOut.Query)
	}

	badEntity := req(t, app, http.MethodGet, "/v1/provider/quickbooks/transactions?realmId=934145002&entity=DropTable", "hanzo", nil)
	if badEntity.Code != http.StatusBadRequest {
		t.Fatalf("unsupported entity want 400, got %d", badEntity.Code)
	}

	// 5. Force token expiry on 934145001 and verify automatic refresh + refresh-token rotation.
	conn, ok, err := mounted.State.store.Get(context.Background(), "hanzo", "", "quickbooks", "934145001")
	if err != nil || !ok {
		t.Fatalf("store.Get 934145001: %v %v", ok, err)
	}
	conn.ExpiresAt = time.Now().Add(-10 * time.Second).Unix()
	if err := mounted.State.store.Upsert(context.Background(), conn); err != nil {
		t.Fatalf("expire conn: %v", err)
	}

	qRes, err := QuickBooksQuery(context.Background(), "hanzo", "934145001", "SELECT * FROM Account MAXRESULTS 1000")
	if err != nil {
		t.Fatalf("QuickBooksQuery after expiry: %v", err)
	}
	if qRes["QueryResponse"] == nil {
		t.Fatalf("expected QueryResponse after refresh, got %+v", qRes)
	}
	mu.Lock()
	gotRefreshes, gotGrant, gotAuth := refreshCount, lastGrantType, lastAuthHeader
	mu.Unlock()
	if gotRefreshes != 1 || gotGrant != "refresh_token" || gotAuth != "Bearer tok-ind-rotated" {
		t.Fatalf("refresh check failed: count=%d grant=%q auth=%q", gotRefreshes, gotGrant, gotAuth)
	}
	path1 := custodyPath(p, "hanzo", "934145001")
	if rotAcc, _ := kmsGet(mounted, path1, accessSecret); string(rotAcc) != "tok-ind-rotated" {
		t.Fatalf("rotated access_token not persisted in KMS: %q", rotAcc)
	}
	if rotRef, _ := kmsGet(mounted, path1, refreshSecret); string(rotRef) != "ref-ind-rotated-2" {
		t.Fatalf("rotated refresh_token not persisted in KMS: %q", rotRef)
	}

	// Verify QuickBooksReport in-process helper works directly.
	repInProc, err := QuickBooksReport(context.Background(), "hanzo", "934145001", "ProfitAndLoss", url.Values{
		"start_date": {"2026-01-01"},
		"end_date":   {"2026-06-30"},
	})
	if err != nil || repInProc["Header"] == nil {
		t.Fatalf("QuickBooksReport in-process failed: %v %+v", err, repInProc)
	}

	// 6. Tenant isolation: another org ("globex") cannot see or read hanzo's companies,
	// nor hijack hanzo's realmId.
	otherList := req(t, app, http.MethodGet, "/v1/provider/quickbooks/companies", "globex", nil)
	if otherList.Code != http.StatusOK {
		t.Fatalf("globex companies want 200, got %d", otherList.Code)
	}
	var otherOut quickbooksCompaniesOut
	_ = json.Unmarshal(otherList.Body, &otherOut)
	if len(otherOut.Companies) != 0 {
		t.Fatalf("tenant isolation violated: globex saw %+v", otherOut.Companies)
	}
	otherRead := req(t, app, http.MethodGet, "/v1/provider/quickbooks/accounts?realmId=934145001", "globex", nil)
	if otherRead.Code != http.StatusFailedDependency {
		t.Fatalf("globex reading hanzo realm want 424, got %d (%s)", otherRead.Code, otherRead.Body)
	}
	hijack := connectCompany("globex", "code-ind", "934145001")
	if hijack.Code != http.StatusFound || !strings.Contains(hijack.Location, "error=quickbooks") {
		t.Fatalf("globex hijacking hanzo realm must be rejected, got %d loc=%q", hijack.Code, hijack.Location)
	}
}
