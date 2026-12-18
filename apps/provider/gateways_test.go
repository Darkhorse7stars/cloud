package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/iam/pkg/pkce"
)

func noRedirectClient(base *http.Client) *http.Client {
	cp := *base
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}

// TestAIGatewaysRegisteredWellFormed proves all 9 AI Gateway connectors are
// registered on the org plane under Category "AI Gateway", non-AdminOnly,
// live-verified, and KMS-sealed.
func TestAIGatewaysRegisteredWellFormed(t *testing.T) {
	want := []string{
		"cloudflare-ai-gateway",
		"vercel-ai-gateway",
		"portkey",
		"helicone",
		"litellm",
		"aws-bedrock",
		"azure-ai",
		"vertex-ai",
		"openai-compatible",
	}
	for _, id := range want {
		p, ok := registry[id]
		if !ok {
			t.Errorf("%s: not registered", id)
			continue
		}
		if p.Category != "AI Gateway" {
			t.Errorf("%s: Category = %q, want %q", id, p.Category, "AI Gateway")
		}
		if p.Scope != "" {
			t.Errorf("%s: Scope = %q, want org plane", id, p.Scope)
		}
		if p.AdminOnly {
			t.Errorf("%s: AdminOnly = true, want false", id)
		}
		if p.Kind != apiKeyKind {
			t.Errorf("%s: Kind = %q, want %q", id, p.Kind, apiKeyKind)
		}
		if p.Verify == nil {
			t.Errorf("%s: nil Verify", id)
		}
		if len(p.Secrets) == 0 {
			t.Errorf("%s: no Secrets declared", id)
		}
		if p.Configured == nil || !p.Configured() {
			t.Errorf("%s: Configured() must be true for apikey path", id)
		}
		if p.Creds == nil {
			t.Errorf("%s: nil Creds", id)
		}
	}
}

// TestNewAIModelProvidersWiringAndFailClosed tests all 20 newly added AI model
// and inference providers in aimodels.go end-to-end: exact path, auth header/scheme,
// KMS secret slot, and fail-closed token-free 401 handling.
func TestNewAIModelProvidersWiringAndFailClosed(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		id, env, path string
		place         placement
		header        string
		scheme        string
	}{
		{"perplexity", "PERPLEXITY_API_BASE", "/async/chat/completions", bearer, "", ""},
		{"cerebras", "CEREBRAS_API_BASE", "/v1/models", bearer, "", ""},
		{"sambanova", "SAMBANOVA_API_BASE", "/v1/models", bearer, "", ""},
		{"nvidia-nim", "NVIDIA_NIM_API_BASE", "/v1/models", bearer, "", ""},
		{"moonshot", "MOONSHOT_API_BASE", "/v1/models", bearer, "", ""},
		{"minimax", "MINIMAX_API_BASE", "/v1/models", bearer, "", ""},
		{"zhipu", "ZHIPU_API_BASE", "/api/paas/v4/models", bearer, "", ""},
		{"dashscope", "DASHSCOPE_API_BASE", "/compatible-mode/v1/models", bearer, "", ""},
		{"baseten", "BASETEN_API_BASE", "/v1/models", headerAt, "Authorization", "Api-Key"},
		{"modal", "MODAL_API_BASE", "/v1/apps", bearer, "", ""},
		{"runpod", "RUNPOD_API_BASE", "/v1/pods", bearer, "", ""},
		{"lambda", "LAMBDA_API_BASE", "/v1/models", bearer, "", ""},
		{"nebius", "NEBIUS_API_BASE", "/v1/models", bearer, "", ""},
		{"siliconflow", "SILICONFLOW_API_BASE", "/v1/models", bearer, "", ""},
		{"hyperbolic", "HYPERBOLIC_API_BASE", "/v1/models", bearer, "", ""},
		{"novita", "NOVITA_API_BASE", "/v3/openai/models", bearer, "", ""},
		{"fal", "FAL_API_BASE", "/v1/models", headerAt, "Authorization", "Key"},
		{"elevenlabs", "ELEVENLABS_API_BASE", "/v1/user", headerAt, "xi-api-key", ""},
		{"voyage", "VOYAGE_API_BASE", "/v1/models", bearer, "", ""},
		{"jina", "JINA_API_BASE", "/v1/models", bearer, "", ""},
	}

	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			p, ok := registry[tc.id]
			if !ok {
				t.Fatalf("%s not registered", tc.id)
			}
			if p.Category != "AI" || p.Scope != userScope {
				t.Fatalf("%s: Category=%q Scope=%q", tc.id, p.Category, p.Scope)
			}

			srv, cap := captureServer(t, http.StatusOK)
			t.Setenv(tc.env, srv.URL)
			res, err := p.Verify(ctx, VerifyInput{Token: sentinel})
			if err != nil {
				t.Fatalf("%s verify: %v", tc.id, err)
			}
			s := cap.snap()
			if s.path != tc.path {
				t.Errorf("%s path = %q, want %q", tc.id, s.path, tc.path)
			}
			switch tc.place {
			case bearer:
				if s.auth != "Bearer "+sentinel {
					t.Errorf("%s auth = %q, want Bearer", tc.id, s.auth)
				}
			case headerAt:
				want := sentinel
				if tc.scheme != "" {
					want = tc.scheme + " " + sentinel
				}
				if got := s.headers.Get(tc.header); got != want {
					t.Errorf("%s header %s = %q, want %q", tc.id, tc.header, got, want)
				}
			}
			if res.Tokens[apiKeySecret] != sentinel {
				t.Errorf("%s did not seal under api_key", tc.id)
			}

			// Fail-closed and token-free on 401.
			rej, _ := captureServer(t, http.StatusUnauthorized)
			t.Setenv(tc.env, rej.URL)
			if res, err := p.Verify(ctx, VerifyInput{Token: sentinel}); err == nil || res != nil {
				t.Fatalf("%s: 401 must fail closed", tc.id)
			} else if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("%s: 401 error leaked secret: %v", tc.id, err)
			}
		})
	}
}

func TestSimpleAIGatewaysWiring(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		id, env, path, header string
	}{
		{"vercel-ai-gateway", "VERCEL_AI_GATEWAY_API_BASE", "/v1/models", "Authorization"},
		{"portkey", "PORTKEY_API_BASE", "/v1/models", "x-portkey-api-key"},
		{"helicone", "HELICONE_API_BASE", "/v1/user/me", "Authorization"},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			srv, cap := captureServer(t, http.StatusOK)
			t.Setenv(tc.env, srv.URL)
			res, err := registry[tc.id].Verify(ctx, VerifyInput{Token: sentinel})
			if err != nil {
				t.Fatalf("%s verify: %v", tc.id, err)
			}
			s := cap.snap()
			if s.path != tc.path {
				t.Errorf("%s path = %q, want %q", tc.id, s.path, tc.path)
			}
			wantHdr := sentinel
			if tc.header == "Authorization" {
				wantHdr = "Bearer " + sentinel
			}
			if got := s.headers.Get(tc.header); got != wantHdr {
				t.Errorf("%s header %s = %q, want %q", tc.id, tc.header, got, wantHdr)
			}
			if res.Tokens[apiKeySecret] != sentinel {
				t.Errorf("%s did not seal api_key", tc.id)
			}

			rej, _ := captureServer(t, http.StatusUnauthorized)
			t.Setenv(tc.env, rej.URL)
			if _, err := registry[tc.id].Verify(ctx, VerifyInput{Token: sentinel}); err == nil || strings.Contains(err.Error(), sentinel) {
				t.Fatalf("%s: 401 must fail closed token-free, got %v", tc.id, err)
			}
		})
	}
}

func TestCloudflareAIGatewayVerifyAndKMS(t *testing.T) {
	const acctHex = "0123456789abcdef0123456789abcdef"
	var gotGatewayPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/user/tokens/verify"):
			if r.Header.Get("Authorization") != "Bearer "+sentinel {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":1000,"message":"bad"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"errors":[],"result":{"id":"tok-gw","status":"active"}}`))
		case strings.HasPrefix(r.URL.Path, "/accounts/"+acctHex+"/ai-gateway/gateways/"):
			gotGatewayPath = r.URL.Path
			if strings.HasSuffix(r.URL.Path, "/missing") {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":7003,"message":"not found"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"errors":[],"result":{"id":"prod-llm"}}`))
		case strings.HasPrefix(r.URL.Path, "/accounts"):
			_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"` + acctHex + `","name":"Acme CF"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CLOUDFLARE_API_BASE", srv.URL)

	kc := newKMS(t)
	app := newApp(t, kc)

	// Non-admin org member may connect (AdminOnly == false).
	res := req(t, app, http.MethodPost, "/v1/provider/cloudflare-ai-gateway/connect", "acme", map[string]any{
		"fields": map[string]string{
			"api_key":    sentinel,
			"account_id": acctHex,
			"gateway_id": "prod-llm",
		},
	})
	if res.Code != http.StatusOK {
		t.Fatalf("connect want 200, got %d (%s)", res.Code, res.Body)
	}
	if gotGatewayPath != "/accounts/"+acctHex+"/ai-gateway/gateways/prod-llm" {
		t.Fatalf("gateway lookup path = %q", gotGatewayPath)
	}
	if bytes.Contains(res.Body, []byte(sentinel)) {
		t.Fatalf("secret leaked in response: %s", res.Body)
	}
	if got, err := kc.Get("/orgs/acme/integrations/cloudflare-ai-gateway", apiKeySecret, kmsEnv); err != nil || string(got) != sentinel {
		t.Fatalf("KMS api_key = %q err=%v", got, err)
	}
	if got, err := kc.Get("/orgs/acme/integrations/cloudflare-ai-gateway", gatewayIDSecret, kmsEnv); err != nil || string(got) != "prod-llm" {
		t.Fatalf("KMS gateway_id = %q err=%v", got, err)
	}

	// Missing gateway fails closed.
	res = req(t, app, http.MethodPost, "/v1/provider/cloudflare-ai-gateway/connect", "beta", map[string]any{
		"fields": map[string]string{
			"api_key":    sentinel,
			"account_id": acctHex,
			"gateway_id": "missing",
		},
	})
	if res.Code != http.StatusBadRequest {
		t.Fatalf("missing gateway want 400, got %d (%s)", res.Code, res.Body)
	}
	if _, err := kc.Get("/orgs/beta/integrations/cloudflare-ai-gateway", apiKeySecret, kmsEnv); err == nil {
		t.Fatal("failed gateway verify must not seal into KMS")
	}
}

func TestGatewaySSRFAndURLValidation(t *testing.T) {
	ctx := context.Background()

	// Offline URL rejects (HTTP, credentials, query, path traversal, empty).
	badURLs := []string{
		"",
		"http://litellm.example.com",
		"ftp://litellm.example.com",
		"https://user:pass@litellm.example.com",
		"https://litellm.example.com?x=1",
		"https://litellm.example.com#frag",
		"https://litellm.example.com/v1/../admin",
	}
	for _, u := range badURLs {
		if _, err := gatewayBaseURL(u); err == nil {
			t.Errorf("gatewayBaseURL(%q): want error", u)
		}
	}

	// Real outbound.Client SSRF guard: loopback & cloud metadata IPs MUST be blocked.
	localTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(localTLS.Close)

	for _, id := range []string{"litellm", "azure-ai", "openai-compatible"} {
		t.Run(id+"-blocks-loopback-ssrf", func(t *testing.T) {
			fields := map[string]string{"base_url": localTLS.URL, "endpoint": localTLS.URL, "api_key": sentinel}
			res, err := registry[id].Verify(ctx, VerifyInput{Fields: fields})
			if err == nil || res != nil {
				t.Fatalf("%s: loopback TLS server MUST be refused by SSRF guard, got res=%v err=%v", id, res, err)
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("%s: SSRF error leaked secret: %v", id, err)
			}
		})
	}
}

func TestLiteLLMAzureAndOpenAICompatible(t *testing.T) {
	ctx := context.Background()

	t.Run("litellm", func(t *testing.T) {
		var gotPath, gotAuth string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"}]}`))
		}))
		t.Cleanup(srv.Close)
		swap(t, &gatewayHTTP, noRedirectClient(srv.Client()))

		res, err := registry["litellm"].Verify(ctx, VerifyInput{Fields: map[string]string{
			"base_url": srv.URL,
			"api_key":  sentinel,
		}})
		if err != nil {
			t.Fatalf("litellm verify: %v", err)
		}
		if gotPath != "/v1/models" || gotAuth != "Bearer "+sentinel {
			t.Fatalf("litellm wire: path=%q auth=%q", gotPath, gotAuth)
		}
		if res.Tokens[apiKeySecret] != sentinel || res.Tokens[baseURLSecret] != strings.ToLower(srv.URL) {
			t.Fatalf("litellm tokens = %v", res.Tokens)
		}
	})

	t.Run("azure-ai", func(t *testing.T) {
		var gotPath, gotQuery, gotKey string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			gotKey = r.Header.Get("api-key")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
		}))
		t.Cleanup(srv.Close)
		swap(t, &gatewayHTTP, noRedirectClient(srv.Client()))

		res, err := registry["azure-ai"].Verify(ctx, VerifyInput{Fields: map[string]string{
			"endpoint": srv.URL,
			"api_key":  sentinel,
		}})
		if err != nil {
			t.Fatalf("azure-ai verify: %v", err)
		}
		if gotPath != "/openai/models" || !strings.Contains(gotQuery, "api-version=") || gotKey != sentinel {
			t.Fatalf("azure-ai wire: path=%q query=%q key=%q", gotPath, gotQuery, gotKey)
		}
		if res.Tokens[apiKeySecret] != sentinel || res.Tokens[baseURLSecret] != strings.ToLower(srv.URL) {
			t.Fatalf("azure-ai tokens = %v", res.Tokens)
		}
	})

	t.Run("openai-compatible-fallback-and-optional-key", func(t *testing.T) {
		var paths []string
		var gotAuth string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			gotAuth = r.Header.Get("Authorization")
			if r.URL.Path == "/v1/models" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.URL.Path == "/models" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":[{"id":"zen-4"}]}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)
		swap(t, &gatewayHTTP, noRedirectClient(srv.Client()))

		res, err := registry["openai-compatible"].Verify(ctx, VerifyInput{Fields: map[string]string{
			"base_url": srv.URL,
		}})
		if err != nil {
			t.Fatalf("openai-compatible verify without key: %v", err)
		}
		if !slices.Equal(paths, []string{"/v1/models", "/models"}) {
			t.Fatalf("expected /v1/models -> /models fallback, got %v", paths)
		}
		if gotAuth != "" {
			t.Fatalf("optional key sent unexpected Authorization header: %q", gotAuth)
		}
		if _, hasKey := res.Tokens[apiKeySecret]; hasKey {
			t.Fatal("empty optional api_key must not be sealed")
		}
		if res.Tokens[baseURLSecret] != strings.ToLower(srv.URL) {
			t.Fatalf("base_url sealed = %q", res.Tokens[baseURLSecret])
		}
	})
}

func TestAWSBedrockBearerAndSigV4(t *testing.T) {
	ctx := context.Background()

	// 1. Bedrock Bearer API Key.
	srv, cap := captureServer(t, http.StatusOK)
	t.Setenv("AWS_BEDROCK_API_BASE", srv.URL)
	res, err := registry["aws-bedrock"].Verify(ctx, VerifyInput{Fields: map[string]string{
		"api_key": sentinel,
		"region":  "us-west-2",
	}})
	if err != nil {
		t.Fatalf("bedrock bearer verify: %v", err)
	}
	s := cap.snap()
	if s.path != "/foundation-models" || s.auth != "Bearer "+sentinel {
		t.Fatalf("bedrock bearer wire: path=%q auth=%q", s.path, s.auth)
	}
	if res.Tokens[apiKeySecret] != sentinel || res.Tokens[gatewayRegionSecret] != "us-west-2" {
		t.Fatalf("bedrock bearer tokens = %v", res.Tokens)
	}

	// 2. AWS IAM SigV4 credentials + session token.
	const ak = "AKIAIOSFODNN7EXAMPLE"
	const sk = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	res, err = registry["aws-bedrock"].Verify(ctx, VerifyInput{Fields: map[string]string{
		"access_key_id":     ak,
		"secret_access_key": sk,
		"session_token":     "sts-tok-1",
		"region":            "eu-west-1",
	}})
	if err != nil {
		t.Fatalf("bedrock sigv4 verify: %v", err)
	}
	s = cap.snap()
	if !strings.HasPrefix(s.auth, "AWS4-HMAC-SHA256 Credential="+ak+"/") ||
		!strings.Contains(s.auth, "/eu-west-1/bedrock/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-security-token, Signature=") {
		t.Fatalf("sigv4 auth header = %q", s.auth)
	}
	if s.headers.Get("X-Amz-Security-Token") != "sts-tok-1" || s.headers.Get("X-Amz-Date") == "" {
		t.Fatalf("sigv4 headers missing: %v", s.headers)
	}
	if res.Tokens[awsAccessKeyIDSecret] != ak || res.Tokens[awsSecretKeySecret] != sk {
		t.Fatalf("bedrock IAM tokens missing")
	}

	// 3. Invalid region rejected offline.
	before := cap.snap().calls
	if _, err := registry["aws-bedrock"].Verify(ctx, VerifyInput{Fields: map[string]string{
		"api_key": sentinel,
		"region":  "us-east-1.evil.com",
	}}); err == nil {
		t.Fatal("invalid aws region must fail")
	}
	if cap.snap().calls != before {
		t.Fatal("invalid region reached network")
	}
}

func TestVertexAIDualPathOAuthAndAPIKey(t *testing.T) {
	ctx := context.Background()

	// 1. API key fallback leg (x-goog-api-key header).
	srv, cap := captureServer(t, http.StatusOK)
	t.Setenv("VERTEX_AI_API_BASE", srv.URL)
	res, err := registry["vertex-ai"].Verify(ctx, VerifyInput{Fields: map[string]string{
		"api_key":    sentinel,
		"project_id": "hanzo-prod-123",
		"region":     "us-central1",
	}})
	if err != nil {
		t.Fatalf("vertex api key verify: %v", err)
	}
	s := cap.snap()
	if s.path != "/v1/projects/hanzo-prod-123/locations/us-central1/publishers/google/models" ||
		s.headers.Get("x-goog-api-key") != sentinel {
		t.Fatalf("vertex api key wire: path=%q key=%q", s.path, s.headers.Get("x-goog-api-key"))
	}
	if res.Tokens[accessSecret] != sentinel || res.Tokens[gatewayProjectSecret] != "hanzo-prod-123" {
		t.Fatalf("vertex api key tokens = %v", res.Tokens)
	}

	// 2. Google OAuth ya29. access token uses Authorization: Bearer.
	yaTok := "ya29." + sentinel
	if _, err := registry["vertex-ai"].Verify(ctx, VerifyInput{Token: yaTok}); err != nil {
		t.Fatalf("vertex ya29 verify: %v", err)
	}
	if got := cap.snap().auth; got != "Bearer "+yaTok {
		t.Fatalf("vertex ya29 auth = %q", got)
	}

	// 3. Dual-path OAuth2 leg: unconfigured -> 503; configured -> authorizeUrl with cloud-platform scope.
	kc := newKMS(t)
	app := newApp(t, kc)
	r := req(t, app, http.MethodPost, "/v1/provider/vertex-ai/connect", "acme", map[string]any{})
	if r.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured vertex oauth want 503, got %d (%s)", r.Code, r.Body)
	}

	t.Setenv("GOOGLE_CLIENT_ID", "g-client-id")
	t.Setenv("GOOGLE_CLIENT_SECRET", "g-client-secret")
	r = req(t, app, http.MethodPost, "/v1/provider/vertex-ai/connect", "acme", map[string]any{})
	if r.Code != http.StatusOK {
		t.Fatalf("configured vertex oauth want 200, got %d (%s)", r.Code, r.Body)
	}
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	_ = json.Unmarshal(r.Body, &out)
	u, err := url.Parse(out.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorizeUrl: %v", err)
	}
	if !strings.Contains(u.Query().Get("scope"), "https://www.googleapis.com/auth/cloud-platform") {
		t.Fatalf("vertex oauth scope = %q, want cloud-platform", u.Query().Get("scope"))
	}
	if !strings.HasSuffix(u.Query().Get("redirect_uri"), "/v1/provider/vertex-ai/callback") {
		t.Fatalf("vertex redirect_uri = %q", u.Query().Get("redirect_uri"))
	}
	if strings.Contains(out.AuthorizeURL, "g-client-secret") {
		t.Fatal("client secret leaked into authorize URL")
	}
}

func TestOpenRouterPKCEAndAPIKeyDualPath(t *testing.T) {
	const issuedKey = "sk-or-v1-SECRET-PKCE-KEY-0123456789abcdef"
	var mu sync.Mutex
	var gotExchange map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/keys":
			b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			var body map[string]string
			_ = json.Unmarshal(b, &body)
			mu.Lock()
			gotExchange = body
			mu.Unlock()
			if body["code"] == "bad-code" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_code"}`))
				return
			}
			_, _ = w.Write([]byte(`{"key":"` + issuedKey + `","user_id":"user-or-42"}`))
		case "/api/v1/auth/key":
			if r.Header.Get("Authorization") != "Bearer "+sentinel {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"label":"my-key"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OPENROUTER_API_BASE", srv.URL)

	kc := newKMS(t)
	app := newApp(t, kc)

	// 1. 1-click PKCE flow requires NO env client id/secret.
	r := req(t, app, http.MethodPost, "/v1/provider/openrouter/connect", "acme", map[string]any{})
	if r.Code != http.StatusOK {
		t.Fatalf("openrouter pkce connect want 200, got %d (%s)", r.Code, r.Body)
	}
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	_ = json.Unmarshal(r.Body, &out)
	u, err := url.Parse(out.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorizeUrl: %v", err)
	}
	if u.Path != "/auth" || u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("code_challenge") == "" {
		t.Fatalf("openrouter authorizeUrl = %q", out.AuthorizeURL)
	}
	cbURL, err := url.Parse(u.Query().Get("callback_url"))
	if err != nil {
		t.Fatalf("parse callback_url: %v", err)
	}
	state := cbURL.Query().Get("state")
	if !strings.HasSuffix(cbURL.Path, "/v1/provider/openrouter/callback") || state == "" {
		t.Fatalf("openrouter callback_url = %q", u.Query().Get("callback_url"))
	}

	// Complete callback -> exchanges code + matching S256 verifier and seals api_key.
	cb := "/v1/provider/openrouter/callback?code=or-code-1&state=" + url.QueryEscape(state)
	cbRes := req(t, app, http.MethodGet, cb, "", nil)
	if cbRes.Code != http.StatusFound {
		t.Fatalf("openrouter callback want 302, got %d (%s)", cbRes.Code, cbRes.Body)
	}
	mu.Lock()
	ex := gotExchange
	mu.Unlock()
	if ex["code"] != "or-code-1" || ex["code_challenge_method"] != "S256" {
		t.Fatalf("openrouter exchange body = %v", ex)
	}
	if pkce.Challenge(ex["code_verifier"]) != u.Query().Get("code_challenge") {
		t.Fatalf("PKCE verifier S256 mismatch: verifier challenge != authorize challenge")
	}
	if got, err := kc.Get("/orgs/acme/integrations/openrouter", apiKeySecret, kmsEnv); err != nil || string(got) != issuedKey {
		t.Fatalf("openrouter PKCE sealed key = %q err=%v", got, err)
	}

	// 2. Direct API key connect seals into the exact same api_key slot.
	r = req(t, app, http.MethodPost, "/v1/provider/openrouter/connect", "beta", map[string]any{"token": sentinel})
	if r.Code != http.StatusOK {
		t.Fatalf("openrouter apikey connect want 200, got %d (%s)", r.Code, r.Body)
	}
	if got, err := kc.Get("/orgs/beta/integrations/openrouter", apiKeySecret, kmsEnv); err != nil || string(got) != sentinel {
		t.Fatalf("openrouter apikey sealed = %q err=%v", got, err)
	}
}

func TestHuggingFaceDualPathOAuthAndToken(t *testing.T) {
	const hfToken = "hf_SECRET_TEST_TOKEN_0123456789"
	const hfOAuthTok = "hf_oauth_SECRET_ACCESS_9876543210"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			_ = r.ParseForm()
			if r.PostForm.Get("code") == "bad" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"` + hfOAuthTok + `","refresh_token":"hf_ref_1","expires_in":3600,"scope":"openid profile read-repos inference-api"}`))
		case "/api/whoami-v2":
			auth := r.Header.Get("Authorization")
			if auth != "Bearer "+hfToken && auth != "Bearer "+hfOAuthTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":"hf-u1","name":"hanzo-ml"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HUGGINGFACE_API_BASE", srv.URL)

	kc := newKMS(t)
	app := newApp(t, kc)

	// 1. Unconfigured OAuth -> honest 503; hf_ token still works.
	r := req(t, app, http.MethodPost, "/v1/provider/huggingface/connect", "acme", map[string]any{})
	if r.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured hf oauth want 503, got %d (%s)", r.Code, r.Body)
	}
	r = req(t, app, http.MethodPost, "/v1/provider/huggingface/connect", "acme", map[string]any{"token": hfToken})
	if r.Code != http.StatusOK {
		t.Fatalf("hf token connect want 200, got %d (%s)", r.Code, r.Body)
	}
	if got, err := kc.Get("/orgs/acme/integrations/huggingface", apiKeySecret, kmsEnv); err != nil || string(got) != hfToken {
		t.Fatalf("hf token sealed = %q err=%v", got, err)
	}

	// 2. Configured OAuth -> authorizeUrl -> callback seals access_token into api_key + refresh_token.
	t.Setenv(huggingfaceOAuthClientIDEnv, "hf-cid")
	t.Setenv(huggingfaceOAuthClientSecretEnv, "hf-csecret")
	r = req(t, app, http.MethodPost, "/v1/provider/huggingface/connect", "beta", map[string]any{})
	if r.Code != http.StatusOK {
		t.Fatalf("configured hf oauth want 200, got %d (%s)", r.Code, r.Body)
	}
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	_ = json.Unmarshal(r.Body, &out)
	u, err := url.Parse(out.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorizeUrl: %v", err)
	}
	if u.Path != "/oauth/authorize" || u.Query().Get("client_id") != "hf-cid" {
		t.Fatalf("hf authorizeUrl = %q", out.AuthorizeURL)
	}
	if strings.Contains(out.AuthorizeURL, "hf-csecret") {
		t.Fatal("hf client secret leaked into authorize URL")
	}

	cb := "/v1/provider/huggingface/callback?code=hf-code-1&state=" + url.QueryEscape(u.Query().Get("state"))
	cbRes := req(t, app, http.MethodGet, cb, "", nil)
	if cbRes.Code != http.StatusFound {
		t.Fatalf("hf callback want 302, got %d (%s)", cbRes.Code, cbRes.Body)
	}
	if got, err := kc.Get("/orgs/beta/integrations/huggingface", apiKeySecret, kmsEnv); err != nil || string(got) != hfOAuthTok {
		t.Fatalf("hf oauth access sealed = %q err=%v", got, err)
	}
	if got, err := kc.Get("/orgs/beta/integrations/huggingface", refreshSecret, kmsEnv); err != nil || string(got) != "hf_ref_1" {
		t.Fatalf("hf oauth refresh sealed = %q err=%v", got, err)
	}
	conn, ok := ConnectionFor("beta", "huggingface", "")
	if !ok || conn.AccountLabel != "hanzo-ml" || conn.ExternalID != "hf-u1" {
		t.Fatalf("hf connection metadata = %+v ok=%v", conn, ok)
	}
}

func TestCloudflareScopesIncludeAIGateway(t *testing.T) {
	for _, want := range []string{"Account:AI Gateway:Edit", "Account:AI Gateway:Read"} {
		if !has(cloudflareScopes, want) {
			t.Errorf("cloudflareScopes missing %q", want)
		}
	}
}
