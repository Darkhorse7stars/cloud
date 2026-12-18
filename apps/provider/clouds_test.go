package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/kms"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

var allCloudInfraIDs = []string{
	"digitalocean", "gcp", "azure", "aws", "hetzner",
	"vercel", "netlify", "vultr", "linode", "fly",
	"render", "railway", "coreweave",
}

func cloudKMSGet(t *testing.T, kc *kms.Client, org, providerID, secretName string) (string, bool) {
	t.Helper()
	v, err := kc.Get("/orgs/"+org+"/integrations/"+providerID, secretName, kmsEnv)
	if err != nil {
		return "", false
	}
	return string(v), true
}

func testRSAPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func testJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal jwt claims: %v", err)
	}
	return hdr + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

// ── Registration, Plane & AdminOnly Gate ─────────────────────────────────────

func TestCloudInfraProvidersRegistered(t *testing.T) {
	oauthIDs := map[string]bool{
		"digitalocean": true, "gcp": true, "azure": true, "vercel": true, "netlify": true,
	}
	refreshIDs := map[string]bool{
		"digitalocean": true, "gcp": true, "azure": true, "netlify": true,
	}

	for _, id := range allCloudInfraIDs {
		p, ok := registry[id]
		if !ok {
			t.Fatalf("cloud provider %q is not registered", id)
		}
		if p.Category != cloudCategory {
			t.Errorf("%s Category = %q, want %q", id, p.Category, cloudCategory)
		}
		if !p.AdminOnly {
			t.Errorf("%s must be AdminOnly", id)
		}
		if p.Scope != "" {
			t.Errorf("%s must be org-scoped, got Scope=%q", id, p.Scope)
		}
		if p.Kind != apiKeyKind {
			t.Errorf("%s Kind = %q, want %q", id, p.Kind, apiKeyKind)
		}
		if p.Configured == nil || !p.Configured() {
			t.Errorf("%s Configured() must be true (credential path always available)", id)
		}
		if p.Creds == nil {
			t.Errorf("%s must declare Creds", id)
		}
		if p.Verify == nil {
			t.Errorf("%s must declare Verify", id)
		}
		if len(p.Secrets) == 0 {
			t.Errorf("%s must declare KMS Secrets", id)
		}
		if oauthIDs[id] {
			if p.RedirectPath != callbackPath(id) {
				t.Errorf("%s RedirectPath = %q, want %q", id, p.RedirectPath, callbackPath(id))
			}
			if p.Authorize == nil || p.Exchange == nil {
				t.Errorf("%s must declare Authorize and Exchange", id)
			}
		}
		if refreshIDs[id] && p.Refresh == nil {
			t.Errorf("%s must declare Refresh", id)
		}
	}
}

func TestCloudInfraRequiresOrgAdmin(t *testing.T) {
	kc := newKMS(t)
	app := newApp(t, kc)

	for _, id := range []string{"digitalocean", "gcp", "azure", "aws", "hetzner"} {
		res := cfReq(t, app, http.MethodPost, "/v1/provider/"+id+"/connect", "acme", false,
			map[string]any{"token": "non-admin-token-12345678"})
		if res.Code != http.StatusForbidden {
			t.Errorf("%s non-admin connect want 403, got %d (%s)", id, res.Code, res.Body)
		}
	}
}

// ── DigitalOcean: Dual-Path OAuth2 + Refresh + API Token ─────────────────────

func TestDigitalOceanOAuthFlowAndRefresh(t *testing.T) {
	const (
		clientID     = "do-client-id"
		clientSecret = "do-client-SECRET-012345"
		accessTok    = "do-oauth-access-SECRET-aaa111"
		refreshTok   = "do-oauth-refresh-SECRET-bbb222"
		rotatedTok   = "do-oauth-access-SECRET-ccc333"
		rotatedRef   = "do-oauth-refresh-SECRET-ddd444"
	)

	var (
		mu             sync.Mutex
		refreshCalled  int
		lastGrantType  string
		lastTokenQuery string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/oauth/token":
			_ = r.ParseForm()
			mu.Lock()
			lastGrantType = r.FormValue("grant_type")
			lastTokenQuery = r.URL.RawQuery
			mu.Unlock()
			if r.FormValue("client_id") != clientID || r.FormValue("client_secret") != clientSecret {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
				return
			}
			switch r.FormValue("grant_type") {
			case "authorization_code":
				if r.FormValue("code") == "bad-code" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				_, _ = w.Write([]byte(`{"access_token":"` + accessTok + `","refresh_token":"` + refreshTok + `","expires_in":3600,"scope":"read write"}`))
			case "refresh_token":
				mu.Lock()
				refreshCalled++
				mu.Unlock()
				if r.FormValue("refresh_token") != refreshTok {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				_, _ = w.Write([]byte(`{"access_token":"` + rotatedTok + `","refresh_token":"` + rotatedRef + `","expires_in":7200,"scope":"read write"}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/v2/account":
			if r.Header.Get("Authorization") != "Bearer "+accessTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"account":{"uuid":"do-uuid-999","email":"ops@acme.io","status":"active"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("DIGITALOCEAN_OAUTH_BASE", srv.URL+"/v1/oauth")
	t.Setenv("DIGITALOCEAN_API_BASE", srv.URL)
	t.Setenv(doOAuthClientIDEnv, clientID)
	t.Setenv(doOAuthClientSecretEnv, clientSecret)

	kc := newKMS(t)
	app := newApp(t, kc)

	// 1. Tokenless /connect produces authorizeUrl without leaking client_secret.
	res := cfReq(t, app, http.MethodPost, "/v1/provider/digitalocean/connect", "acme", true, map[string]any{})
	if res.Code != http.StatusOK {
		t.Fatalf("connect want 200, got %d (%s)", res.Code, res.Body)
	}
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	if err := json.Unmarshal(res.Body, &out); err != nil || out.AuthorizeURL == "" {
		t.Fatalf("missing authorizeUrl: %s", res.Body)
	}
	if strings.Contains(out.AuthorizeURL, clientSecret) {
		t.Fatalf("client_secret leaked in authorizeUrl")
	}
	u, err := url.Parse(out.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorizeUrl: %v", err)
	}
	q := u.Query()
	if q.Get("client_id") != clientID || q.Get("scope") != "read write" || q.Get("response_type") != "code" {
		t.Fatalf("unexpected authorize query: %v", q)
	}
	if !strings.HasSuffix(q.Get("redirect_uri"), "/v1/provider/digitalocean/callback") {
		t.Fatalf("unexpected redirect_uri: %q", q.Get("redirect_uri"))
	}

	// 2. Callback exchanges code, seals access_token, api_token, and refresh_token.
	cb := "/v1/provider/digitalocean/callback?code=good-code&state=" + url.QueryEscape(q.Get("state"))
	r := cfReq(t, app, http.MethodGet, cb, "", false, nil)
	if r.Code != http.StatusFound || !strings.Contains(r.Location, "connected=digitalocean") {
		t.Fatalf("callback want 302 connected=digitalocean, got %d loc=%q", r.Code, r.Location)
	}
	mu.Lock()
	if lastGrantType != "authorization_code" || lastTokenQuery != "" {
		t.Fatalf("token exchange grant=%q query=%q", lastGrantType, lastTokenQuery)
	}
	mu.Unlock()

	if got, ok := cloudKMSGet(t, kc, "acme", "digitalocean", accessSecret); !ok || got != accessTok {
		t.Fatalf("KMS access_token mismatch: ok=%v", ok)
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "digitalocean", cloudTokenSecret); !ok || got != accessTok {
		t.Fatalf("KMS api_token mismatch: ok=%v", ok)
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "digitalocean", refreshSecret); !ok || got != refreshTok {
		t.Fatalf("KMS refresh_token mismatch: ok=%v", ok)
	}
	conn, ok := ConnectionFor("acme", "digitalocean", "")
	if !ok || conn.ExternalID != "do-uuid-999" || conn.AccountLabel != "ops@acme.io" {
		t.Fatalf("unexpected connection metadata: ok=%v conn=%+v", ok, conn)
	}

	// 3. Force expiry and verify TokenFor triggers freshOrg automatic refresh.
	conn.ExpiresAt = time.Now().Add(-5 * time.Minute).Unix()
	if err := mounted.State.store.Upsert(context.Background(), conn); err != nil {
		t.Fatalf("expire conn: %v", err)
	}
	gotTok, err := TokenFor(context.Background(), "acme", "digitalocean", accessSecret)
	if err != nil {
		t.Fatalf("TokenFor refresh: %v", err)
	}
	if string(gotTok) != rotatedTok {
		t.Fatalf("TokenFor want rotated token, got %q", string(gotTok))
	}
	mu.Lock()
	if refreshCalled != 1 {
		t.Fatalf("want 1 refresh call, got %d", refreshCalled)
	}
	mu.Unlock()
	if got, ok := cloudKMSGet(t, kc, "acme", "digitalocean", cloudTokenSecret); !ok || got != rotatedTok {
		t.Fatalf("refresh must also update api_token in KMS")
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "digitalocean", refreshSecret); !ok || got != rotatedRef {
		t.Fatalf("refresh must rotate refresh_token in KMS")
	}

	// 4. Fail-closed on bad authorization code.
	res2 := cfReq(t, app, http.MethodPost, "/v1/provider/digitalocean/connect", "beta", true, map[string]any{})
	var out2 struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	_ = json.Unmarshal(res2.Body, &out2)
	u2, _ := url.Parse(out2.AuthorizeURL)
	cb2 := "/v1/provider/digitalocean/callback?code=bad-code&state=" + url.QueryEscape(u2.Query().Get("state"))
	r2 := cfReq(t, app, http.MethodGet, cb2, "", false, nil)
	if r2.Code != http.StatusFound || !strings.Contains(r2.Location, "error=digitalocean") {
		t.Fatalf("bad code callback want error redirect, got %d loc=%q", r2.Code, r2.Location)
	}
	if _, ok := cloudKMSGet(t, kc, "beta", "digitalocean", accessSecret); ok {
		t.Fatal("failed exchange must seal nothing")
	}
}

func TestDigitalOceanAPITokenVerifyAndFailClosed(t *testing.T) {
	const goodTok = "dop_v1_SECRET_valid_token_001"
	const badTok = "dop_v1_SECRET_rejected_token_002"
	const lockedTok = "dop_v1_SECRET_locked_token_003"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer " + goodTok:
			_, _ = w.Write([]byte(`{"account":{"uuid":"do-acc-42","email":"cloud@acme.io","status":"active"}}`))
		case "Bearer " + lockedTok:
			_, _ = w.Write([]byte(`{"account":{"uuid":"do-acc-43","email":"locked@acme.io","status":"locked"}}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"id":"unauthorized","message":"Unable to authenticate you."}`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DIGITALOCEAN_API_BASE", srv.URL)

	kc := newKMS(t)
	app := newApp(t, kc)

	// Without OAuth creds configured, tokenless connect is 503, API token still works.
	if r := cfReq(t, app, http.MethodPost, "/v1/provider/digitalocean/connect", "acme", true, map[string]any{}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured oauth want 503, got %d", r.Code)
	}

	// Valid API token seals both access_token and api_token.
	r := cfReq(t, app, http.MethodPost, "/v1/provider/digitalocean/connect", "acme", true, map[string]any{"token": goodTok})
	if r.Code != http.StatusOK {
		t.Fatalf("good token connect want 200, got %d (%s)", r.Code, r.Body)
	}
	if bytes.Contains(r.Body, []byte(goodTok)) {
		t.Fatal("token leaked in response body")
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "digitalocean", cloudTokenSecret); !ok || got != goodTok {
		t.Fatalf("api_token not sealed in KMS")
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "digitalocean", accessSecret); !ok || got != goodTok {
		t.Fatalf("access_token not sealed in KMS")
	}

	// Rejected token fails closed and stores nothing.
	rBad := cfReq(t, app, http.MethodPost, "/v1/provider/digitalocean/connect", "beta", true, map[string]any{"token": badTok})
	if rBad.Code != http.StatusBadRequest {
		t.Fatalf("bad token want 400, got %d", rBad.Code)
	}
	if bytes.Contains(rBad.Body, []byte(badTok)) {
		t.Fatal("bad token leaked in error body")
	}
	if _, ok := cloudKMSGet(t, kc, "beta", "digitalocean", cloudTokenSecret); ok {
		t.Fatal("rejected token must not be sealed")
	}

	// Locked account fails closed.
	rLocked := cfReq(t, app, http.MethodPost, "/v1/provider/digitalocean/connect", "gamma", true, map[string]any{"token": lockedTok})
	if rLocked.Code != http.StatusBadRequest {
		t.Fatalf("locked account want 400, got %d", rLocked.Code)
	}
	if _, ok := ConnectionFor("gamma", "digitalocean", ""); ok {
		t.Fatal("locked account must not create a connection row")
	}
}

// ── Google Cloud (GCP): OAuth2 (with GOOGLE fallback) + Refresh + SA JSON ────

func TestGCPOAuthFlowFallbackAndRefresh(t *testing.T) {
	const (
		googleCID    = "google-fallback-cid"
		googleSecret = "google-fallback-SECRET"
		accessTok    = "ya29.gcp-SECRET-access-1"
		refreshTok   = "1//gcp-SECRET-refresh-1"
		rotatedTok   = "ya29.gcp-SECRET-access-2"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			if r.FormValue("client_id") != googleCID || r.FormValue("client_secret") != googleSecret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.FormValue("grant_type") {
			case "authorization_code":
				_, _ = w.Write([]byte(`{"access_token":"` + accessTok + `","refresh_token":"` + refreshTok + `","expires_in":3600,"scope":"openid email https://www.googleapis.com/auth/cloud-platform"}`))
			case "refresh_token":
				if r.FormValue("refresh_token") != refreshTok {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"access_token":"` + rotatedTok + `","expires_in":3600}`))
			}
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer "+accessTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":"gcp-user-77","email":"gcp@acme.io"}`))
		case "/revoke":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	// Leave GCP_OAUTH_* unset to prove fallback to GOOGLE_CLIENT_ID / SECRET.
	t.Setenv(gcpOAuthClientIDEnv, "")
	t.Setenv(gcpOAuthClientSecretEnv, "")
	t.Setenv(googleClientIDEnv, googleCID)
	t.Setenv(googleClientSecretEnv, googleSecret)
	t.Setenv("GCP_OAUTH_AUTH_URL", srv.URL+"/auth")
	t.Setenv("GCP_OAUTH_TOKEN_URL", srv.URL+"/token")
	t.Setenv("GCP_OAUTH_REVOKE_URL", srv.URL+"/revoke")
	t.Setenv("GCP_USERINFO_URL", srv.URL+"/userinfo")

	kc := newKMS(t)
	app := newApp(t, kc)

	res := cfReq(t, app, http.MethodPost, "/v1/provider/gcp/connect", "acme", true, map[string]any{})
	if res.Code != http.StatusOK {
		t.Fatalf("gcp connect want 200, got %d (%s)", res.Code, res.Body)
	}
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	_ = json.Unmarshal(res.Body, &out)
	u, err := url.Parse(out.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	q := u.Query()
	if q.Get("client_id") != googleCID || q.Get("access_type") != "offline" || q.Get("prompt") != "consent" {
		t.Fatalf("unexpected gcp authorize query: %v", q)
	}
	if !strings.Contains(q.Get("scope"), "https://www.googleapis.com/auth/cloud-platform") {
		t.Fatalf("gcp scope missing cloud-platform: %q", q.Get("scope"))
	}
	if strings.Contains(out.AuthorizeURL, googleSecret) {
		t.Fatal("client secret leaked in authorizeUrl")
	}

	cb := "/v1/provider/gcp/callback?code=gcp-code-1&state=" + url.QueryEscape(q.Get("state"))
	r := cfReq(t, app, http.MethodGet, cb, "", false, nil)
	if r.Code != http.StatusFound || !strings.Contains(r.Location, "connected=gcp") {
		t.Fatalf("gcp callback want connected=gcp, got %d loc=%q", r.Code, r.Location)
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "gcp", accessSecret); !ok || got != accessTok {
		t.Fatalf("gcp access_token mismatch")
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "gcp", refreshSecret); !ok || got != refreshTok {
		t.Fatalf("gcp refresh_token mismatch")
	}

	// Refresh preserves original refresh_token when Google does not rotate it.
	refRes, err := registry["gcp"].Refresh(context.Background(), refreshTok)
	if err != nil {
		t.Fatalf("gcp refresh: %v", err)
	}
	if refRes.Tokens[accessSecret] != rotatedTok || refRes.Tokens[refreshSecret] != refreshTok {
		t.Fatalf("unexpected gcp refresh result: %+v", refRes)
	}

	// Explicit GCP_OAUTH_CLIENT_ID takes precedence over GOOGLE_CLIENT_ID.
	t.Setenv(gcpOAuthClientIDEnv, "gcp-explicit-cid")
	if got := gcpCreds().ClientID; got != "gcp-explicit-cid" {
		t.Fatalf("GCP_OAUTH_CLIENT_ID precedence failed, got %q", got)
	}
}

func TestGCPServiceAccountJSONVerifyAndFailClosed(t *testing.T) {
	pemKey := testRSAPrivateKeyPEM(t)
	goodSA, _ := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "hanzo-prod-123",
		"client_email": "deployer@hanzo-prod-123.iam.gserviceaccount.com",
		"private_key":  pemKey,
	})

	kc := newKMS(t)
	app := newApp(t, kc)

	// Valid SA JSON via fields seals service_account_json + project_id.
	res := cfReq(t, app, http.MethodPost, "/v1/provider/gcp/connect", "acme", true, map[string]any{
		"fields": map[string]string{gcpServiceAccountSecret: string(goodSA)},
	})
	if res.Code != http.StatusOK {
		t.Fatalf("valid SA JSON want 200, got %d (%s)", res.Code, res.Body)
	}
	if bytes.Contains(res.Body, []byte("BEGIN PRIVATE KEY")) {
		t.Fatal("private key leaked in response body")
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "gcp", gcpServiceAccountSecret); !ok || got != string(goodSA) {
		t.Fatal("service_account_json not sealed in KMS")
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "gcp", gcpProjectIDSecret); !ok || got != "hanzo-prod-123" {
		t.Fatalf("project_id mismatch: %q", got)
	}
	conn, ok := ConnectionFor("acme", "gcp", "")
	if !ok || conn.ExternalID != "hanzo-prod-123" || conn.AccountLabel != "deployer@hanzo-prod-123.iam.gserviceaccount.com" {
		t.Fatalf("unexpected gcp connection metadata: ok=%v conn=%+v", ok, conn)
	}

	// Invalid SA JSON cases must all fail closed and store nothing.
	badCases := []struct {
		name string
		body string
	}{
		{"wrong type", `{"type":"authorized_user","project_id":"p1","client_email":"a@b.c","private_key":"x"}`},
		{"missing project_id", `{"type":"service_account","client_email":"a@b.c","private_key":"x"}`},
		{"bad email", `{"type":"service_account","project_id":"p1","client_email":"not-an-email","private_key":"x"}`},
		{"bad private key", `{"type":"service_account","project_id":"p1","client_email":"a@b.c","private_key":"SECRET-NOT-A-PEM-KEY"}`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			r := cfReq(t, app, http.MethodPost, "/v1/provider/gcp/connect", "badorg", true, map[string]any{"token": tc.body})
			if r.Code != http.StatusBadRequest {
				t.Fatalf("%s want 400, got %d (%s)", tc.name, r.Code, r.Body)
			}
			if bytes.Contains(r.Body, []byte("SECRET-NOT-A-PEM-KEY")) {
				t.Fatal("private key leaked in error response")
			}
			if _, ok := cloudKMSGet(t, kc, "badorg", "gcp", gcpServiceAccountSecret); ok {
				t.Fatal("invalid SA JSON must not be sealed")
			}
		})
	}
}

// ── Microsoft Azure: OAuth2 (with MICROSOFT fallback) + Refresh + SP ─────────

func TestAzureOAuthFlowFallbackRefreshAndServicePrincipal(t *testing.T) {
	const (
		msCID        = "ms-fallback-cid"
		msSecret     = "ms-fallback-SECRET"
		accessTok    = "eyJ.azure-SECRET-access-1"
		refreshTok   = "0.azure-SECRET-refresh-1"
		rotatedTok   = "eyJ.azure-SECRET-access-2"
		spSecret     = "sp-client-SECRET-98765"
		spAccessTok  = "eyJ.azure-sp-SECRET-token"
		subID        = "11111111-2222-3333-4444-555555555555"
		tenantID     = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	)

	idTok := testJWT(t, map[string]any{"oid": "az-oid-1", "preferred_username": "admin@acme.onmicrosoft.com"})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/common/oauth2/v2.0/token":
			_ = r.ParseForm()
			if r.FormValue("client_id") != msCID || r.FormValue("client_secret") != msSecret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.FormValue("grant_type") {
			case "authorization_code":
				_, _ = w.Write([]byte(`{"access_token":"` + accessTok + `","refresh_token":"` + refreshTok + `","id_token":"` + idTok + `","expires_in":3600,"scope":"openid profile offline_access https://management.azure.com/.default"}`))
			case "refresh_token":
				_, _ = w.Write([]byte(`{"access_token":"` + rotatedTok + `","refresh_token":"` + refreshTok + `","expires_in":3600}`))
			}
		case "/" + tenantID + "/oauth2/v2.0/token":
			_ = r.ParseForm()
			if r.FormValue("grant_type") == "client_credentials" && r.FormValue("client_secret") == spSecret {
				_, _ = w.Write([]byte(`{"access_token":"` + spAccessTok + `","expires_in":3600}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		case "/subscriptions":
			auth := r.Header.Get("Authorization")
			if auth != "Bearer "+accessTok && auth != "Bearer "+spAccessTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"value":[{"subscriptionId":"` + subID + `","displayName":"Acme Prod Sub"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv(azureOAuthClientIDEnv, "")
	t.Setenv(azureOAuthClientSecretEnv, "")
	t.Setenv(microsoftOAuthClientIDEnv, msCID)
	t.Setenv(microsoftOAuthSecretEnv, msSecret)
	t.Setenv("AZURE_OAUTH_AUTH_URL", srv.URL+"/common/oauth2/v2.0/authorize")
	t.Setenv("AZURE_OAUTH_TOKEN_URL", srv.URL+"/common/oauth2/v2.0/token")
	t.Setenv("AZURE_LOGIN_BASE", srv.URL)
	t.Setenv("AZURE_ARM_BASE", srv.URL)

	kc := newKMS(t)
	app := newApp(t, kc)

	// 1. OAuth2 authorize + callback flow.
	res := cfReq(t, app, http.MethodPost, "/v1/provider/azure/connect", "acme", true, map[string]any{})
	if res.Code != http.StatusOK {
		t.Fatalf("azure connect want 200, got %d (%s)", res.Code, res.Body)
	}
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	_ = json.Unmarshal(res.Body, &out)
	u, _ := url.Parse(out.AuthorizeURL)
	q := u.Query()
	if q.Get("client_id") != msCID || !strings.Contains(q.Get("scope"), "https://management.azure.com/.default") {
		t.Fatalf("unexpected azure authorize query: %v", q)
	}
	if strings.Contains(out.AuthorizeURL, msSecret) {
		t.Fatal("azure client secret leaked in authorizeUrl")
	}

	cb := "/v1/provider/azure/callback?code=az-code&state=" + url.QueryEscape(q.Get("state"))
	r := cfReq(t, app, http.MethodGet, cb, "", false, nil)
	if r.Code != http.StatusFound || !strings.Contains(r.Location, "connected=azure") {
		t.Fatalf("azure callback want connected=azure, got %d loc=%q", r.Code, r.Location)
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "azure", accessSecret); !ok || got != accessTok {
		t.Fatal("azure access_token mismatch")
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "azure", azureSubscriptionIDSecret); !ok || got != subID {
		t.Fatalf("azure subscription_id mismatch: %q", got)
	}

	// 2. Refresh.
	refRes, err := registry["azure"].Refresh(context.Background(), refreshTok)
	if err != nil || refRes.Tokens[accessSecret] != rotatedTok {
		t.Fatalf("azure refresh failed: res=%+v err=%v", refRes, err)
	}

	// 3. Service Principal live verification (accept).
	rSP := cfReq(t, app, http.MethodPost, "/v1/provider/azure/connect", "sporg", true, map[string]any{
		"fields": map[string]string{
			azureTenantIDSecret:   tenantID,
			azureClientIDSecret:   "sp-app-id",
			azureClientSecretName: spSecret,
		},
	})
	if rSP.Code != http.StatusOK {
		t.Fatalf("azure SP connect want 200, got %d (%s)", rSP.Code, rSP.Body)
	}
	if got, ok := cloudKMSGet(t, kc, "sporg", "azure", azureClientSecretName); !ok || got != spSecret {
		t.Fatal("azure SP client_secret not sealed")
	}
	if got, ok := cloudKMSGet(t, kc, "sporg", "azure", accessSecret); !ok || got != spAccessTok {
		t.Fatal("azure SP access_token not sealed")
	}

	// 4. Service Principal fail-closed reject.
	rSPBad := cfReq(t, app, http.MethodPost, "/v1/provider/azure/connect", "spbad", true, map[string]any{
		"fields": map[string]string{
			azureTenantIDSecret:   tenantID,
			azureClientIDSecret:   "sp-app-id",
			azureClientSecretName: "WRONG-SP-SECRET-999",
		},
	})
	if rSPBad.Code != http.StatusBadRequest {
		t.Fatalf("bad azure SP want 400, got %d", rSPBad.Code)
	}
	if bytes.Contains(rSPBad.Body, []byte("WRONG-SP-SECRET-999")) {
		t.Fatal("SP client_secret leaked in response")
	}
	if _, ok := cloudKMSGet(t, kc, "spbad", "azure", azureClientSecretName); ok {
		t.Fatal("rejected SP must not be sealed")
	}
}

// ── AWS: OIDC Role ARN + Live SigV4 sts:GetCallerIdentity ────────────────────

func TestAWSRoleARNAndSigV4GetCallerIdentity(t *testing.T) {
	const (
		validAK = "AKIAIOSFODNN7EXAMPLE"
		validSK = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
		badSK   = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYWRONGKEY99"
		roleARN = "arn:aws:iam::123456789012:role/hanzo-compute-deploy"
	)

	// Mock STS endpoint that cryptographically validates AWS SigV4 signatures.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "Action=GetCallerIdentity") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		auth := r.Header.Get("Authorization")
		amzDate := r.Header.Get("X-Amz-Date")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || len(amzDate) < 8 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		// Recompute expected SigV4 signature using validSK and compare.
		parsedTime, err := time.Parse("20060102T150405Z", amzDate)
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		checkReq, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
		checkReq.Header.Set("Content-Type", r.Header.Get("Content-Type"))
		// Extract region from Credential=<ak>/<date>/<region>/sts/aws4_request
		credPart := strings.TrimPrefix(strings.Split(auth, ",")[0], "AWS4-HMAC-SHA256 Credential=")
		parts := strings.Split(credPart, "/")
		if len(parts) != 5 || parts[0] != validAK || parts[3] != "sts" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		signAWSV4(checkReq, validAK, validSK, parts[2], "sts", body, parsedTime)
		if checkReq.Header.Get("Authorization") != auth {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<ErrorResponse><Error><Code>SignatureDoesNotMatch</Code></Error></ErrorResponse>`))
			return
		}
		payloadSum := sha256.Sum256(body)
		if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(payloadSum[:]) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>arn:aws:iam::222222222222:user/hanzo-bot</Arn><Account>222222222222</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_STS_ENDPOINT", srv.URL)

	kc := newKMS(t)
	app := newApp(t, kc)

	// 1. Zero-static-key OIDC Role ARN seals role_arn + region, zero static keys.
	rRole := cfReq(t, app, http.MethodPost, "/v1/provider/aws/connect", "oidc-org", true, map[string]any{
		"fields": map[string]string{
			awsRoleARNSecret: roleARN,
			awsRegionSecret:  "us-west-2",
		},
	})
	if rRole.Code != http.StatusOK {
		t.Fatalf("aws role_arn connect want 200, got %d (%s)", rRole.Code, rRole.Body)
	}
	if got, ok := cloudKMSGet(t, kc, "oidc-org", "aws", awsRoleARNSecret); !ok || got != roleARN {
		t.Fatalf("role_arn not sealed: ok=%v got=%q", ok, got)
	}
	if got, ok := cloudKMSGet(t, kc, "oidc-org", "aws", awsRegionSecret); !ok || got != "us-west-2" {
		t.Fatalf("region mismatch: %q", got)
	}
	if _, ok := cloudKMSGet(t, kc, "oidc-org", "aws", awsSecretAccessKeySecret); ok {
		t.Fatal("OIDC role_arn flow must not seal any static secret_access_key")
	}

	// 2. Malformed Role ARNs fail closed.
	for _, badARN := range []string{
		"arn:aws:iam::12345:role/short-account",
		"arn:aws:iam::123456789012:user/not-a-role",
		"arn:aws:iam::123456789012:role/../escape",
	} {
		rBad := cfReq(t, app, http.MethodPost, "/v1/provider/aws/connect", "bad-arn-org", true, map[string]any{"token": badARN})
		if rBad.Code != http.StatusBadRequest {
			t.Fatalf("bad ARN %q want 400, got %d", badARN, rBad.Code)
		}
	}

	// 3. Valid IAM access key passes SigV4 verification and seals all fields.
	rIAM := cfReq(t, app, http.MethodPost, "/v1/provider/aws/connect", "iam-org", true, map[string]any{
		"fields": map[string]string{
			awsAccessKeyIDSecret:     validAK,
			awsSecretAccessKeySecret: validSK,
			awsRegionSecret:          "eu-central-1",
		},
	})
	if rIAM.Code != http.StatusOK {
		t.Fatalf("aws IAM connect want 200, got %d (%s)", rIAM.Code, rIAM.Body)
	}
	if bytes.Contains(rIAM.Body, []byte(validSK)) {
		t.Fatal("AWS secret_access_key leaked in response body")
	}
	if got, ok := cloudKMSGet(t, kc, "iam-org", "aws", awsAccessKeyIDSecret); !ok || got != validAK {
		t.Fatal("access_key_id not sealed")
	}
	if got, ok := cloudKMSGet(t, kc, "iam-org", "aws", awsSecretAccessKeySecret); !ok || got != validSK {
		t.Fatal("secret_access_key not sealed")
	}
	conn, ok := ConnectionFor("iam-org", "aws", "")
	if !ok || conn.ExternalID != "222222222222" || conn.AccountLabel != "arn:aws:iam::222222222222:user/hanzo-bot" {
		t.Fatalf("unexpected aws metadata: ok=%v conn=%+v", ok, conn)
	}

	// 4. Invalid SigV4 signature fails closed and seals nothing.
	rBadIAM := cfReq(t, app, http.MethodPost, "/v1/provider/aws/connect", "bad-iam-org", true, map[string]any{
		"fields": map[string]string{
			awsAccessKeyIDSecret:     validAK,
			awsSecretAccessKeySecret: badSK,
		},
	})
	if rBadIAM.Code != http.StatusBadRequest {
		t.Fatalf("bad IAM key want 400, got %d (%s)", rBadIAM.Code, rBadIAM.Body)
	}
	if bytes.Contains(rBadIAM.Body, []byte(badSK)) {
		t.Fatal("bad secret_access_key leaked in error body")
	}
	if _, ok := cloudKMSGet(t, kc, "bad-iam-org", "aws", awsSecretAccessKeySecret); ok {
		t.Fatal("rejected IAM key must not be sealed")
	}
}

// ── Netlify & Vercel: Dual-Path OAuth2 + API Token ───────────────────────────

func TestNetlifyOAuthFlowRefreshAndAPIToken(t *testing.T) {
	const (
		cid        = "ntl-cid"
		csec       = "ntl-client-SECRET"
		accessTok  = "nfp_oauth_SECRET_access"
		refreshTok = "nfp_oauth_SECRET_refresh"
		rotatedTok = "nfp_oauth_SECRET_rotated"
		patTok     = "nfp_pat_SECRET_direct_123"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			_ = r.ParseForm()
			if r.FormValue("client_id") != cid || r.FormValue("client_secret") != csec {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.FormValue("grant_type") {
			case "authorization_code":
				_, _ = w.Write([]byte(`{"access_token":"` + accessTok + `","refresh_token":"` + refreshTok + `","expires_in":3600}`))
			case "refresh_token":
				_, _ = w.Write([]byte(`{"access_token":"` + rotatedTok + `","refresh_token":"` + refreshTok + `","expires_in":3600}`))
			}
		case "/api/v1/user":
			switch r.Header.Get("Authorization") {
			case "Bearer " + accessTok:
				_, _ = w.Write([]byte(`{"id":"ntl-u-1","email":"web@acme.io","slug":"acme-web"}`))
			case "Bearer " + patTok:
				_, _ = w.Write([]byte(`{"id":"ntl-u-2","email":"pat@patorg.io","slug":"patorg-web"}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv(netlifyOAuthClientIDEnv, cid)
	t.Setenv(netlifyOAuthClientSecretEnv, csec)
	t.Setenv("NETLIFY_OAUTH_AUTH_URL", srv.URL+"/authorize")
	t.Setenv("NETLIFY_OAUTH_TOKEN_URL", srv.URL+"/oauth/token")
	t.Setenv("NETLIFY_API_BASE", srv.URL)

	kc := newKMS(t)
	app := newApp(t, kc)

	// 1. OAuth2 authorize + callback.
	res := cfReq(t, app, http.MethodPost, "/v1/provider/netlify/connect", "acme", true, map[string]any{})
	if res.Code != http.StatusOK {
		t.Fatalf("netlify oauth connect want 200, got %d (%s)", res.Code, res.Body)
	}
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	_ = json.Unmarshal(res.Body, &out)
	if strings.Contains(out.AuthorizeURL, csec) {
		t.Fatal("netlify client_secret leaked in authorizeUrl")
	}
	u, _ := url.Parse(out.AuthorizeURL)
	cb := "/v1/provider/netlify/callback?code=ntl-code&state=" + url.QueryEscape(u.Query().Get("state"))
	r := cfReq(t, app, http.MethodGet, cb, "", false, nil)
	if r.Code != http.StatusFound || !strings.Contains(r.Location, "connected=netlify") {
		t.Fatalf("netlify callback want connected=netlify, got %d loc=%q", r.Code, r.Location)
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "netlify", accessSecret); !ok || got != accessTok {
		t.Fatal("netlify oauth access_token mismatch")
	}
	if got, ok := cloudKMSGet(t, kc, "acme", "netlify", cloudTokenSecret); !ok || got != accessTok {
		t.Fatal("netlify oauth api_token mismatch")
	}

	// 2. Refresh.
	refRes, err := registry["netlify"].Refresh(context.Background(), refreshTok)
	if err != nil || refRes.Tokens[accessSecret] != rotatedTok || refRes.Tokens[cloudTokenSecret] != rotatedTok {
		t.Fatalf("netlify refresh failed: res=%+v err=%v", refRes, err)
	}

	// 3. API token fallback (accept + fail-closed).
	rPat := cfReq(t, app, http.MethodPost, "/v1/provider/netlify/connect", "patorg", true, map[string]any{"token": patTok})
	if rPat.Code != http.StatusOK {
		t.Fatalf("netlify PAT want 200, got %d (%s)", rPat.Code, rPat.Body)
	}
	rBad := cfReq(t, app, http.MethodPost, "/v1/provider/netlify/connect", "badorg", true, map[string]any{"token": "nfp_invalid_SECRET"})
	if rBad.Code != http.StatusBadRequest {
		t.Fatalf("bad netlify PAT want 400, got %d", rBad.Code)
	}
	if _, ok := cloudKMSGet(t, kc, "badorg", "netlify", cloudTokenSecret); ok {
		t.Fatal("rejected netlify token must not be sealed")
	}
}

func TestVercelOAuthAndAPIToken(t *testing.T) {
	const (
		cid    = "vcl-cid"
		csec   = "vcl-SECRET"
		patTok = "vercel_SECRET_token_12345"
		oTok   = "vercel_oauth_SECRET_67890"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/oauth/access_token":
			_ = r.ParseForm()
			if r.FormValue("client_id") != cid || r.FormValue("client_secret") != csec {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"` + oTok + `","team_id":"team_acme","user_id":"usr_1"}`))
		case "/v2/user":
			auth := r.Header.Get("Authorization")
			if auth != "Bearer "+patTok && auth != "Bearer "+oTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"user":{"id":"usr_1","email":"dev@acme.io","username":"acmedev"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv(vercelOAuthClientIDEnv, cid)
	t.Setenv(vercelOAuthClientSecretEnv, csec)
	t.Setenv(vercelIntegrationSlugEnv, "hanzo-cloud")
	t.Setenv("VERCEL_OAUTH_TOKEN_URL", srv.URL+"/v2/oauth/access_token")
	t.Setenv("VERCEL_API_BASE", srv.URL)

	// Authorize URL uses integration slug when configured and never leaks secret.
	authURL, err := vercelAuthorize(vercelCreds(), "https://api.hanzo.ai/v1/provider/vercel/callback", "st-1")
	if err != nil || !strings.HasPrefix(authURL, "https://vercel.com/integrations/hanzo-cloud/new?") {
		t.Fatalf("unexpected vercel authorize url: %q err=%v", authURL, err)
	}
	if strings.Contains(authURL, csec) {
		t.Fatal("vercel secret leaked in authorize url")
	}

	kc := newKMS(t)
	app := newApp(t, kc)

	// OAuth exchange via callback.
	res := cfReq(t, app, http.MethodPost, "/v1/provider/vercel/connect", "oauth-org", true, map[string]any{})
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	_ = json.Unmarshal(res.Body, &out)
	u, _ := url.Parse(out.AuthorizeURL)
	cb := "/v1/provider/vercel/callback?code=vcl-code&state=" + url.QueryEscape(u.Query().Get("state"))
	if r := cfReq(t, app, http.MethodGet, cb, "", false, nil); r.Code != http.StatusFound || !strings.Contains(r.Location, "connected=vercel") {
		t.Fatalf("vercel callback want connected=vercel, got %d loc=%q", r.Code, r.Location)
	}
	if got, ok := cloudKMSGet(t, kc, "oauth-org", "vercel", cloudTokenSecret); !ok || got != oTok {
		t.Fatal("vercel oauth token not sealed")
	}

	// API token verify (accept + reject).
	if r := cfReq(t, app, http.MethodPost, "/v1/provider/vercel/connect", "tok-org", true, map[string]any{"token": patTok}); r.Code != http.StatusOK {
		t.Fatalf("vercel token connect want 200, got %d (%s)", r.Code, r.Body)
	}
	if r := cfReq(t, app, http.MethodPost, "/v1/provider/vercel/connect", "bad-org", true, map[string]any{"token": "vercel_bad_SECRET"}); r.Code != http.StatusBadRequest {
		t.Fatalf("bad vercel token want 400, got %d", r.Code)
	}
	if _, ok := cloudKMSGet(t, kc, "bad-org", "vercel", cloudTokenSecret); ok {
		t.Fatal("rejected vercel token must not be sealed")
	}
}

// ── Hetzner, Vultr, Linode, Render: Live Key Verify ──────────────────────────

func TestCloudAPIKeyProvidersVerifyAndFailClosed(t *testing.T) {
	cases := []struct {
		id, envKey, wantPath string
	}{
		{"hetzner", "HETZNER_API_BASE", "/v1/locations"},
		{"vultr", "VULTR_API_BASE", "/v2/account"},
		{"linode", "LINODE_API_BASE", "/v4/profile"},
		{"render", "RENDER_API_BASE", "/v1/owners"},
	}

	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			goodTok := tc.id + "-SECRET-valid-token-9999"
			badTok := tc.id + "-SECRET-invalid-token-0000"

			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				if r.Header.Get("Authorization") != "Bearer "+goodTok {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			t.Cleanup(srv.Close)
			t.Setenv(tc.envKey, srv.URL)

			kc := newKMS(t)
			app := newApp(t, kc)

			// Valid token seals under api_token.
			r := cfReq(t, app, http.MethodPost, "/v1/provider/"+tc.id+"/connect", "acme", true, map[string]any{"token": goodTok})
			if r.Code != http.StatusOK {
				t.Fatalf("%s connect want 200, got %d (%s)", tc.id, r.Code, r.Body)
			}
			if gotPath != tc.wantPath {
				t.Errorf("%s verify path = %q, want %q", tc.id, gotPath, tc.wantPath)
			}
			if got, ok := cloudKMSGet(t, kc, "acme", tc.id, cloudTokenSecret); !ok || got != goodTok {
				t.Fatalf("%s api_token not sealed in KMS", tc.id)
			}

			// Invalid token fails closed, stores nothing, leaks nothing.
			rBad := cfReq(t, app, http.MethodPost, "/v1/provider/"+tc.id+"/connect", "beta", true, map[string]any{"token": badTok})
			if rBad.Code != http.StatusBadRequest {
				t.Fatalf("%s bad token want 400, got %d", tc.id, rBad.Code)
			}
			if bytes.Contains(rBad.Body, []byte(badTok)) {
				t.Fatalf("%s bad token leaked in error body", tc.id)
			}
			if _, ok := cloudKMSGet(t, kc, "beta", tc.id, cloudTokenSecret); ok {
				t.Fatalf("%s rejected token must not be sealed", tc.id)
			}
		})
	}
}

// ── Fly.io, Railway, CoreWeave ───────────────────────────────────────────────

func TestFlyRailwayAndCoreWeaveVerify(t *testing.T) {
	t.Run("fly graphql accept and fail-closed on graphql errors", func(t *testing.T) {
		const goodTok = "FlyV1_SECRET_valid_token"
		const gqlErrTok = "FlyV1_SECRET_graphql_err"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Header.Get("Authorization") {
			case "Bearer " + goodTok:
				_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"fly-u-1","email":"fly@acme.io"}}}`))
			case "Bearer " + gqlErrTok:
				// HTTP 200 with GraphQL errors MUST still fail closed!
				_, _ = w.Write([]byte(`{"data":{"viewer":null},"errors":[{"message":"Unauthorized"}]}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		t.Cleanup(srv.Close)
		t.Setenv("FLY_API_BASE", srv.URL)

		kc := newKMS(t)
		app := newApp(t, kc)
		if r := cfReq(t, app, http.MethodPost, "/v1/provider/fly/connect", "acme", true, map[string]any{"token": goodTok}); r.Code != http.StatusOK {
			t.Fatalf("fly connect want 200, got %d (%s)", r.Code, r.Body)
		}
		if got, ok := cloudKMSGet(t, kc, "acme", "fly", cloudTokenSecret); !ok || got != goodTok {
			t.Fatal("fly api_token not sealed")
		}
		if r := cfReq(t, app, http.MethodPost, "/v1/provider/fly/connect", "beta", true, map[string]any{"token": gqlErrTok}); r.Code != http.StatusBadRequest {
			t.Fatalf("fly graphql error want 400, got %d", r.Code)
		}
		if _, ok := cloudKMSGet(t, kc, "beta", "fly", cloudTokenSecret); ok {
			t.Fatal("fly graphql error must not seal token")
		}
	})

	t.Run("railway graphql accept and fail-closed", func(t *testing.T) {
		const goodTok = "rw_SECRET_valid_token_99"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path != "/graphql/v2" || r.Header.Get("Authorization") != "Bearer "+goodTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"me":{"id":"rw-u-1","email":"rw@acme.io","name":"Acme"}}}`))
		}))
		t.Cleanup(srv.Close)
		t.Setenv("RAILWAY_API_BASE", srv.URL)

		kc := newKMS(t)
		app := newApp(t, kc)
		if r := cfReq(t, app, http.MethodPost, "/v1/provider/railway/connect", "acme", true, map[string]any{"token": goodTok}); r.Code != http.StatusOK {
			t.Fatalf("railway connect want 200, got %d (%s)", r.Code, r.Body)
		}
		if r := cfReq(t, app, http.MethodPost, "/v1/provider/railway/connect", "beta", true, map[string]any{"token": "rw_bad_SECRET_00"}); r.Code != http.StatusBadRequest {
			t.Fatalf("railway bad token want 400, got %d", r.Code)
		}
	})

	t.Run("coreweave api token and kubeconfig", func(t *testing.T) {
		const goodTok = "cw_SECRET_token_12345"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/namespaces" && r.Header.Get("Authorization") == "Bearer "+goodTok {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"items":[]}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)
		t.Setenv("COREWEAVE_API_BASE", srv.URL)

		kc := newKMS(t)
		app := newApp(t, kc)

		// Live API token verify.
		if r := cfReq(t, app, http.MethodPost, "/v1/provider/coreweave/connect", "tok-org", true, map[string]any{"token": goodTok}); r.Code != http.StatusOK {
			t.Fatalf("coreweave token want 200, got %d (%s)", r.Code, r.Body)
		}
		if got, ok := cloudKMSGet(t, kc, "tok-org", "coreweave", cloudTokenSecret); !ok || got != goodTok {
			t.Fatal("coreweave api_token not sealed")
		}
		if r := cfReq(t, app, http.MethodPost, "/v1/provider/coreweave/connect", "bad-org", true, map[string]any{"token": "cw_invalid_SECRET"}); r.Code != http.StatusBadRequest {
			t.Fatalf("coreweave bad token want 400, got %d", r.Code)
		}

		// Valid CoreWeave kubeconfig seals to kubeconfig.
		validKC := "apiVersion: v1\nkind: Config\ncurrent-context: ord1-gpu\nclusters:\n- name: ord1\n  cluster:\n    server: https://api.ord1.cks.coreweave.com\nusers:\n- name: hanzo\n  user:\n    token: cw-kc-SECRET\n"
		if r := cfReq(t, app, http.MethodPost, "/v1/provider/coreweave/connect", "kc-org", true, map[string]any{
			"fields": map[string]string{coreweaveKubeconfigSecret: validKC},
		}); r.Code != http.StatusOK {
			t.Fatalf("coreweave valid kubeconfig want 200, got %d (%s)", r.Code, r.Body)
		}
		if got, ok := cloudKMSGet(t, kc, "kc-org", "coreweave", coreweaveKubeconfigSecret); !ok || got != strings.TrimSpace(validKC) {
			t.Fatal("coreweave kubeconfig not sealed")
		}

		// Non-CoreWeave host kubeconfig fails closed.
		badKC := "apiVersion: v1\nclusters:\n- cluster:\n    server: https://evil.example.com\nusers:\n- name: u\n"
		if r := cfReq(t, app, http.MethodPost, "/v1/provider/coreweave/connect", "evil-org", true, map[string]any{
			"fields": map[string]string{coreweaveKubeconfigSecret: badKC},
		}); r.Code != http.StatusBadRequest {
			t.Fatalf("non-coreweave kubeconfig want 400, got %d", r.Code)
		}
	})
}

// ── Secret-Leakage Audit Across Logs, Errors & Metadata ──────────────────────

func TestCloudConnectorsNoSecretLeakage(t *testing.T) {
	secrets := []string{
		"do-SECRET-leak-check-111",
		"hetzner-SECRET-leak-check-222",
		"wJalrXUtnFEMI/K7MDENG/bPxRfiCYLEAKCHECK333",
		"az-sp-SECRET-leak-check-444",
	}

	kc := newKMS(t)
	logs := &syncBuf{}
	app := zip.New(zip.Config{Logger: luxlog.NewWriter(logs)})
	compose(app)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("CLOUD_DOMAIN", "api.hanzo.ai")
	// Unroutable endpoints force transport-error paths without leaving localhost.
	t.Setenv("DIGITALOCEAN_API_BASE", "http://127.0.0.1:1")
	t.Setenv("HETZNER_API_BASE", "http://127.0.0.1:1")
	t.Setenv("AWS_STS_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("AZURE_LOGIN_BASE", "http://127.0.0.1:1")

	if err := Use(app, cloud.Deps{KMS: kc, MasterKey: testMaster}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	r1 := cfReq(t, app, http.MethodPost, "/v1/provider/digitalocean/connect", "acme", true, map[string]any{"token": secrets[0]})
	r2 := cfReq(t, app, http.MethodPost, "/v1/provider/hetzner/connect", "acme", true, map[string]any{"token": secrets[1]})
	r3 := cfReq(t, app, http.MethodPost, "/v1/provider/aws/connect", "acme", true, map[string]any{
		"fields": map[string]string{awsAccessKeyIDSecret: "AKIAIOSFODNN7EXAMPLE", awsSecretAccessKeySecret: secrets[2]},
	})
	r4 := cfReq(t, app, http.MethodPost, "/v1/provider/azure/connect", "acme", true, map[string]any{
		"fields": map[string]string{azureTenantIDSecret: "tenant-1", azureClientIDSecret: "client-1", azureClientSecretName: secrets[3]},
	})

	combined := logs.String() + string(r1.Body) + string(r2.Body) + string(r3.Body) + string(r4.Body)
	for _, s := range secrets {
		if strings.Contains(combined, s) {
			t.Fatalf("secret %q leaked into logs or HTTP responses", s)
		}
	}
}
