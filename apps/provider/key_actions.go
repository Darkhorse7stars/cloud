package provider

// key_actions.go turns every declarative keySpec api_key connector into a real,
// runnable connector (in both provider.WithActions() and script.Run /
// POST /v1/auto/provider/:id/run). Every request is anchored to the provider's
// own keySpec.origin and authenticated with applyAuth, keeping credentials
// token-free in all errors and never permitting caller-supplied host overrides.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/hanzoai/cloud/script"
)

var (
	keySpecsMu sync.RWMutex
	keySpecs   = map[string]keySpec{}
)

func registerKeySpec(sp keySpec) {
	if sp.provider == "" {
		return
	}
	keySpecsMu.Lock()
	keySpecs[sp.provider] = sp
	keySpecsMu.Unlock()
	script.RegisterNative(sp.provider, func(ctx context.Context, org, action string, auth any, props map[string]any) (any, error) {
		return runNativeKeyAction(ctx, org, sp, action, auth, props)
	})
}

// attachKeyActions attaches native Go actions to every registered keySpec
// api_key connector without displacing existing actions or colliding on MCP
// tool names. Called under pieces.Lock from withPieces.
func attachKeyActions(tools map[string]bool) {
	keySpecsMu.RLock()
	ids := make([]string, 0, len(keySpecs))
	for id := range keySpecs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	specs := make([]keySpec, 0, len(ids))
	for _, id := range ids {
		specs = append(specs, keySpecs[id])
	}
	keySpecsMu.RUnlock()

	for _, sp := range specs {
		// GitHub is an App install, not a customer-held API key: it keeps its
		// own credential path and offers no generic API request.
		if sp.provider == "github" {
			continue
		}
		p, ok := registry[sp.provider]
		if !ok {
			continue
		}
		if p.Actions == nil {
			p.Actions = map[string]*Action{}
		}
		for _, a := range nativeActionsForKeySpec(sp) {
			if _, exists := p.Actions[a.Name]; exists {
				continue
			}
			tool := sp.provider + "_" + a.Name
			if tools[tool] {
				continue
			}
			tools[tool] = true
			p.Actions[a.Name] = a
		}
	}
}

func nativeActionsForKeySpec(sp keySpec) []*Action {
	actions := []*Action{
		{
			Name:        "api_request",
			DisplayName: "API Request",
			Description: fmt.Sprintf("Send an authenticated HTTP request to %s using the organization's connected API key.", sp.provider),
			Props: []PropSpec{
				{Name: "method", DisplayName: "Method", Type: "string", Description: "HTTP method: GET, POST, PUT, PATCH, or DELETE (defaults to GET)."},
				{Name: "path", DisplayName: "Path", Type: "string", Required: true, Description: "API path starting with '/' (anchored to the provider's base URL)."},
				{Name: "query", DisplayName: "Query Parameters", Type: "object", Description: "Optional URL query parameters."},
				{Name: "headers", DisplayName: "Headers", Type: "object", Description: "Optional non-auth request headers."},
				{Name: "body", DisplayName: "Body", Type: "object", Description: "Optional JSON request body."},
				{Name: "accountId", DisplayName: "Account ID", Type: "string", Description: "Optional store domain or account ID override."},
			},
			Run: func(ctx context.Context, rc RunContext) (any, error) {
				tok, acct, err := resolveKeyActionCred(rc.Org, sp, rc.Input, rc.Token)
				if err != nil {
					return nil, err
				}
				return execKeySpecRequest(ctx, sp, tok, acct, rc.Input)
			},
		},
	}

	// Shopify already has richer native actions registered by apps/auto
	// (list_orders, list_products, get_order, …). Their names stay theirs;
	// script.Run still accepts the convenience names through runNativeKeyAction.

	return actions
}

func execShopifyList(ctx context.Context, sp keySpec, tok, acct, endpoint string, props map[string]any, withStatus bool) (any, error) {
	q := map[string]any{}
	if withStatus {
		status := strings.TrimSpace(strVal(props["status"]))
		if status == "" {
			status = "any"
		}
		q["status"] = status
	}
	if lim := intVal(props["limit"]); lim > 0 {
		if lim > 250 {
			lim = 250
		}
		q["limit"] = strconv.Itoa(lim)
	} else {
		q["limit"] = "50"
	}
	return execKeySpecRequest(ctx, sp, tok, acct, map[string]any{
		"method": http.MethodGet,
		"path":   endpoint,
		"query":  q,
	})
}

func runNativeKeyAction(ctx context.Context, org string, sp keySpec, action string, auth any, props map[string]any) (any, error) {
	if props == nil {
		props = map[string]any{}
	}
	tok, acct, err := resolveNativeAuth(ctx, org, sp, auth, props)
	if err != nil {
		return nil, err
	}
	switch action {
	case "api_request", "custom_api_call":
		return execKeySpecRequest(ctx, sp, tok, acct, props)
	case "get_shop":
		if sp.provider == "shopify" {
			return execKeySpecRequest(ctx, sp, tok, acct, map[string]any{
				"method": http.MethodGet,
				"path":   "/admin/api/2024-10/shop.json",
			})
		}
	case "list_orders", "get_orders":
		if sp.provider == "shopify" {
			return execShopifyList(ctx, sp, tok, acct, "/admin/api/2024-10/orders.json", props, true)
		}
	case "list_products", "get_products":
		if sp.provider == "shopify" {
			return execShopifyList(ctx, sp, tok, acct, "/admin/api/2024-10/products.json", props, false)
		}
	}
	return nil, fmt.Errorf("unknown action %q on provider %q", action, sp.provider)
}

func resolveKeyActionCred(org string, sp keySpec, props map[string]any, tokFn func(string) ([]byte, error)) (string, string, error) {
	slot := sp.secret
	if slot == "" {
		slot = apiKeySecret
	}
	if tokFn == nil {
		return "", "", fmt.Errorf("%s: credential resolver unavailable", sp.provider)
	}
	raw, err := tokFn(slot)
	if err != nil {
		return "", "", err
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", "", fmt.Errorf("%s: empty credential", sp.provider)
	}
	acct := accountFromProps(props)
	if acct == "" && org != "" {
		acct = storedAccountID(org, sp.provider)
	}
	return tok, acct, nil
}

func resolveNativeAuth(ctx context.Context, org string, sp keySpec, auth any, props map[string]any) (string, string, error) {
	acct := accountFromProps(props)
	var tok string
	switch v := auth.(type) {
	case string:
		tok = strings.TrimSpace(v)
	case map[string]any:
		for _, k := range []string{"token", "apiKey", "api_key", "adminToken", "accessToken", "secret", "key"} {
			if s := strings.TrimSpace(strVal(v[k])); s != "" {
				tok = s
				break
			}
		}
		if acct == "" {
			acct = accountFromProps(v)
		}
	}
	if tok == "" && org != "" && mounted != nil && mounted.State.kms != nil {
		slot := sp.secret
		if slot == "" {
			slot = apiKeySecret
		}
		if conns := Connections(org, sp.provider); len(conns) > 0 {
			c := conns[0]
			if acct == "" {
				acct = strings.TrimSpace(c.ExternalID)
			}
			if path := custodyPath(registry[sp.provider], org, c.Label); path != "" {
				if raw, err := mounted.State.kms.GetSecret(ctx, kmsRef(path, slot)); err == nil {
					tok = strings.TrimSpace(string(raw))
				}
			}
		}
	}
	if acct == "" && org != "" {
		acct = storedAccountID(org, sp.provider)
	}
	if tok == "" {
		return "", "", fmt.Errorf("%s: credential is required", sp.provider)
	}
	return tok, acct, nil
}

func storedAccountID(org, providerID string) string {
	for _, c := range Connections(org, providerID) {
		if id := strings.TrimSpace(c.ExternalID); id != "" {
			return id
		}
	}
	return ""
}

func accountFromProps(m map[string]any) string {
	if m == nil {
		return ""
	}
	for _, k := range []string{"accountId", "account_id", "shop", "shopName", "shop_name", "domain", "store"} {
		if s := strings.TrimSpace(strVal(m[k])); s != "" {
			return s
		}
	}
	return ""
}

func execKeySpecRequest(ctx context.Context, sp keySpec, token, accountID string, props map[string]any) (any, error) {
	method := strings.ToUpper(strings.TrimSpace(strVal(props["method"])))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return nil, fmt.Errorf("%s: unsupported HTTP method %q", sp.provider, method)
	}

	reqPath := strings.TrimSpace(strVal(props["path"]))
	if reqPath == "" {
		reqPath = strings.TrimSpace(strVal(props["url"]))
	}
	if reqPath == "" || !strings.HasPrefix(reqPath, "/") || strings.HasPrefix(reqPath, "//") || strings.Contains(reqPath, "://") || strings.Contains(reqPath, "..") {
		return nil, fmt.Errorf("%s: path must be a relative path starting with '/'", sp.provider)
	}

	in := VerifyInput{Token: token, AccountID: accountID}
	origin, err := sp.origin(in)
	if err != nil {
		return nil, err
	}
	if strings.Contains(reqPath, accountToken) {
		acct := strings.TrimSpace(accountID)
		if acct == "" {
			return nil, fmt.Errorf("%s needs an account identifier", sp.provider)
		}
		reqPath = strings.ReplaceAll(reqPath, accountToken, url.PathEscape(acct))
	}

	parsed, err := url.Parse(strings.TrimRight(origin, "/") + reqPath)
	if err != nil {
		return nil, fmt.Errorf("%s: invalid request path", sp.provider)
	}
	q := parsed.Query()
	if qm, ok := props["query"].(map[string]any); ok {
		for k, v := range qm {
			if s := strVal(v); s != "" {
				q.Set(k, s)
			}
		}
	}
	if sp.place == queryAt {
		q.Set(sp.name, token)
	}
	parsed.RawQuery = q.Encode()

	var body io.Reader
	hasBody := false
	if b, ok := props["body"]; ok && b != nil {
		switch bv := b.(type) {
		case string:
			body = strings.NewReader(bv)
			hasBody = true
		default:
			raw, err := json.Marshal(bv)
			if err != nil {
				return nil, fmt.Errorf("%s: encode body: %w", sp.provider, err)
			}
			body = bytes.NewReader(raw)
			hasBody = true
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, parsed.String(), body)
	if err != nil {
		return nil, fmt.Errorf("%s: build request", sp.provider)
	}
	for k, v := range sp.extra {
		req.Header.Set(k, v)
	}
	if hm, ok := props["headers"].(map[string]any); ok {
		for k, v := range hm {
			if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Host") || (sp.name != "" && strings.EqualFold(k, sp.name)) {
				continue
			}
			if s := strVal(v); s != "" {
				req.Header.Set(k, s)
			}
		}
	}
	if hasBody && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	applyAuth(req, sp, token, in)

	resp, err := authClient.Do(req)
	if err != nil {
		// Unwrapped to guarantee query-placed API keys never leak via *url.Error.
		return nil, fmt.Errorf("%s request failed", sp.provider)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: read response failed", sp.provider)
	}

	var decoded any
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &decoded); err != nil {
			decoded = string(raw)
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("%s %s %s returned HTTP %d", sp.provider, method, parsed.Path, resp.StatusCode)
	}
	return map[string]any{
		"status": resp.StatusCode,
		"body":   decoded,
	}, nil
}

func strVal(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	default:
		return ""
	}
}

func intVal(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}
