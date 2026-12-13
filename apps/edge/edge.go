package edge

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	actingOrgHeader       = "X-Hanzo-Acting-Org"
	maxPurgeFiles         = 30
	maxCacheRuleExprBytes = 4096
)

var zoneIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{1,127}$`)

type state struct{}

// Use mounts the Hanzo Edge control plane at /v1/edge.
func Use(app cloud.Router, deps cloud.Deps) error {
	return cloud.Use(app, deps, "edge",
		func(cloud.Base) (state, error) { return state{}, nil },
		routes)
}

type ops struct{ s *cloud.Service[state] }

//go:generate go run zap-proto.io/zip/cmd/zipdoc

func routes(app cloud.Router, s *cloud.Service[state]) {
	o := ops{s: s}
	g := app.Group("/v1/edge")
	g.Use(cloud.Bridge())

	g.Get("/providers", o.providersList)
	g.Get("/zones", o.zonesList)
	g.Get("/zones/:zone", o.zoneGet)
	g.Get("/zones/:zone/analytics", o.zoneAnalytics)
	g.Post("/zones/:zone/purge", o.zonePurge)
	g.Get("/zones/:zone/cache-rules", o.zoneCacheRulesGet)
	g.Put("/zones/:zone/cache-rules", o.zoneCacheRulesPut)
	g.Get("/zones/:zone/tiered-cache", o.zoneTieredCacheGet)
	g.Patch("/zones/:zone/tiered-cache", o.zoneTieredCacheSet)
}

func requestedProvider(ctx context.Context, explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if c, ok := cloud.Request(ctx); ok {
		if q := strings.TrimSpace(c.Query("provider")); q != "" {
			return q
		}
		if h := strings.TrimSpace(c.Header("X-Edge-Provider")); h != "" {
			return h
		}
	}
	return ""
}

func (ops) authRead(ctx context.Context, explicitProvider string) (Provider, string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, "", err
	}
	p, err := resolveProvider(ctx, org, requestedProvider(ctx, explicitProvider))
	if err != nil {
		return nil, org, err
	}
	if c, ok := cloud.Request(ctx); ok {
		c.SetHeader(actingOrgHeader, org)
	}
	return p, org, nil
}

func (o ops) authWrite(ctx context.Context, explicitProvider string) (Provider, string, error) {
	c, ok := cloud.Request(ctx)
	if !ok || !principal.IsOrgAdmin(c) {
		return nil, "", zip.ErrForbidden("this action requires org admin")
	}
	return o.authRead(ctx, explicitProvider)
}

func validZone(raw string) (string, error) {
	z := strings.TrimSpace(raw)
	if !zoneIDRE.MatchString(z) || strings.Contains(z, "..") {
		return "", zip.ErrBadRequest("zone id is invalid")
	}
	return z, nil
}

// ProvidersList lists registered Hanzo Edge provider adapters and reports which
// ones have KMS credentials connected for the caller's org. Any org member may read.
func (ops) providersList(ctx context.Context, _ *struct{}) (*ProvidersOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	all := registeredProviders()
	out := &ProvidersOut{
		Default:   strings.ToLower(strings.TrimSpace(os.Getenv("HANZO_EDGE_PROVIDER"))),
		Providers: make([]ProviderStatus, 0, len(all)),
	}
	for _, p := range all {
		conn := p.Connected(ctx, org)
		out.Providers = append(out.Providers, ProviderStatus{
			Provider:     p.Slug(),
			Connected:    conn,
			Capabilities: p.Capabilities(),
		})
		if out.Default == "" && conn {
			out.Default = p.Slug()
		}
	}
	return out, nil
}

type zonesIn struct {
	// Provider optionally selects a specific connected edge provider adapter.
	Provider string `json:"provider"`
	// Page is the 1-based page number.
	Page string `json:"page"`
	// PerPage bounds results per page.
	PerPage string `json:"per_page"`
	// Name filters zones by domain name.
	Name string `json:"name"`
	// Status filters zones by status (active, pending, etc.).
	Status string `json:"status"`
	// Order and Direction control sorting.
	Order     string `json:"order"`
	Direction string `json:"direction"`
}

// ZonesList lists the edge zones visible to the org's configured edge provider.
// Any org member may read. DNS record management remains on /v1/dns.
func (o ops) zonesList(ctx context.Context, in *zonesIn) (*Result, error) {
	p, org, err := o.authRead(ctx, in.Provider)
	if err != nil {
		return nil, err
	}
	return p.ZonesList(ctx, org, in)
}

type zoneRef struct {
	// Zone is the edge zone identifier from the URL path.
	Zone string `json:"zone"`
	// Provider optionally selects a specific connected edge provider adapter.
	Provider string `json:"provider"`
}

// ZoneGet reads one edge zone from the org's configured edge provider. Any org
// member may read.
func (o ops) zoneGet(ctx context.Context, in *zoneRef) (*Result, error) {
	p, org, err := o.authRead(ctx, in.Provider)
	if err != nil {
		return nil, err
	}
	zone, err := validZone(in.Zone)
	if err != nil {
		return nil, err
	}
	return p.ZoneGet(ctx, org, zone)
}

type analyticsIn struct {
	// Zone is the edge zone identifier from the URL path.
	Zone string `json:"zone"`
	// Provider optionally selects a specific connected edge provider adapter.
	Provider string `json:"provider"`
	// Since and Until bound the analytics window.
	Since string `json:"since"`
	Until string `json:"until"`
	// Continuous requests only fully aggregated buckets.
	Continuous string `json:"continuous"`
}

// ZoneAnalytics reads traffic and cache analytics for an edge zone. Any org
// member may read.
func (o ops) zoneAnalytics(ctx context.Context, in *analyticsIn) (*Result, error) {
	p, org, err := o.authRead(ctx, in.Provider)
	if err != nil {
		return nil, err
	}
	zone, err := validZone(in.Zone)
	if err != nil {
		return nil, err
	}
	return p.ZoneAnalytics(ctx, org, zone, in)
}

type purgeIn struct {
	// Zone is the edge zone identifier from the URL path.
	Zone string `json:"zone"`
	// Provider optionally selects a specific connected edge provider adapter.
	Provider string `json:"provider"`
	// Everything invalidates the entire zone edge cache.
	Everything bool `json:"purge_everything"`
	// Files invalidates up to 30 exact URLs.
	Files []string `json:"files"`
}

// ZonePurge invalidates edge cache entries for a zone (either purge_everything
// or up to 30 explicit file URLs) using the org's KMS-sealed edge provider
// credentials. Requires org admin.
func (o ops) zonePurge(ctx context.Context, in *purgeIn) (*Result, error) {
	p, org, err := o.authWrite(ctx, in.Provider)
	if err != nil {
		return nil, err
	}
	zone, err := validZone(in.Zone)
	if err != nil {
		return nil, err
	}
	switch {
	case in.Everything && len(in.Files) > 0:
		return nil, zip.ErrBadRequest("purge_everything and files are mutually exclusive")
	case !in.Everything && len(in.Files) == 0:
		return nil, zip.ErrBadRequest("set purge_everything or a non-empty files list")
	case len(in.Files) > maxPurgeFiles:
		return nil, zip.ErrBadRequest("files exceeds the per-request limit")
	}
	return p.ZonePurge(ctx, org, zone, &PurgeRequest{Everything: in.Everything, Files: in.Files})
}

type cacheRulesPutIn struct {
	// Zone is the edge zone identifier from the URL path.
	Zone string `json:"zone"`
	// Provider optionally selects a specific connected edge provider adapter.
	Provider string `json:"provider"`
	// Rules is the complete ordered list of cache rules to install on the zone.
	Rules []CacheRule `json:"rules"`
}

// ZoneCacheRulesGet reads a zone's active edge cache ruleset. Any org member
// may read.
func (o ops) zoneCacheRulesGet(ctx context.Context, in *zoneRef) (*Result, error) {
	p, org, err := o.authRead(ctx, in.Provider)
	if err != nil {
		return nil, err
	}
	zone, err := validZone(in.Zone)
	if err != nil {
		return nil, err
	}
	return p.CacheRulesGet(ctx, org, zone)
}

// ZoneCacheRulesPut replaces a zone's edge cache ruleset using the org's
// KMS-sealed edge credentials. Validates every rule fail-closed before calling
// the provider. Requires org admin.
func (o ops) zoneCacheRulesPut(ctx context.Context, in *cacheRulesPutIn) (*Result, error) {
	p, org, err := o.authWrite(ctx, in.Provider)
	if err != nil {
		return nil, err
	}
	zone, err := validZone(in.Zone)
	if err != nil {
		return nil, err
	}
	if in.Rules == nil {
		return nil, zip.ErrBadRequest("rules is required (pass [] to clear)")
	}
	for _, r := range in.Rules {
		if r.Action != "set_cache_settings" {
			return nil, zip.ErrBadRequest("every cache rule action must be set_cache_settings")
		}
		if strings.TrimSpace(r.Expression) == "" {
			return nil, zip.ErrBadRequest("every cache rule requires a non-empty expression")
		}
		if len(r.Expression) > maxCacheRuleExprBytes {
			return nil, zip.ErrBadRequest("cache rule expression exceeds 4096 bytes")
		}
		ap := strings.TrimSpace(string(r.ActionParameters))
		if len(ap) < 2 || ap[0] != '{' || !json.Valid(r.ActionParameters) {
			return nil, zip.ErrBadRequest("every cache rule requires a JSON object action_parameters")
		}
	}
	return p.CacheRulesPut(ctx, org, zone, in.Rules)
}

type tieredCacheSetIn struct {
	// Zone is the edge zone identifier from the URL path.
	Zone string `json:"zone"`
	// Provider optionally selects a specific connected edge provider adapter.
	Provider string `json:"provider"`
	// Value must be "on" or "off".
	Value string `json:"value"`
	// SmartTopology toggles smart tiered cache topology when supported by the provider.
	SmartTopology bool `json:"smart_topology"`
}

// ZoneTieredCacheGet reads a zone's tiered edge caching setting. Any org
// member may read.
func (o ops) zoneTieredCacheGet(ctx context.Context, in *zoneRef) (*Result, error) {
	p, org, err := o.authRead(ctx, in.Provider)
	if err != nil {
		return nil, err
	}
	zone, err := validZone(in.Zone)
	if err != nil {
		return nil, err
	}
	return p.TieredCacheGet(ctx, org, zone)
}

// ZoneTieredCacheSet toggles tiered edge caching (or smart topology) on a zone
// using the org's KMS-sealed edge credentials. Requires org admin.
func (o ops) zoneTieredCacheSet(ctx context.Context, in *tieredCacheSetIn) (*Result, error) {
	p, org, err := o.authWrite(ctx, in.Provider)
	if err != nil {
		return nil, err
	}
	zone, err := validZone(in.Zone)
	if err != nil {
		return nil, err
	}
	if in.Value != "on" && in.Value != "off" {
		return nil, zip.ErrBadRequest("value must be on or off")
	}
	return p.TieredCacheSet(ctx, org, zone, &TieredCacheRequest{
		Value:         in.Value,
		SmartTopology: in.SmartTopology,
	})
}
