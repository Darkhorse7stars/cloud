package edge

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"

	"hanzo.ai/cloud/apps/provider"
	"zap-proto.io/zip"
)

// tokenFor is the single entry point to per-org KMS-sealed edge provider tokens.
// Package var only for unit-test injection; production always uses provider.TokenFor.
var tokenFor = provider.TokenFor

// Result wraps a provider response body for typed zip handlers.
type Result struct {
	Provider string          `json:"provider"`
	Data     json.RawMessage `json:"data"`
}

// ProviderStatus reports one registered edge provider adapter and whether the
// caller's org currently has credentials connected in Hanzo KMS.
type ProviderStatus struct {
	Provider     string   `json:"provider"`
	Connected    bool     `json:"connected"`
	Capabilities []string `json:"capabilities"`
}

// ProvidersOut lists registered edge providers for the caller's org.
type ProvidersOut struct {
	Default   string           `json:"default,omitempty"`
	Providers []ProviderStatus `json:"providers"`
}

// PurgeRequest is a provider-agnostic cache invalidation selector.
// Exactly one of Everything or Files must be set.
type PurgeRequest struct {
	Everything bool     `json:"purge_everything,omitempty"`
	Files      []string `json:"files,omitempty"`
}

// CacheRule is a single edge cache policy rule.
type CacheRule struct {
	// Action identifies the cache rule action (e.g. "set_cache_settings").
	Action string `json:"action"`
	// Enabled toggles the rule without removing it.
	Enabled bool `json:"enabled"`
	// Description is a human-readable summary of the rule.
	Description string `json:"description,omitempty"`
	// Expression is the edge filter expression (<= 4096 bytes).
	Expression string `json:"expression"`
	// ActionParameters carries provider cache settings (TTL, cache key, stale policy).
	ActionParameters json.RawMessage `json:"action_parameters"`
}

// TieredCacheRequest toggles tiered edge caching on a zone.
type TieredCacheRequest struct {
	Value         string `json:"value"`
	SmartTopology bool   `json:"smart_topology,omitempty"`
}

// Provider is the pluggable backend contract for Hanzo Edge (/v1/edge).
// Any CDN/edge vendor or native Hanzo Edge runtime implements this interface.
type Provider interface {
	Slug() string
	Capabilities() []string
	Connected(ctx context.Context, org string) bool
	ZonesList(ctx context.Context, org string, in *zonesIn) (*Result, error)
	ZoneGet(ctx context.Context, org, zone string) (*Result, error)
	ZoneAnalytics(ctx context.Context, org, zone string, in *analyticsIn) (*Result, error)
	ZonePurge(ctx context.Context, org, zone string, in *PurgeRequest) (*Result, error)
	CacheRulesGet(ctx context.Context, org, zone string) (*Result, error)
	CacheRulesPut(ctx context.Context, org, zone string, rules []CacheRule) (*Result, error)
	TieredCacheGet(ctx context.Context, org, zone string) (*Result, error)
	TieredCacheSet(ctx context.Context, org, zone string, in *TieredCacheRequest) (*Result, error)
}

var (
	regMu     sync.RWMutex
	providers = map[string]Provider{}
)

// RegisterProvider registers a pluggable Edge provider adapter by slug.
func RegisterProvider(p Provider) {
	if p == nil || strings.TrimSpace(p.Slug()) == "" {
		return
	}
	regMu.Lock()
	providers[strings.ToLower(strings.TrimSpace(p.Slug()))] = p
	regMu.Unlock()
}

// unregisterProvider removes a provider (test helper).
func unregisterProvider(slug string) {
	regMu.Lock()
	delete(providers, strings.ToLower(strings.TrimSpace(slug)))
	regMu.Unlock()
}

// registeredProviders returns all registered adapters in deterministic slug order.
func registeredProviders() []Provider {
	regMu.RLock()
	defer regMu.RUnlock()
	slugs := make([]string, 0, len(providers))
	for k := range providers {
		slugs = append(slugs, k)
	}
	sort.Strings(slugs)
	out := make([]Provider, 0, len(slugs))
	for _, k := range slugs {
		out = append(out, providers[k])
	}
	return out
}

func resolveProvider(ctx context.Context, org, requested string) (Provider, error) {
	req := strings.ToLower(strings.TrimSpace(requested))
	regMu.RLock()
	defer regMu.RUnlock()

	if req != "" {
		p, ok := providers[req]
		if !ok {
			return nil, zip.ErrBadRequest("unknown edge provider: " + req)
		}
		if !p.Connected(ctx, org) {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "edge provider %s is not connected for this org", req)
		}
		return p, nil
	}

	if def := strings.ToLower(strings.TrimSpace(os.Getenv("HANZO_EDGE_PROVIDER"))); def != "" {
		if p, ok := providers[def]; ok && p.Connected(ctx, org) {
			return p, nil
		}
	}

	// Deterministic priority: prefer connected provider in sorted slug order.
	slugs := make([]string, 0, len(providers))
	for k := range providers {
		slugs = append(slugs, k)
	}
	sort.Strings(slugs)
	for _, k := range slugs {
		if p := providers[k]; p.Connected(ctx, org) {
			return p, nil
		}
	}
	return nil, zip.Errorf(http.StatusServiceUnavailable, "no edge provider is connected for this org")
}
