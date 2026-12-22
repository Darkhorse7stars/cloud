package platform

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	luxlog "lux.network/log"

	"regexp"
	"strings"
	"time"

	"hanzo.ai/cloud/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/internal/lock"
	"hanzo.ai/cloud/internal/remote"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/fqdn"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/namespace"
	"zap-proto.io/zip"
)

// slugRE constrains a project/app slug to a DNS/identifier-safe token. It is the
// org-unique handle AND the CR name AND part of the namespace/URL, so it is the
// injection/traversal guard at the boundary.
var slugRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// buildTypes is the closed set of buildable strategies for a git source. "pack"
// (hanzoai/pack, a BuildKit gateway.v0 frontend) is the zero-config default that
// detects any project — Go, Node, Python, Rust, static; "dockerfile" is the
// explicit escape hatch. An image source never builds (buildType "image"), so it
// is not a member here — it is forced by source in createApp.
var buildTypes = map[string]bool{
	"pack": true, "dockerfile": true,
}

// EnvVarJSON is the JSON shape of one application env var as stored/served.
type EnvVarJSON struct {
	// Key is the variable's name in the container, which must match
	// `^[A-Za-z_][A-Za-z0-9_]*$`. For a sealed value it is also the last segment
	// of the KMS ref, so it is what identifies the value across a round trip.
	Key string `json:"key"`
	// Value is the plaintext, and it is WRITE-ONLY once the entry is secret: a
	// sealed value reads back as "", and sending "" again KEEPS what is sealed
	// rather than wiping it. Only a non-empty value seals a new one.
	Value string `json:"value"`
	// Secret says the value lives in KMS and never in the database. A caller may
	// only ADD secrecy: the server seals a value whose key or shape looks like a
	// credential anyway (secretshape.go), so an entry can come back secret that
	// was not sent that way.
	Secret bool `json:"secret"`
}

// state is platform's own data; the shared deps (log, kms, bill, brand, env,
// domain) live in the embedded cloud.Base, reached as s.Log / s.KMS / s.Bill /
// s.Brand / s.Env / s.Domain — never re-plumbed here.
type state struct {
	store       *Store
	audit       *audit.Recorder
	projects    ProjectStore // IAM-backed project lifecycle (projects.go); apps live under its names
	k8s         *k8sClient
	kmsIdentity tenantKMSIdentity  // per-tenant KMS machine-identity provisioner (secrets.go); nil ⇒ sync stays fail-closed pending
	cancel      context.CancelFunc // stops the build reconciler on Shutdown
	sitesHost   string             // the apps apex: an app answers at <name>.<sitesHost>
	appLock     lock.Keyed         // per-app serialization, across replicas, of apply-CR→finalize-live (applylive.go, RED LOW-1)
	deployGate  inflightGate       // per-org in-flight synchronous-deploy cap (deploy.go, RED LOW L1)
	resolver    fqdn.Resolver      // custom-domain ownership verification (domains.go); nil ⇒ system resolver
	tip         tipFunc            // a branch's head commit (tip.go); nil ⇒ the build keeps the branch name
	demand      demand             // the orgs with a runner waiting for room (capacity.go)
	rivals        demand        // the providers other than the forge with a runner waiting for room, by name (capacity.go)
	reconcileWake chan struct{} // event-driven wake for runBuildReconciler (reconcile.go)
	queueWake     chan struct{} // event-driven wake for runQueue (queue.go)
	// credential reads an org's sealed runner credential (broker.go); nil ⇒ KMS
	credential func(ctx context.Context, ref string) ([]byte, error)
}

// mounted is the active service so Shutdown can release the store.
var mounted *cloud.Service[state]

// Use wires the /v1/platform surface onto app per HIP-0106.
func Use(app cloud.Router, deps cloud.Deps) error {
	return use(app, deps, true)
}

// UseEmbedded wires /v1/platform inside the unified /cloud host where the host
// already owns GET /v1/platform/capabilities (openapi.UseCapabilities) with
// live fleet absence state.
func UseEmbedded(app cloud.Router, deps cloud.Deps) error {
	return use(app, deps, false)
}

func use(app cloud.Router, deps cloud.Deps, mountCapabilities bool) error {
	if app == nil {
		return errors.New("platform: nil app")
	}
	log := luxlog.Default().New("subsystem", "platform")
	if cloud.DataDir() == "" {
		return fmt.Errorf("platform.Use:  empty DataDir")
	}
	store, err := openStore(cloud.DataDir(), deps.MasterKey, deps.KMS)
	if err != nil {
		return fmt.Errorf("platform.Use:  open store: %w", err)
	}

	// Build Jobs run in a DEDICATED, isolated namespace — NOT the main platform
	// namespace (which holds cloud's own ~hundreds of secrets). The default is
	// fail-secure: an unset CLOUD_PLATFORM_BUILD_NS lands privileged-ish builds in
	// the isolated build ns (holding only the per-org push creds + git token), never
	// alongside the platform secrets (H2). The operator provisions this namespace and
	// its scoped credentials (like every other build credential today).
	buildNS := env.Or("CLOUD_PLATFORM_BUILD_NS", defaultBuildNamespace)
	sitesHost := env.Or("CLOUD_PLATFORM_SITES_HOST", defaultSitesHost)
	if savedRec, sErr := store.GetPlatformSettings(context.Background()); sErr == nil && strings.TrimSpace(savedRec.Config) != "" {
		var saved PlatformSettings
		if json.Unmarshal([]byte(savedRec.Config), &saved) == nil {
			if saved.BuildNamespace != "" {
				buildNS = saved.BuildNamespace
			}
			if saved.SitesHost != "" {
				sitesHost = saved.SitesHost
			}
		}
	}
	k := newK8sClient(env.Or("CLOUD_PLATFORM_IMAGE_PREFIX", defaultBuildImagePrefix), buildNS)
	if k.initErr != "" {
		log.Warn("kubernetes client unavailable; deploy/build will fail closed", "err", k.initErr)
	}

	k.apex = sitesHost
	s := &cloud.Service[state]{Base: cloud.NewBase(deps, "platform"),
		State: state{store: store, audit: deps.Audit, k8s: k, kmsIdentity: newKMSOrgIdentity(deps.KMS, deps.IAMIssuer, cloud.Brand()),
			sitesHost: sitesHost, tip: lsRemoteTip,
			reconcileWake: make(chan struct{}, 1), queueWake: make(chan struct{}, 1)}}
	// The project source is the CANONICAL IAM: the iam peer over the plane when
	// the deployment names a separate one (IAM_URL), the embedded store when this
	// binary IS the IAM. Neither takes an address or a credential — the peer is
	// addressed by name and the tenant rides the call.
	s.State.projects = newProjectStore()
	mounted = s
	// UNIFIED PAYWALL (server-side enforcement). To hold the /v1/platform surface to
	// the caller's plan, ask entitlement in each operation's PREAMBLE. Wrapping the
	// routes would cover the REST route and nothing else: MCP, the call plane, the
	// graph and the CLI reach a typed operation directly, with the caller already
	// authenticated.
	// DEFERRED — DO NOT ENABLE YET: the "platform" product is ABSENT from @hanzo/plans
	// licensing.product_ids (v1.4.4), so enforcing now would 402 every org. Flip on
	// once the catalog licenses "platform" to a tier. See clients/entitlements.
	routes(app, s, mountCapabilities)

	// The fleet board (/v1/platform/fleet) — the platform's view of its OWN service
	// tier, folded in from what used to be the separate /v1/paas product. It carries
	// its own dynamic client because it observes the whole platform tier, not one
	// tenant namespace; the routes are siblings under the one /v1/platform prefix.
	fb := cloud.NewBase(deps, "platform")
	fs := &cloud.Service[fleetState]{Base: fb, State: buildFleet(fb)}
	fleetRoutes(app, fs)

	// The delivery surface (/v1/platform/apps, /v1/platform/cd) — declarations in
	// universe git reconciled by cd.hanzo.ai, which is the ONE deploy plane. It
	// takes both services because it joins two planes: the declaration comes from
	// git (s holds the KMS client a declared secret is sealed with) and the
	// reconciliation from the cluster (fs holds the dynamic client). Handed both
	// here rather than reaching a package global at request time — see apps.go.
	appsRoutes(app, s, fs)

	// The cloud's own embedded-git apex is a trusted build source (clients/git
	// serves repos at this host), so a self-hosted-git app builds with no env.
	//
	// The APEX, not cloud.Domain() verbatim. cloud.Domain() is this deployment's own
	// host — "api.hanzo.ai" — and the forge is "git.hanzo.ai": a SIBLING, not a
	// child. hostAllowed matches selfGitHost or a subdomain OF it, so handing it
	// the API host made the self-hosted-git allowance unreachable: every native
	// build was refused with `host "git.hanzo.ai" is not an allowed git
	// provider`, and the estate fell back to GitHub. Taking the registrable apex
	// ("hanzo.ai") admits every sibling the deployment owns — git., ci., cd. —
	// for hanzo.ai, lux.network, zoo.network and any white-label domain alike,
	// with no list to maintain per brand.
	selfGitHost = brand.Apex(cloud.Domain())

	// The forge, by the same reasoning and from the ONE derivation of it. It is
	// what makes an application's github.com RepoURL and a delivery's git.hanzo.ai
	// clone URL the same repository while the migration runs (normRepo).
	forgeHost = forge.Host(cloud.Domain())

	// git-push-to-deploy: a push landed on the embedded git server (clients/git)
	// triggers a build for every app tracking that repo+branch. Inverted so git
	// never imports platform — build.go RegisterPushBuilder ⇄ OnGitPush (push.go).
	cloud.RegisterPushBuilder(func(ctx context.Context, ev cloud.GitPushEvent) (int, error) {
		n, err := buildFromPush(mounted, ctx, ev)
		if n > 0 && mounted != nil {
			coord.Wake(mounted.State.reconcileWake)
		}
		return n, err
	})

	// The same trigger on the plane. git and platform are separate processes, so
	// the registration above is nil in the process where pushes actually land —
	// which made OnGitPush's nil-when-unregistered a silent no-op for every push
	// the fleet has ever served.
	exposePush()
	exposeBuild()

	// A queued workflow job, delivered to integrations and verified there, becomes
	// one runner Job here. Same inversion, same plane half.
	cloud.RegisterRunner(func(ctx context.Context, ev cloud.JobEvent) (string, error) {
		id, err := launch(mounted, ctx, ev)
		if err == nil && mounted != nil {
			coord.Wake(mounted.State.queueWake)
		}
		return id, err
	})
	exposeJob()

	// The same trigger from the FORGE reaches this builder through
	// apps/integrations' receiver (forge_webhook.go), like every other provider's
	// delivery: in-process when co-resident, over the plane when not. Platform
	// holds the builder and no receiver.

	// Own the git build→deploy handoff: a background reconciler that applies the
	// Service CR once a build Job succeeds (reconcile.go). Restart-safe — it reads
	// "building" deployments from the store, so it resumes across a cloud restart.
	// Started only when the cluster client resolved (else deploy/build fail closed
	// and there is nothing to reconcile).
	if k.dyn != nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.State.cancel = cancel
		go runBuildReconciler(s, ctx)
		go runOrphanReaper(s, ctx)
		// Start the runners queued jobs are missing (queue.go), and keep what each
		// runner used, which sizes the next of its workload (usage.go).
		go runQueue(s, ctx)
		go runUsage(s, ctx)
		// Say once, at start, which cluster reads a runner launch needs and this
		// process is not granted, and whether a quota bounds runners (capacity.go).
		go checkRunnerGrants(s, ctx)
		// Meter running deployments' compute onto their org's ledger every interval —
		// the last wire in the OSS compute-royalty loop (computemeter.go). Same cancel
		// context as the reconciler, so Shutdown stops both; single-writer by the same
		// topology the build meter relies on.
		go runComputeMeter(s, ctx)
		// Settle members' review branches in universe: delete the merged, the
		// stale and the never-written, so a member's deploys leave nothing behind
		// that no one removes (review.go).
		go runReviewSweeper(s, ctx)
	}

	log.Info("platform control plane mounted",
		"prefix", "/v1/platform", "k8s", k.dyn != nil, "brand", cloud.Brand(), "env", cloud.Env())
	return nil
}

// routes registers the /v1/platform and /v1/build surfaces as TYPED ops. Extracted from Mount so
// tests can mount the same routes over a Service with an injected (fake/nil) k8s
// client — hermetic, never touching a real cluster.
//
// Each prefix is spelled whole in this file, and every leaf below is relative to
// the group it is declared on.
//
// Registration order is match order, and it is the order these routes have always
// had: the static collections before the parameterised forms, /v1/platform/run and
// the flat console reads at order 124 so they bind ahead of the AI /v1/* catch-all
// (150).
//
// This surface installs no middleware of its own — see ops.go on why the identity
// bridge belongs to whoever composes the app.
func routes(app cloud.Router, s *cloud.Service[state], mountCapabilities ...bool) {
	withCaps := len(mountCapabilities) == 0 || mountCapabilities[0]
	o := ops{s: s}

	g := app.Group("/v1/platform")
	// The operator lane: container apps filed under an IAM project, each a Service
	// CR this process applies itself. /v1/platform/projects and
	// /v1/platform/projects/:project are the declared projects (project.go), read
	// from universe; the IAM project a path here names is only this lane's key.
	g.Get("/projects/:project/apps", o.listApps)
	g.Post("/projects/:project/apps", o.createApp, zip.WithStatus(http.StatusCreated))
	g.Get("/projects/:project/apps/:app", o.getApp)
	g.Delete("/projects/:project/apps/:app", o.deleteApp)

	// env management: replace an app's env set (plain + secret). Secret values are
	// sealed into KMS; plaintext is never persisted (secrets.go). One write path.
	g.Put("/projects/:project/apps/:app/env", o.setEnv)

	// deploy lifecycle + history (deploy.go)
	g.Post("/projects/:project/apps/:app/deploy", o.deploy, zip.WithStatus(http.StatusAccepted))
	g.Post("/projects/:project/apps/:app/stop", o.stop)
	g.Post("/projects/:project/apps/:app/start", o.start)
	g.Get("/projects/:project/apps/:app/deployments", o.listDeployments)
	g.Get("/projects/:project/apps/:app/deployments/:id", o.getDeployment)
	g.Get("/projects/:project/apps/:app/deployments/:id/logs", o.deploymentLogs)

	// Vercel-style release flows (preview.go), all reusing the ONE deploy mechanic
	// (deployTagCore → applyLive; write the Service CR, the operator reconciles):
	// a per-branch preview target with its OWN slug + host, promote an already-built
	// tag/deployment to prod, and rollback to a prior image. Org-scoped like the rest.
	g.Post("/projects/:project/apps/:app/preview", o.preview, zip.WithStatus(http.StatusAccepted))
	g.Post("/projects/:project/apps/:app/promote", o.promote, zip.WithStatus(http.StatusAccepted))
	g.Post("/projects/:project/apps/:app/rollback", o.rollback, zip.WithStatus(http.StatusAccepted))

	// custom domains (domains.go): list, add (pending-with-challenge), verify a
	// custom claim's DNS, remove.
	g.Get("/projects/:project/apps/:app/domains", o.listDomains)
	// Two success statuses, because attaching a host has two honest outcomes: a new
	// claim is 201, and re-adding this app's own is idempotent at 200. The answer
	// states which (domainView.StatusCode), so the document publishes both.
	g.Post("/projects/:project/apps/:app/domains", o.addDomain,
		zip.WithStatus(http.StatusOK, http.StatusCreated))
	// Declared even though 200 is the default, because domainView STATES its status
	// and zip refuses a code an op did not declare — an answer may only send what
	// the document publishes. Verifying never creates a claim, so 200 is the whole
	// set here.
	g.Post("/projects/:project/apps/:app/domains/:host/verify", o.verifyDomain,
		zip.WithStatus(http.StatusOK))
	g.Delete("/projects/:project/apps/:app/domains/:host", o.removeDomain)

	// The probe declares its 503 because it answers a failure with its OWN body —
	// the real reason and whether the CRD was found — rather than the error envelope.
	g.Get("/health", o.health, zip.WithStatus(http.StatusOK, http.StatusServiceUnavailable))
	if withCaps {
		g.Get("/capabilities", o.capabilities)
	}

	// Container-serverless one-shot: POST /v1/platform/run — create-or-update an
	// image app (in the org's default project) and deploy it via the SAME Service-CR
	// writer, returning its live URL. A shortcut across the project→app→deploy flow
	// above; org-scoped by the validated identity, never by the body (run.go).
	g.Post("/run", o.run, zip.WithStatus(http.StatusAccepted))

	// console aggregates (Environments / Pipelines / Builds / Releases) — REST
	// DERIVED from the SAME project/app/deploy/build data above (console.go).
	// GET-only projections: the ONE write path stays POST .../apps and .../deploy.
	// Every op is org-scoped through the validated identity like the rest.
	g.Get("/environments", o.listEnvironments)
	g.Get("/pipelines", o.listPipelines)
	g.Get("/builds", o.listBuilds)
	g.Get("/releases", o.listReleases)

	// Native build API (the no-GitHub-builders trigger, ex-/v1/arcd). Privileged:
	// token-gated + image-ref allowlisted (runner.go). `hanzo build` and the
	// git-push-to-deploy hook both POST here.
	//
	// FLAT, and not under platform: building is its own concept. Nested under a
	// product it read as something platform owns, which is how CI came to post
	// its builds at /v1/runner — the runner daemon's own wire, five ops that have
	// nothing to do with building — and get a 404 nobody could explain from the
	// address alone. One concept, one service, addressed where its name says.
	b := app.Group("/v1/build")
	b.Post("", o.runnerBuild, zip.WithStatus(http.StatusAccepted))
	b.Get("/:id", o.getBuild)
	b.Get("/:id/logs", o.getBuildLog)

	// Live operator-managed platform settings for admin.hanzo.ai (settings.go).
	// SuperAdmin-only (owner == "admin", person credential), backed by hanzo-sql.
	admin := app.Group("/v1/admin/platform")
	admin.Get("/settings", o.getPlatformSettings, zip.WithOperationID("get_platform_settings"))
	admin.Put("/settings", o.setPlatformSettings, zip.WithOperationID("set_platform_settings"))
}

// ── tenancy ──────────────────────────────────────────────────────────────────

// tenant resolves the org for a request from the VALIDATED identity.
//
// REQUIRES A VALIDATED PRINCIPAL (RED HIGH), mirroring clients/s3.tenant.
// SanitizeIdentity sets X-User-Id and X-Org-Id ONLY for a principal it
// validated (middleware_identity.go). /v1/platform is a control plane that
// MUTATES cluster state (creates operator Service CRs + BuildKit Jobs in
// tenant-<org>), so it never trusts an org on its own: it gates on c.User() being
// present, which every legitimate caller carries.
//
// Empty org is allowed only for a validated SuperAdmin (bucketed under
// "admin"): a forged X-User-IsAdmin cannot exist without a validated principal
// (SanitizeIdentity sets it only for a JWT-verified SuperAdmin, HIP-0026), and
// even then reaches only the admin bucket, never a real tenant's namespace. This
// is the ONLY source of the tenant; no handler reads an org from body or path.
func tenant(c *zip.Ctx) (string, bool) {
	if !principal.Validated(c) {
		return "", false // no validated principal — an org alone names nobody
	}
	// ONE org normalizer, cloud-wide: the injective namespace.Sanitize, so a
	// tenant resolved here keys the SAME namespace/image boundary as everywhere
	// else and two distinct owners never collapse onto one tenant (CRIT-2).
	if org := namespace.Sanitize(c.Org()); org != "" {
		return org, true
	}
	if principal.Super(c) {
		return "admin", true
	}
	return "", false
}

// ── HTTP views (the published contract; mirrors the Goa design result types) ──

// gitSource is the git origin of an application as the views serve it back — the
// read side of the gitOrigin a create sends.
type gitSource struct {
	// URL is the clone URL a git app builds from, stored as sent once the build
	// path's allowlist accepted it (validateRepoURL). It is also what a landed
	// push is MATCHED against, so a push to any other repo never builds this app.
	URL string `json:"url,omitempty"`
	// Branch is the branch a push-to-deploy build tracks, `main` when the create
	// named none — a push to any other branch, and every tag push, builds nothing
	// here. A deploy may name a commit instead, for that deploy alone.
	Branch string `json:"branch,omitempty"`
	// Provider is derived from the URL — github, gitlab, bitbucket, or `git` for
	// anything else. It is a label for display; no behaviour keys on it.
	Provider string `json:"provider,omitempty"`
}

// imageView is the container image an application runs, as the views serve it
// back. For a git app the built image ref is on the deployment instead.
type imageView struct {
	// Repository is the image path without a tag (ghcr.io/acme/api). Required for
	// source `image`, which runs it as-is. A git app's built image is NOT this: the
	// build pushes to a path derived from the org and slug, and the deployment
	// records that full ref.
	Repository string `json:"repository,omitempty"`
	// Tag is the tag to run: what the create declared, then RE-STAMPED on every
	// transition to live with the tag that actually went live. So after a deploy
	// it names what is running, not what was asked for.
	Tag string `json:"tag,omitempty"`
}

type appOut struct {
	// ID is the server-minted application id (`app_…`). Routes address an app by
	// project and slug; this is the key its deployments and builds carry.
	ID string `json:"id"`
	// Org is the tenant that owns the app. It comes from the validated identity,
	// never from the request, and it is the boundary every route is scoped to.
	Org string `json:"org"`
	// ProjectID is the IAM project the app lives under, and it is that project's
	// NAME — the (org,name) key IAM identifies it by, which is also what the
	// `:project` path segment carries. There is no platform-minted project id.
	ProjectID string `json:"projectId"`
	// Slug is the app's identity in the cluster: the operator CR's name, the first
	// label of its default host, and the `:app` path segment. Unique per project.
	Slug string `json:"slug"`
	// Name is the display name. It is not an address — the slug is.
	Name string `json:"name"`
	// Description is free text about what the app is. Nothing derives from it.
	Description string `json:"description,omitempty"`
	// Environment is the deploy target this app names, `production` when none was
	// given. It is a LABEL: /v1/platform/environments derives the environment list
	// from the apps that name one, so an environment exists as long as an app
	// points at it and no route creates or deletes one.
	Environment string `json:"environment"`
	// Source is what the app deploys FROM: `git`, which builds Repo, or `image`,
	// which runs Image as it is. It decides whether a deploy builds at all.
	Source string `json:"source"`
	// Repo is the git origin a source `git` app builds from, and the repo+branch a
	// landed push has to match to build it.
	Repo gitSource `json:"repo"`
	// Image is the image a source `image` app runs. For a git app only the tag is
	// filled, stamped by the deploy that went live; the built ref is on the
	// deployment.
	Image imageView `json:"image"`
	// BuildType is how a git app builds: `pack`, the zero-config default that
	// detects the project, or `dockerfile`. An image app carries `image`, which
	// means it never builds.
	BuildType string `json:"buildType,omitempty"`
	// Dockerfile is the path inside the repo to build from, for buildType
	// `dockerfile`. The build path keys off its presence, and it is validated at
	// create against the same allowlist the privileged build enforces.
	Dockerfile string `json:"dockerfile,omitempty"`
	// Env is the app's environment variables, with every SECRET value masked to ""
	// — the plaintext is in KMS and this surface never echoes it. That masking is
	// why an empty secret value means "keep what is sealed" when posted back.
	Env []EnvVarJSON `json:"env"`
	// Port is the container port traffic is sent to. 8080 when the create asked
	// for none, or for one outside 1–65535.
	Port int `json:"port"`
	// Replicas is how many copies the CR declares. It is CLAMPED to the
	// deployment's ceiling rather than refused, so it can be below what was asked.
	Replicas int `json:"replicas"`
	// StorageGB is the persistent volume size in GiB. Absent means stateless —
	// no volume at all — and it is clamped like Replicas.
	StorageGB int `json:"storageGb,omitempty"`
	// Domains are the ingress hosts rendered into the app's CR, its own
	// `<slug>.<sites host>` first. That one is seeded at create and cannot be
	// removed; a custom host joins only after add-domain and DNS verification.
	Domains []string `json:"domains"`
	// Status is the lifecycle THIS store records: draft (created, nothing in the
	// cluster yet), building, deploying, live, stopped or error. What the cluster
	// itself says is Phase and Health.
	Status string `json:"status"`
	// Namespace is where the app's cluster objects live, `tenant-<org>`. It is
	// derived from the validated org and is never accepted from a request.
	Namespace string `json:"namespace,omitempty"`
	// CurrentDeploymentID is the deployment that is live — the pointer a deploy
	// advances monotonically by version, so it never regresses to an older one.
	// Empty until the first deploy reaches the cluster.
	CurrentDeploymentID string `json:"currentDeploymentId,omitempty"`
	// Phase is the operator's own `status.phase` for the app's Service CR, read
	// from the cluster on this request. Empty when there is no CR yet or the
	// cluster could not be read.
	Phase string `json:"phase,omitempty"`
	// Health rolls ready-vs-desired replicas up to a colour: green (all ready),
	// yellow (some ready, or deliberately scaled to zero), red (none), or "" when
	// the cluster reports no replica counts at all — unknown, never a guessed green.
	Health string `json:"health,omitempty"`
	// SecretSync is how far the app's secret env has got into the cluster:
	// ""|pending|syncing|ready|failed (secrets.go). It is best-effort and never
	// fails a deploy, so `pending` is ordinary right after one.
	SecretSync string `json:"secretSync,omitempty"`
	// SecretSyncDetail is the honest reason when the sync is not ready — a missing
	// CRD, an RBAC grant, a per-tenant credential. Empty when it is.
	SecretSyncDetail string `json:"secretSyncDetail,omitempty"`
	// CreatedAt is when the app was created, unix seconds.
	CreatedAt int64 `json:"createdAt"`
	// UpdatedAt is when it last changed, unix seconds. Every lifecycle transition
	// moves it, so it tracks deploys as well as edits.
	UpdatedAt int64 `json:"updatedAt"`
}

func toAppOut(a Application) appOut {
	env := []EnvVarJSON{}
	if a.EnvJSON != "" {
		_ = json.Unmarshal([]byte(a.EnvJSON), &env)
	}
	// Never echo secret values back over the API — mask them.
	for i := range env {
		if env[i].Secret {
			env[i].Value = ""
		}
	}
	domains := []string{}
	if a.DomainsJSON != "" {
		_ = json.Unmarshal([]byte(a.DomainsJSON), &domains)
	}
	return appOut{
		ID: a.ID, Org: a.Org, ProjectID: a.ProjectID, Slug: a.Slug, Name: a.Name,
		Description: a.Description, Environment: a.Environment, Source: a.Source,
		Repo:      gitSource{URL: a.RepoURL, Branch: a.RepoBranch, Provider: a.RepoProvider},
		Image:     imageView{Repository: a.ImageRepo, Tag: a.ImageTag},
		BuildType: a.BuildType, Dockerfile: a.Dockerfile, Env: env, Port: a.Port,
		Replicas: a.Replicas, StorageGB: a.StorageGB, Domains: domains, Status: a.Status, Namespace: a.Namespace,
		CurrentDeploymentID: a.CurrentDeploy, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
}

type deploymentView struct {
	// ID is the deployment's id (`dep_…`), minted when the attempt is recorded.
	// The app's currentDeploymentId points at one of these.
	ID string `json:"id"`
	// Org is the tenant the deployment belongs to, from the validated identity.
	Org string `json:"org"`
	// ApplicationID is the app this deployed — the app's `id`, not its slug.
	ApplicationID string `json:"applicationId"`
	// Version counts this app's deployments, from 1 and monotonically. It is what
	// ORDERS them: a deploy only goes live if no higher version already is, so a
	// build that finishes late is superseded instead of overwriting a newer one.
	Version int `json:"version"`
	// Status is where the attempt got to: `building` while its image is being
	// built, `deploying` once its CR reached the cluster — which is the terminal
	// success state, the app's own status is what turns `live` — `error` with the
	// reason in Message, or `superseded` when a newer version went live first.
	Status string `json:"status"`
	// Source is which lane produced it: `git` (built from the repo) or `image`
	// (an already-built ref deployed as-is, including promote and rollback).
	Source string `json:"source"`
	// Commit is the git ref this built — the commit a deploy or a push named,
	// else the app's branch. Empty for an image deploy, which builds nothing.
	Commit string `json:"commit,omitempty"`
	// Image is the full `repo:tag` this deployment put in the CR. For a git deploy
	// it is the ref the in-cluster build pushes to, known before the build runs.
	Image string `json:"image,omitempty"`
	// BuildID is the build record behind a git deploy, whose logs and status live
	// at /v1/platform/builds. Empty for an image deploy.
	BuildID string `json:"buildId,omitempty"`
	// Message is why this attempt is not live: the failure, or the note that a
	// newer deployment went live before this build finished. Empty while it is fine.
	Message string `json:"message,omitempty"`
	// CreatedAt is when the attempt was recorded, unix seconds.
	CreatedAt int64 `json:"createdAt"`
	// UpdatedAt is its last transition, unix seconds — so for a terminal
	// deployment it is when it reached that state.
	UpdatedAt int64 `json:"updatedAt"`
}

func toDeploymentView(d Deployment) deploymentView {
	return deploymentView{
		ID: d.ID, Org: d.Org, ApplicationID: d.ApplicationID, Version: d.Version,
		Status: d.Status, Source: d.Source, Commit: d.Commit, Image: d.Image,
		BuildID: d.BuildID, Message: d.Message, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt,
	}
}

// ── application handlers ─────────────────────────────────────────────────────

// createAppReq is a new application, from a git repo or a container image.
//
// Every field but Project carries `url:"-"`, which is what keeps this a BODY:
// zip's binder fills an In field from the query string as well as the body, and
// this route has never taken an application's fields there — without the opt-out
// `?slug=other` would silently redirect the write the body asked for.
type createAppReq struct {
	// Project is the project to create the application under, from the path.
	Project string `json:"project"`
	// Name is the application's display name. Required; the slug is derived from
	// it when none is given.
	Name string `json:"name" url:"-"`
	// Slug is the app's identity in the cluster — its CR name and part of its
	// host. Given or derived from Name, it must match
	// `^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`, and one already used in this
	// project is 409.
	Slug string `json:"slug" url:"-"`
	// Description is free text about what the application is.
	Description string `json:"description" url:"-"`
	// Environment is the deploy target this app names ("production" by default).
	Environment string `json:"environment" url:"-"`
	// Source is `git`, which requires repo.url, or `image`, which requires
	// image.repository. Anything else is 400.
	Source string `json:"source" url:"-"` // git | image
	// Repo is the git source to build from, for source `git`.
	Repo gitOrigin `json:"repo" url:"-"`
	// Image is the container image to run, for source `image`.
	Image imageOrigin `json:"image" url:"-"`
	// BuildType is `pack` — the zero-config default that detects any project —
	// or `dockerfile`, the explicit escape hatch. An image app never builds.
	BuildType string `json:"buildType" url:"-"`
	// Dockerfile is the path to build from, for buildType `dockerfile`.
	Dockerfile string `json:"dockerfile" url:"-"`
	// Port is the container port the app listens on.
	Port int `json:"port" url:"-"`
	// Replicas is how many copies to run; clamped to the deployment's limit
	// rather than refused.
	Replicas int `json:"replicas" url:"-"`
	// StorageGB is the persistent volume size in GiB; absent means stateless.
	// Clamped to the deployment's limit rather than refused.
	StorageGB int `json:"storageGb" url:"-"`
	// Env is the application's environment. Keys must match
	// `^[A-Za-z_][A-Za-z0-9_]*$`; a variable marked `secret: true` is sealed into
	// KMS and its plaintext is never written to the database.
	Env []EnvVarJSON `json:"env" url:"-"`
	// Domains are extra ingress hosts. The canonical default host is always
	// attached; a bare custom host is refused here and must go through
	// add-domain → verify first.
	Domains []string `json:"domains" url:"-"`
}

// gitOrigin is the git source an application builds from. It is a named type
// rather than the anonymous struct it was, because the document names what it
// publishes and an anonymous struct has no name to publish.
type gitOrigin struct {
	// URL is the repository clone URL. Required for source `git`, and validated
	// against the same allowlist the privileged build enforces.
	URL string `json:"url"`
	// Branch is the branch to build; defaults to `main` for a git source.
	Branch string `json:"branch"`
}

// imageOrigin is the container image an application runs.
type imageOrigin struct {
	// Repository is the image repository. Required for source `image`.
	Repository string `json:"repository"`
	// Tag is the image tag to deploy; `latest` when omitted.
	Tag string `json:"tag"`
}

// requireProject confirms the request's project exists in IAM for org, returning
// its name (the app-scope key) or a mapped 404/500. It is the ONE place the app
// routes verify project existence before touching platform's app tree.
func requireProject(s *cloud.Service[state], ctx context.Context, org, project string) (string, error) {
	project = slugOf(project)
	ok, err := projectLive(s, ctx, org, project)
	if err != nil {
		return "", zip.Errorf(http.StatusInternalServerError, "get project: %v", err)
	}
	if !ok {
		return "", zip.ErrNotFound("project not found")
	}
	return project, nil
}

// projectLive reports whether org's project exists, the one answer requireProject
// and the orphan reaper both read. The DEFAULT project is implicit — part of what
// an org IS. Its row is owed by IAM provisioning, and no surface (run, apps under
// it, the reaper) fails or reaps an org's apps for a row IAM owes it. Every other
// project must exist in IAM.
func projectLive(s *cloud.Service[state], ctx context.Context, org, project string) (bool, error) {
	if project == principal.DefaultProject {
		return true, nil
	}
	return s.State.projects.Exists(ctx, org, project)
}

// createApp creates an application from a git repo or a container image.
//
// It registers a new application under one of the caller org's projects and
// answers 201 with it. Creating does NOT deploy: the app lands in `draft` and
// nothing reaches the cluster until /deploy.
//
// `source` is `git` — which requires `repo.url` — or `image`, which requires
// `image.repository`; anything else is 400. A git app builds with zero-config
// `pack` by default and may opt into `dockerfile`; an image app never builds. The
// repo URL and Dockerfile path are validated here against the SAME allowlist the
// privileged build enforces, so an unsafe source is refused before it is ever
// persisted.
//
// The `slug` is the app's identity in the cluster: given or derived from `name`,
// it must match `^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`, and a slug already used in
// this project is 409. `replicas` and `storageGb` are clamped to the deployment's
// limits rather than refused.
//
// Env keys must match `^[A-Za-z_][A-Za-z0-9_]*$`. A variable marked `secret: true`
// is SEALED into KMS and its plaintext is never written to the database — and if
// KMS is unavailable the create fails 503 rather than falling back to storing a
// secret in the clear.
//
// The app is seeded with its canonical default host, so it has a working HTTPS URL
// the moment it deploys. A bare custom domain cannot be attached here — it has to
// go through add-domain and DNS verification first. Requires a validated
// principal; 401 without one, and every cluster object it will later create lands
// in that org's own `tenant-<org>` namespace.
func (o ops) createApp(ctx context.Context, body *createAppReq) (*appOut, error) {
	s := o.s
	c, org, err := o.caller(ctx)
	if err != nil {
		return nil, err
	}
	l := laneOf(org, cloud.Admin.Admits(cloud.AuthorityOf(c)))
	tier, _ := resolveBuildTier(s, ctx, l, org, strings.TrimSpace(c.User()))
	if err := checkFreeAppLimit(s, ctx, org, tier); err != nil {
		return nil, err
	}
	project, err := requireProject(s, ctx, org, body.Project)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	slug := normalizeSlug(body.Slug, name)
	if !slugRE.MatchString(slug) {
		return nil, zip.ErrBadRequest("slug must match ^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$")
	}
	source := strings.ToLower(strings.TrimSpace(body.Source))
	switch source {
	case "git":
		if strings.TrimSpace(body.Repo.URL) == "" {
			return nil, zip.ErrBadRequest("source 'git' requires repo.url")
		}
		// (CRIT-1) Reject an unsafe repo.url / dockerfile at the boundary (400)
		// before it is ever persisted or reaches the privileged build. This is the
		// SAME validator the build path enforces (validate.go) — refusing early is
		// defense in depth + a clear client error, not a new rule.
		if _, err := validateRepoURL(body.Repo.URL); err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
		if strings.TrimSpace(body.Dockerfile) != "" {
			if _, err := validateDockerfile(body.Dockerfile); err != nil {
				return nil, zip.ErrBadRequest(err.Error())
			}
		}
	case "image":
		if strings.TrimSpace(body.Image.Repository) == "" {
			return nil, zip.ErrBadRequest("source 'image' requires image.repository")
		}
	default:
		return nil, zip.ErrBadRequest("source must be 'git' or 'image'")
	}
	// buildType is a function of source: an image app never builds ("image"); a
	// git app defaults to zero-config pack and may opt into the dockerfile escape
	// hatch. The build path (buildFrontendCmd) keys off dockerfile presence, so
	// buildType is honest metadata, not a second switch.
	buildType := "image"
	if source == "git" {
		buildType = strings.ToLower(strings.TrimSpace(body.BuildType))
		if buildType == "" {
			buildType = "pack"
		}
		if !buildTypes[buildType] {
			return nil, zip.ErrBadRequest("buildType must be 'pack' or 'dockerfile'")
		}
	}
	// Validate env keys at the boundary, then SEAL secret:true values into KMS so
	// plaintext is NEVER persisted (sealSecretEnv blanks the stored value; the real
	// value lives only in the embedded KMS). Fails closed if KMS is unavailable —
	// a plaintext secret never lands in the DB as a fallback.
	for _, e := range body.Env {
		if !envKeyRE.MatchString(e.Key) {
			return nil, zip.ErrBadRequest("env key must match ^[A-Za-z_][A-Za-z0-9_]*$")
		}
	}
	// Validate the hosts asked for (the app's own name passes; a custom host at
	// create still 501s — it must go through add-domain → verify first), then take
	// the name, before anything is written: a name someone else holds is the 409,
	// never a renumbered slug.
	asked := sanitizeDomains(body.Domains)
	if err := validateOrgDomains(s, ctx, org, slug, asked); err != nil {
		return nil, err
	}
	id := genID("app")
	if err := claim(s, ctx, org, slug, holder(id)); err != nil {
		return nil, err
	}
	sealedEnv, err := sealSecretEnv(s, ctx, org, slug, body.Env)
	if err != nil {
		release(s, ctx, org, slug, holder(id))
		return nil, zip.Errorf(http.StatusServiceUnavailable, "%v", err)
	}
	envJSON, _ := json.Marshal(sealedEnv)
	// The canonical default host first, so every app has a working HTTPS URL the
	// moment it deploys.
	domainsJSON, _ := json.Marshal(appHosts(s, slug, asked))

	now := time.Now().Unix()
	a := Application{
		ID: id, Org: org, ProjectID: project, Slug: slug, Name: name, Description: strings.TrimSpace(body.Description),
		Environment: cmp.Or(strings.TrimSpace(body.Environment), "production"), Source: source,
		RepoURL: strings.TrimSpace(body.Repo.URL), RepoBranch: cmp.Or(strings.TrimSpace(body.Repo.Branch), branchDefault(body.Repo.URL)),
		RepoProvider: remote.Provider(body.Repo.URL), ImageRepo: strings.TrimSpace(body.Image.Repository), ImageTag: strings.TrimSpace(body.Image.Tag),
		BuildType: buildType, Dockerfile: strings.TrimSpace(body.Dockerfile), Port: portOr(body.Port), Replicas: s.State.k8s.limits.clampReplicas(body.Replicas),
		StorageGB: s.State.k8s.limits.clampStorage(body.StorageGB),
		EnvJSON:   string(envJSON), DomainsJSON: string(domainsJSON), Status: "draft", Namespace: tenantNamespace(org),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.State.store.CreateApplication(ctx, a); err != nil {
		release(s, ctx, org, slug, holder(id))
		if errors.Is(err, errConflict) {
			return nil, zip.ErrConflict("application slug already exists in this project")
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "persist: %v", err)
	}
	v := toAppOut(a)
	return &v, nil
}

// appList is one project's applications as a list answers them — a bare JSON
// array, named so the document can describe it.
type appList []appOut

// listApps returns the applications in one project, with what the cluster says
// about them.
//
// It lists the caller org's applications under one project. Each row carries the
// stored record and, for an app that is live or deploying, the LIVE phase and
// health read from its operator Service CR; an app with sealed env also carries
// its secret-sync state. Those cluster reads are best-effort — an unreachable
// cluster leaves those fields empty and never blocks the listing.
//
// The project must exist in IAM for this org, or the answer is 404; the `default`
// project is implicit and always accepted, because it is part of what an org IS.
// Requires a validated principal; 401 without one.
func (o ops) listApps(ctx context.Context, in *projectRef) (*appList, error) {
	s := o.s
	_, org, err := o.caller(ctx)
	if err != nil {
		return nil, err
	}
	project, err := requireProject(s, ctx, org, in.Project)
	if err != nil {
		return nil, err
	}
	rows, err := s.State.store.ListApplications(ctx, org, project)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list apps: %v", err)
	}
	out := make(appList, 0, len(rows))
	for _, a := range rows {
		v := toAppOut(a)
		// Attach live phase/health from the operator CR when the cluster is
		// reachable (best-effort; never blocks the list).
		if a.Status == "live" || a.Status == "deploying" {
			v.Phase, v.Health = s.State.k8s.observeService(ctx, org, a.Slug)
		}
		if len(secretEnvKeys(a.EnvJSON)) > 0 {
			v.SecretSync, v.SecretSyncDetail = s.State.k8s.observeSecretSync(ctx, org, a.Slug, true)
		}
		out = append(out, v)
	}
	return &out, nil
}

// loadApp resolves (projectName, app) for the caller's org, re-verifying tenancy
// at each hop: the project must exist in IAM, then the app under it. Returns the
// project name (the app-scope key / operator part-of label) and application, or a
// mapped HTTP error.
func loadApp(s *cloud.Service[state], ctx context.Context, org, project, app string) (string, Application, error) {
	project, herr := requireProject(s, ctx, org, project)
	if herr != nil {
		return "", Application{}, herr
	}
	a, err := s.State.store.GetApplication(ctx, org, project, slugOf(app))
	if errors.Is(err, errNotFound) {
		return "", Application{}, zip.ErrNotFound("application not found")
	}
	if err != nil {
		return "", Application{}, zip.Errorf(http.StatusInternalServerError, "get app: %v", err)
	}
	return project, a, nil
}

// getApp returns one application, with its live phase, health and secret sync.
//
// It returns a single application of the caller's org together with what the
// cluster currently reports for it: the operator Service CR's phase and health,
// and whether its sealed env has synced. An app this org and project do not have
// is 404. Requires a validated principal; 401 without one.
func (o ops) getApp(ctx context.Context, in *appRef) (*appOut, error) {
	s := o.s
	_, org, err := o.caller(ctx)
	if err != nil {
		return nil, err
	}
	_, a, err := loadApp(s, ctx, org, in.Project, in.App)
	if err != nil {
		return nil, err
	}
	v := toAppOut(a)
	v.Phase, v.Health = s.State.k8s.observeService(ctx, org, a.Slug)
	v.SecretSync, v.SecretSyncDetail = s.State.k8s.observeSecretSync(ctx, org, a.Slug, len(secretEnvKeys(a.EnvJSON)) > 0)
	return &v, nil
}

// deleteApp deletes an application and tears down what it runs.
//
// It removes the application record and tears down what it owns in the org's
// tenant namespace — its operator Service CR and its KMSSecret — then answers 204.
// An app this org and project do not have is 404, never a silent success.
//
// Teardown is best-effort by design: a cluster that refuses or is unreachable does
// not block the delete, so the record cannot be left orphaned behind a broken
// cluster; the failure is logged for operators and the orphan reaper reconciles
// it. Requires a validated principal; 401 without one.
func (o ops) deleteApp(ctx context.Context, in *appRef) (*cloud.Unit, error) {
	s := o.s
	_, org, err := o.caller(ctx)
	if err != nil {
		return nil, err
	}
	project, err := requireProject(s, ctx, org, in.Project)
	if err != nil {
		return nil, err
	}
	a, deleted, err := s.State.store.DeleteApplication(ctx, org, project, slugOf(in.App))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "delete: %v", err)
	}
	if !deleted {
		return nil, zip.ErrNotFound("application not found")
	}
	release(s, ctx, org, a.Slug, holder(a.ID))
	if err := s.State.k8s.deleteService(ctx, org, a.Slug); err != nil {
		s.Log.Warn("teardown service CR failed (continuing)", "org", org, "app", a.Slug, "err", err)
	}
	if err := s.State.k8s.deleteKMSSecret(ctx, org, a.Slug); err != nil {
		s.Log.Warn("teardown KMSSecret failed (continuing)", "org", org, "app", a.Slug, "err", err)
	}
	return nil, nil
}

// ── env management ─────────────────────────────────────────────────────────────

// setEnvReq is an application's whole environment set. Env carries `url:"-"` so
// the variables can only arrive in the body: this route has never taken them off
// the query string, and a binder that filled them from there would let a URL
// rewrite an app's environment.
type setEnvReq struct {
	// Project is the project the application lives under, from the path.
	Project string `json:"project"`
	// App is the application's slug, from the path.
	App string `json:"app"`
	// Env is the app's whole environment set, REPLACING what it had. Keys must
	// match `^[A-Za-z_][A-Za-z0-9_]*$`; a variable marked `secret: true` is
	// sealed into KMS and blanked in the database.
	Env []EnvVarJSON `json:"env" url:"-"`
}

// setEnv replaces an app's environment variables.
//
// It writes the app's whole environment set and answers the updated application.
// This is the one post-create write path for env, and it REPLACES rather than
// merges: a variable absent from the body is gone, and a secret dropped from the
// set leaves the app's Secret on its next deploy.
//
// Keys must match `^[A-Za-z_][A-Za-z0-9_]*$`. A value marked `secret: true` is
// sealed into KMS and blanked in the database, so plaintext is never persisted —
// and the write fails 503 if KMS is unavailable rather than storing one in the
// clear.
//
// The rule worth knowing: this does not restart anything. Once the app has been
// deployed the secret sync is re-declared immediately so the operator
// re-materialises the Secret, but RUNNING pods keep the environment they started
// with until their next deploy or restart. Requires a validated principal; 401
// without one.
func (o ops) setEnv(ctx context.Context, body *setEnvReq) (*appOut, error) {
	s := o.s
	_, org, err := o.caller(ctx)
	if err != nil {
		return nil, err
	}
	_, a, err := loadApp(s, ctx, org, body.Project, body.App)
	if err != nil {
		return nil, err
	}
	for _, e := range body.Env {
		if !envKeyRE.MatchString(e.Key) {
			return nil, zip.ErrBadRequest("env key must match ^[A-Za-z_][A-Za-z0-9_]*$")
		}
	}
	sealed, err := sealSecretEnv(s, ctx, org, a.Slug, body.Env)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "%v", err)
	}
	envJSON, _ := json.Marshal(sealed)
	a.EnvJSON = string(envJSON)
	a.UpdatedAt = time.Now().Unix()
	if err := s.State.store.UpdateApplication(ctx, a); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "persist env: %v", err)
	}
	// Re-declare the secret sync so an added/removed secret updates the KMSSecret CR
	// now (only meaningful once the tenant namespace exists — i.e. after a deploy).
	if a.Namespace != "" {
		ensureSecretSync(s, ctx, org, a)
	}
	v := toAppOut(a)
	v.Phase, v.Health = s.State.k8s.observeService(ctx, org, a.Slug)
	v.SecretSync, v.SecretSyncDetail = s.State.k8s.observeSecretSync(ctx, org, a.Slug, len(secretEnvKeys(a.EnvJSON)) > 0)
	return &v, nil
}

// ── health ───────────────────────────────────────────────────────────────────

// readiness is what the probe answers: whether this control plane can actually
// deploy anything, and when it cannot, why.
//
// It states its own HTTP status (see StatusCode) because the two outcomes are the
// SAME body at two codes — a degraded probe answers its real reason rather than
// the error envelope, so the reason is a field a client reads and not a string it
// parses out of a message.
type readiness struct {
	// Service is always "platform" — which control plane answered.
	Service string `json:"service"`
	// Status is "ok" when this plane can deploy, "degraded" when it cannot.
	Status string `json:"status"`
	// K8s is whether a cluster client resolved at all. False means no kubeconfig.
	K8s bool `json:"k8s"`
	// CRD is whether the operator App CRD was found, and is absent when no
	// cluster client resolved and the question could not be asked.
	CRD *bool `json:"crd,omitempty"`
	// Error is the real reason the plane is degraded; absent when it is not.
	Error string `json:"error,omitempty"`
}

// StatusCode is the code this answer carries: 200 for a plane that can deploy, 503
// for one that cannot. Declared on the op with zip.WithStatus, so the document,
// the SDKs and the CLI publish both.
func (r *readiness) StatusCode() int {
	if r.Status == "ok" {
		return http.StatusOK
	}
	return http.StatusServiceUnavailable
}

// health reports whether this control plane can actually deploy anything.
//
// A real probe, not a status page. It answers 200 only when the metadata store is
// open AND the cluster is genuinely reachable — proved by LISTING the operator App
// CRD, which settles reachability and CRD presence in one bounded call, and which
// is the exact question every deploy depends on. Anything else is 503 carrying the
// real reason and whether the CRD was found.
//
// A constructed cluster client proves nothing — it is built from a kubeconfig, not
// from a reachable apiserver — so this deliberately spends a round trip rather than
// reporting `ok` while every deploy fails. Not admin-gated: liveness has to be
// probe-able without a credential.
func (o ops) health(ctx context.Context, _ *cloud.Unit) (*readiness, error) {
	s := o.s
	res := readiness{Service: "platform", Status: "ok", K8s: s.State.k8s.dyn != nil}
	if s.State.k8s.dyn == nil {
		res.Status, res.Error = "degraded", s.State.k8s.initErr
		return &res, nil
	}
	if _, err := s.State.k8s.dyn.Resource(k8s.Apps).Namespace(scanOrder()[0]).
		List(ctx, metav1.ListOptions{Limit: 1}); err != nil {
		found := false
		res.Status, res.CRD, res.Error = "degraded", &found, err.Error()
		return &res, nil
	}
	found := true
	res.CRD = &found
	return &res, nil
}

// ── helpers ──────────────────────────────────────────────────────────────────

var envKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// normalizeSlug returns an explicit slug (lowercased/trimmed) or derives one
// from the name.
func normalizeSlug(explicit, name string) string {
	slug := strings.ToLower(strings.TrimSpace(explicit))
	if slug == "" {
		slug = slugify(name)
	}
	return slug
}

func slugify(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	prevDash := false
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteRune('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 40 {
		out = strings.Trim(out[:40], "-")
	}
	return out
}

func branchDefault(repoURL string) string {
	if strings.TrimSpace(repoURL) == "" {
		return ""
	}
	return "main"
}

// validateOrgDomains binds every ingress host that will render into the operator
// CR to the CALLER's own org (RED — cross-tenant/apex domain hijack). Without it,
// a tenant could set domains:["api.hanzo.ai"] or another org's host and the
// operator would render an Ingress claiming it. A host is accepted iff it is
// EITHER the app's own name "<slug>.<sitesHost>" (claimed for it in the one
// namespace, names.go) OR a BYO custom domain this org has already PROVEN
// ownership of (a verified platform_domains row). Every other host — another
// name under the apex, an unverified claim, another org's domain, a Hanzo apex —
// is refused, so an arbitrary host can only reach the ingress through add-domain
// → DNS verify, never blindly.
func validateOrgDomains(s *cloud.Service[state], ctx context.Context, org, slug string, domains []string) error {
	for _, d := range domains {
		if d == defaultHost(s, slug) {
			continue
		}
		if underSitesApex(s, d) {
			return zip.ErrForbidden("a host under " + s.State.sitesHost + " is an app's own name; this app's is " + defaultHost(s, slug))
		}
		// A custom host is allowed only when this org owns a VERIFIED claim on it.
		// LookupDomain is the global (cross-org) uniqueness read; we accept it only
		// when the row is this org's AND verified — a foreign or pending row is
		// refused, so the ownership boundary holds.
		if s.State.store != nil {
			if row, found, err := s.State.store.LookupDomain(ctx, d); err == nil && found && row.Org == org && row.Status == "verified" {
				continue
			}
		}
		return zip.Errorf(http.StatusNotImplemented,
			"custom domain %q is not verified for this org; add it to the app and complete DNS verification first (only the app's own %q, or an ownership-verified custom domain, is accepted)", d, defaultHost(s, slug))
	}
	return nil
}

// sanitizeDomains lowercases, trims, and drops empties/dupes from ingress hosts.
func sanitizeDomains(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, d := range in {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

// genID returns "<prefix>_<22-char-url-safe-token>" (96 bits of entropy).
// genID mints this package's ids: sixteen random bytes in base64url, which is the
// shape its rows already carry — shorter than the hex mint.ID makes, and not
// interchangeable with it for that reason.
//
// No error. crypto/rand.Read fills the buffer or panics; since Go 1.24 it cannot
// report a short read, so there was never a failure for a caller to handle.
func genID(prefix string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return prefix + "_" + base64.RawURLEncoding.EncodeToString(b)
}

// Shutdown closes the platform store. Idempotent. Mirrors the projects
// Shutdown contract so the serve layer releases subsystem resources uniformly.
func Shutdown() error {
	// UNREGISTER FIRST, because the registration outlives the thing it reaches.
	// The push builder is a closure over `mounted`, which the last line of this
	// function sets to nil — so a push arriving after a shutdown (a co-resident git
	// server draining, a rolling deploy) dispatched buildFromPush(nil, …) and
	// dereferenced a nil Service. A self-inflicted panic in the process that owns
	// builds, on the one path that is meant to be best-effort.
	//
	// Unregistered, OnGitPush falls to the plane and gets an honest failure from a
	// platform that is going away, which is what a caller can act on. Before the
	// guard below: an unregistration is correct whether or not a store was ever
	// opened, and Register is the one thing Mount does that has no other undo.
	cloud.RegisterPushBuilder(nil)
	if mounted == nil || mounted.State.store == nil {
		return nil
	}
	if mounted.State.cancel != nil {
		mounted.State.cancel() // stop the build reconciler
	}
	err := mounted.State.store.Close()
	mounted = nil
	return err
}
