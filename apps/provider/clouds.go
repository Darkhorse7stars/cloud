package provider

// clouds.go registers native Cloud Infrastructure Account connectors on the
// org-scoped /v1/provider plane (Category: "Infrastructure", AdminOnly: true).
// Every connector seals verified credentials into the org's KMS namespace at
// /orgs/{org}/integrations/<id>/* so hanzoai/compute and other services
// discover them automatically via provider.TokenFor.
//
// Providers that support upstream OAuth2 (DigitalOcean, Google Cloud, Microsoft
// Azure, Vercel, Netlify) are dual-path following cloudflare.go:
//   - a tokenless POST /v1/provider/<id>/connect starts the 3-legged OAuth2
//     Authorization Code flow when app creds are configured in ENV (otherwise
//     answers an honest 503 pointing at the credential path);
//   - a credential-bearing /connect verifies the token / Service Account JSON /
//     Service Principal / IAM key live BEFORE sealing anything into KMS.
//
// Fail-closed and token-free by construction: invalid credentials store nothing
// (no KMS write, no connection row), and no secret, code, or private key ever
// appears in an error, metadata field, response, or log line.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
)

const (
	cloudCategory = "Infrastructure"

	// cloudTokenSecret is the canonical KMS secret name for cloud provider API
	// tokens at /orgs/{org}/integrations/<id>/api_token.
	cloudTokenSecret = "api_token"

	// GCP Service Account KMS secret names.
	gcpServiceAccountSecret = "service_account_json"
	gcpProjectIDSecret      = "project_id"

	// Azure Service Principal KMS secret names.
	azureTenantIDSecret       = "tenant_id"
	azureClientIDSecret       = "client_id"
	azureClientSecretName     = "client_secret"
	azureSubscriptionIDSecret = "subscription_id"

	// AWS KMS secret names (picked up directly by hanzoai/compute).
	awsAccessKeyIDSecret     = "access_key_id"
	awsSecretAccessKeySecret = "secret_access_key"
	awsRegionSecret          = "region"
	awsRoleARNSecret         = "role_arn"

	// CoreWeave kubeconfig KMS secret name.
	coreweaveKubeconfigSecret = "kubeconfig"

	// maxCloudFieldLen bounds multi-line credential fields (GCP SA JSON, kubeconfig).
	maxCloudFieldLen = 16384
)

var (
	// cloudHTTP is the shared client for cloud infrastructure verify, OAuth, and
	// identity calls. A tight timeout ensures a slow upstream never wedges connect.
	cloudHTTP = &http.Client{Timeout: 15 * time.Second}

	digitaloceanScopes = []string{"read", "write"}
	gcpScopes          = []string{"openid", "email", "https://www.googleapis.com/auth/cloud-platform"}
	azureScopes        = []string{"openid", "profile", "offline_access", "https://management.azure.com/.default"}
	awsScopes          = []string{"sts:GetCallerIdentity", "sts:AssumeRoleWithWebIdentity"}
	vercelScopes       = []string{"user:read", "projects:write", "deployments:write"}
	netlifyScopes      = []string{"sites", "deploys"}

	// awsRoleARNRE validates cross-account IAM Role ARNs for OIDC AssumeRoleWithWebIdentity.
	awsRoleARNRE = regexp.MustCompile(`^arn:aws(-cn|-us-gov)?:iam::([0-9]{12}):role/([A-Za-z0-9_+=,.@/-]{1,512})$`)
	awsRegionRE  = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	awsKeyIDRE   = regexp.MustCompile(`^[A-Z0-9]{16,128}$`)
	azureSegRE   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

func init() {
	// 1. DigitalOcean — dual-path OAuth2 (with refresh) + scoped API token.
	register(&Provider{
		ID:           "digitalocean",
		Name:         "DigitalOcean",
		Description:  "Droplets, DOKS Kubernetes, volumes, and VPCs via OAuth2 or a scoped API token.",
		Category:     cloudCategory,
		Kind:         apiKeyKind,
		AdminOnly:    true,
		Scopes:       digitaloceanScopes,
		Secrets:      []string{accessSecret, cloudTokenSecret, refreshSecret},
		Configured:   func() bool { return true },
		RedirectPath: callbackPath("digitalocean"),
		Creds:        digitaloceanCreds,
		Authorize:    digitaloceanAuthorize,
		Exchange:     digitaloceanExchange,
		Refresh:      digitaloceanRefresh,
		Verify:       digitaloceanVerify,
		Fields: []Field{
			{Name: "token", Label: "API Token", Secret: true, Required: true, Help: "Create a personal access token in DigitalOcean → API → Tokens."},
		},
	})

	// 2. Google Cloud — dual-path OAuth2 (offline refresh) + Service Account JSON.
	register(&Provider{
		ID:           "gcp",
		Name:         "Google Cloud",
		Description:  "GCE, GKE, Cloud Storage, and IAM via OAuth2 or a Service Account JSON key.",
		Category:     cloudCategory,
		Kind:         apiKeyKind,
		AdminOnly:    true,
		Scopes:       gcpScopes,
		Secrets:      []string{accessSecret, refreshSecret, gcpServiceAccountSecret, gcpProjectIDSecret},
		Configured:   func() bool { return true },
		RedirectPath: callbackPath("gcp"),
		Creds:        gcpCreds,
		Authorize:    gcpAuthorize,
		Exchange:     gcpExchange,
		Refresh:      gcpRefresh,
		Revoke:       gcpRevoke,
		Verify:       gcpVerify,
		Fields: []Field{
			{Name: gcpServiceAccountSecret, Label: "Service Account JSON", Type: "text", Secret: true, Required: true, Help: "Paste the JSON key file downloaded from Google Cloud IAM → Service Accounts."},
		},
	})

	// 3. Microsoft Azure — dual-path OAuth2 (offline refresh) + Service Principal / ARM token.
	register(&Provider{
		ID:           "azure",
		Name:         "Microsoft Azure",
		Description:  "Azure VMs, AKS, storage, and subscriptions via OAuth2 or a Service Principal.",
		Category:     cloudCategory,
		Kind:         apiKeyKind,
		AdminOnly:    true,
		Scopes:       azureScopes,
		Secrets:      []string{accessSecret, refreshSecret, azureTenantIDSecret, azureClientIDSecret, azureClientSecretName, azureSubscriptionIDSecret},
		Configured:   func() bool { return true },
		RedirectPath: callbackPath("azure"),
		Creds:        azureCreds,
		Authorize:    azureAuthorize,
		Exchange:     azureExchange,
		Refresh:      azureRefresh,
		Verify:       azureVerify,
		Fields: []Field{
			{Name: azureTenantIDSecret, Label: "Tenant ID", Secret: false, Required: true, Help: "Microsoft Entra ID (Azure AD) Directory/Tenant ID."},
			{Name: azureClientIDSecret, Label: "Client ID", Secret: false, Required: true, Help: "Service Principal Application (Client) ID."},
			{Name: azureClientSecretName, Label: "Client Secret", Secret: true, Required: true, Help: "Service Principal client secret value (verified live via client_credentials)."},
			{Name: azureSubscriptionIDSecret, Label: "Subscription ID", Secret: false, Required: false, Help: "Optional default Azure Subscription ID."},
		},
	})

	// 4. AWS — zero-static-key OIDC Cross-Account Role ARN + SigV4-verified IAM Access Keys.
	register(&Provider{
		ID:          "aws",
		Name:        "Amazon Web Services",
		Description: "EC2, EKS, S3, and Bedrock via cross-account OIDC Role ARN or live-verified IAM access keys.",
		Category:    cloudCategory,
		Kind:        apiKeyKind,
		AdminOnly:   true,
		Scopes:      awsScopes,
		Secrets:     []string{awsAccessKeyIDSecret, awsSecretAccessKeySecret, awsRegionSecret, awsRoleARNSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify:      awsVerify,
		Fields: []Field{
			{Name: awsRoleARNSecret, Label: "OIDC Role ARN", Secret: false, Required: false, Help: "Recommended: cross-account IAM Role ARN (arn:aws:iam::<account>:role/<name>) trusting hanzo.id OIDC."},
			{Name: awsAccessKeyIDSecret, Label: "Access Key ID", Secret: false, Required: false, Help: "IAM Access Key ID (leave empty when using an OIDC Role ARN)."},
			{Name: awsSecretAccessKeySecret, Label: "Secret Access Key", Secret: true, Required: false, Help: "IAM Secret Access Key (verified live via sts:GetCallerIdentity before sealing)."},
			{Name: awsRegionSecret, Label: "Region", Secret: false, Required: false, Default: "us-east-1", Help: "Default AWS region (e.g. us-east-1)."},
		},
	})

	// 5. Hetzner Cloud — scoped API token verified live via GET /v1/locations.
	register(&Provider{
		ID:          "hetzner",
		Name:        "Hetzner Cloud",
		Description: "Dedicated cloud servers, volumes, networks, and load balancers via a scoped API token.",
		Category:    cloudCategory,
		Kind:        apiKeyKind,
		AdminOnly:   true,
		Secrets:     []string{cloudTokenSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify: keyVerify(keySpec{
			provider: "hetzner",
			origin:   constOrigin("HETZNER_API_BASE", "https://api.hetzner.cloud"),
			path:     "/v1/locations",
			place:    bearer,
			minLen:   8,
			secret:   cloudTokenSecret,
		}),
	})

	// 6. Vercel — dual-path OAuth2 integration + personal access token.
	register(&Provider{
		ID:           "vercel",
		Name:         "Vercel",
		Description:  "Deployments, domains, and serverless functions via OAuth2 integration or an API token.",
		Category:     cloudCategory,
		Kind:         apiKeyKind,
		AdminOnly:    true,
		Scopes:       vercelScopes,
		Secrets:      []string{accessSecret, cloudTokenSecret},
		Configured:   func() bool { return true },
		RedirectPath: callbackPath("vercel"),
		Creds:        vercelCreds,
		Authorize:    vercelAuthorize,
		Exchange:     vercelExchange,
		Verify:       vercelVerify,
		Fields: []Field{
			{Name: "token", Label: "Access Token", Secret: true, Required: true, Help: "Create a token in Vercel Settings → Tokens."},
		},
	})

	// 7. Netlify — dual-path OAuth2 (with refresh) + Personal Access Token.
	register(&Provider{
		ID:           "netlify",
		Name:         "Netlify",
		Description:  "Static sites, edge functions, and continuous deploys via OAuth2 or a Personal Access Token.",
		Category:     cloudCategory,
		Kind:         apiKeyKind,
		AdminOnly:    true,
		Scopes:       netlifyScopes,
		Secrets:      []string{accessSecret, cloudTokenSecret, refreshSecret},
		Configured:   func() bool { return true },
		RedirectPath: callbackPath("netlify"),
		Creds:        netlifyCreds,
		Authorize:    netlifyAuthorize,
		Exchange:     netlifyExchange,
		Refresh:      netlifyRefresh,
		Verify:       netlifyVerify,
		Fields: []Field{
			{Name: "token", Label: "Personal Access Token", Secret: true, Required: true, Help: "Create a token in Netlify User Settings → Applications → Personal access tokens."},
		},
	})

	// 8. Vultr — API key verified live via GET /v2/account.
	register(&Provider{
		ID:          "vultr",
		Name:        "Vultr",
		Description: "Cloud compute, bare metal, and GPU instances via a Vultr API key.",
		Category:    cloudCategory,
		Kind:        apiKeyKind,
		AdminOnly:   true,
		Secrets:     []string{cloudTokenSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify: keyVerify(keySpec{
			provider: "vultr",
			origin:   constOrigin("VULTR_API_BASE", "https://api.vultr.com"),
			path:     "/v2/account",
			place:    bearer,
			minLen:   8,
			secret:   cloudTokenSecret,
		}),
	})

	// 9. Linode / Akamai — Personal Access Token verified live via GET /v4/profile.
	register(&Provider{
		ID:          "linode",
		Name:        "Linode / Akamai",
		Description: "Akamai Connected Cloud compute, LKE Kubernetes, and object storage via a Personal Access Token.",
		Category:    cloudCategory,
		Kind:        apiKeyKind,
		AdminOnly:   true,
		Secrets:     []string{cloudTokenSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify: keyVerify(keySpec{
			provider: "linode",
			origin:   constOrigin("LINODE_API_BASE", "https://api.linode.com"),
			path:     "/v4/profile",
			place:    bearer,
			minLen:   8,
			secret:   cloudTokenSecret,
		}),
	})

	// 10. Fly.io — API token verified live via GraphQL viewer query.
	register(&Provider{
		ID:          "fly",
		Name:        "Fly.io",
		Description: "Global Machines, GPUs, and edge apps via a Fly.io API token.",
		Category:    cloudCategory,
		Kind:        apiKeyKind,
		AdminOnly:   true,
		Secrets:     []string{cloudTokenSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify:      flyVerify,
	})

	// 11. Render — API key verified live via GET /v1/owners.
	register(&Provider{
		ID:          "render",
		Name:        "Render",
		Description: "Web services, workers, and managed Postgres via a Render API key.",
		Category:    cloudCategory,
		Kind:        apiKeyKind,
		AdminOnly:   true,
		Secrets:     []string{cloudTokenSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify: keyVerify(keySpec{
			provider: "render",
			origin:   constOrigin("RENDER_API_BASE", "https://api.render.com"),
			path:     "/v1/owners?limit=1",
			place:    bearer,
			minLen:   8,
			secret:   cloudTokenSecret,
		}),
	})

	// 12. Railway — API token verified live via GraphQL me query.
	register(&Provider{
		ID:          "railway",
		Name:        "Railway",
		Description: "Services, environments, and databases via a Railway API token.",
		Category:    cloudCategory,
		Kind:        apiKeyKind,
		AdminOnly:   true,
		Secrets:     []string{cloudTokenSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify:      railwayVerify,
	})

	// 13. CoreWeave — API token (verified live) or validated kubeconfig.
	register(&Provider{
		ID:          "coreweave",
		Name:        "CoreWeave",
		Description: "Dedicated GPU cloud Kubernetes clusters via a CoreWeave API token or kubeconfig.",
		Category:    cloudCategory,
		Kind:        apiKeyKind,
		AdminOnly:   true,
		Secrets:     []string{cloudTokenSecret, coreweaveKubeconfigSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify:      coreweaveVerify,
		Fields: []Field{
			{Name: "token", Label: "API Token", Secret: true, Required: false, Help: "CoreWeave bearer API token (verified live before sealing)."},
			{Name: coreweaveKubeconfigSecret, Label: "Kubeconfig", Type: "text", Secret: true, Required: false, Help: "CoreWeave Kubernetes kubeconfig YAML (must target *.coreweave.com)."},
		},
	})
}

// ── Shared helpers ───────────────────────────────────────────────────────────

func cloudOrigin(envKey, def string) string {
	if v := envBase(envKey); v != "" {
		return v
	}
	return def
}

func cloudFirstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(env.Or(k, "")); v != "" {
			return v
		}
	}
	return ""
}

func cloudInputToken(in VerifyInput, fieldNames ...string) string {
	if tok := strings.TrimSpace(in.Token); tok != "" {
		return tok
	}
	for _, name := range fieldNames {
		if v := strings.TrimSpace(in.Fields[name]); v != "" {
			return v
		}
	}
	return ""
}

func cloudRefreshCreds(ctx context.Context, id string, fallback func() OAuthConfig) OAuthConfig {
	c := fallback()
	if org, ok := cloud.Tenant(ctx); ok && mounted != nil {
		if own, hit := orgApp(mounted.State.kms, org, id); hit && own.ClientID != "" {
			return own
		}
	}
	return c
}

type cloudOAuthTokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	TeamID       string `json:"team_id"`
	UserID       string `json:"user_id"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

// cloudPostFormToken performs a bounded, fail-closed, token-free OAuth2 token
// POST (authorization_code, refresh_token, or client_credentials). No secret,
// code, or raw response body ever appears in returned errors.
func cloudPostFormToken(ctx context.Context, provider, endpoint string, form url.Values) (*cloudOAuthTokenResp, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%s oauth: build request", provider)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := cloudHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s oauth token request failed", provider)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return nil, fmt.Errorf("%s oauth token: read failed", provider)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var er struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &er) == nil && er.Error != "" {
			return nil, fmt.Errorf("%s oauth token http %d: %s", provider, resp.StatusCode, truncate(sanitizeMeta(er.Error), 64))
		}
		return nil, fmt.Errorf("%s oauth token http %d", provider, resp.StatusCode)
	}
	var out cloudOAuthTokenResp
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("%s oauth token: malformed response", provider)
	}
	if out.Error != "" {
		return nil, fmt.Errorf("%s oauth token refused: %s", provider, truncate(sanitizeMeta(out.Error), 64))
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return nil, fmt.Errorf("%s oauth token: missing access_token", provider)
	}
	return &out, nil
}

// cloudBearerGetJSON issues a GET with Authorization: Bearer <token>, checks
// HTTP 2xx, and decodes JSON into out. Errors never include the token.
func cloudBearerGetJSON(ctx context.Context, provider, endpoint, token string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("%s verify: build request", provider)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := cloudHTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s verify request failed", provider)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("%s verify: read failed", provider)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, fmt.Errorf("%s rejected the credential (%d)", provider, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("%s verify failed (%d)", provider, resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s verify: malformed response", provider)
		}
	}
	return resp.StatusCode, nil
}

// ── 1. DigitalOcean ──────────────────────────────────────────────────────────

const (
	doOAuthClientIDEnv     = "DIGITALOCEAN_OAUTH_CLIENT_ID"
	doOAuthClientSecretEnv = "DIGITALOCEAN_OAUTH_CLIENT_SECRET"
)

func doOAuthBase() string { return cloudOrigin("DIGITALOCEAN_OAUTH_BASE", "https://cloud.digitalocean.com/v1/oauth") }
func doAPIBase() string   { return cloudOrigin("DIGITALOCEAN_API_BASE", "https://api.digitalocean.com") }

func digitaloceanCreds() OAuthConfig {
	return OAuthConfig{
		ClientID:     env.Or(doOAuthClientIDEnv, ""),
		ClientSecret: env.Or(doOAuthClientSecretEnv, ""),
	}
}

func digitaloceanAuthorize(creds OAuthConfig, redirectURI, state string) (string, error) {
	q := url.Values{
		"client_id":     {creds.ClientID},
		"redirect_uri":  {redirectURI},
		"response_type": {"code"},
		"scope":         {strings.Join(digitaloceanScopes, " ")},
		"state":         {state},
	}
	return doOAuthBase() + "/authorize?" + q.Encode(), nil
}

type doAccountResp struct {
	Account struct {
		UUID   string `json:"uuid"`
		Email  string `json:"email"`
		Status string `json:"status"`
	} `json:"account"`
}

func doFetchAccount(ctx context.Context, token string) (uuid, email, status string, err error) {
	var r doAccountResp
	if _, err := cloudBearerGetJSON(ctx, "digitalocean", doAPIBase()+"/v2/account", token, &r); err != nil {
		return "", "", "", err
	}
	return strings.TrimSpace(r.Account.UUID), strings.TrimSpace(r.Account.Email), strings.ToLower(strings.TrimSpace(r.Account.Status)), nil
}

func digitaloceanExchange(ctx context.Context, creds OAuthConfig, redirectURI, code string) (*ExchangeResult, error) {
	if strings.TrimSpace(creds.ClientSecret) == "" {
		return nil, fmt.Errorf("digitalocean oauth is not fully configured: %s is not set", doOAuthClientSecretEnv)
	}
	tok, err := cloudPostFormToken(ctx, "digitalocean", doOAuthBase()+"/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
		"redirect_uri":  {redirectURI},
		"code":          {code},
	})
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(tok.AccessToken)
	tokens := map[string]string{
		accessSecret:     access,
		cloudTokenSecret: access,
	}
	if rt := strings.TrimSpace(tok.RefreshToken); rt != "" {
		tokens[refreshSecret] = rt
	}
	// Best-effort account identity via GET /v2/account.
	extID, email, _, _ := doFetchAccount(ctx, access)
	scopes := digitaloceanScopes
	if granted := strings.Fields(strings.TrimSpace(tok.Scope)); len(granted) > 0 {
		scopes = granted
	}
	var expiresAt int64
	if tok.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   extID,
		AccountLabel: email,
		Scopes:       scopes,
		ExpiresAt:    expiresAt,
	}, nil
}

func digitaloceanRefresh(ctx context.Context, refresh string) (*ExchangeResult, error) {
	creds := cloudRefreshCreds(ctx, "digitalocean", digitaloceanCreds)
	if creds.ClientID == "" || creds.ClientSecret == "" {
		return nil, fmt.Errorf("digitalocean oauth client is not configured")
	}
	tok, err := cloudPostFormToken(ctx, "digitalocean", doOAuthBase()+"/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
	})
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(tok.AccessToken)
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
			accessSecret:     access,
			cloudTokenSecret: access,
			refreshSecret:    nextRefresh,
		},
		Scopes:    strings.Fields(strings.TrimSpace(tok.Scope)),
		ExpiresAt: expiresAt,
	}, nil
}

func digitaloceanVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	token := cloudInputToken(in, "token", cloudTokenSecret)
	if token == "" {
		return nil, fmt.Errorf("digitalocean: empty token")
	}
	uuid, email, status, err := doFetchAccount(ctx, token)
	if err != nil {
		return nil, err
	}
	if status != "" && status != "active" {
		return nil, fmt.Errorf("digitalocean account is not active (status %q)", status)
	}
	extID := firstNonEmpty(strings.TrimSpace(in.AccountID), uuid, email)
	if extID == "" {
		return nil, fmt.Errorf("digitalocean verify: account response missing uuid")
	}
	return &ExchangeResult{
		Tokens: map[string]string{
			accessSecret:     token,
			cloudTokenSecret: token,
		},
		ExternalID:   extID,
		AccountLabel: email,
		Scopes:       digitaloceanScopes,
	}, nil
}

// ── 2. Google Cloud (GCP) ────────────────────────────────────────────────────

const (
	gcpOAuthClientIDEnv     = "GCP_OAUTH_CLIENT_ID"
	gcpOAuthClientSecretEnv = "GCP_OAUTH_CLIENT_SECRET"
)

func gcpAuthURL() string     { return cloudOrigin("GCP_OAUTH_AUTH_URL", "https://accounts.google.com/o/oauth2/v2/auth") }
func gcpTokenURL() string    { return cloudOrigin("GCP_OAUTH_TOKEN_URL", "https://oauth2.googleapis.com/token") }
func gcpRevokeURL() string   { return cloudOrigin("GCP_OAUTH_REVOKE_URL", "https://oauth2.googleapis.com/revoke") }
func gcpUserinfoURL() string { return cloudOrigin("GCP_USERINFO_URL", "https://www.googleapis.com/oauth2/v2/userinfo") }

func gcpCreds() OAuthConfig {
	return OAuthConfig{
		ClientID:     cloudFirstEnv(gcpOAuthClientIDEnv, googleClientIDEnv),
		ClientSecret: cloudFirstEnv(gcpOAuthClientSecretEnv, googleClientSecretEnv),
	}
}

func gcpAuthorize(creds OAuthConfig, redirectURI, state string) (string, error) {
	q := url.Values{
		"client_id":              {creds.ClientID},
		"redirect_uri":           {redirectURI},
		"response_type":          {"code"},
		"scope":                  {strings.Join(gcpScopes, " ")},
		"state":                  {state},
		"access_type":            {"offline"},
		"include_granted_scopes": {"true"},
		"prompt":                 {"consent"},
	}
	return gcpAuthURL() + "?" + q.Encode(), nil
}

func gcpFetchUserinfo(ctx context.Context, token string) (id, email string, err error) {
	var u struct {
		ID    string `json:"id"`
		Sub   string `json:"sub"`
		Email string `json:"email"`
	}
	if _, err := cloudBearerGetJSON(ctx, "gcp", gcpUserinfoURL(), token, &u); err != nil {
		return "", "", err
	}
	return firstNonEmpty(strings.TrimSpace(u.ID), strings.TrimSpace(u.Sub)), strings.TrimSpace(u.Email), nil
}

func gcpExchange(ctx context.Context, creds OAuthConfig, redirectURI, code string) (*ExchangeResult, error) {
	if strings.TrimSpace(creds.ClientSecret) == "" {
		return nil, fmt.Errorf("gcp oauth is not fully configured: %s is not set", gcpOAuthClientSecretEnv)
	}
	tok, err := cloudPostFormToken(ctx, "gcp", gcpTokenURL(), url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
		"redirect_uri":  {redirectURI},
		"code":          {code},
	})
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(tok.AccessToken)
	tokens := map[string]string{accessSecret: access}
	if rt := strings.TrimSpace(tok.RefreshToken); rt != "" {
		tokens[refreshSecret] = rt
	}
	extID, email, _ := gcpFetchUserinfo(ctx, access)
	scopes := gcpScopes
	if granted := strings.Fields(strings.TrimSpace(tok.Scope)); len(granted) > 0 {
		scopes = granted
	}
	var expiresAt int64
	if tok.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   extID,
		AccountLabel: email,
		Scopes:       scopes,
		ExpiresAt:    expiresAt,
	}, nil
}

func gcpRefresh(ctx context.Context, refresh string) (*ExchangeResult, error) {
	creds := cloudRefreshCreds(ctx, "gcp", gcpCreds)
	if creds.ClientID == "" || creds.ClientSecret == "" {
		return nil, fmt.Errorf("gcp oauth client is not configured")
	}
	tok, err := cloudPostFormToken(ctx, "gcp", gcpTokenURL(), url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
	})
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(tok.AccessToken)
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
			accessSecret:  access,
			refreshSecret: nextRefresh,
		},
		Scopes:    strings.Fields(strings.TrimSpace(tok.Scope)),
		ExpiresAt: expiresAt,
	}, nil
}

func gcpRevoke(ctx context.Context, _ OAuthConfig, token string) error {
	if strings.TrimSpace(token) == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gcpRevokeURL(),
		strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := cloudHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("gcp revoke request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return nil
}

type gcpServiceAccount struct {
	Type        string `json:"type"`
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
}

func gcpVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	raw := cloudInputToken(in, gcpServiceAccountSecret, "token")
	if raw == "" {
		return nil, fmt.Errorf("gcp: empty credential")
	}
	if len(raw) > maxCloudFieldLen {
		return nil, fmt.Errorf("gcp: credential too large")
	}
	// Path A: Service Account JSON key.
	if strings.HasPrefix(raw, "{") {
		var sa gcpServiceAccount
		if err := json.Unmarshal([]byte(raw), &sa); err != nil {
			return nil, fmt.Errorf("gcp service account: malformed json")
		}
		if strings.TrimSpace(sa.Type) != "service_account" {
			return nil, fmt.Errorf("gcp service account: type must be service_account")
		}
		projectID := strings.TrimSpace(sa.ProjectID)
		if projectID == "" {
			return nil, fmt.Errorf("gcp service account: missing project_id")
		}
		email := strings.TrimSpace(sa.ClientEmail)
		if email == "" || !strings.Contains(email, "@") {
			return nil, fmt.Errorf("gcp service account: invalid client_email")
		}
		if err := validatePEMPrivateKey(sa.PrivateKey); err != nil {
			return nil, fmt.Errorf("gcp service account: %v", err)
		}
		extID := firstNonEmpty(strings.TrimSpace(in.AccountID), projectID)
		return &ExchangeResult{
			Tokens: map[string]string{
				gcpServiceAccountSecret: raw,
				gcpProjectIDSecret:      projectID,
			},
			ExternalID:   extID,
			AccountLabel: email,
			Scopes:       gcpScopes,
		}, nil
	}
	// Path B: OAuth2 access token (also used by POST /v1/provider/gcp/verify).
	id, email, err := gcpFetchUserinfo(ctx, raw)
	if err != nil {
		return nil, err
	}
	return &ExchangeResult{
		Tokens:       map[string]string{accessSecret: raw},
		ExternalID:   firstNonEmpty(strings.TrimSpace(in.AccountID), id, email),
		AccountLabel: email,
		Scopes:       gcpScopes,
	}, nil
}

// validatePEMPrivateKey parses a PEM-encoded PKCS#8 or PKCS#1 RSA private key
// without echoing any key material on failure.
func validatePEMPrivateKey(raw string) error {
	block, _ := pem.Decode([]byte(strings.TrimSpace(raw)))
	if block == nil || !strings.Contains(block.Type, "PRIVATE KEY") {
		return fmt.Errorf("invalid private_key pem block")
	}
	if _, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		return nil
	}
	if _, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return nil
	}
	return fmt.Errorf("unparseable private_key")
}

// ── 3. Microsoft Azure ───────────────────────────────────────────────────────

const (
	azureOAuthClientIDEnv     = "AZURE_OAUTH_CLIENT_ID"
	azureOAuthClientSecretEnv = "AZURE_OAUTH_CLIENT_SECRET"
	microsoftOAuthClientIDEnv = "MICROSOFT_CLIENT_ID"
	microsoftOAuthSecretEnv   = "MICROSOFT_CLIENT_SECRET"
)

func azureAuthURL() string {
	return cloudOrigin("AZURE_OAUTH_AUTH_URL", "https://login.microsoftonline.com/common/oauth2/v2.0/authorize")
}
func azureTokenURL() string {
	return cloudOrigin("AZURE_OAUTH_TOKEN_URL", "https://login.microsoftonline.com/common/oauth2/v2.0/token")
}
func azureLoginBase() string { return cloudOrigin("AZURE_LOGIN_BASE", "https://login.microsoftonline.com") }
func azureARMBase() string   { return cloudOrigin("AZURE_ARM_BASE", "https://management.azure.com") }

func azureCreds() OAuthConfig {
	return OAuthConfig{
		ClientID:     cloudFirstEnv(azureOAuthClientIDEnv, microsoftOAuthClientIDEnv),
		ClientSecret: cloudFirstEnv(azureOAuthClientSecretEnv, microsoftOAuthSecretEnv),
	}
}

func azureAuthorize(creds OAuthConfig, redirectURI, state string) (string, error) {
	q := url.Values{
		"client_id":     {creds.ClientID},
		"response_type": {"code"},
		"redirect_uri":  {redirectURI},
		"scope":         {strings.Join(azureScopes, " ")},
		"state":         {state},
		"response_mode": {"query"},
	}
	return azureAuthURL() + "?" + q.Encode(), nil
}

type azureSubscriptionsResp struct {
	Value []struct {
		SubscriptionID string `json:"subscriptionId"`
		DisplayName    string `json:"displayName"`
	} `json:"value"`
}

func azureDiscoverSubscription(ctx context.Context, token string) (subID, name string, err error) {
	var r azureSubscriptionsResp
	if _, err := cloudBearerGetJSON(ctx, "azure", azureARMBase()+"/subscriptions?api-version=2022-12-01", token, &r); err != nil {
		return "", "", err
	}
	if len(r.Value) == 0 {
		return "", "", nil
	}
	return strings.TrimSpace(r.Value[0].SubscriptionID), strings.TrimSpace(r.Value[0].DisplayName), nil
}

func azureExchange(ctx context.Context, creds OAuthConfig, redirectURI, code string) (*ExchangeResult, error) {
	if strings.TrimSpace(creds.ClientSecret) == "" {
		return nil, fmt.Errorf("azure oauth is not fully configured: %s is not set", azureOAuthClientSecretEnv)
	}
	tok, err := cloudPostFormToken(ctx, "azure", azureTokenURL(), url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
		"redirect_uri":  {redirectURI},
		"code":          {code},
		"scope":         {strings.Join(azureScopes, " ")},
	})
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(tok.AccessToken)
	tokens := map[string]string{accessSecret: access}
	if rt := strings.TrimSpace(tok.RefreshToken); rt != "" {
		tokens[refreshSecret] = rt
	}
	extID, label := microsoftAccount(tok.IDToken)
	if subID, subName, err := azureDiscoverSubscription(ctx, access); err == nil && subID != "" {
		tokens[azureSubscriptionIDSecret] = subID
		if extID == "" {
			extID = subID
		}
		if label == "" {
			label = subName
		}
	}
	scopes := azureScopes
	if granted := strings.Fields(strings.TrimSpace(tok.Scope)); len(granted) > 0 {
		scopes = granted
	}
	var expiresAt int64
	if tok.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   extID,
		AccountLabel: label,
		Scopes:       scopes,
		ExpiresAt:    expiresAt,
	}, nil
}

func azureRefresh(ctx context.Context, refresh string) (*ExchangeResult, error) {
	creds := cloudRefreshCreds(ctx, "azure", azureCreds)
	if creds.ClientID == "" || creds.ClientSecret == "" {
		return nil, fmt.Errorf("azure oauth client is not configured")
	}
	tok, err := cloudPostFormToken(ctx, "azure", azureTokenURL(), url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
		"scope":         {strings.Join(azureScopes, " ")},
	})
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(tok.AccessToken)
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
			accessSecret:  access,
			refreshSecret: nextRefresh,
		},
		Scopes:    strings.Fields(strings.TrimSpace(tok.Scope)),
		ExpiresAt: expiresAt,
	}, nil
}

func azureVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	tenantID := strings.TrimSpace(in.Fields[azureTenantIDSecret])
	clientID := strings.TrimSpace(in.Fields[azureClientIDSecret])
	clientSecret := strings.TrimSpace(in.Fields[azureClientSecretName])
	subID := firstNonEmpty(strings.TrimSpace(in.Fields[azureSubscriptionIDSecret]), strings.TrimSpace(in.AccountID))

	// Allow Service Principal JSON passed via Token as well.
	if tenantID == "" && clientID == "" && clientSecret == "" && strings.HasPrefix(strings.TrimSpace(in.Token), "{") {
		var sp struct {
			TenantID       string `json:"tenant_id"`
			ClientID       string `json:"client_id"`
			ClientSecret   string `json:"client_secret"`
			SubscriptionID string `json:"subscription_id"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(in.Token)), &sp); err != nil {
			return nil, fmt.Errorf("azure service principal: malformed json")
		}
		tenantID = strings.TrimSpace(sp.TenantID)
		clientID = strings.TrimSpace(sp.ClientID)
		clientSecret = strings.TrimSpace(sp.ClientSecret)
		if subID == "" {
			subID = strings.TrimSpace(sp.SubscriptionID)
		}
	}

	// Path A: Service Principal verified live via OAuth2 client_credentials.
	if tenantID != "" || clientID != "" || clientSecret != "" {
		if tenantID == "" || clientID == "" || clientSecret == "" {
			return nil, fmt.Errorf("azure service principal requires tenant_id, client_id, and client_secret")
		}
		if !azureSegRE.MatchString(tenantID) || tenantID == "." || tenantID == ".." {
			return nil, fmt.Errorf("azure service principal: invalid tenant_id")
		}
		endpoint := azureLoginBase() + "/" + url.PathEscape(tenantID) + "/oauth2/v2.0/token"
		tok, err := cloudPostFormToken(ctx, "azure", endpoint, url.Values{
			"grant_type":    {"client_credentials"},
			"client_id":     {clientID},
			"client_secret": {clientSecret},
			"scope":         {"https://management.azure.com/.default"},
		})
		if err != nil {
			return nil, err
		}
		access := strings.TrimSpace(tok.AccessToken)
		tokens := map[string]string{
			accessSecret:          access,
			azureTenantIDSecret:   tenantID,
			azureClientIDSecret:   clientID,
			azureClientSecretName: clientSecret,
		}
		label := clientID + "@" + tenantID
		if discSub, discName, err := azureDiscoverSubscription(ctx, access); err == nil && discSub != "" {
			if subID == "" {
				subID = discSub
			}
			if discName != "" {
				label = discName
			}
		}
		if subID != "" {
			tokens[azureSubscriptionIDSecret] = subID
		}
		var expiresAt int64
		if tok.ExpiresIn > 0 {
			expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
		}
		return &ExchangeResult{
			Tokens:       tokens,
			ExternalID:   firstNonEmpty(subID, tenantID),
			AccountLabel: label,
			Scopes:       azureScopes,
			ExpiresAt:    expiresAt,
		}, nil
	}

	// Path B: Raw ARM bearer token verified live against /subscriptions.
	token := strings.TrimSpace(in.Token)
	if token == "" {
		return nil, fmt.Errorf("azure: empty credential")
	}
	discSub, discName, err := azureDiscoverSubscription(ctx, token)
	if err != nil {
		return nil, err
	}
	if subID == "" {
		subID = discSub
	}
	tokens := map[string]string{accessSecret: token}
	if subID != "" {
		tokens[azureSubscriptionIDSecret] = subID
	}
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   subID,
		AccountLabel: discName,
		Scopes:       azureScopes,
	}, nil
}

// ── 4. Amazon Web Services (AWS) ─────────────────────────────────────────────

func awsVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	roleARN := strings.TrimSpace(in.Fields[awsRoleARNSecret])
	accessKeyID := strings.TrimSpace(in.Fields[awsAccessKeyIDSecret])
	secretAccessKey := strings.TrimSpace(in.Fields[awsSecretAccessKeySecret])
	region := strings.TrimSpace(in.Fields[awsRegionSecret])

	// Single-token CLI intake supports either a Role ARN ("arn:aws:iam::...") or
	// "ACCESS_KEY_ID:SECRET_ACCESS_KEY".
	if raw := strings.TrimSpace(in.Token); raw != "" {
		switch {
		case strings.HasPrefix(raw, "arn:aws"):
			if roleARN == "" {
				roleARN = raw
			}
		case strings.Contains(raw, ":"):
			ak, sk, _ := strings.Cut(raw, ":")
			if accessKeyID == "" {
				accessKeyID = strings.TrimSpace(ak)
			}
			if secretAccessKey == "" {
				secretAccessKey = strings.TrimSpace(sk)
			}
		default:
			return nil, fmt.Errorf("aws credential must be an OIDC role_arn or access_key_id:secret_access_key")
		}
	}

	if region == "" {
		region = "us-east-1"
	}
	if !awsRegionRE.MatchString(region) {
		return nil, fmt.Errorf("aws: invalid region")
	}

	if roleARN == "" && accessKeyID == "" && secretAccessKey == "" {
		return nil, fmt.Errorf("aws requires either role_arn or access_key_id and secret_access_key")
	}

	var roleAccount string
	if roleARN != "" {
		m := awsRoleARNRE.FindStringSubmatch(roleARN)
		if len(m) < 4 || strings.Contains(m[3], "..") || strings.HasSuffix(m[3], "/") {
			return nil, fmt.Errorf("aws: invalid role_arn (expected arn:aws:iam::<12-digit-account>:role/<name>)")
		}
		roleAccount = m[2]
	}

	tokens := map[string]string{awsRegionSecret: region}
	if roleARN != "" {
		tokens[awsRoleARNSecret] = roleARN
	}

	// Zero-static-key OIDC Cross-Account Role ARN only.
	if accessKeyID == "" && secretAccessKey == "" {
		return &ExchangeResult{
			Tokens:       tokens,
			ExternalID:   firstNonEmpty(strings.TrimSpace(in.AccountID), roleAccount),
			AccountLabel: roleARN,
			Scopes:       awsScopes,
		}, nil
	}

	// IAM Access Key path: both halves are required and verified live via AWS
	// SigV4 sts:GetCallerIdentity BEFORE sealing anything into KMS.
	if accessKeyID == "" || secretAccessKey == "" {
		return nil, fmt.Errorf("aws iam credentials require both access_key_id and secret_access_key")
	}
	if !awsKeyIDRE.MatchString(accessKeyID) || len(secretAccessKey) < 16 {
		return nil, fmt.Errorf("aws: invalid iam access key format")
	}
	account, callerARN, err := awsGetCallerIdentity(ctx, accessKeyID, secretAccessKey, region)
	if err != nil {
		return nil, err
	}
	tokens[awsAccessKeyIDSecret] = accessKeyID
	tokens[awsSecretAccessKeySecret] = secretAccessKey
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   firstNonEmpty(strings.TrimSpace(in.AccountID), account, roleAccount),
		AccountLabel: firstNonEmpty(callerARN, roleARN),
		Scopes:       awsScopes,
	}, nil
}

// awsGetCallerIdentity calls AWS STS GetCallerIdentity signed with AWS SigV4
// (AWS4-HMAC-SHA256). Fails closed on any transport error or non-2xx; never
// echoes access_key_id or secret_access_key.
func awsGetCallerIdentity(ctx context.Context, accessKeyID, secretAccessKey, region string) (account, arn string, err error) {
	endpoint, signRegion := awsSTSEndpoint(region)
	const payload = "Action=GetCallerIdentity&Version=2011-06-15"
	const contentType = "application/x-www-form-urlencoded; charset=utf-8"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(payload))
	if err != nil {
		return "", "", fmt.Errorf("aws sts: build request")
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	signAWSV4(req, accessKeyID, secretAccessKey, signRegion, "sts", []byte(payload), time.Now().UTC())

	resp, err := cloudHTTP.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("aws sts verify request failed")
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return "", "", fmt.Errorf("aws sts: read failed")
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", "", fmt.Errorf("aws rejected the credentials (%d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", "", fmt.Errorf("aws sts verify failed (%d)", resp.StatusCode)
	}
	account, arn = parseAWSCallerIdentity(body)
	if account == "" && arn == "" {
		return "", "", fmt.Errorf("aws sts verify: malformed response")
	}
	return account, arn, nil
}

func awsSTSEndpoint(region string) (endpoint, signRegion string) {
	if override := envBase("AWS_STS_ENDPOINT"); override != "" {
		return override + "/", region
	}
	switch {
	case strings.HasPrefix(region, "us-gov-"):
		return "https://sts." + region + ".amazonaws.com/", region
	case strings.HasPrefix(region, "cn-"):
		return "https://sts." + region + ".amazonaws.com.cn/", region
	default:
		// Global STS endpoint signs against us-east-1 regardless of default compute region.
		return "https://sts.amazonaws.com/", "us-east-1"
	}
}

// signAWSV4 attaches AWS Signature Version 4 headers (X-Amz-Date,
// X-Amz-Content-Sha256, Authorization) to req.
func signAWSV4(req *http.Request, accessKeyID, secretAccessKey, region, service string, payload []byte, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := amzDate[:8]
	payloadSum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(payloadSum[:])

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := req.URL.Query().Encode()
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	contentType := req.Header.Get("Content-Type")

	canonicalHeaders := "content-type:" + strings.TrimSpace(contentType) + "\n" +
		"host:" + strings.TrimSpace(host) + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"
	signedHeaders := "content-type;host;x-amz-content-sha256;x-amz-date"

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")
	canonicalHash := sha256.Sum256([]byte(canonicalReq))

	credentialScope := dateStamp + "/" + region + "/" + service + "/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		hex.EncodeToString(canonicalHash[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKeyID, credentialScope, signedHeaders, signature,
	))
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func parseAWSCallerIdentity(body []byte) (account, arn string) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", ""
	}
	if trimmed[0] == '{' {
		var jr struct {
			Response struct {
				Result struct {
					Account string `json:"Account"`
					Arn     string `json:"Arn"`
				} `json:"GetCallerIdentityResult"`
			} `json:"GetCallerIdentityResponse"`
		}
		if json.Unmarshal(trimmed, &jr) == nil {
			return strings.TrimSpace(jr.Response.Result.Account), strings.TrimSpace(jr.Response.Result.Arn)
		}
		return "", ""
	}
	var xr struct {
		Result struct {
			Account string `xml:"Account"`
			Arn     string `xml:"Arn"`
		} `xml:"GetCallerIdentityResult"`
	}
	if xml.Unmarshal(trimmed, &xr) == nil {
		return strings.TrimSpace(xr.Result.Account), strings.TrimSpace(xr.Result.Arn)
	}
	return "", ""
}

// ── 6. Vercel ────────────────────────────────────────────────────────────────

const (
	vercelOAuthClientIDEnv     = "VERCEL_OAUTH_CLIENT_ID"
	vercelOAuthClientSecretEnv = "VERCEL_OAUTH_CLIENT_SECRET"
	vercelIntegrationSlugEnv   = "VERCEL_INTEGRATION_SLUG"
)

func vercelAPIBase() string { return cloudOrigin("VERCEL_API_BASE", "https://api.vercel.com") }

func vercelCreds() OAuthConfig {
	return OAuthConfig{
		ClientID:     env.Or(vercelOAuthClientIDEnv, ""),
		ClientSecret: env.Or(vercelOAuthClientSecretEnv, ""),
		Extra:        map[string]string{"slug": env.Or(vercelIntegrationSlugEnv, "")},
	}
}

func vercelAuthorize(creds OAuthConfig, redirectURI, state string) (string, error) {
	base := envBase("VERCEL_OAUTH_AUTH_URL")
	if base == "" {
		if slug := strings.TrimSpace(creds.Extra["slug"]); slug != "" {
			base = "https://vercel.com/integrations/" + url.PathEscape(slug) + "/new"
		} else {
			base = "https://vercel.com/oauth/authorize"
		}
	}
	q := url.Values{
		"client_id":     {creds.ClientID},
		"redirect_uri":  {redirectURI},
		"response_type": {"code"},
		"state":         {state},
	}
	return base + "?" + q.Encode(), nil
}

func vercelFetchUser(ctx context.Context, token string) (id, label string, err error) {
	var r struct {
		User struct {
			ID       string `json:"id"`
			UID      string `json:"uid"`
			Email    string `json:"email"`
			Username string `json:"username"`
		} `json:"user"`
	}
	if _, err := cloudBearerGetJSON(ctx, "vercel", vercelAPIBase()+"/v2/user", token, &r); err != nil {
		return "", "", err
	}
	return firstNonEmpty(strings.TrimSpace(r.User.ID), strings.TrimSpace(r.User.UID)),
		firstNonEmpty(strings.TrimSpace(r.User.Email), strings.TrimSpace(r.User.Username)), nil
}

func vercelExchange(ctx context.Context, creds OAuthConfig, redirectURI, code string) (*ExchangeResult, error) {
	if strings.TrimSpace(creds.ClientSecret) == "" {
		return nil, fmt.Errorf("vercel oauth is not fully configured: %s is not set", vercelOAuthClientSecretEnv)
	}
	tokenURL := cloudOrigin("VERCEL_OAUTH_TOKEN_URL", "https://api.vercel.com/v2/oauth/access_token")
	tok, err := cloudPostFormToken(ctx, "vercel", tokenURL, url.Values{
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
		"code":          {code},
		"redirect_uri":  {redirectURI},
	})
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(tok.AccessToken)
	uid, label, _ := vercelFetchUser(ctx, access)
	extID := firstNonEmpty(strings.TrimSpace(tok.TeamID), strings.TrimSpace(tok.UserID), uid)
	return &ExchangeResult{
		Tokens: map[string]string{
			accessSecret:     access,
			cloudTokenSecret: access,
		},
		ExternalID:   extID,
		AccountLabel: label,
		Scopes:       vercelScopes,
	}, nil
}

func vercelVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	token := cloudInputToken(in, "token", cloudTokenSecret)
	if token == "" {
		return nil, fmt.Errorf("vercel: empty token")
	}
	uid, label, err := vercelFetchUser(ctx, token)
	if err != nil {
		return nil, err
	}
	return &ExchangeResult{
		Tokens: map[string]string{
			accessSecret:     token,
			cloudTokenSecret: token,
		},
		ExternalID:   firstNonEmpty(strings.TrimSpace(in.AccountID), uid, label),
		AccountLabel: label,
		Scopes:       vercelScopes,
	}, nil
}

// ── 7. Netlify ───────────────────────────────────────────────────────────────

const (
	netlifyOAuthClientIDEnv     = "NETLIFY_OAUTH_CLIENT_ID"
	netlifyOAuthClientSecretEnv = "NETLIFY_OAUTH_CLIENT_SECRET"
)

func netlifyAuthURL() string  { return cloudOrigin("NETLIFY_OAUTH_AUTH_URL", "https://app.netlify.com/authorize") }
func netlifyTokenURL() string { return cloudOrigin("NETLIFY_OAUTH_TOKEN_URL", "https://api.netlify.com/oauth/token") }
func netlifyAPIBase() string  { return cloudOrigin("NETLIFY_API_BASE", "https://api.netlify.com") }

func netlifyCreds() OAuthConfig {
	return OAuthConfig{
		ClientID:     env.Or(netlifyOAuthClientIDEnv, ""),
		ClientSecret: env.Or(netlifyOAuthClientSecretEnv, ""),
	}
}

func netlifyAuthorize(creds OAuthConfig, redirectURI, state string) (string, error) {
	q := url.Values{
		"client_id":     {creds.ClientID},
		"response_type": {"code"},
		"redirect_uri":  {redirectURI},
		"state":         {state},
	}
	return netlifyAuthURL() + "?" + q.Encode(), nil
}

func netlifyFetchUser(ctx context.Context, token string) (id, label string, err error) {
	var u struct {
		ID       string `json:"id"`
		Email    string `json:"email"`
		FullName string `json:"full_name"`
		Slug     string `json:"slug"`
	}
	if _, err := cloudBearerGetJSON(ctx, "netlify", netlifyAPIBase()+"/api/v1/user", token, &u); err != nil {
		return "", "", err
	}
	return strings.TrimSpace(u.ID), firstNonEmpty(strings.TrimSpace(u.Email), strings.TrimSpace(u.FullName), strings.TrimSpace(u.Slug)), nil
}

func netlifyExchange(ctx context.Context, creds OAuthConfig, redirectURI, code string) (*ExchangeResult, error) {
	if strings.TrimSpace(creds.ClientSecret) == "" {
		return nil, fmt.Errorf("netlify oauth is not fully configured: %s is not set", netlifyOAuthClientSecretEnv)
	}
	tok, err := cloudPostFormToken(ctx, "netlify", netlifyTokenURL(), url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
		"redirect_uri":  {redirectURI},
		"code":          {code},
	})
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(tok.AccessToken)
	tokens := map[string]string{
		accessSecret:     access,
		cloudTokenSecret: access,
	}
	if rt := strings.TrimSpace(tok.RefreshToken); rt != "" {
		tokens[refreshSecret] = rt
	}
	uid, label, _ := netlifyFetchUser(ctx, access)
	var expiresAt int64
	if tok.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   uid,
		AccountLabel: label,
		Scopes:       netlifyScopes,
		ExpiresAt:    expiresAt,
	}, nil
}

func netlifyRefresh(ctx context.Context, refresh string) (*ExchangeResult, error) {
	creds := cloudRefreshCreds(ctx, "netlify", netlifyCreds)
	if creds.ClientID == "" || creds.ClientSecret == "" {
		return nil, fmt.Errorf("netlify oauth client is not configured")
	}
	tok, err := cloudPostFormToken(ctx, "netlify", netlifyTokenURL(), url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
	})
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(tok.AccessToken)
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
			accessSecret:     access,
			cloudTokenSecret: access,
			refreshSecret:    nextRefresh,
		},
		Scopes:    netlifyScopes,
		ExpiresAt: expiresAt,
	}, nil
}

func netlifyVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	token := cloudInputToken(in, "token", cloudTokenSecret)
	if token == "" {
		return nil, fmt.Errorf("netlify: empty token")
	}
	uid, label, err := netlifyFetchUser(ctx, token)
	if err != nil {
		return nil, err
	}
	return &ExchangeResult{
		Tokens: map[string]string{
			accessSecret:     token,
			cloudTokenSecret: token,
		},
		ExternalID:   firstNonEmpty(strings.TrimSpace(in.AccountID), uid, label),
		AccountLabel: label,
		Scopes:       netlifyScopes,
	}, nil
}

// ── 10 & 12. GraphQL Cloud Verifiers (Fly.io, Railway) ───────────────────────

func cloudGraphQLPost(ctx context.Context, provider, endpoint, token, query string, dataOut any) error {
	payload, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		return fmt.Errorf("%s verify: encode", provider)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("%s verify: build request", provider)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := cloudHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s verify request failed", provider)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return fmt.Errorf("%s verify: read failed", provider)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%s rejected the credential (%d)", provider, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s verify failed (%d)", provider, resp.StatusCode)
	}
	var envlp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &envlp); err != nil {
		return fmt.Errorf("%s verify: malformed response", provider)
	}
	if len(envlp.Errors) > 0 {
		return fmt.Errorf("%s rejected the credential", provider)
	}
	if len(bytes.TrimSpace(envlp.Data)) == 0 || string(bytes.TrimSpace(envlp.Data)) == "null" {
		return fmt.Errorf("%s verify: empty data", provider)
	}
	if dataOut != nil {
		if err := json.Unmarshal(envlp.Data, dataOut); err != nil {
			return fmt.Errorf("%s verify: malformed data", provider)
		}
	}
	return nil
}

func flyVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	token := cloudInputToken(in, "token", cloudTokenSecret)
	if len(token) < 8 {
		return nil, fmt.Errorf("fly: credential is empty or too short")
	}
	endpoint := cloudOrigin("FLY_API_BASE", "https://api.fly.io") + "/graphql"
	var data struct {
		Viewer struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"viewer"`
	}
	if err := cloudGraphQLPost(ctx, "fly", endpoint, token, `{ viewer { id email } }`, &data); err != nil {
		return nil, err
	}
	if strings.TrimSpace(data.Viewer.ID) == "" && strings.TrimSpace(data.Viewer.Email) == "" {
		return nil, fmt.Errorf("fly verify: empty viewer identity")
	}
	return &ExchangeResult{
		Tokens:       map[string]string{cloudTokenSecret: token},
		ExternalID:   firstNonEmpty(strings.TrimSpace(in.AccountID), strings.TrimSpace(data.Viewer.ID), strings.TrimSpace(data.Viewer.Email)),
		AccountLabel: strings.TrimSpace(data.Viewer.Email),
	}, nil
}

func railwayVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	token := cloudInputToken(in, "token", cloudTokenSecret)
	if len(token) < 8 {
		return nil, fmt.Errorf("railway: credential is empty or too short")
	}
	endpoint := cloudOrigin("RAILWAY_API_BASE", "https://backboard.railway.app") + "/graphql/v2"
	var data struct {
		Me struct {
			ID    string `json:"id"`
			Email string `json:"email"`
			Name  string `json:"name"`
		} `json:"me"`
	}
	if err := cloudGraphQLPost(ctx, "railway", endpoint, token, `{ me { id email name } }`, &data); err != nil {
		return nil, err
	}
	if strings.TrimSpace(data.Me.ID) == "" {
		return nil, fmt.Errorf("railway verify: empty viewer identity")
	}
	return &ExchangeResult{
		Tokens:       map[string]string{cloudTokenSecret: token},
		ExternalID:   firstNonEmpty(strings.TrimSpace(in.AccountID), strings.TrimSpace(data.Me.ID)),
		AccountLabel: firstNonEmpty(strings.TrimSpace(data.Me.Email), strings.TrimSpace(data.Me.Name)),
	}, nil
}

// ── 13. CoreWeave ────────────────────────────────────────────────────────────

func coreweaveVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	kubeconfig := strings.TrimSpace(in.Fields[coreweaveKubeconfigSecret])
	token := strings.TrimSpace(in.Fields["token"])
	if raw := strings.TrimSpace(in.Token); raw != "" {
		if looksLikeKubeconfig(raw) {
			if kubeconfig == "" {
				kubeconfig = raw
			}
		} else if token == "" {
			token = raw
		}
	}
	if token == "" && kubeconfig == "" {
		return nil, fmt.Errorf("coreweave requires an api token or kubeconfig")
	}
	if len(kubeconfig) > maxCloudFieldLen {
		return nil, fmt.Errorf("coreweave: kubeconfig too large")
	}

	tokens := map[string]string{}
	var label, extID string

	if kubeconfig != "" {
		serverHost, ctxName, err := validateCoreWeaveKubeconfig(kubeconfig)
		if err != nil {
			return nil, err
		}
		tokens[coreweaveKubeconfigSecret] = kubeconfig
		label = firstNonEmpty(ctxName, serverHost)
		extID = firstNonEmpty(strings.TrimSpace(in.AccountID), serverHost)
	}

	if token != "" {
		if len(token) < 8 {
			return nil, fmt.Errorf("coreweave: credential is too short")
		}
		endpoint := cloudOrigin("COREWEAVE_API_BASE", "https://api.coreweave.com") + "/v1/namespaces"
		if _, err := cloudBearerGetJSON(ctx, "coreweave", endpoint, token, nil); err != nil {
			return nil, err
		}
		tokens[cloudTokenSecret] = token
		if extID == "" {
			extID = strings.TrimSpace(in.AccountID)
		}
	}

	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   extID,
		AccountLabel: label,
	}, nil
}

func looksLikeKubeconfig(s string) bool {
	return strings.Contains(s, "apiVersion:") && strings.Contains(s, "clusters:")
}

// validateCoreWeaveKubeconfig checks that a kubeconfig contains the required
// sections and a valid HTTPS CoreWeave API server URL (never echoing the file).
func validateCoreWeaveKubeconfig(raw string) (serverHost, currentContext string, err error) {
	if !strings.Contains(raw, "apiVersion:") ||
		!strings.Contains(raw, "clusters:") ||
		!strings.Contains(raw, "users:") {
		return "", "", fmt.Errorf("coreweave kubeconfig: missing required sections (apiVersion, clusters, users)")
	}
	for _, line := range strings.Split(raw, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "current-context:") && currentContext == "" {
			currentContext = strings.Trim(strings.TrimSpace(strings.TrimPrefix(t, "current-context:")), `"'`)
		}
		if strings.HasPrefix(t, "server:") && serverHost == "" {
			rawURL := strings.Trim(strings.TrimSpace(strings.TrimPrefix(t, "server:")), `"'`)
			u, perr := url.Parse(rawURL)
			if perr != nil || u.Scheme != "https" || u.Hostname() == "" {
				return "", "", fmt.Errorf("coreweave kubeconfig: invalid server url")
			}
			host := strings.ToLower(u.Hostname())
			if host != "coreweave.com" && !strings.HasSuffix(host, ".coreweave.com") && !strings.HasSuffix(host, ".cks.coreweave.com") {
				return "", "", fmt.Errorf("coreweave kubeconfig: server host must be under coreweave.com")
			}
			serverHost = host
		}
	}
	if serverHost == "" {
		return "", "", fmt.Errorf("coreweave kubeconfig: missing https server url")
	}
	return serverHost, currentContext, nil
}
