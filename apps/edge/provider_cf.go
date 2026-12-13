package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"zap-proto.io/zip"
)

const (
	cfSlug         = "cloudflare"
	cfSecretName   = "api_token"
	cfDefaultBase  = "https://api.cloudflare.com/client/v4"
	cfTimeout      = 30 * time.Second
	cfMaxBodyBytes = 4 << 20
)

var cfHTTPClient = &http.Client{Timeout: cfTimeout}

// cfAdapter implements Provider backed by an org's KMS-sealed edge token.
type cfAdapter struct{}

func init() {
	RegisterProvider(cfAdapter{})
}

func (cfAdapter) Slug() string { return cfSlug }

func (cfAdapter) Capabilities() []string {
	return []string{"zones", "analytics", "purge", "cache-rules", "tiered-cache"}
}

func (cfAdapter) Connected(ctx context.Context, org string) bool {
	tok, err := tokenFor(ctx, org, cfSlug, cfSecretName)
	return err == nil && len(bytes.TrimSpace(tok)) > 0
}

func cfBaseURL() string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("CLOUDFLARE_API_BASE")), "/"); v != "" {
		return v
	}
	return cfDefaultBase
}

func (cfAdapter) relay(ctx context.Context, org, method, path string, body any) (*Result, error) {
	tok, err := tokenFor(ctx, org, cfSlug, cfSecretName)
	if err != nil || len(bytes.TrimSpace(tok)) == 0 {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "edge provider is not connected for this org")
	}

	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, zip.ErrBadRequest("invalid request body")
		}
		rdr = bytes.NewReader(b)
	}

	reqCtx, cancel := context.WithTimeout(ctx, cfTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, cfBaseURL()+path, rdr)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "build upstream edge request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(tok)))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := cfHTTPClient.Do(req)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "upstream edge request failed")
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, cfMaxBodyBytes+1))
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "read upstream edge response failed")
	}
	if len(raw) > cfMaxBodyBytes {
		return nil, zip.Errorf(http.StatusBadGateway, "upstream edge response exceeds 4 MiB")
	}

	var env struct {
		Success bool            `json:"success"`
		Result  json.RawMessage `json:"result"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		if resp.StatusCode >= 400 {
			return nil, zip.Errorf(resp.StatusCode, "upstream edge returned HTTP %d", resp.StatusCode)
		}
		return &Result{Provider: cfSlug, Data: raw}, nil
	}
	if resp.StatusCode >= 400 || !env.Success {
		status := resp.StatusCode
		if status < 400 {
			status = http.StatusBadGateway
		}
		msg := fmt.Sprintf("upstream edge returned HTTP %d", status)
		if len(env.Errors) > 0 && env.Errors[0].Message != "" {
			msg = env.Errors[0].Message
		}
		return nil, zip.Errorf(status, "%s", msg)
	}
	out := env.Result
	if len(out) == 0 {
		out = json.RawMessage(`{}`)
	}
	return &Result{Provider: cfSlug, Data: out}, nil
}

func (a cfAdapter) ZonesList(ctx context.Context, org string, in *zonesIn) (*Result, error) {
	q := buildQuery(map[string]string{
		"page": in.Page, "per_page": in.PerPage, "name": in.Name,
		"status": in.Status, "order": in.Order, "direction": in.Direction,
	})
	return a.relay(ctx, org, http.MethodGet, "/zones"+q, nil)
}

func (a cfAdapter) ZoneGet(ctx context.Context, org, zone string) (*Result, error) {
	return a.relay(ctx, org, http.MethodGet, "/zones/"+zone, nil)
}

func (a cfAdapter) ZoneAnalytics(ctx context.Context, org, zone string, in *analyticsIn) (*Result, error) {
	q := buildQuery(map[string]string{
		"since": in.Since, "until": in.Until, "continuous": in.Continuous,
	})
	return a.relay(ctx, org, http.MethodGet, "/zones/"+zone+"/analytics/dashboard"+q, nil)
}

func (a cfAdapter) ZonePurge(ctx context.Context, org, zone string, in *PurgeRequest) (*Result, error) {
	return a.relay(ctx, org, http.MethodPost, "/zones/"+zone+"/purge_cache", in)
}

func (a cfAdapter) CacheRulesGet(ctx context.Context, org, zone string) (*Result, error) {
	return a.relay(ctx, org, http.MethodGet, "/zones/"+zone+"/rulesets/phases/http_request_cache_settings/entrypoint", nil)
}

func (a cfAdapter) CacheRulesPut(ctx context.Context, org, zone string, rules []CacheRule) (*Result, error) {
	return a.relay(ctx, org, http.MethodPut, "/zones/"+zone+"/rulesets/phases/http_request_cache_settings/entrypoint",
		map[string]any{"rules": rules})
}

func (a cfAdapter) TieredCacheGet(ctx context.Context, org, zone string) (*Result, error) {
	return a.relay(ctx, org, http.MethodGet, "/zones/"+zone+"/argo/tiered_caching", nil)
}

func (a cfAdapter) TieredCacheSet(ctx context.Context, org, zone string, in *TieredCacheRequest) (*Result, error) {
	upstream := "/zones/" + zone + "/argo/tiered_caching"
	if in.SmartTopology {
		upstream = "/zones/" + zone + "/cache/tiered_cache_smart_topology_enable"
	}
	return a.relay(ctx, org, http.MethodPatch, upstream, map[string]string{"value": in.Value})
}

func buildQuery(kv map[string]string) string {
	v := url.Values{}
	for k, val := range kv {
		if strings.TrimSpace(val) != "" {
			v.Set(k, strings.TrimSpace(val))
		}
	}
	if len(v) == 0 {
		return ""
	}
	return "?" + v.Encode()
}
