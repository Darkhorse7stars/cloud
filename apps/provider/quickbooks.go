package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

// QuickBooks Online is a native multi-company OAuth 2.0 provider on the shared
// org provider registry. One Hanzo org (e.g. a holding company) may connect
// multiple Intuit QuickBooks Online companies (one per realmId); each company's
// access_token, refresh_token, and realm_id are sealed under its own per-target
// KMS path (/orgs/{org}/integrations/quickbooks/{realmId}) and tracked as a
// distinct Connection row keyed by realmId.
func init() {
	register(&Provider{
		ID:            quickbooksProviderID,
		Name:          "QuickBooks Online",
		Description:   "Connect QuickBooks Online companies to read accounts, financial reports, and transactions and sync multi-entity books into Hanzo Finance.",
		Category:      "Finance",
		Scopes:        quickbooksScopes,
		RedirectPath:  callbackPath(quickbooksProviderID),
		Secrets:       []string{accessSecret, refreshSecret, quickbooksRealmSecret},
		MultiAccount:  true,
		PerTarget:     true,
		Configured:    quickbooksConfigured,
		Creds:         quickbooksCreds,
		Authorize:     quickbooksAuthorize,
		ExchangeQuery: quickbooksExchangeQuery,
		Refresh:       quickbooksRefresh,
		Revoke:        quickbooksRevoke,
	})
}

const (
	quickbooksProviderID  = "quickbooks"
	quickbooksRealmSecret = "realm_id"

	intuitClientIDEnv         = "INTUIT_CLIENT_ID"
	intuitClientSecretEnv     = "INTUIT_CLIENT_SECRET"
	quickbooksClientIDEnv     = "QUICKBOOKS_CLIENT_ID"
	quickbooksClientSecretEnv = "QUICKBOOKS_CLIENT_SECRET"

	quickbooksMinorVersion = "73"
	quickbooksMaxReadBytes = 16 << 20 // 16 MiB cap for large QBO TrialBalance / GeneralLedger responses
	quickbooksDefaultMax   = 200
	quickbooksMaxLimit     = 1000
)

// Endpoint URLs are package vars (not consts) so tests can point OAuth and QBO
// API calls at an httptest mock server. They are never mutated in production.
var (
	quickbooksAuthURL   = "https://appcenter.intuit.com/connect/oauth2"
	quickbooksTokenURL  = "https://oauth.platform.intuit.com/oauth2/v1/tokens/bearer"
	quickbooksRevokeURL = "https://developer.api.intuit.com/v2/oauth2/tokens/revoke"
	quickbooksAPIBase   = "https://quickbooks.api.intuit.com/v3/company"
)

var quickbooksScopes = []string{"com.intuit.quickbooks.accounting"}

var quickbooksHTTP = &http.Client{Timeout: 25 * time.Second}

// quickbooksAllowedReports maps lowercase report slugs to Intuit's canonical
// Reports API path segment so callers cannot traverse arbitrary QBO paths.
var quickbooksAllowedReports = map[string]string{
	"profitandloss": "ProfitAndLoss",
	"balancesheet":  "BalanceSheet",
	"trialbalance":  "TrialBalance",
	"generalledger": "GeneralLedger",
}

// quickbooksAllowedEntities maps lowercase entity names to Intuit's canonical
// Query API entity identifiers so callers cannot inject arbitrary QBO SQL.
var quickbooksAllowedEntities = map[string]string{
	"journalentry": "JournalEntry",
	"purchase":     "Purchase",
	"invoice":      "Invoice",
	"bill":         "Bill",
	"deposit":      "Deposit",
}

func quickbooksCreds() OAuthConfig {
	id := strings.TrimSpace(env.Or(intuitClientIDEnv, ""))
	if id == "" {
		id = strings.TrimSpace(env.Or(quickbooksClientIDEnv, ""))
	}
	sec := strings.TrimSpace(env.Or(intuitClientSecretEnv, ""))
	if sec == "" {
		sec = strings.TrimSpace(env.Or(quickbooksClientSecretEnv, ""))
	}
	return OAuthConfig{ClientID: id, ClientSecret: sec}
}

func quickbooksConfigured() bool { return quickbooksCreds().ClientID != "" }

func quickbooksAuthorize(creds OAuthConfig, redirectURI, state string) (string, error) {
	q := url.Values{
		"client_id":     {creds.ClientID},
		"redirect_uri":  {redirectURI},
		"response_type": {"code"},
		"scope":         {strings.Join(quickbooksScopes, " ")},
		"state":         {state},
	}
	return quickbooksAuthURL + "?" + q.Encode(), nil
}

type quickbooksTokenResponse struct {
	AccessToken           string `json:"access_token"`
	RefreshToken          string `json:"refresh_token"`
	ExpiresIn             int64  `json:"expires_in"`
	XRefreshTokenExpIn    int64  `json:"x_refresh_token_expires_in"`
	TokenType             string `json:"token_type"`
	Error                 string `json:"error"`
	ErrorDescription      string `json:"error_description"`
}

func quickbooksExchangeQuery(ctx context.Context, creds OAuthConfig, redirectURI, code string, query url.Values) (*ExchangeResult, error) {
	realmID := strings.TrimSpace(query.Get("realmId"))
	if realmID == "" {
		return nil, fmt.Errorf("quickbooks callback missing required realmId query parameter")
	}
	if !validLabel(realmID) {
		return nil, fmt.Errorf("quickbooks callback returned invalid realmId")
	}
	if strings.TrimSpace(creds.ClientSecret) == "" {
		return nil, fmt.Errorf("quickbooks integration is not fully configured on this deployment: INTUIT_CLIENT_SECRET is not set")
	}

	form := url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {redirectURI},
	}
	var tok quickbooksTokenResponse
	if err := quickbooksPostToken(ctx, creds, form, &tok); err != nil {
		return nil, err
	}
	if tok.Error != "" {
		return nil, fmt.Errorf("quickbooks token exchange error: %s (%s)", tok.Error, tok.ErrorDescription)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, fmt.Errorf("quickbooks token exchange returned no access_token")
	}

	tokens := map[string]string{
		accessSecret:          tok.AccessToken,
		quickbooksRealmSecret: realmID,
	}
	if strings.TrimSpace(tok.RefreshToken) != "" {
		tokens[refreshSecret] = tok.RefreshToken
	}

	var expiresAt int64
	if tok.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}

	companyName := quickbooksCompanyName(ctx, realmID, tok.AccessToken)
	if companyName == "" {
		companyName = "QuickBooks Company " + realmID
	}

	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   realmID,
		AccountLabel: companyName,
		Scopes:       append([]string(nil), quickbooksScopes...),
		ExpiresAt:    expiresAt,
	}, nil
}

func quickbooksRefresh(ctx context.Context, refresh string) (*ExchangeResult, error) {
	if strings.TrimSpace(refresh) == "" {
		return nil, fmt.Errorf("quickbooks refresh: empty refresh token")
	}
	creds := quickbooksCredsForCtx(ctx)
	if strings.TrimSpace(creds.ClientID) == "" || strings.TrimSpace(creds.ClientSecret) == "" {
		return nil, fmt.Errorf("quickbooks refresh: Intuit OAuth credentials are not configured")
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
	}
	var tok quickbooksTokenResponse
	if err := quickbooksPostToken(ctx, creds, form, &tok); err != nil {
		return nil, err
	}
	if tok.Error != "" {
		return nil, fmt.Errorf("quickbooks token refresh error: %s (%s)", tok.Error, tok.ErrorDescription)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, fmt.Errorf("quickbooks token refresh returned no access_token")
	}

	nextRefresh := strings.TrimSpace(tok.RefreshToken)
	if nextRefresh == "" {
		nextRefresh = refresh
	}
	var expiresAt int64
	if tok.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}
	return &ExchangeResult{
		Tokens: map[string]string{
			accessSecret:  tok.AccessToken,
			refreshSecret: nextRefresh,
		},
		Scopes:    append([]string(nil), quickbooksScopes...),
		ExpiresAt: expiresAt,
	}, nil
}

func quickbooksCredsForCtx(ctx context.Context) OAuthConfig {
	if mounted != nil {
		if org, ok := cloud.Tenant(ctx); ok && org != "" {
			if own, hit := orgApp(mounted.State.kms, org, quickbooksProviderID); hit && own.ClientID != "" {
				return own
			}
		} else if org, ok := principal.OrgFrom(ctx); ok && org != "" {
			if own, hit := orgApp(mounted.State.kms, org, quickbooksProviderID); hit && own.ClientID != "" {
				return own
			}
		}
	}
	return quickbooksCreds()
}

func quickbooksRevoke(ctx context.Context, creds OAuthConfig, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, quickbooksRevokeURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("quickbooks revoke request: %w", err)
	}
	req.SetBasicAuth(creds.ClientID, creds.ClientSecret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := quickbooksHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("quickbooks revoke call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("quickbooks revoke http %d", resp.StatusCode)
	}
	return nil
}

func quickbooksPostToken(ctx context.Context, creds OAuthConfig, form url.Values, out *quickbooksTokenResponse) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, quickbooksTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("quickbooks token request: %w", err)
	}
	req.SetBasicAuth(creds.ClientID, creds.ClientSecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := quickbooksHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("quickbooks token call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("quickbooks token read: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("quickbooks token http %d: %s", resp.StatusCode, truncateBody(body))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("quickbooks token decode: %w", err)
	}
	return nil
}

// quickbooksCompanyName fetches CompanyInfo.CompanyName best-effort during OAuth
// callback so the connection row displays the human company name (e.g. "Hanzo AI, Inc.").
func quickbooksCompanyName(ctx context.Context, realmID, accessToken string) string {
	endpoint := fmt.Sprintf("%s/%s/companyinfo/%s?minorversion=%s",
		strings.TrimRight(quickbooksAPIBase, "/"),
		url.PathEscape(realmID),
		url.PathEscape(realmID),
		quickbooksMinorVersion,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := quickbooksHTTP.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode/100 != 2 {
		return ""
	}
	var payload struct {
		CompanyInfo struct {
			CompanyName string `json:"CompanyName"`
			LegalName   string `json:"LegalName"`
		} `json:"CompanyInfo"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	if name := strings.TrimSpace(payload.CompanyInfo.CompanyName); name != "" {
		return name
	}
	return strings.TrimSpace(payload.CompanyInfo.LegalName)
}

// ── Exported in-process client for apps/books ─────────────────────────────────

// QuickBooksCompany describes one connected QuickBooks Online company for an org.
type QuickBooksCompany struct {
	// RealmID is Intuit's QuickBooks Online company identifier (realmId).
	RealmID string
	// Label is the connected company's display name (e.g. "Hanzo Industries, Inc.").
	Label string
	// ConnectedAt is when the company was last connected, unix seconds.
	ConnectedAt int64
	// ExpiresAt is when the cached access token expires, unix seconds.
	ExpiresAt int64
}

// QuickBooksCompanies lists all connected QuickBooks Online companies for org,
// sorted deterministically by RealmID. Returns an empty slice when unmounted or
// when the org has no QuickBooks connections.
func QuickBooksCompanies(org string) []QuickBooksCompany {
	conns := Connections(org, quickbooksProviderID)
	out := make([]QuickBooksCompany, 0, len(conns))
	for _, c := range conns {
		realmID := strings.TrimSpace(c.ExternalID)
		if realmID == "" {
			realmID = strings.TrimSpace(c.Label)
		}
		if realmID == "" {
			continue
		}
		label := strings.TrimSpace(c.AccountLabel)
		if label == "" {
			label = "QuickBooks Company " + realmID
		}
		out = append(out, QuickBooksCompany{
			RealmID:     realmID,
			Label:       label,
			ConnectedAt: c.ConnectedAt,
			ExpiresAt:   c.ExpiresAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RealmID < out[j].RealmID })
	return out
}

// QuickBooksQuery runs an Intuit QuickBooks Online SQL query (e.g.
// "SELECT * FROM Account MAXRESULTS 1000") against the specified org and realmID
// using the org's KMS-custodied OAuth access token (refreshing automatically when
// expiring). If realmID is empty and the org has exactly one connected company,
// that company is queried.
func QuickBooksQuery(ctx context.Context, org, realmID, query string) (map[string]any, error) {
	if mounted == nil {
		return nil, fmt.Errorf("quickbooks: integrations service not mounted")
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("quickbooks: query is required")
	}
	conn, tok, err := quickbooksAccessToken(ctx, mounted, org, realmID)
	if err != nil {
		return nil, err
	}
	targetRealm := quickbooksConnRealm(conn)
	q := url.Values{
		"query":        {query},
		"minorversion": {quickbooksMinorVersion},
	}
	endpoint := fmt.Sprintf("%s/%s/query?%s",
		strings.TrimRight(quickbooksAPIBase, "/"),
		url.PathEscape(targetRealm),
		q.Encode(),
	)
	return quickbooksGetJSON(ctx, endpoint, tok)
}

// QuickBooksReport fetches an Intuit QuickBooks Online financial report
// (ProfitAndLoss, BalanceSheet, TrialBalance, or GeneralLedger) for org and
// realmID with optional report parameters (start_date, end_date,
// accounting_method).
func QuickBooksReport(ctx context.Context, org, realmID, report string, params url.Values) (map[string]any, error) {
	if mounted == nil {
		return nil, fmt.Errorf("quickbooks: integrations service not mounted")
	}
	canonical, ok := canonicalQuickBooksReport(report)
	if !ok {
		return nil, fmt.Errorf("quickbooks: unsupported report %q (allowed: ProfitAndLoss, BalanceSheet, TrialBalance, GeneralLedger)", report)
	}
	conn, tok, err := quickbooksAccessToken(ctx, mounted, org, realmID)
	if err != nil {
		return nil, err
	}
	targetRealm := quickbooksConnRealm(conn)
	q := url.Values{}
	for k, vs := range params {
		for _, v := range vs {
			if strings.TrimSpace(v) != "" {
				q.Add(k, strings.TrimSpace(v))
			}
		}
	}
	q.Set("minorversion", quickbooksMinorVersion)
	endpoint := fmt.Sprintf("%s/%s/reports/%s?%s",
		strings.TrimRight(quickbooksAPIBase, "/"),
		url.PathEscape(targetRealm),
		url.PathEscape(canonical),
		q.Encode(),
	)
	return quickbooksGetJSON(ctx, endpoint, tok)
}

func quickbooksConnRealm(c Connection) string {
	if id := strings.TrimSpace(c.ExternalID); id != "" {
		return id
	}
	return strings.TrimSpace(c.Label)
}

func quickbooksAccessToken(ctx context.Context, s *cloud.Service[state], org, realmID string) (Connection, string, error) {
	conns, err := s.State.store.ListFor(ctx, org, quickbooksProviderID)
	if err != nil {
		return Connection{}, "", err
	}
	if len(conns) == 0 {
		return Connection{}, "", fmt.Errorf("quickbooks is not connected for this org")
	}
	conn, err := pickConn(conns, strings.TrimSpace(realmID))
	if err != nil {
		return Connection{}, "", err
	}
	tok, err := tokenForTarget(s, cloud.For(ctx, org), org, quickbooksProviderID, quickbooksConnRealm(conn), accessSecret)
	if err != nil {
		return Connection{}, "", err
	}
	return conn, string(tok), nil
}

func quickbooksGetJSON(ctx context.Context, endpoint, accessToken string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("quickbooks request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := quickbooksHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("quickbooks call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, quickbooksMaxReadBytes))
	if err != nil {
		return nil, fmt.Errorf("quickbooks read: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("quickbooks api http %d: %s", resp.StatusCode, truncateBody(body))
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("quickbooks decode: %w", err)
	}
	if decoded == nil {
		decoded = map[string]any{}
	}
	return decoded, nil
}

func canonicalQuickBooksReport(raw string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(raw))
	key = strings.NewReplacer("-", "", "_", "", " ", "").Replace(key)
	canon, ok := quickbooksAllowedReports[key]
	return canon, ok
}

func canonicalQuickBooksEntity(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "JournalEntry", true
	}
	key := strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(s))
	canon, ok := quickbooksAllowedEntities[key]
	return canon, ok
}

// ── Live read routes on /v1/provider/quickbooks/* ─────────────────────────────

// mountQuickBooksRoutes registers the typed QuickBooks Online live read ops
// under /v1/provider ahead of the /:provider wildcards.
func mountQuickBooksRoutes(app cloud.Router, o ops) {
	g := app.Group("/v1/provider")
	g.Use(zip.H(channelFacts))
	g.Get("/quickbooks/companies", o.quickbooksCompanies)
	g.Get("/quickbooks/accounts", o.quickbooksAccounts)
	g.Get("/quickbooks/reports/:report", o.quickbooksReport)
	g.Get("/quickbooks/transactions", o.quickbooksTransactions)
}

// quickbooksCompanyView describes one QuickBooks Online company connected to the caller's org.
type quickbooksCompanyView struct {
	// RealmID is Intuit's QuickBooks Online company identifier (realmId).
	RealmID string `json:"realmId"`
	// AccountLabel is the QuickBooks company display name (e.g. "Hanzo Industries, Inc.").
	AccountLabel string `json:"accountLabel"`
	// ConnectedAt is when the company was last connected, RFC 3339 UTC.
	ConnectedAt string `json:"connectedAt"`
	// ExpiresAt is when the cached access token expires, RFC 3339 UTC.
	ExpiresAt string `json:"expiresAt,omitempty"`
}

// quickbooksCompaniesOut lists every QuickBooks Online company connected for the caller's org.
type quickbooksCompaniesOut struct {
	// Companies are the connected QuickBooks Online companies, sorted by realmId. Never null.
	Companies []quickbooksCompanyView `json:"companies"`
}

// quickbooksAccountsIn queries the Chart of Accounts for one connected QuickBooks company.
type quickbooksAccountsIn struct {
	// RealmID selects which connected QuickBooks company to query; optional when only one company is connected.
	RealmID string `json:"realmId"`
}

// quickbooksQueryOut carries the decoded Intuit QuickBooks Online Query API response.
type quickbooksQueryOut struct {
	// RealmID is the QuickBooks company realmId that was queried.
	RealmID string `json:"realmId"`
	// AccountLabel is the display name of the queried QuickBooks company.
	AccountLabel string `json:"accountLabel"`
	// Query is the Intuit QBO query executed against the company.
	Query string `json:"query"`
	// Response is the decoded QuickBooks Online Query API JSON envelope.
	Response map[string]any `json:"response"`
}

// quickbooksReportIn selects a QuickBooks Online financial report and reporting window.
type quickbooksReportIn struct {
	// Report is the QuickBooks Online report name from the :report path parameter:
	// ProfitAndLoss, BalanceSheet, TrialBalance, or GeneralLedger.
	Report string `json:"report"`
	// RealmID selects which connected QuickBooks company to query; optional when only one company is connected.
	RealmID string `json:"realmId"`
	// StartDate is the optional report start date in YYYY-MM-DD format.
	StartDate string `json:"start_date"`
	// EndDate is the optional report end date in YYYY-MM-DD format.
	EndDate string `json:"end_date"`
	// AccountingMethod selects "Accrual" (default) or "Cash" accounting basis.
	AccountingMethod string `json:"accounting_method"`
}

// quickbooksReportOut carries the decoded Intuit QuickBooks Online Reports API payload.
type quickbooksReportOut struct {
	// RealmID is the QuickBooks company realmId that was queried.
	RealmID string `json:"realmId"`
	// AccountLabel is the display name of the queried QuickBooks company.
	AccountLabel string `json:"accountLabel"`
	// Report is the canonical QuickBooks Online report name fetched.
	Report string `json:"report"`
	// Response is the decoded QuickBooks Online Reports API JSON payload.
	Response map[string]any `json:"response"`
}

// quickbooksTransactionsIn queries QuickBooks Online transaction entities for one connected company.
type quickbooksTransactionsIn struct {
	// RealmID selects which connected QuickBooks company to query; optional when only one company is connected.
	RealmID string `json:"realmId"`
	// Entity selects the QuickBooks transaction entity: JournalEntry (default), Purchase, Invoice, Bill, or Deposit.
	Entity string `json:"entity"`
	// Max caps the maximum number of records returned (1..1000, default 200).
	Max int `json:"max"`
}

// QuickBooksCompanies lists every QuickBooks Online company connected for the caller's
// org, including each company's Intuit realmId, display label, connection timestamp, and
// access-token expiry. Tokens stay sealed in KMS and never appear in the response.
//
// Example: {}
// Response: {"companies":[{"realmId":"934145001","accountLabel":"Hanzo Industries, Inc.","connectedAt":"2026-12-19T01:00:00Z"}]}
func (o ops) quickbooksCompanies(ctx context.Context, _ *cloud.Unit) (*quickbooksCompaniesOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	conns, err := o.s.State.store.ListFor(ctx, org, quickbooksProviderID)
	if err != nil {
		return nil, storeErr(o.s, "quickbooks companies", err)
	}
	out := make([]quickbooksCompanyView, 0, len(conns))
	for _, c := range conns {
		realmID := quickbooksConnRealm(c)
		if realmID == "" {
			continue
		}
		v := quickbooksCompanyView{
			RealmID:      realmID,
			AccountLabel: c.AccountLabel,
			ConnectedAt:  text.Unix(c.ConnectedAt),
		}
		if c.ExpiresAt > 0 {
			v.ExpiresAt = text.Unix(c.ExpiresAt)
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RealmID < out[j].RealmID })
	return &quickbooksCompaniesOut{Companies: out}, nil
}

// QuickBooksAccounts queries the connected QuickBooks Online company's Chart of Accounts
// (`SELECT * FROM Account MAXRESULTS 1000`) using the org's KMS-custodied OAuth credential,
// automatically rotating expiring access tokens before calling Intuit.
//
// Example: {"realmId":"934145001"}
func (o ops) quickbooksAccounts(ctx context.Context, in *quickbooksAccountsIn) (*quickbooksQueryOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	conn, tok, err := quickbooksAccessToken(ctx, o.s, org, in.RealmID)
	if err != nil {
		return nil, quickbooksHTTPStatus(err)
	}
	query := "SELECT * FROM Account MAXRESULTS 1000"
	targetRealm := quickbooksConnRealm(conn)
	q := url.Values{"query": {query}, "minorversion": {quickbooksMinorVersion}}
	endpoint := fmt.Sprintf("%s/%s/query?%s", strings.TrimRight(quickbooksAPIBase, "/"), url.PathEscape(targetRealm), q.Encode())
	payload, err := quickbooksGetJSON(ctx, endpoint, tok)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "%v", err)
	}
	return &quickbooksQueryOut{
		RealmID:      targetRealm,
		AccountLabel: conn.AccountLabel,
		Query:        query,
		Response:     payload,
	}, nil
}

// QuickBooksReport fetches a live financial report (`ProfitAndLoss`, `BalanceSheet`,
// `TrialBalance`, or `GeneralLedger`) from QuickBooks Online for a connected company over
// an optional `start_date`..`end_date` window under `Accrual` (default) or `Cash` basis.
//
// Example: {"report":"TrialBalance","realmId":"934145001","start_date":"2026-01-01","end_date":"2026-12-31","accounting_method":"Accrual"}
func (o ops) quickbooksReport(ctx context.Context, in *quickbooksReportIn) (*quickbooksReportOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	report, ok := canonicalQuickBooksReport(in.Report)
	if !ok {
		return nil, zip.ErrBadRequest("unsupported report: must be ProfitAndLoss, BalanceSheet, TrialBalance, or GeneralLedger")
	}
	method := strings.TrimSpace(in.AccountingMethod)
	if method == "" {
		method = "Accrual"
	} else {
		switch strings.ToLower(method) {
		case "accrual":
			method = "Accrual"
		case "cash":
			method = "Cash"
		default:
			return nil, zip.ErrBadRequest("accounting_method must be Accrual or Cash")
		}
	}
	conn, tok, err := quickbooksAccessToken(ctx, o.s, org, in.RealmID)
	if err != nil {
		return nil, quickbooksHTTPStatus(err)
	}
	q := url.Values{
		"accounting_method": {method},
		"minorversion":      {quickbooksMinorVersion},
	}
	if sd := strings.TrimSpace(in.StartDate); sd != "" {
		q.Set("start_date", sd)
	}
	if ed := strings.TrimSpace(in.EndDate); ed != "" {
		q.Set("end_date", ed)
	}
	targetRealm := quickbooksConnRealm(conn)
	endpoint := fmt.Sprintf("%s/%s/reports/%s?%s",
		strings.TrimRight(quickbooksAPIBase, "/"),
		url.PathEscape(targetRealm),
		url.PathEscape(report),
		q.Encode(),
	)
	payload, err := quickbooksGetJSON(ctx, endpoint, tok)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "%v", err)
	}
	return &quickbooksReportOut{
		RealmID:      targetRealm,
		AccountLabel: conn.AccountLabel,
		Report:       report,
		Response:     payload,
	}, nil
}

// QuickBooksTransactions queries live transaction records (`JournalEntry`, `Purchase`,
// `Invoice`, `Bill`, or `Deposit`) from a connected QuickBooks Online company.
//
// Example: {"realmId":"934145001","entity":"JournalEntry","max":200}
func (o ops) quickbooksTransactions(ctx context.Context, in *quickbooksTransactionsIn) (*quickbooksQueryOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	entity, ok := canonicalQuickBooksEntity(in.Entity)
	if !ok {
		return nil, zip.ErrBadRequest("unsupported entity: must be JournalEntry, Purchase, Invoice, Bill, or Deposit")
	}
	maxRows := in.Max
	if maxRows <= 0 {
		maxRows = quickbooksDefaultMax
	}
	if maxRows > quickbooksMaxLimit {
		maxRows = quickbooksMaxLimit
	}
	conn, tok, err := quickbooksAccessToken(ctx, o.s, org, in.RealmID)
	if err != nil {
		return nil, quickbooksHTTPStatus(err)
	}
	query := fmt.Sprintf("SELECT * FROM %s MAXRESULTS %d", entity, maxRows)
	targetRealm := quickbooksConnRealm(conn)
	q := url.Values{"query": {query}, "minorversion": {quickbooksMinorVersion}}
	endpoint := fmt.Sprintf("%s/%s/query?%s", strings.TrimRight(quickbooksAPIBase, "/"), url.PathEscape(targetRealm), q.Encode())
	payload, err := quickbooksGetJSON(ctx, endpoint, tok)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "%v", err)
	}
	return &quickbooksQueryOut{
		RealmID:      targetRealm,
		AccountLabel: conn.AccountLabel,
		Query:        query,
		Response:     payload,
	}, nil
}

func quickbooksHTTPStatus(err error) error {
	if err == nil {
		return nil
	}
	var rf refreshFailure
	if errors.As(err, &rf) {
		return zip.Errorf(http.StatusBadGateway, "quickbooks token refresh failed")
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "not connected"):
		return zip.Errorf(http.StatusFailedDependency, "%v", err)
	case strings.Contains(msg, "name the account"):
		return zip.ErrBadRequest("multiple QuickBooks companies are connected; specify realmId")
	default:
		return zip.Errorf(http.StatusBadGateway, "%v", err)
	}
}
