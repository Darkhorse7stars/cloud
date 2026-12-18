package provider

// aimodels.go registers the model-provider and vector-store connectors an AI
// startup reaches for beyond the anthropic/openai keys already present: each is
// a customer-held key verified live against the provider's cheapest
// authenticated read (a models list, an account/key echo, or an index list).
//
// OpenRouter and Hugging Face are registered as dual-path org-plane connectors
// (AdminOnly: false) so users can connect with EITHER an API key/token OR a
// browser OAuth2 / PKCE flow sealing into the exact same KMS slot (api_key).

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/iam/pkg/pkce"
)

const (
	openrouterProvider  = "openrouter"
	huggingfaceProvider = "huggingface"

	huggingfaceOAuthClientIDEnv     = "HUGGINGFACE_OAUTH_CLIENT_ID"
	huggingfaceOAuthClientSecretEnv = "HUGGINGFACE_OAUTH_CLIENT_SECRET"
)

// huggingfaceOAuthScopes are the OAuth2 scopes requested when connecting
// Hugging Face via the browser consent flow.
var huggingfaceOAuthScopes = []string{"openid", "profile", "read-repos", "inference-api"}

func init() {
	register(&Provider{
		ID: "gemini", Name: "Google Gemini",
		Description: "Gemini models via API key.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "gemini",
			origin:   constOrigin("GEMINI_API_BASE", "https://generativelanguage.googleapis.com"),
			path:     "/v1beta/models", place: queryAt, name: "key", minLen: 16,
		}),
	})

	register(&Provider{
		ID: "groq", Name: "Groq",
		Description: "Fast inference on open models.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "groq",
			origin:   constOrigin("GROQ_API_BASE", "https://api.groq.com"),
			path:     "/openai/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "mistral", Name: "Mistral",
		Description: "Mistral models via API key.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "mistral",
			origin:   constOrigin("MISTRAL_API_BASE", "https://api.mistral.ai"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "cohere", Name: "Cohere",
		Description: "Command models, embeddings, and rerank.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "cohere",
			origin:   constOrigin("COHERE_API_BASE", "https://api.cohere.com"),
			// /v1/models 401s a bad key. NOT /v1/check-api-key: it returns HTTP 200
			// with {"valid":false} in the BODY, which a status-only gate accepts —
			// fail-open. Do not "helpfully" switch back.
			path: "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "together", Name: "Together",
		Description: "Open models, fine-tuning, and inference.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "together",
			origin:   constOrigin("TOGETHER_API_BASE", "https://api.together.xyz"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "replicate", Name: "Replicate",
		Description: "Run and host models.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "replicate",
			origin:   constOrigin("REPLICATE_API_BASE", "https://api.replicate.com"),
			path:     "/v1/account", place: tokenAuth, minLen: 16,
		}),
	})

	// Hugging Face — dual-path connector: hf_ API token (Verify) OR browser OAuth2
	// (Authorize/Exchange/Refresh using HUGGINGFACE_OAUTH_CLIENT_ID/SECRET). Both
	// legs seal into the same primary KMS coordinate (api_key).
	register(&Provider{
		ID:           huggingfaceProvider,
		Name:         "Hugging Face",
		Description:  "Models, datasets, and inference via OAuth2 or hf_ access token.",
		Category:     "AI",
		Kind:         apiKeyKind,
		AdminOnly:    false,
		Scopes:       huggingfaceOAuthScopes,
		RedirectPath: callbackPath(huggingfaceProvider),
		Secrets:      []string{apiKeySecret, refreshSecret},
		Configured:   func() bool { return true },
		Creds:        huggingfaceCreds,
		Authorize:    huggingfaceAuthorize,
		Exchange:     huggingfaceExchange,
		Refresh:      huggingfaceRefresh,
		Verify: keyVerify(keySpec{
			provider: huggingfaceProvider,
			origin:   constOrigin("HUGGINGFACE_API_BASE", "https://huggingface.co"),
			path:     "/api/whoami-v2", place: bearer, minLen: 8, prefix: "hf_",
		}),
	})

	// OpenRouter — dual-path connector: API key (Verify) OR 1-click OAuth PKCE
	// (Authorize/Exchange, no client secret required). Both legs seal the
	// resulting OpenRouter API key into the exact same KMS slot (api_key).
	register(&Provider{
		ID:             openrouterProvider,
		Name:           "OpenRouter",
		Description:    "One key, many model providers — connect via 1-click OAuth PKCE or API key.",
		Category:       "AI",
		Kind:           apiKeyKind,
		AdminOnly:      false,
		RedirectPath:   callbackPath(openrouterProvider),
		Secrets:        []string{apiKeySecret},
		Configured:     func() bool { return true },
		Creds:          func() OAuthConfig { return OAuthConfig{} },
		AuthorizeReady: func() bool { return true },
		Authorize:      openrouterAuthorize,
		Exchange:       openrouterExchange,
		Verify: keyVerify(keySpec{
			provider: openrouterProvider,
			origin:   constOrigin("OPENROUTER_API_BASE", "https://openrouter.ai"),
			path:     "/api/v1/auth/key", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "xai", Name: "xAI",
		Description: "Grok models via API key.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "xai",
			origin:   constOrigin("XAI_API_BASE", "https://api.x.ai"),
			path:     "/v1/api-key", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "fireworks", Name: "Fireworks",
		Description: "Fast inference on open models.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "fireworks",
			origin:   constOrigin("FIREWORKS_API_BASE", "https://api.fireworks.ai"),
			path:     "/inference/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "deepseek", Name: "DeepSeek",
		Description: "DeepSeek models via API key.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "deepseek",
			origin:   constOrigin("DEEPSEEK_API_BASE", "https://api.deepseek.com"),
			path:     "/user/balance", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "perplexity", Name: "Perplexity",
		Description: "Sonar search-grounded models via API key.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "perplexity",
			origin:   constOrigin("PERPLEXITY_API_BASE", "https://api.perplexity.ai"),
			path:     "/async/chat/completions", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "cerebras", Name: "Cerebras",
		Description: "Ultra-fast wafer-scale LLM inference.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "cerebras",
			origin:   constOrigin("CEREBRAS_API_BASE", "https://api.cerebras.ai"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "sambanova", Name: "SambaNova",
		Description: "Fast open-model inference on SambaNova Cloud.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "sambanova",
			origin:   constOrigin("SAMBANOVA_API_BASE", "https://api.sambanova.ai"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "nvidia-nim", Name: "NVIDIA NIM",
		Description: "NVIDIA NIM microservices and foundation models.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "nvidia-nim",
			origin:   constOrigin("NVIDIA_NIM_API_BASE", "https://integrate.api.nvidia.com"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "moonshot", Name: "Moonshot AI",
		Description: "Kimi models via Moonshot API key.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "moonshot",
			origin:   constOrigin("MOONSHOT_API_BASE", "https://api.moonshot.ai"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "minimax", Name: "MiniMax",
		Description: "MiniMax text, audio, and video models.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "minimax",
			origin:   constOrigin("MINIMAX_API_BASE", "https://api.minimax.io"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "zhipu", Name: "Zhipu AI (GLM)",
		Description: "GLM models via BigModel API key.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "zhipu",
			origin:   constOrigin("ZHIPU_API_BASE", "https://open.bigmodel.cn"),
			path:     "/api/paas/v4/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "dashscope", Name: "Alibaba DashScope (Qwen)",
		Description: "Qwen models via Alibaba Cloud Model Studio.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "dashscope",
			origin:   constOrigin("DASHSCOPE_API_BASE", "https://dashscope-intl.aliyuncs.com"),
			path:     "/compatible-mode/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "baseten", Name: "Baseten",
		Description: "Dedicated model inference and serverless GPUs.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "baseten",
			origin:   constOrigin("BASETEN_API_BASE", "https://api.baseten.co"),
			path:     "/v1/models", place: headerAt, name: "Authorization", scheme: "Api-Key", minLen: 16,
		}),
	})

	register(&Provider{
		ID: "modal", Name: "Modal",
		Description: "Serverless GPU compute and model endpoints.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "modal",
			origin:   constOrigin("MODAL_API_BASE", "https://api.modal.com"),
			path:     "/v1/apps", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "runpod", Name: "RunPod",
		Description: "Serverless GPU endpoints and pods.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "runpod",
			origin:   constOrigin("RUNPOD_API_BASE", "https://rest.runpod.io"),
			path:     "/v1/pods", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "lambda", Name: "Lambda",
		Description: "Lambda Inference API and GPU cloud.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "lambda",
			origin:   constOrigin("LAMBDA_API_BASE", "https://api.lambda.ai"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "nebius", Name: "Nebius AI Studio",
		Description: "Open foundation models on Nebius GPU infrastructure.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "nebius",
			origin:   constOrigin("NEBIUS_API_BASE", "https://api.studio.nebius.com"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "siliconflow", Name: "SiliconFlow",
		Description: "Fast inference for open language and multimodal models.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "siliconflow",
			origin:   constOrigin("SILICONFLOW_API_BASE", "https://api.siliconflow.com"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "hyperbolic", Name: "Hyperbolic",
		Description: "Open-access AI inference and decentralized GPUs.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "hyperbolic",
			origin:   constOrigin("HYPERBOLIC_API_BASE", "https://api.hyperbolic.xyz"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "novita", Name: "Novita AI",
		Description: "LLM, image, and video inference API.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "novita",
			origin:   constOrigin("NOVITA_API_BASE", "https://api.novita.ai"),
			path:     "/v3/openai/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "fal", Name: "fal.ai",
		Description: "Generative media inference for image, video, and audio models.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "fal",
			origin:   constOrigin("FAL_API_BASE", "https://api.fal.ai"),
			path:     "/v1/models", place: headerAt, name: "Authorization", scheme: "Key", minLen: 16,
		}),
	})

	register(&Provider{
		ID: "elevenlabs", Name: "ElevenLabs",
		Description: "Voice synthesis, cloning, and audio intelligence.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "elevenlabs",
			origin:   constOrigin("ELEVENLABS_API_BASE", "https://api.elevenlabs.io"),
			path:     "/v1/user", place: headerAt, name: "xi-api-key", minLen: 16,
		}),
	})

	register(&Provider{
		ID: "voyage", Name: "Voyage AI",
		Description: "Domain-specific embeddings and rerankers.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "voyage",
			origin:   constOrigin("VOYAGE_API_BASE", "https://api.voyageai.com"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "jina", Name: "Jina AI",
		Description: "Embeddings, rerankers, and web reader models.",
		Category:    "AI", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "jina",
			origin:   constOrigin("JINA_API_BASE", "https://api.jina.ai"),
			path:     "/v1/models", place: bearer, minLen: 16,
		}),
	})

	register(&Provider{
		ID: "pinecone", Name: "Pinecone",
		Description: "Managed vector database.",
		Category:    "Data", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "pinecone",
			origin:   constOrigin("PINECONE_API_BASE", "https://api.pinecone.io"),
			path:     "/indexes", place: headerAt, name: "Api-Key", minLen: 16,
			extra: map[string]string{"X-Pinecone-API-Version": "2024-10"},
		}),
	})
}

// ── OpenRouter 1-click OAuth PKCE ──────────────────────────────────────────────

var (
	openrouterFallbackOnce   sync.Once
	openrouterFallbackSecret []byte
)

func openrouterBase() string {
	if v := envBase("OPENROUTER_API_BASE"); v != "" {
		return v
	}
	return "https://openrouter.ai"
}

// openrouterPKCEVerifier computes a 43-character RFC-7636 PKCE verifier bound
// to this deployment's secret state key (or OPENROUTER_PKCE_SECRET when set).
// Only its S256 challenge rides the public authorize URL; the verifier stays
// server-side and is sent on the POST /api/v1/auth/keys exchange.
func openrouterPKCEVerifier() string {
	var seed []byte
	switch {
	case env.Or("OPENROUTER_PKCE_SECRET", "") != "":
		seed = []byte(env.Or("OPENROUTER_PKCE_SECRET", ""))
	case mounted != nil && len(mounted.State.stateKey) > 0:
		seed = mounted.State.stateKey
	default:
		openrouterFallbackOnce.Do(func() {
			b := make([]byte, 32)
			_, _ = rand.Read(b)
			openrouterFallbackSecret = b
		})
		seed = openrouterFallbackSecret
	}
	h := sha256.New()
	_, _ = h.Write(seed)
	_, _ = h.Write([]byte("|hanzo-openrouter-pkce-v1"))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// openrouterAuthorize builds OpenRouter's 1-click PKCE consent URL. OpenRouter
// redirects back to callback_url with &code=<code>, so the signed CSRF state is
// carried on callback_url and arrives back at /v1/provider/openrouter/callback.
func openrouterAuthorize(_ OAuthConfig, redirectURI, state string) (string, error) {
	cb := redirectURI + "?state=" + url.QueryEscape(state)
	q := url.Values{
		"callback_url":          {cb},
		"code_challenge":        {pkce.Challenge(openrouterPKCEVerifier())},
		"code_challenge_method": {"S256"},
	}
	return openrouterBase() + "/auth?" + q.Encode(), nil
}

// openrouterExchange trades OpenRouter's PKCE authorization code for a scoped
// user API key via POST /api/v1/auth/keys and seals it under api_key.
func openrouterExchange(ctx context.Context, _ OAuthConfig, _, code string) (*ExchangeResult, error) {
	payload, err := json.Marshal(map[string]string{
		"code":                  code,
		"code_verifier":         openrouterPKCEVerifier(),
		"code_challenge_method": "S256",
	})
	if err != nil {
		return nil, fmt.Errorf("openrouter oauth: encode request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, openrouterBase()+"/api/v1/auth/keys", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("openrouter oauth: build request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := authClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openrouter oauth exchange failed")
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return nil, fmt.Errorf("openrouter oauth read failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("openrouter oauth exchange rejected (%d)", resp.StatusCode)
	}
	var out struct {
		Key    string `json:"key"`
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("openrouter oauth: malformed response")
	}
	key := strings.TrimSpace(out.Key)
	if key == "" {
		return nil, fmt.Errorf("openrouter oauth: empty key returned")
	}
	label := strings.TrimSpace(out.UserID)
	if label == "" {
		label = "OpenRouter"
	}
	return &ExchangeResult{
		Tokens:       map[string]string{apiKeySecret: key},
		ExternalID:   strings.TrimSpace(out.UserID),
		AccountLabel: label,
	}, nil
}

// ── Hugging Face dual-path OAuth2 ──────────────────────────────────────────────

func huggingfaceBase() string {
	if v := envBase("HUGGINGFACE_API_BASE"); v != "" {
		return v
	}
	return "https://huggingface.co"
}

func huggingfaceCreds() OAuthConfig {
	return OAuthConfig{
		ClientID:     env.Or(huggingfaceOAuthClientIDEnv, ""),
		ClientSecret: env.Or(huggingfaceOAuthClientSecretEnv, ""),
	}
}

func huggingfaceAuthorize(creds OAuthConfig, redirectURI, state string) (string, error) {
	q := url.Values{
		"client_id":     {creds.ClientID},
		"redirect_uri":  {redirectURI},
		"response_type": {"code"},
		"scope":         {strings.Join(huggingfaceOAuthScopes, " ")},
		"state":         {state},
	}
	return huggingfaceBase() + "/oauth/authorize?" + q.Encode(), nil
}

type huggingfaceTokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

func huggingfaceExchange(ctx context.Context, creds OAuthConfig, redirectURI, code string) (*ExchangeResult, error) {
	if strings.TrimSpace(creds.ClientSecret) == "" {
		return nil, fmt.Errorf("huggingface oauth is not fully configured: %s is not set", huggingfaceOAuthClientSecretEnv)
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
	}
	var r huggingfaceTokenResp
	if err := oauthPostForm(ctx, huggingfaceProvider, huggingfaceBase()+"/oauth/token", nil, form, &r); err != nil {
		return nil, err
	}
	if r.Error != "" {
		return nil, fmt.Errorf("huggingface oauth token error: %s", r.Error)
	}
	tok := strings.TrimSpace(r.AccessToken)
	if tok == "" {
		return nil, fmt.Errorf("huggingface oauth returned no access_token")
	}
	tokens := map[string]string{apiKeySecret: tok}
	if rt := strings.TrimSpace(r.RefreshToken); rt != "" {
		tokens[refreshSecret] = rt
	}
	extID, label := huggingfaceWhoami(ctx, tok)
	if label == "" {
		label = "Hugging Face"
	}
	scopes := strings.Fields(r.Scope)
	if len(scopes) == 0 {
		scopes = huggingfaceOAuthScopes
	}
	var expiresAt int64
	if r.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(r.ExpiresIn) * time.Second).Unix()
	}
	return &ExchangeResult{
		Tokens:       tokens,
		ExternalID:   extID,
		AccountLabel: label,
		Scopes:       scopes,
		ExpiresAt:    expiresAt,
	}, nil
}

func huggingfaceRefresh(ctx context.Context, refresh string) (*ExchangeResult, error) {
	creds := huggingfaceCreds()
	if strings.TrimSpace(creds.ClientID) == "" || strings.TrimSpace(creds.ClientSecret) == "" {
		return nil, fmt.Errorf("huggingface oauth is not configured for refresh")
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
	}
	var r huggingfaceTokenResp
	if err := oauthPostForm(ctx, huggingfaceProvider, huggingfaceBase()+"/oauth/token", nil, form, &r); err != nil {
		return nil, err
	}
	if r.Error != "" || strings.TrimSpace(r.AccessToken) == "" {
		return nil, fmt.Errorf("huggingface token refresh refused: %s", r.Error)
	}
	tokens := map[string]string{apiKeySecret: strings.TrimSpace(r.AccessToken), refreshSecret: refresh}
	if rt := strings.TrimSpace(r.RefreshToken); rt != "" {
		tokens[refreshSecret] = rt
	}
	var expiresAt int64
	if r.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(r.ExpiresIn) * time.Second).Unix()
	}
	return &ExchangeResult{
		Tokens:    tokens,
		Scopes:    strings.Fields(r.Scope),
		ExpiresAt: expiresAt,
	}, nil
}

func huggingfaceWhoami(ctx context.Context, token string) (id, name string) {
	var out struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Fullname string `json:"fullname"`
	}
	headers := map[string]string{"Authorization": "Bearer " + token}
	if err := oauthGetJSON(ctx, huggingfaceProvider, huggingfaceBase()+"/api/whoami-v2", headers, &out); err != nil {
		return "", ""
	}
	label := strings.TrimSpace(out.Name)
	if label == "" {
		label = strings.TrimSpace(out.Fullname)
	}
	return strings.TrimSpace(out.ID), label
}
