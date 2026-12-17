package sync

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/text"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// sync_api.go is the /v1/sync control plane: the console's CRUD over the sync
// intent, provider-agnostic in shape. A create is an UPSERT (re-syncing the same
// source→target updates it) plus an optional immediate reconcile; a patch adjusts
// direction/trigger/actor; a delete tears down the derived outbound mirror so an
// unsynced repo never keeps pushing.

var orgRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$`)

// gitHostForProvider is the clone host a git source provider must live on — the
// same {github.com, gitlab.com} the git plane's outbound-target allowlist admits,
// so a sync can never point at an untrusted host.
var gitHostForProvider = map[string]string{
	provGitHub: "github.com",
	provGitLab: "gitlab.com",
}

// endpointReq is one end of a sync: which platform, and which resource on it.
type endpointReq struct {
	// Connector names the stored credential to reach this endpoint with.
	Connector string `json:"connector,omitempty"`
	// Provider is the platform: github, gitlab, forge, or hanzo-git; a target
	// defaults to the native Hanzo Forge / Hanzo Git plane.
	Provider string `json:"provider"`
	// Locator addresses the resource. For a git source it is the https clone URL on
	// the provider's own host, with no embedded credentials; for a native target it
	// is the repository name.
	Locator string `json:"locator"`
}

// syncReq declares a sync between two endpoints.
type syncReq struct {
	// Kind is what is being synced: "git" (default), "collab" (issues, PRs/MRs,
	// thread comments, and CI commit statuses), or "ci" (CI commit statuses only).
	Kind string `json:"kind"`
	// Source is the upstream end. Required.
	Source endpointReq `json:"source"`
	// Target is the downstream end. Optional for git: a native repository named
	// after the source is derived when it is omitted.
	Target endpointReq `json:"target"`
	// Direction is both (the default), pull, push or off.
	Direction string `json:"direction"`
	// Trigger is what starts a reconcile: webhook (the default), poll or manual.
	Trigger string `json:"trigger"`
	// Actor is the identity the sync writes as, used as the loop guard so its own
	// writes do not re-trigger it. Defaults to the deployment's GIT_SYNC_ACTOR.
	Actor string `json:"actor"`
	// Run reconciles once immediately after the upsert, in the background.
	Run bool `json:"run"`
}

// syncOps binds the service to sync's typed ops. A TypedHandler is
// func(context.Context, *In) (*Out, error) — no parameter for the service — so it
// arrives as a RECEIVER and every op is a method value, which is also the only bound
// form cmd/zipdoc can lift prose from.
type syncOps struct{ s *cloud.Service[state] }

// syncRef addresses one sync. The id is the path segment: the URL is the addressing
// authority, so it binds from there whatever a body says.
type syncRef struct {
	// ID is the sync to act on, from the path.
	ID string `json:"id"`
}

// syncList is every sync link the caller's org has.
type syncList struct {
	// Data is the org's syncs, each with its endpoints, policy and last-synced time.
	Data []syncView `json:"data"`
}

// syncQueued acknowledges a reconcile handed to the background worker.
type syncQueued struct {
	// Queued is true when the reconcile was accepted; it has not run yet.
	Queued bool `json:"queued"`
	// ID is the sync the reconcile was queued for.
	ID string `json:"id"`
}

// orgOf is the validated org for a typed op — the one the gateway asserted and
// cloud.Bridge parked on the context, never a field of In. An In field is
// caller-supplied, so a tenant key read from one is a cross-tenant read the caller
// asserted for itself. A malformed org is refused as hard as a missing one: the org
// is a storage key here, so only the exact slug shape is admitted.
func orgOf(ctx context.Context) (string, error) {
	o, err := principal.Acting(ctx)
	if err != nil || !orgRE.MatchString(o) {
		return "", zip.ErrUnauthorized("a validated principal is required")
	}
	return o, nil
}

// endpointView is one side of a sync as the API answers it: the concrete
// integration and the thing it points at.
type endpointView struct {
	// Connector names a connected account from the org's connector registry, when the
	// endpoint reaches its provider through one. Absent means the locator stands on
	// its own; the pair below is always sufficient either way.
	Connector string `json:"connector,omitempty"`
	// Provider is the concrete integration: "github", "gitlab" or "hanzo-git".
	Provider string `json:"provider"`
	// Locator addresses the thing INSIDE that provider, in the provider's own terms —
	// an https clone URL for a hosted forge, a bare repository name for hanzo-git. It
	// never carries a credential.
	Locator string `json:"locator"`
}

// syncView is one declared link as the API answers it. The engine's cursor is
// deliberately not here: it is internal state, not a fact about the intent.
type syncView struct {
	// ID is the link's handle, derived from its source and target — which is what
	// makes re-declaring the same pair an update rather than a duplicate.
	ID string `json:"id"`
	// Kind is what is being synced. "git" today; the field exists so a storage or
	// database link is a value here rather than a second route family.
	Kind string `json:"kind"`
	// Source is the side read FROM on a pull.
	Source endpointView `json:"source"`
	// Target is the side written TO on a push.
	Target endpointView `json:"target"`
	// Direction is which way work flows: "both", "pull" (target ← source), "push"
	// (source → target), or "off" — which keeps the link declared and moves nothing.
	Direction string `json:"direction"`
	// Trigger is what starts a reconcile: "webhook" (the provider tells us),
	// "poll" (we ask on a schedule), or "manual" (only an explicit call).
	Trigger string `json:"trigger"`
	// Actor is the identity a reconcile writes AS. It is the loop guard: a change
	// this identity made is one we already have, so it is not synced back.
	Actor string `json:"actor,omitempty"`
	// CreatedAt is when the link was first declared, RFC3339 in UTC.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is bumped by every reconcile, so it reads as the LAST-SYNCED time
	// rather than the last edit. Absent until the first one runs.
	UpdatedAt string `json:"updatedAt,omitempty"`
	// Scope is "repo" for a link to one repository, or "account" for a link to a
	// whole GitHub account, which declares a repo link for every repository the
	// account holds — the ones created later included.
	Scope string `json:"scope"`
	// Native is the repo link's copy on the forge: where it lives and how it
	// stands. Absent for an account link, and absent when the forge could not be
	// read — an unread forge is not reported as a healthy one.
	Native *nativeView `json:"native,omitempty"`
	// Refused is why the engine would not reach one of the link's endpoints the
	// last time it tried, as "source: " or "target: " and one of a fixed set of
	// reasons — a locator naming another host, a namespace that is not the
	// org's — so the link moves nothing until it is fixed. Absent once a
	// reconcile reaches both.
	Refused string `json:"refused,omitempty"`
}

// nativeView is a repo link's copy on the forge.
type nativeView struct {
	// URL is the repository's page on the forge.
	URL string `json:"url,omitempty"`
	// Clone is the https address to clone it from.
	Clone string `json:"clone,omitempty"`
	// SSH is the ssh address to clone it from, when the forge serves one.
	SSH string `json:"ssh,omitempty"`
	// Branch is the forge's default branch, which an import sets to the
	// upstream's once that branch has landed.
	Branch string `json:"branch,omitempty"`
	// Status is one of "synced" (the forge holds it and no ref is in conflict),
	// "conflict" (an upstream ref diverged and the forge kept its own history),
	// "pending" (the forge does not hold it yet) or "paused" (the link's
	// direction is off).
	Status string `json:"status"`
	// SizeBytes is the repository's size on the forge, in bytes.
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// AdvancedAt is when an import or a push last moved one of its refs, RFC3339
	// in UTC. Absent until one has.
	AdvancedAt string `json:"advancedAt,omitempty"`
}

func syncToView(v Sync) syncView {
	scope := "repo"
	if v.account() != "" {
		scope = "account"
	}
	return syncView{
		ID: v.ID, Kind: v.Kind,
		Source:    endpointView{Connector: v.Source.Connector, Provider: v.Source.Provider, Locator: v.Source.Locator},
		Target:    endpointView{Connector: v.Target.Connector, Provider: v.Target.Provider, Locator: v.Target.Locator},
		Direction: v.Direction, Trigger: v.Trigger, Actor: v.Actor,
		CreatedAt: text.Unix(v.CreatedAt), UpdatedAt: text.Unix(v.UpdatedAt),
		Scope: scope, Refused: v.Refused,
	}
}

// Create declares a sync between two endpoints and returns it. It is an UPSERT:
// re-declaring the same source and target updates that link rather than piling up
// duplicates, so a console that re-submits is safe. The org comes from the validated
// principal, never from the request, so a sync can only ever bind endpoints inside
// the caller's own org. A git source must be an https clone URL on the provider's own
// host with no embedded credentials; a target left empty is derived as a native
// repository named after the source. A source naming only a GitHub account
// (https://github.com/<account>) links the whole account: every repository the org's
// GitHub installation grants on it gets a repo link of its own, with this link's
// direction and trigger, and so does every repository created there later. With run=true the first reconcile is queued in
// the background, so a large initial import never blocks this response.
//
// Example: {"source": {"provider": "github", "locator": "https://github.com/acme/site"}, "run": true}
func (o syncOps) create(ctx context.Context, in *syncReq) (*syncView, error) {
	s := o.s
	org, err := orgOf(ctx)
	if err != nil {
		return nil, err
	}
	body := *in
	kind := strings.ToLower(strings.TrimSpace(body.Kind))
	if kind == "" {
		kind = "git"
	}
	if kind != "git" && kind != kindCollab && kind != kindCI {
		return nil, zip.ErrBadRequest("unsupported kind (must be git|collab|ci)")
	}
	direction := strings.ToLower(strings.TrimSpace(body.Direction))
	if direction == "" {
		direction = dirBoth
	}
	if !validDirection(direction) {
		return nil, zip.ErrBadRequest("direction must be both|pull|push|off")
	}
	trigger := strings.ToLower(strings.TrimSpace(body.Trigger))
	if trigger == "" {
		trigger = trigWebhook
	}
	if !validTrigger(trigger) {
		return nil, zip.ErrBadRequest("trigger must be webhook|poll|manual")
	}
	var src, tgt Endpoint
	if isCollabKind(kind) {
		src, err = validateCollabEndpoint(body.Source, "source")
		if err != nil {
			return nil, err
		}
		tgt, err = deriveCollabTarget(body.Target, src)
		if err != nil {
			return nil, err
		}
	} else {
		src, err = validateGitSource(body.Source)
		if err != nil {
			return nil, err
		}
		tgt = deriveGitTarget(body.Target, src)
	}
	actor := strings.TrimSpace(body.Actor)
	if actor == "" {
		actor = env.Or("GIT_SYNC_ACTOR", "")
	}
	store, err := storeFor(s, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "open store: %v", err)
	}
	id := mint.ID("sync")
	now := time.Now().Unix()
	if err := store.Upsert(ctx, Sync{
		ID: id, Org: org, Kind: kind, Source: src, Target: tgt,
		Direction: direction, Trigger: trigger, Actor: actor,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "upsert sync: %v", err)
	}
	stored, err := store.GetByEndpoints(ctx, org, kind, src.Locator, tgt.Locator)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "read sync: %v", err)
	}
	// The repository is one of the org's projects from now on (project.go). A
	// failure here leaves the link unstamped, and the boot backfill makes it.
	if err := project(ctx, store, []Sync{stored}); err != nil {
		s.Log.Warn("sync: link not yet a project", "sync", stored.ID, "err", err)
	}
	if body.Run {
		spawnReconcile(store, stored)
	}
	v := syncToView(stored)
	return &v, nil
}

// patchSyncIn is a partial update of one sync's mutable policy. Every policy field is
// a pointer so an OMITTED field is left alone; the id comes from the path.
//
// A JSON null and an absent key arrive identically here — encoding/json leaves a
// pointer nil for both — and that is exactly what this route has always meant, since
// none of these fields is clearable: each one either takes a new legal value or keeps
// the stored one. The pointers therefore carry the wire unchanged rather than turning
// a "clear" into a no-op, which is the trap a pointer In sets on a route that DOES
// distinguish the two. Pinned by TestPatchSync_NullIsAbsent.
type patchSyncIn struct {
	// ID is the sync to update, from the path.
	ID string `json:"id"`
	// Direction is both, pull, push or off. Omitted, the stored direction stands.
	Direction *string `json:"direction"`
	// Trigger is webhook, poll or manual. Omitted, the stored trigger stands.
	Trigger *string `json:"trigger"`
	// Actor is the loop-guard identity the sync writes as. Omitted, the stored actor
	// stands.
	Actor *string `json:"actor"`
	// Source, Target and Kind are DECLARED HERE IN ORDER TO BE REFUSED.
	//
	// They are immutable by design — re-pointing a sync is a delete and a create, so
	// a link can never silently start syncing somewhere else — but an UNDECLARED
	// field is dropped by the binder before the handler sees it, so a request asking
	// to repoint answered 200, changed nothing, and said nothing. The operator then
	// believes a moved repository has been repointed and it has not.
	//
	// Live: a sync still naming github.com/hanzoai/cloud after the repository moved
	// to hanzo-inc/cloud failed every reconcile with "Repository not found", and the
	// PATCH that appeared to fix it did nothing at all. Declaring the fields is what
	// lets the documented immutability actually answer.
	// Source names a new upstream, and is refused. Delete this sync and create the
	// one you want.
	Source *endpointReq `json:"source"`
	// Target names a new native repository, and is refused, for the same reason.
	Target *endpointReq `json:"target"`
	// Kind names a different kind of sync, and is refused, for the same reason.
	Kind *string `json:"kind"`
}

// Patch updates one sync's mutable policy — direction, trigger and actor — in place.
// The endpoints and the kind are immutable: re-pointing a sync is a delete and a
// create, so a link can never silently start syncing somewhere else. A field the
// request omits is left as it was. Changing the direction immediately reconciles the
// derived outbound mirror, so turning push off stops the upstream being written to
// rather than merely recording the intent.
//
// Example: {"id": "sync_1", "direction": "pull"}
func (o syncOps) patch(ctx context.Context, in *patchSyncIn) (*syncView, error) {
	s := o.s
	org, err := orgOf(ctx)
	if err != nil {
		return nil, err
	}
	store, err := storeFor(s, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "open store: %v", err)
	}
	cur, err := store.Get(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, zip.ErrNotFound("sync not found")
	}
	body := *in
	// Refused WHOLE and BEFORE anything is applied: a request that asks to repoint
	// AND to change the direction must not have half of it honoured while the half
	// the caller cared about is dropped.
	if body.Source != nil || body.Target != nil || body.Kind != nil {
		return nil, zip.ErrBadRequest(
			"a sync's endpoints and kind are immutable: delete this sync and create the one you want, so a link never silently starts syncing somewhere else")
	}
	if body.Direction != nil {
		d := strings.ToLower(strings.TrimSpace(*body.Direction))
		if !validDirection(d) {
			return nil, zip.ErrBadRequest("direction must be both|pull|push|off")
		}
		cur.Direction = d
	}
	if body.Trigger != nil {
		tg := strings.ToLower(strings.TrimSpace(*body.Trigger))
		if !validTrigger(tg) {
			return nil, zip.ErrBadRequest("trigger must be webhook|poll|manual")
		}
		cur.Trigger = tg
	}
	if body.Actor != nil {
		cur.Actor = strings.TrimSpace(*body.Actor)
	}
	cur.UpdatedAt = time.Now().Unix()
	if err := store.Upsert(ctx, cur); err != nil { // endpoints unchanged → updates in place
		return nil, zip.Errorf(http.StatusInternalServerError, "update sync: %v", err)
	}
	// Reconcile the derived outbound push-mirror to the (possibly new) direction.
	// An account sync has no repository of its own to mirror; its repositories'
	// syncs carry their own direction.
	if cur.Kind == "git" && cur.account() == "" {
		reconcileOutboundMirror(ctx, s, cur, dirPushes(cur.Direction))
	}
	stored, err := store.Get(ctx, org, cur.ID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "read sync: %v", err)
	}
	v := syncToView(stored)
	return &v, nil
}

// List returns every sync link the caller's org has, each with its two endpoints, its
// direction and trigger policy, the time it last reconciled, and for a repo link its
// native copy on the forge — the address to clone it from, its default branch and
// whether it is in step. Scoped to the caller's own org — another tenant's links are
// structurally unreachable.
func (o syncOps) list(ctx context.Context, _ *cloud.Unit) (*syncList, error) {
	org, err := orgOf(ctx)
	if err != nil {
		return nil, err
	}
	store, err := storeFor(o.s, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "open store: %v", err)
	}
	rows, err := store.List(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
	held := natives(ctx, o.s, org, store, rows)
	out := make([]syncView, 0, len(rows))
	for _, v := range rows {
		view := syncToView(v)
		view.Native = held[v.ID]
		out = append(out, view)
	}
	return &syncList{Data: out}, nil
}

// Get returns one sync by id. It is org-scoped: an id belonging to another tenant is
// the same 404 an unknown id gives, so a probe learns nothing about what exists.
//
// Example: {"id": "sync_1"}
func (o syncOps) get(ctx context.Context, in *syncRef) (*syncView, error) {
	org, err := orgOf(ctx)
	if err != nil {
		return nil, err
	}
	store, err := storeFor(o.s, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "open store: %v", err)
	}
	v, err := store.Get(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, zip.ErrNotFound("sync not found")
	}
	view := syncToView(v)
	view.Native = natives(ctx, o.s, org, store, []Sync{v})[v.ID]
	return &view, nil
}

// Delete removes one sync and tears down the outbound mirror it derived, answering
// 204. The teardown is the point: without it an unsynced repository would keep
// force-pushing to the upstream it is no longer linked to. Org-scoped, so another
// tenant's id is the same 404 an unknown id gives.
//
// Example: {"id": "sync_1"}
func (o syncOps) delete(ctx context.Context, in *syncRef) (*cloud.Unit, error) {
	s := o.s
	org, err := orgOf(ctx)
	if err != nil {
		return nil, err
	}
	store, err := storeFor(s, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "open store: %v", err)
	}
	id := strings.TrimSpace(in.ID)
	sy, err := store.Get(ctx, org, id)
	if err != nil {
		return nil, zip.ErrNotFound("sync not found")
	}
	// Tear down the outbound push-mirror (best-effort) so an unsynced repo never
	// keeps pushing to the upstream. An account sync has none; deleting it stops
	// new repositories being declared and leaves the ones it declared syncing.
	if sy.Kind == "git" && sy.account() == "" {
		reconcileOutboundMirror(ctx, s, sy, false)
	}
	if _, err := store.Delete(ctx, org, id); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
	return nil, nil
}

// Run reconciles one sync now — the manual re-sync, and the initial import for a link
// created without run=true. The work is handed to a bounded background worker and the
// call answers 202 immediately, so a large mirror-in never holds the request open;
// queued=true means accepted, not finished.
//
// Example: {"id": "sync_1"}
func (o syncOps) run(ctx context.Context, in *syncRef) (*syncQueued, error) {
	org, err := orgOf(ctx)
	if err != nil {
		return nil, err
	}
	store, err := storeFor(o.s, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "open store: %v", err)
	}
	sy, err := store.Get(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, zip.ErrNotFound("sync not found")
	}
	spawnReconcile(store, sy)
	return &syncQueued{Queued: true, ID: sy.ID}, nil
}

// ── validation + helpers ─────────────────────────────────────────────────────

// validateGitSource checks a git source endpoint: provider ∈ {github,gitlab}, an
// https clone URL, no userinfo, on the provider's canonical host. Returns the
// canonicalized endpoint.
func validateGitSource(e endpointReq) (Endpoint, error) {
	provider := strings.ToLower(strings.TrimSpace(e.Provider))
	host, ok := gitHostForProvider[provider]
	if !ok {
		return Endpoint{}, zip.ErrBadRequest("source.provider must be github or gitlab")
	}
	raw := strings.TrimSpace(e.Locator)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return Endpoint{}, zip.ErrBadRequest("source.locator must be an https clone URL")
	}
	if !strings.EqualFold(u.Hostname(), host) {
		return Endpoint{}, zip.ErrBadRequest("source.locator host must be " + host)
	}
	u.User = nil // credentials ride env-only at fetch time, never a stored value
	// An address naming only an account is an ACCOUNT sync (account.go): every
	// repository that account holds. Only GitHub — a GitLab group nests, and the
	// flat forge cannot spell what lives under a nested one.
	if account := accountLocator(u.String()); account != "" {
		if provider != provGitHub {
			return Endpoint{}, zip.ErrBadRequest("an account source is a GitHub account: https://github.com/<account>")
		}
		if !accountRE.MatchString(account) {
			return Endpoint{}, zip.ErrBadRequest(fmt.Sprintf("%q is not a GitHub account name", account))
		}
		return Endpoint{Connector: strings.TrimSpace(e.Connector), Provider: provider, Locator: "https://" + host + "/" + account}, nil
	}
	// Which repository this is, asked at the entry point with the SAME rule the import
	// answers to ([newRepo]): an account and a name the flat forge can spell. A
	// source it could never hold — a nested GitLab namespace, a name outside the
	// fold — is refused here with a status, rather than accepted and then refused
	// by every reconcile into a log nobody reads.
	if _, err := newRepo(accountOf(u.String()), repoNameFromLocator(u.String())); err != nil {
		return Endpoint{}, zip.ErrBadRequest(err.Error())
	}
	return Endpoint{Connector: strings.TrimSpace(e.Connector), Provider: provider, Locator: u.String()}, nil
}

// deriveGitTarget fills a git target from the request, defaulting to a native
// Hanzo Git repo of the source's short name when the caller omits it.
func deriveGitTarget(e endpointReq, src Endpoint) Endpoint {
	provider := strings.ToLower(strings.TrimSpace(e.Provider))
	if provider == "" {
		provider = provNative
	}
	locator := strings.TrimSpace(e.Locator)
	if accountLocator(src.Locator) != "" {
		// Every repository lands under its own name; there is no one name to give.
		locator = accountTarget
	} else if locator == "" {
		locator = repoNameFromLocator(src.Locator)
	}
	return Endpoint{Connector: strings.TrimSpace(e.Connector), Provider: provider, Locator: locator}
}

// reconcileOutboundMirror ensures (push) or tears down (!push) the native repo's
// outbound mirror to the sync's upstream — the native git plane's mirror_out lifecycle
// does the actual pushing; here we only declare or remove the target via the ONE
// outbound-target registrar (cloud.EnsureGitMirror). Best-effort: a miss is logged,
// never fatal to the CRUD op (a webhook / re-run reconciles). push=false removes the
// target; push=true ensures it.
func reconcileOutboundMirror(ctx context.Context, s *cloud.Service[state], sy Sync, push bool) {
	native := fold(sy.Target.Locator)
	// The target is declared for THIS repository, which is (account, name) and not
	// a name alone — the sync's own source URL says which account, and without it
	// a second sync of a same-named repository from another account would take
	// this one's target over.
	if err := cloud.EnsureGitMirror(ctx, sy.Org, accountOf(sy.Source.Locator), native, sy.Source.Locator, push); err != nil {
		s.Log.Warn("sync: outbound mirror", "sync", sy.ID, "push", push, "err", err)
	}
}

// reconcileSem bounds concurrent background reconciles across all orgs so an import
// storm can't exhaust goroutines/FDs or hammer a provider's rate limit.
var reconcileSem = make(chan struct{}, 4)

// spawnReconcile runs one sync's reconcile detached (cancel-immune) under a global
// slot + timeout + panic-recover, so the HTTP response returns immediately and a
// large mirror-in never blocks it. Best-effort: runOne logs a failure; the sync
// stays and a webhook/retry re-syncs.
func spawnReconcile(store *store, sy Sync) {
	s := mounted.Load()
	if s == nil {
		return
	}
	go func() {
		defer func() { _ = recover() }()
		select {
		case reconcileSem <- struct{}{}:
		case <-time.After(30 * time.Second):
			s.Log.Warn("sync: reconcile queue full", "sync", sy.ID)
			return
		}
		defer func() { <-reconcileSem }()
		ctx, cancel := context.WithTimeout(context.Background(), reconcileTimeout)
		defer cancel()
		runOne(ctx, store, sy, Event{Provider: sy.Source.Provider, Org: sy.Org, Manual: true})
	}()
}

// collabHostForProvider is the default public host for each forge in collab/ci
// syncs; custom self-hosted hosts are also admitted when configured via env.
var collabHostForProvider = map[string]string{
	provGitHub: "github.com",
	provGitLab: "gitlab.com",
	provForge:  "forge.hanzo.ai",
}

func validateCollabEndpoint(e endpointReq, field string) (Endpoint, error) {
	prov := canonicalCollabProvider(e.Provider)
	if !validCollabProvider(prov) {
		return Endpoint{}, zip.ErrBadRequest(field + ".provider must be github, gitlab, or forge")
	}
	raw := strings.TrimSpace(e.Locator)
	if raw == "" {
		return Endpoint{}, zip.ErrBadRequest(field + ".locator is required")
	}
	// Allow bare owner/repo for Hanzo Forge and expand it to the canonical URL.
	if prov == provForge && !strings.Contains(raw, "://") {
		repo, _, err := parseCollabRepo(prov, raw)
		if err != nil {
			return Endpoint{}, zip.ErrBadRequest(err.Error())
		}
		return Endpoint{
			Connector: strings.TrimSpace(e.Connector),
			Provider:  prov,
			Locator:   "https://forge.hanzo.ai/" + repo.Slug(),
		}, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return Endpoint{}, zip.ErrBadRequest(field + ".locator must be an https URL")
	}
	wantHost := collabHostForProvider[prov]
	hostOK := strings.EqualFold(u.Hostname(), wantHost) || (prov == provForge && strings.EqualFold(u.Hostname(), "git.hanzo.ai"))
	if !hostOK {
		return Endpoint{}, zip.ErrBadRequest(field + ".locator host must be " + wantHost)
	}
	u.User = nil
	if _, _, err := parseCollabRepo(prov, u.String()); err != nil {
		return Endpoint{}, zip.ErrBadRequest(err.Error())
	}
	return Endpoint{
		Connector: strings.TrimSpace(e.Connector),
		Provider:  prov,
		Locator:   strings.TrimSuffix(u.String(), ".git"),
	}, nil
}

func deriveCollabTarget(e endpointReq, src Endpoint) (Endpoint, error) {
	if strings.TrimSpace(e.Provider) == "" && strings.TrimSpace(e.Locator) == "" {
		if canonicalCollabProvider(src.Provider) == provForge {
			return Endpoint{}, zip.ErrBadRequest("target is required when source.provider is forge")
		}
		repo, _, err := parseCollabRepo(src.Provider, src.Locator)
		if err != nil {
			return Endpoint{}, zip.ErrBadRequest(err.Error())
		}
		return Endpoint{
			Connector: strings.TrimSpace(e.Connector),
			Provider:  provForge,
			Locator:   "https://forge.hanzo.ai/" + repo.Slug(),
		}, nil
	}
	tgt, err := validateCollabEndpoint(e, "target")
	if err != nil {
		return Endpoint{}, err
	}
	if canonicalCollabProvider(tgt.Provider) == canonicalCollabProvider(src.Provider) &&
		strings.EqualFold(tgt.Locator, src.Locator) {
		return Endpoint{}, zip.ErrBadRequest("source and target endpoints must differ")
	}
	return tgt, nil
}
