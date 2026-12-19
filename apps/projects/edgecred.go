package projects

import (
	"context"
	"strings"
	"sync"
	"time"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/apps/sites"
	"hanzo.ai/cloud/apps/sites/cloudflare"
	"hanzo.ai/cloud/client"
	autopeer "hanzo.ai/cloud/client/auto"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/secret"
)

// edgeOrg is the org whose Cloudflare connection fronts the SITE PLANE. It is our
// own tenancy, not a customer's: the CDN in front of <slug>.hanzo.app is Hanzo's
// infrastructure, and a customer's connection governs a customer's zones through
// /v1/cloudflare and /v1/dns. Reading a tenant's token to purge our own edge
// would be the two concerns collapsing into one credential.
const edgeOrg = "hanzo"

// edgeTokenRef is the canonical KMS coordinate where apps/provider seals the
// org's verified Cloudflare API token (apps/provider/cloudflare.go, env
// "default"). Written without a leading slash so apps/kms's tenantOf recognises
// the tenant prefix while parseRef normalises it to the exact same storage path
// ("/orgs/hanzo/integrations/cloudflare", "api_token", "default").
const edgeTokenRef = "orgs/" + edgeOrg + "/integrations/cloudflare/api_token@default"

// edgeRetryInterval bounds how often an unconfigured edge re-checks KMS /
// provider after a miss, so startup beating kms readiness (or connecting
// Cloudflare after boot) recovers without restarting and without spamming KMS.
const edgeRetryInterval = 30 * time.Second

// edgeResolveTimeout bounds a single credential lookup over the ZAP peer plane
// so a slow or unreachable KMS peer cannot stall /v1/project/edge or a deploy.
const edgeResolveTimeout = 5 * time.Second

// edgeTodoDedupeKey and edgeTodoScope bind the self-healing Inbox to-do card
// emitted when the site edge's Cloudflare integration credential is missing.
const (
	edgeTodoDedupeKey = "provider-cred:cloudflare:edge"
	edgeTodoScope     = "provider.connect.cloudflare"
	edgeTodoAction    = "hanzo provider connect cloudflare"
)

// edgeCredentialTodo builds the canonical org- and scope-bound Inbox to-do
// payload for the missing or recovered Cloudflare edge integration credential.
func edgeCredentialTodo(resolved bool) client.InboxTodoSyncIn {
	return client.InboxTodoSyncIn{
		DedupeKey: edgeTodoDedupeKey,
		Scope:     edgeTodoScope,
		Action:    edgeTodoAction,
		Title:     "Connect Cloudflare for Edge cache invalidation",
		Summary:   "The site edge holds no Cloudflare API token (KMS " + edgeTokenRef + " and CF_API_TOKEN are unset); /v1/project/edge returns 503 and publishes wait for edge TTL.",
		Why:       "Connecting the Cloudflare integration for org " + edgeOrg + " enables immediate cache-tag invalidation on deploy and clears the degraded edge status.",
		Agent:     "projects/edge",
		Resolved:  resolved,
	}
}

// syncEdgeInboxTodo is the default fail-soft peer-plane hook that emits or
// auto-resolves the deduplicated Inbox to-do card in apps/auto acting strictly
// as edgeOrg. A var so unit tests can intercept or verify calls directly.
var syncEdgeInboxTodo = defaultSyncEdgeInboxTodo

func defaultSyncEdgeInboxTodo(ctx context.Context, in client.InboxTodoSyncIn) error {
	tctx, cancel := context.WithTimeout(plane.For(context.Background(), edgeOrg), edgeResolveTimeout)
	defer cancel()
	if ctx != nil {
		defer context.AfterFunc(ctx, cancel)()
	}
	_, err := autopeer.AutoInboxTodoSync(tctx, &in)
	return err
}

// providerTokenFor is the co-resident in-process integrations fallback. A var so
// unit tests can exercise co-resident resolution without mutating provider's
// package global.
var providerTokenFor = provider.TokenFor

// edgeEgressSentinel marks an edge whose Cloudflare credential is custodied in
// hanzo-egress (/v1/route/cloudflare); never sent on the wire.
const edgeEgressSentinel = "\x00egress"

// resolveEdgeToken resolves the Cloudflare API token in priority order:
//  0. hanzo-egress when HANZO_EGRESS_ENFORCE=true (zero local CF_API_TOKEN).
//  1. Canonical KMS client (deps.KMS: cloud.KMSPeer over ZAP in split-plugin
//     mode, or the embedded *kms.Client when co-resident), acting as edgeOrg.
//  2. Co-resident in-process provider.TokenFor when integrations shares a process.
//  3. Process environment fallback (CF_API_TOKEN).
//  4. hanzo-egress when HANZO_EGRESS_URL is configured without enforce.
//
// The KMS lookup uses a fresh context stamped with edgeOrg (mirroring
// forge/source.go) so a caller request from another tenant cannot override the
// acting org on the peer call, while still honouring ctx cancellation.
func resolveEdgeToken(ctx context.Context, kms secret.Store) (token, source string) {
	if cloudflare.EgressEnforced() {
		return edgeEgressSentinel, "egress"
	}

	rctx, cancel := context.WithTimeout(plane.For(context.Background(), edgeOrg), edgeResolveTimeout)
	defer cancel()
	if ctx != nil {
		defer context.AfterFunc(ctx, cancel)()
	}

	if kms != nil {
		if tok, err := kms.GetSecret(rctx, edgeTokenRef); err == nil {
			if t := strings.TrimSpace(string(tok)); t != "" {
				return t, "kms"
			}
		}
	}

	if tok, err := providerTokenFor(rctx, edgeOrg, "cloudflare", "api_token"); err == nil {
		if t := strings.TrimSpace(string(tok)); t != "" {
			return t, "provider"
		}
	}

	if t := strings.TrimSpace(env.Or("CF_API_TOKEN", "")); t != "" {
		return t, "env"
	}

	if cloudflare.EgressConfigured() {
		return edgeEgressSentinel, "egress"
	}
	return "", ""
}

// lazyEdge wraps a sites.Edge so an unconfigured edge never permanently locks
// into configured=false when startup beats KMS/provider readiness. Once a
// credential is resolved, calls hit the configured edge with no further KMS
// round-trips; while unconfigured, re-checks are rate-limited to retryAfter.
type lazyEdge struct {
	mu         sync.Mutex
	edge       sites.Edge
	configured bool
	todoOpen   bool
	lastTry    time.Time
	retryAfter time.Duration
	now        func() time.Time
	resolve    func(context.Context) (string, string)
	build      func(token, zone string) sites.Edge
	syncTodo   func(context.Context, client.InboxTodoSyncIn) error
	zone       string
	log        luxlog.Logger
}

func newLazyEdge(
	ctx context.Context,
	zone string,
	log luxlog.Logger,
	resolve func(context.Context) (string, string),
	build func(token, zone string) sites.Edge,
) *lazyEdge {
	l := &lazyEdge{
		edge:       build("", zone),
		retryAfter: edgeRetryInterval,
		now:        time.Now,
		resolve:    resolve,
		build:      build,
		syncTodo:   syncEdgeInboxTodo,
		zone:       zone,
		log:        log,
	}
	if !l.current(ctx).Configured() && log != nil {
		log.Warn("edge has no credential: the cloudflare integration is not readable and CF_API_TOKEN is unset; publishes are live only after the edge TTL")
	}
	return l
}

func (l *lazyEdge) current(ctx context.Context) sites.Edge {
	l.mu.Lock()
	if l.configured {
		e := l.edge
		l.mu.Unlock()
		return e
	}
	now := l.now()
	if !l.lastTry.IsZero() && now.Sub(l.lastTry) < l.retryAfter {
		e := l.edge
		l.mu.Unlock()
		return e
	}
	l.lastTry = now
	fallback := l.edge
	alreadyReported := l.todoOpen
	syncFn := l.syncTodo
	l.mu.Unlock()

	tok, src := l.resolve(ctx)
	if tok == "" {
		if !alreadyReported && syncFn != nil {
			if err := syncFn(ctx, edgeCredentialTodo(false)); err == nil {
				l.mu.Lock()
				if !l.configured {
					l.todoOpen = true
				}
				l.mu.Unlock()
			}
		}
		return fallback
	}

	l.mu.Lock()
	if l.configured {
		e := l.edge
		l.mu.Unlock()
		return e
	}
	e := l.build(tok, l.zone)
	l.edge = e
	l.configured = e.Configured()
	wasConfigured := l.configured
	if wasConfigured {
		l.todoOpen = false
	}
	if l.log != nil {
		l.log.Info("edge credential resolved", "source", src, "org", edgeOrg, "zone", l.zone != "")
	}
	l.mu.Unlock()

	if wasConfigured && syncFn != nil {
		_ = syncFn(ctx, edgeCredentialTodo(true))
	}
	return e
}

// ConfiguredContext reports whether the edge holds credentials, honouring ctx
// cancellation on lazy KMS/auto peer lookups.
func (l *lazyEdge) ConfiguredContext(ctx context.Context) bool {
	return l.current(ctx).Configured()
}

func (l *lazyEdge) Name() string {
	l.mu.Lock()
	e := l.edge
	l.mu.Unlock()
	return e.Name()
}

func (l *lazyEdge) Reach() []string {
	l.mu.Lock()
	e := l.edge
	l.mu.Unlock()
	return e.Reach()
}

func (l *lazyEdge) Configured() bool {
	return l.current(context.Background()).Configured()
}

func (l *lazyEdge) PurgeTags(ctx context.Context, tags ...string) error {
	return l.current(ctx).PurgeTags(ctx, tags...)
}

func (l *lazyEdge) PurgePrefixes(ctx context.Context, prefixes ...string) error {
	return l.current(ctx).PurgePrefixes(ctx, prefixes...)
}

func (l *lazyEdge) PurgeURLs(ctx context.Context, urls ...string) error {
	return l.current(ctx).PurgeURLs(ctx, urls...)
}

func (l *lazyEdge) EnsureVerbatim(ctx context.Context) {
	l.current(ctx).EnsureVerbatim(ctx)
}

// newEdge resolves the edge's credential from KMS (where the Cloudflare
// integration seals it at /orgs/{org}/integrations/cloudflare/api_token) first,
// co-resident provider.TokenFor second, and the environment third.
//
// In split-plugin mode plugin/project runs in its own process where
// provider.mounted is nil, so reading deps.KMS (cloud.KMSPeer over ZAP) is what
// reaches the sealed integration token without bypassing KMS.
//
// FAIL SOFT, ALWAYS. Every failure returns a working edge rather than an error:
// unmounted integrations, no connection, a KMS refusal or boot race. While
// unconfigured, the returned edge re-checks lazily on a bounded interval so
// startup races and post-boot connects self-heal without a restart.
func newEdge(ctx context.Context, kms secret.Store, log luxlog.Logger) sites.Edge {
	zone := env.Or("CF_ZONE_ID", "")
	return newLazyEdge(
		ctx,
		zone,
		log,
		func(c context.Context) (string, string) { return resolveEdgeToken(c, kms) },
		func(tok, z string) sites.Edge {
			if tok == edgeEgressSentinel {
				return cloudflare.WithEgress(z, log)
			}
			return cloudflare.With(tok, z, log)
		},
	)
}
