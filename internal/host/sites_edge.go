// Copyright © 2026 Hanzo AI. MIT License.

package host

import (
	"context"
	"fmt"

	"hanzo.ai/cloud/apps/sites"
	"zap-proto.io/zip"
)

// MountSitesEdge installs the published-site edge middleware on app and
// registers the cross-process site resolver backed by projectApp over ZAP.
//
// The config is resolved by apps/sites itself (sites.ConfigFromEnv), so the
// host and per-app processes share one env contract. A dial or call failure is
// returned (503 at the edge), never swallowed into not-found (404).
func MountSitesEdge(app *zip.App, projectApp string) {
	sites.SetFallbackResolver(hostPlaneResolver{projectApp: projectApp})
	app.Use(sites.New(sites.ConfigFromEnv(""), app.Logger()).Middleware())
}

// NewSitesEdgeResolver returns the cross-process site resolver backed by
// projectApp over ZAP.
func NewSitesEdgeResolver(projectApp string) sites.Resolver {
	return hostPlaneResolver{projectApp: projectApp}
}

type hostPlaneResolver struct{ projectApp string }

func (r hostPlaneResolver) Resolve(ctx context.Context, slug string) (sites.Site, bool, error) {
	return askSiteEdge(ctx, r.projectApp, "sites_resolve", &sites.PlaneSiteIn{Slug: slug})
}

func (r hostPlaneResolver) ResolveOrg(ctx context.Context, org, slug string) (sites.Site, bool, error) {
	return askSiteEdge(ctx, r.projectApp, "sites_resolve_org", &sites.PlaneSiteIn{Slug: slug, Org: org})
}

func askSiteEdge(ctx context.Context, projectApp, op string, in *sites.PlaneSiteIn) (sites.Site, bool, error) {
	c, err := zip.DialApp(projectApp)
	if err != nil {
		return sites.Site{}, false, fmt.Errorf("sites: dial %s: %w", projectApp, err)
	}
	defer func() { _ = c.Close() }()

	out, err := zip.Call[sites.PlaneSiteIn, sites.PlaneSite](ctx, c, op, in)
	if err != nil {
		return sites.Site{}, false, fmt.Errorf("sites: %s %s: %w", projectApp, op, err)
	}
	s, ok := sites.SiteOf(out)
	return s, ok, nil
}
