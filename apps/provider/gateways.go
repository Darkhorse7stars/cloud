package provider

// gateways.go registers the AI Gateway connectors on the org plane
// (/v1/provider, Category: "AI Gateway", AdminOnly: false). Each connector is
// verified live before sealing into KMS, fails closed on any non-2xx or
// transport error, and never echoes secret material in any error, row, or log.
//
// Tenant-supplied custom endpoints (LiteLLM, Azure AI Foundry, OpenAI-compatible
// gateways) are restricted to HTTPS and dialled exclusively through
// hanzo.ai/outbound.Client (public IPs only at socket dial time, zero
// redirects), closing SSRF, DNS-rebinding, and metadata-endpoint reach.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	cf "hanzo.ai/cloud/internal/cloudflare"
	"hanzo.ai/outbound"
)

const (
	cloudflareAIGatewayProvider = "cloudflare-ai-gateway"
	vercelAIGatewayProvider     = "vercel-ai-gateway"
	portkeyProvider             = "portkey"
	heliconeProvider            = "helicone"
	litellmProvider             = "litellm"
	awsBedrockProvider          = "aws-bedrock"
	azureAIProvider             = "azure-ai"
	vertexAIProvider            = "vertex-ai"
	openaiCompatibleProvider    = "openai-compatible"

	baseURLSecret         = "base_url"
	gatewayAccountSecret  = "account_id"
	gatewayIDSecret       = "gateway_id"
	gatewayRegionSecret   = "region"
	gatewayProjectSecret  = "project_id"
	awsAccessKeyIDSecret  = "access_key_id"
	awsSecretKeySecret    = "secret_access_key"
	awsSessionTokenSecret = "session_token"
)

var (
	// gatewayHTTP dials tenant-supplied AI gateway endpoints. Public addresses
	// only (socket-level Control hook in hanzo.ai/outbound) and zero redirects.
	// A var solely so tests can stand in a local TLS test server.
	gatewayHTTP = outbound.Client(outbound.Options{
		Timeout:   15 * time.Second,
		Redirects: 0,
		Limit:     1 << 16,
		Secret:    []string{"api-key", "x-portkey-api-key", "x-goog-api-key"},
	})

	// vertexAIScopes are the Google OAuth2 scopes for the Vertex AI dual-path
	// connector (reusing GOOGLE_CLIENT_ID / GOOGLE_CLIENT_SECRET).
	vertexAIScopes = []string{
		"openid",
		"email",
		"https://www.googleapis.com/auth/cloud-platform",
	}

	cfGatewaySlugRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	cfAccountHexRE  = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	awsRegionRE     = regexp.MustCompile(`^[a-z]{2}(?:-[a-z]+)+-[0-9]+$`)
	gcpRegionRE     = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	gcpProjectRE    = regexp.MustCompile(`^[a-z][a-z0-9-]{4,29}$`)
)

func init() {
	register(&Provider{
		ID:          cloudflareAIGatewayProvider,
		Name:        "Cloudflare AI Gateway",
		Description: "Route, cache, and observe LLM calls through Cloudflare AI Gateway.",
		Category:    "AI Gateway",
		Kind:        apiKeyKind,
		AdminOnly:   false,
		Secrets:     []string{apiKeySecret, gatewayAccountSecret, gatewayIDSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify:      cloudflareAIGatewayVerify,
		Fields: []Field{
			{Name: "api_key", Label: "Cloudflare API Token", Secret: true, Required: true, Help: "Scoped Cloudflare API token with Account:AI Gateway permissions."},
			{Name: "account_id", Label: "Account ID", Required: false, Help: "32-character Cloudflare Account ID (auto-discovered when omitted)."},
			{Name: "gateway_id", Label: "Gateway ID", Required: false, Help: "Optional AI Gateway slug to verify and bind."},
		},
	})

	register(&Provider{
		ID:          vercelAIGatewayProvider,
		Name:        "Vercel AI Gateway",
		Description: "Unified multi-provider routing and observability via Vercel AI Gateway.",
		Category:    "AI Gateway",
		Kind:        apiKeyKind,
		AdminOnly:   false,
		Secrets:     []string{apiKeySecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify: keyVerify(keySpec{
			provider: vercelAIGatewayProvider,
			origin:   constOrigin("VERCEL_AI_GATEWAY_API_BASE", "https://ai-gateway.vercel.sh"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID:          portkeyProvider,
		Name:        "Portkey",
		Description: "AI gateway with fallbacks, caching, and guardrails via Portkey.",
		Category:    "AI Gateway",
		Kind:        apiKeyKind,
		AdminOnly:   false,
		Secrets:     []string{apiKeySecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify: keyVerify(keySpec{
			provider: portkeyProvider,
			origin:   constOrigin("PORTKEY_API_BASE", "https://api.portkey.ai"),
			path:     "/v1/models", place: headerAt, name: "x-portkey-api-key", minLen: 16,
		}),
	})

	register(&Provider{
		ID:          heliconeProvider,
		Name:        "Helicone",
		Description: "LLM observability, caching, and gateway routing via Helicone.",
		Category:    "AI Gateway",
		Kind:        apiKeyKind,
		AdminOnly:   false,
		Secrets:     []string{apiKeySecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify: keyVerify(keySpec{
			provider: heliconeProvider,
			origin:   constOrigin("HELICONE_API_BASE", "https://api.helicone.ai"),
			path:     "/v1/user/me", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID:          litellmProvider,
		Name:        "LiteLLM Proxy",
		Description: "Connect a LiteLLM Proxy gateway with a custom base URL and API key.",
		Category:    "AI Gateway",
		Kind:        apiKeyKind,
		AdminOnly:   false,
		Secrets:     []string{apiKeySecret, baseURLSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify:      litellmVerify,
		Fields: []Field{
			{Name: "base_url", Label: "Base URL", Required: true, Help: "HTTPS URL of your LiteLLM proxy (e.g. https://litellm.example.com)."},
			{Name: "api_key", Label: "API Key", Secret: true, Required: true, Help: "LiteLLM virtual key or master key."},
		},
	})

	register(&Provider{
		ID:          awsBedrockProvider,
		Name:        "AWS Bedrock",
		Description: "Foundation models on Amazon Bedrock via Bedrock API key or AWS IAM credentials.",
		Category:    "AI Gateway",
		Kind:        apiKeyKind,
		AdminOnly:   false,
		Secrets:     []string{apiKeySecret, awsAccessKeyIDSecret, awsSecretKeySecret, awsSessionTokenSecret, gatewayRegionSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify:      awsBedrockVerify,
		Fields: []Field{
			{Name: "region", Label: "AWS Region", Required: false, Default: "us-east-1", Help: "AWS region hosting Bedrock (e.g. us-east-1, us-west-2)."},
			{Name: "api_key", Label: "Bedrock API Key (Bearer)", Secret: true, Required: false, Help: "Amazon Bedrock Bearer API key (leave blank when using IAM access keys)."},
			{Name: "access_key_id", Label: "AWS Access Key ID", Required: false, Help: "IAM Access Key ID for SigV4 authentication."},
			{Name: "secret_access_key", Label: "AWS Secret Access Key", Secret: true, Required: false, Help: "IAM Secret Access Key for SigV4 authentication."},
			{Name: "session_token", Label: "AWS Session Token", Secret: true, Required: false, Help: "Optional temporary STS session token."},
		},
	})

	register(&Provider{
		ID:          azureAIProvider,
		Name:        "Azure AI Foundry",
		Description: "Azure OpenAI and Azure AI Foundry deployments via endpoint and api-key.",
		Category:    "AI Gateway",
		Kind:        apiKeyKind,
		AdminOnly:   false,
		Secrets:     []string{apiKeySecret, baseURLSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify:      azureAIVerify,
		Fields: []Field{
			{Name: "endpoint", Label: "Endpoint URL", Required: true, Help: "HTTPS Azure OpenAI or AI Foundry endpoint (e.g. https://my-resource.openai.azure.com)."},
			{Name: "api_key", Label: "API Key", Secret: true, Required: true, Help: "Azure AI Foundry / Azure OpenAI api-key."},
		},
	})

	// Google Vertex AI — dual-path connector: OAuth2 reusing GOOGLE_CLIENT_ID /
	// GOOGLE_CLIENT_SECRET with cloud-platform scope OR direct API key / access
	// token fallback. Both paths seal the primary credential under access_token.
	register(&Provider{
		ID:           vertexAIProvider,
		Name:         "Google Vertex AI",
		Description:  "Vertex AI models via Google Cloud OAuth2 or API key / access token.",
		Category:     "AI Gateway",
		Kind:         apiKeyKind,
		AdminOnly:    false,
		Scopes:       vertexAIScopes,
		RedirectPath: callbackPath(vertexAIProvider),
		Secrets:      []string{accessSecret, refreshSecret, gatewayProjectSecret, gatewayRegionSecret},
		Configured:   func() bool { return true },
		Creds:        googleCreds,
		Authorize:    googleAuthorizeWith(vertexAIScopes),
		Exchange:     googleExchange,
		Refresh:      googleUserRefresh,
		Revoke:       googleRevoke,
		Verify:       vertexAIVerify,
		Fields: []Field{
			{Name: "api_key", Label: "API Key or Access Token", Secret: true, Required: true, Help: "Vertex AI Express API key or Google Cloud OAuth2 access token."},
			{Name: "project_id", Label: "GCP Project ID", Required: false, Help: "Optional Google Cloud project ID."},
			{Name: "region", Label: "Region", Required: false, Default: "us-central1", Help: "Vertex AI location (e.g. us-central1, global)."},
		},
	})

	register(&Provider{
		ID:          openaiCompatibleProvider,
		Name:        "OpenAI-Compatible Endpoint",
		Description: "Connect any OpenAI-compatible gateway or self-hosted server (vLLM, SGLang, Hanzo Engine, Ollama).",
		Category:    "AI Gateway",
		Kind:        apiKeyKind,
		AdminOnly:   false,
		Secrets:     []string{apiKeySecret, baseURLSecret},
		Configured:  func() bool { return true },
		Creds:       func() OAuthConfig { return OAuthConfig{} },
		Verify:      openaiCompatibleVerify,
		Fields: []Field{
			{Name: "base_url", Label: "Base URL", Required: true, Help: "HTTPS base URL of your OpenAI-compatible server (e.g. https://llm.example.com/v1)."},
			{Name: "api_key", Label: "API Key (optional)", Secret: true, Required: false, Help: "Optional Bearer token if your endpoint requires authentication."},
		},
	})
}

// ── shared helpers ─────────────────────────────────────────────────────────────

// firstField returns the first non-empty trimmed value from in.Fields[keys...]
// or fallback.
func firstField(in VerifyInput, fallback string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(in.Fields[k]); v != "" {
			return v
		}
	}
	return strings.TrimSpace(fallback)
}

// gatewayBaseURL validates a tenant-supplied gateway base URL: HTTPS only,
// non-empty host, no userinfo, no query or fragment, and no ".." path segments.
// Trailing slashes are stripped. Socket-level SSRF protection (blocking private,
// loopback, link-local, metadata IPs, and DNS rebinding) is enforced by
// gatewayHTTP (hanzo.ai/outbound.Client).
func gatewayBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", verifyRefused("Enter the gateway HTTPS base URL.")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", verifyRefused("Enter a valid HTTPS gateway URL.")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", verifyRefused("Gateway URL must use https.")
	}
	if u.User != nil {
		return "", verifyRefused("Gateway URL must not contain credentials.")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", verifyRefused("Gateway URL must not contain query parameters or fragments.")
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		if seg == ".." {
			return "", verifyRefused("Gateway URL path must not contain '..'.")
		}
	}
	u.Scheme = "https"
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

// gatewayProbe sends a bounded GET request via client and returns the HTTP
// status code. Errors are deliberately unwrapped and token-free.
func gatewayProbe(ctx context.Context, client *http.Client, provider, target string, headers map[string]string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, fmt.Errorf("%s verify: build request", provider)
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s verify request failed", provider)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, nil
}

// ── Cloudflare AI Gateway ──────────────────────────────────────────────────────

func cloudflareAIGatewayVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	token := firstField(in, in.Token, "api_key", "token")
	if token == "" {
		return nil, verifyRefused("Enter a Cloudflare API token.")
	}
	status, tokenID, err := cfTokenStatus(ctx, token)
	if err != nil {
		return nil, err
	}
	if status != "active" {
		return nil, fmt.Errorf("cloudflare-ai-gateway token is not active (status %q)", status)
	}

	accountID := firstField(in, in.AccountID, "account_id")
	accountLabel := ""
	if accountID == "" {
		accountID, accountLabel = cfDiscoverAccount(ctx, token)
	}
	if accountID != "" && !cfAccountHexRE.MatchString(accountID) {
		return nil, verifyRefused("Cloudflare account_id must be a 32-character hex id.")
	}

	gatewayID := firstField(in, "", "gateway_id")
	if gatewayID != "" {
		if !cfGatewaySlugRE.MatchString(gatewayID) {
			return nil, verifyRefused("Cloudflare AI Gateway id must be 1-64 letters, digits, hyphens, or underscores.")
		}
		if accountID == "" {
			return nil, verifyRefused("Cloudflare account_id is required when binding a specific gateway_id.")
		}
		target := cf.APIBase() + "/accounts/" + url.PathEscape(accountID) + "/ai-gateway/gateways/" + url.PathEscape(gatewayID)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, fmt.Errorf("cloudflare-ai-gateway verify: build request")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		resp, err := cfHTTPClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("cloudflare-ai-gateway verify request failed")
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("cloudflare-ai-gateway rejected the token (%d)", resp.StatusCode)
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return nil, fmt.Errorf("cloudflare-ai-gateway lookup failed (%d)", resp.StatusCode)
		}
		var env cf.Envelope
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&env); err != nil || !env.Success {
			return nil, fmt.Errorf("cloudflare-ai-gateway lookup unsuccessful")
		}
	}

	tokens := map[string]string{apiKeySecret: token}
	if accountID != "" {
		tokens[gatewayAccountSecret] = accountID
	}
	if gatewayID != "" {
		tokens[gatewayIDSecret] = gatewayID
	}

	extID := accountID
	if accountID != "" && gatewayID != "" {
		extID = accountID + "/" + gatewayID
	} else if extID == "" {
		extID = tokenID
	}
	label := gatewayID
	if label == "" {
		label = accountLabel
	}
	if label == "" {
		label = "Cloudflare AI Gateway"
	}
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   extID,
		AccountLabel: label,
		Scopes:       []string{"Account:AI Gateway:Read", "Account:AI Gateway:Edit"},
	}, nil
}

// ── LiteLLM Proxy ──────────────────────────────────────────────────────────────

func litellmVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	key := firstField(in, in.Token, "api_key", "token")
	if key == "" {
		return nil, verifyRefused("Enter your LiteLLM API key.")
	}
	rawBase := firstField(in, in.AccountID, "base_url")
	if rawBase == "" {
		rawBase = envBase("LITELLM_API_BASE")
	}
	base, err := gatewayBaseURL(rawBase)
	if err != nil {
		return nil, err
	}
	probeURL := base + "/v1/models"
	if strings.HasSuffix(base, "/v1") {
		probeURL = base + "/models"
	}
	status, err := gatewayProbe(ctx, gatewayHTTP, litellmProvider, probeURL, map[string]string{
		"Authorization": "Bearer " + key,
	})
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, fmt.Errorf("litellm rejected the credential (%d)", status)
	}
	if status < 200 || status > 299 {
		return nil, fmt.Errorf("litellm verify failed (%d)", status)
	}
	return &ExchangeResult{
		Tokens:       map[string]string{apiKeySecret: key, baseURLSecret: base},
		ExternalID:   base,
		AccountLabel: base,
	}, nil
}

// ── AWS Bedrock ────────────────────────────────────────────────────────────────

func awsBedrockVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	region := firstField(in, in.AccountID, "region")
	if region == "" {
		region = "us-east-1"
	}
	if !awsRegionRE.MatchString(region) {
		return nil, verifyRefused("AWS region must look like us-east-1 or eu-west-1.")
	}

	bearerKey := firstField(in, "", "api_key")
	accessKeyID := firstField(in, "", "access_key_id")
	secretKey := firstField(in, "", "secret_access_key")
	sessionToken := firstField(in, "", "session_token")

	// Also allow top-level token submission: either "ACCESS_KEY:SECRET_KEY" for
	// IAM or a standalone Bedrock Bearer API key.
	if bearerKey == "" && accessKeyID == "" && secretKey == "" {
		tok := strings.TrimSpace(in.Token)
		if id, sec, ok := strings.Cut(tok, ":"); ok && id != "" && sec != "" {
			accessKeyID, secretKey = strings.TrimSpace(id), strings.TrimSpace(sec)
		} else if tok != "" {
			bearerKey = tok
		}
	}

	useIAM := accessKeyID != "" || secretKey != ""
	if useIAM {
		if len(accessKeyID) < 16 || len(secretKey) < 16 {
			return nil, verifyRefused("Provide both a valid AWS access_key_id and secret_access_key.")
		}
	} else if len(bearerKey) < 16 {
		return nil, verifyRefused("Provide a Bedrock API key or AWS access_key_id + secret_access_key.")
	}

	origin := envBase("AWS_BEDROCK_API_BASE")
	if origin == "" {
		origin = "https://bedrock." + region + ".amazonaws.com"
	}
	target := origin + "/foundation-models"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("aws-bedrock verify: build request")
	}
	req.Header.Set("Accept", "application/json")
	if useIAM {
		signAWSSigV4(req, "bedrock", region, accessKeyID, secretKey, sessionToken, time.Now().UTC())
	} else {
		req.Header.Set("Authorization", "Bearer "+bearerKey)
	}

	resp, err := authClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("aws-bedrock verify request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("aws-bedrock rejected the credential (%d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("aws-bedrock verify failed (%d)", resp.StatusCode)
	}

	tokens := map[string]string{gatewayRegionSecret: region}
	if useIAM {
		tokens[apiKeySecret] = accessKeyID + ":" + secretKey
		tokens[awsAccessKeyIDSecret] = accessKeyID
		tokens[awsSecretKeySecret] = secretKey
		if sessionToken != "" {
			tokens[awsSessionTokenSecret] = sessionToken
		}
	} else {
		tokens[apiKeySecret] = bearerKey
	}
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   region,
		AccountLabel: "AWS Bedrock (" + region + ")",
	}, nil
}

// signAWSSigV4 signs a bodyless AWS REST request with AWS Signature Version 4.
func signAWSSigV4(req *http.Request, service, region, accessKey, secretKey, sessionToken string, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")
	emptyHash := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", emptyHash)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}

	host := req.URL.Host
	canonicalPath := req.URL.EscapedPath()
	if canonicalPath == "" {
		canonicalPath = "/"
	}
	var canonicalHeaders strings.Builder
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalHeaders.WriteString("host:" + host + "\n")
	canonicalHeaders.WriteString("x-amz-content-sha256:" + emptyHash + "\n")
	canonicalHeaders.WriteString("x-amz-date:" + amzDate + "\n")
	if sessionToken != "" {
		canonicalHeaders.WriteString("x-amz-security-token:" + sessionToken + "\n")
		signedHeaders += ";x-amz-security-token"
	}

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalPath,
		req.URL.RawQuery,
		canonicalHeaders.String(),
		signedHeaders,
		emptyHash,
	}, "\n")
	crHash := sha256.Sum256([]byte(canonicalReq))

	scope := dateStamp + "/" + region + "/" + service + "/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(crHash[:])

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("Authorization",
		fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
			accessKey, scope, signedHeaders, sig))
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(data))
	return m.Sum(nil)
}

// ── Azure AI Foundry / Azure OpenAI ────────────────────────────────────────────

func azureAIVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	key := firstField(in, in.Token, "api_key", "token")
	if len(key) < 16 {
		return nil, verifyRefused("Enter a valid Azure AI API key.")
	}
	rawEndpoint := firstField(in, in.AccountID, "endpoint", "base_url")
	if rawEndpoint == "" {
		rawEndpoint = envBase("AZURE_AI_API_BASE")
	}
	endpoint, err := gatewayBaseURL(rawEndpoint)
	if err != nil {
		return nil, err
	}
	target := endpoint + "/openai/models?api-version=2024-10-21"
	status, err := gatewayProbe(ctx, gatewayHTTP, azureAIProvider, target, map[string]string{
		"api-key": key,
	})
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, fmt.Errorf("azure-ai rejected the credential (%d)", status)
	}
	if status < 200 || status > 299 {
		return nil, fmt.Errorf("azure-ai verify failed (%d)", status)
	}
	return &ExchangeResult{
		Tokens:       map[string]string{apiKeySecret: key, baseURLSecret: endpoint},
		ExternalID:   endpoint,
		AccountLabel: endpoint,
	}, nil
}

// ── Google Vertex AI (API Key / Access Token fallback leg) ─────────────────────

func vertexAIVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	key := firstField(in, in.Token, "api_key", "token")
	if len(key) < 16 {
		return nil, verifyRefused("Enter a valid Vertex AI API key or Google Cloud access token.")
	}
	project := firstField(in, in.AccountID, "project_id")
	if project != "" && !gcpProjectRE.MatchString(project) {
		return nil, verifyRefused("GCP project_id must be 6-30 lowercase letters, digits, or hyphens starting with a letter.")
	}
	region := firstField(in, "", "region")
	if region == "" {
		region = "us-central1"
	}
	if !gcpRegionRE.MatchString(region) {
		return nil, verifyRefused("Vertex AI region is invalid.")
	}

	origin := envBase("VERTEX_AI_API_BASE")
	if origin == "" {
		if project == "" || region == "global" {
			origin = "https://aiplatform.googleapis.com"
		} else {
			origin = "https://" + region + "-aiplatform.googleapis.com"
		}
	}
	path := "/v1/publishers/google/models?pageSize=1"
	if project != "" {
		path = "/v1/projects/" + url.PathEscape(project) + "/locations/" + url.PathEscape(region) + "/publishers/google/models?pageSize=1"
	}

	headers := map[string]string{}
	if strings.HasPrefix(key, "ya29.") {
		headers["Authorization"] = "Bearer " + key
	} else {
		headers["x-goog-api-key"] = key
	}
	status, err := gatewayProbe(ctx, authClient, vertexAIProvider, origin+path, headers)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, fmt.Errorf("vertex-ai rejected the credential (%d)", status)
	}
	if status < 200 || status > 299 {
		return nil, fmt.Errorf("vertex-ai verify failed (%d)", status)
	}

	tokens := map[string]string{
		accessSecret:        key,
		gatewayRegionSecret: region,
	}
	if project != "" {
		tokens[gatewayProjectSecret] = project
	}
	extID := project
	label := "Vertex AI (" + region + ")"
	if project != "" {
		label = project + " (" + region + ")"
	}
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   extID,
		AccountLabel: label,
	}, nil
}

// ── Generic OpenAI-Compatible Endpoint ─────────────────────────────────────────

func openaiCompatibleVerify(ctx context.Context, in VerifyInput) (*ExchangeResult, error) {
	rawBase := firstField(in, in.AccountID, "base_url")
	if rawBase == "" {
		rawBase = envBase("OPENAI_COMPATIBLE_API_BASE")
	}
	base, err := gatewayBaseURL(rawBase)
	if err != nil {
		return nil, err
	}
	key := firstField(in, in.Token, "api_key", "token")
	headers := map[string]string{}
	if key != "" {
		headers["Authorization"] = "Bearer " + key
	}

	var candidates []string
	if strings.HasSuffix(base, "/v1") {
		candidates = []string{base + "/models"}
	} else {
		candidates = []string{base + "/v1/models", base + "/models"}
	}

	var lastStatus int
	for i, target := range candidates {
		status, err := gatewayProbe(ctx, gatewayHTTP, openaiCompatibleProvider, target, headers)
		if err != nil {
			return nil, err
		}
		lastStatus = status
		if status >= 200 && status <= 299 {
			tokens := map[string]string{baseURLSecret: base}
			if key != "" {
				tokens[apiKeySecret] = key
			}
			return &ExchangeResult{
				Tokens:       tokens,
				ExternalID:   base,
				AccountLabel: base,
			}, nil
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return nil, fmt.Errorf("openai-compatible rejected the credential (%d)", status)
		}
		if status != http.StatusNotFound || i == len(candidates)-1 {
			break
		}
	}
	return nil, fmt.Errorf("openai-compatible verify failed (%d)", lastStatus)
}
