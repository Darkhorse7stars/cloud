# Hanzo Content — the agentic-marketing loop

`apps/content` is the native Go marketing content loop — the ONE replacement for
the bespoke karma Python scripts (studio→S3→library.json→karma-queue→sync-*→karma.style).
It is a framework app-lane (like `cms`/`knowledge`): a framework MODULE (DocType
fixtures + a lifecycle hook) PLUS a thin control-plane subsystem. It opens NO store of
its own — content IS framework documents; content is a stateless orchestrator.

Multi-tenant for ANY brand with zero brand-specific code: org = tenant (validated IAM
owner), `project` field = brand/site sub-scope.

## The pieces

| File | Concern |
|------|---------|
| `lifecycle.go` | the ONE state machine (states + legal edges), a pure value |
| `doctypes.go`  | module "marketing": `Campaign`, `SocialPost`, `Asset` fixtures |
| `hooks.go`     | before_save gate enforcing status-edge legality on EVERY write |
| `content.go`   | Mount + `/v1/content/*` handlers + exported `Transition` |
| `generate.go`  | `Generator` client (zen5 copy + studio assets) + `Generate` write path |
| `publish.go`   | `Distributor` client + `Publish` |
| `channels.go`  | the REAL `Distributor`: asks `apps/social` (the one publish lifecycle) over the plane |
| `storefront.go`| `Storefront` client (Hanzo Commerce) + `StorefrontPublish`: a published catalog `Asset` → the storefront product image |

## Lifecycle (one state machine, one place)

```
draft → in_review → approved → queued → published        (+ archived off any; reopen → draft)
```

- `lifecycle.go` owns the rule (`transitions`, `CanTransition`). Two consumers read it:
  the before_save hook (enforces edges at the storage boundary — even a raw
  `PUT /v1/framework/:doctype` cannot make an illegal jump) and the `/v1/content`
  transition endpoint (same check + the distribution side effect). Side effects live
  ONLY in the endpoint, never the hook.
- `queued`/`published` trigger a channel fan-out (`entersDistribution`). The site is
  PULL: `published` == site-visible, so the site reads live docs directly (no push).

## Surface (`/v1/content/*`, org-scoped via `principal.Org`)

```
GET  /v1/content/lifecycle                     states + legal edges (console board columns)
GET  /v1/content/board?status=&project=&doctype=&limit=   cross-DocType queue board
POST /v1/content/generate    {doctype,brief,...}          draft via zen5+studio → 201
POST /v1/content/publish     {doctype,name,scheduleAt}    distribute to channels
GET  /v1/content/channels                                 a brand's connected channels
POST /v1/content/:doctype/:name/transition {to,scheduleAt}  lifecycle move (+ distribution)
```

CRUD/tenancy/permissions/install are the framework's generic surface — content adds NO
parallel CRUD. Raw content reads/writes go to `/v1/framework/<DocType>`; install the
lane per-org with `POST /v1/framework/modules/marketing/install`.

## In-process client (the exported ops)

`Generate`/`Publish`/`Transition` are the ONE implementation. The HTTP handlers AND the
automations connector (`apps/automations/connector_content.go`) both call them, so a
human console, an `/v1/automations` flow, an MCP `tools/call`, and a headless hanzo-bot
drive the same code. They read/write the CMS through `framework.Ingest/Get/Search/
UpdateData/Installed` (validation + lifecycle hooks run through those).

## Autonomous loop

The `content` automations connector exposes `content_generate`/`content_transition`/
`content_publish` as flow steps AND as tools on the unified plane (`POST /v1/tools/call`,
and therefore on the fleet's one MCP endpoint). It calls the
ops IN-PROCESS (org-scoped by `rc.Org`) — NOT `core.http_request`, whose SSRF guard
blocks internal `/v1/*`. Canonical flow (cron polling trigger):

```
content_generate → core.wait_for_approval → content_transition → content_publish
```

## Edges (wired in `Mount`, follow-ups)

- `Generator`: zen5 copy via `deps.AI.ChatCompletion` (metered `b.Bill.Gate/MeterUsage`)
  + studio assets via the ComfyUI `POST /prompt` Qwen-Image-Edit-2511 graph.
- `Distributor`: `apps/social` over the plane — `social_channels_list` (channels) and
  `social_post_create` (one post per channel, keyed `content/<doctype>/<name>|<channel>`,
  `status: now|scheduled`). Content holds no social credential and sends nothing itself:
  the post lives in social, once, and its state (`scheduled`, `submitted`, `published`,
  `failed`, `rejected`) is social's record of the provider's answer. `external_ids` maps
  channel → social's post id.

Until wired, both are the fail-closed default: generate/publish/channels return 503,
and a transition into distribution records `distribution:{"status":"not_configured"}`
WITHOUT failing the status change. Social not being part of the deployment is that same
503. Never a 5xx from a foreseeable condition.

### The double-post window (closed)

Red review's last open item: `external_ids` is recorded only after the whole fan-out, and
the per-item lease can be stolen from a live holder after `publishLeaseTTL` (pinned by
`TestRedLease_ExpiredLiveHolderIsPreempted`), so a contender could re-read an empty
skip-set and post the whole set again. That no longer double-posts: every post is keyed
by (item, channel) in social, and a repeat of the same key returns the post that exists
and sends nothing (`TestPublishRepeatWithEmptySkipSetDoesNotDoublePost`, and in social
`TestLifecycle_DuplicateScheduleDoesNotDoublePost`). Content never re-sends a failed
post on its own — social cannot always know whether a failed send reached the network —
so a failed channel names social's post, and the retry is a deliberate publish in social
(`TestPublishNeverResendsAFailedPost`).

## karma migration

karma.style swaps its data sources onto this CMS (markup unchanged): `journal.json` →
`GET /v1/framework/Post?filters=[["status","in",["published"]]]`; products stay Hanzo
Commerce (`design` == the product `slug` is the join key). library.json/karma-queue/
sync-* are subsumed: studio render → `Asset`, blog → `Post`, social → `SocialPost`,
campaign → `Campaign`; the lifecycle replaces karma-queue. Phase 2 widens cms
`Post`/`Page`/`Article` `status` to this shared lifecycle so ONE state machine governs
all publishable content.

### the product image: the Storefront edge (`storefront.go`)

The OLD image path was a BUILD-TIME batch: studio → S3 → `library.json` → `sync-*` →
site build (`img/<slug>/<role>.webp`). That whole pipeline is replaced by ONE edge on
the publish transition. karma.style already reads its product images at RUNTIME from
Hanzo Commerce (`site/commerce.js`: `GET /v1/store/:store/listing` → `headerImage.url`),
so the client is: when a catalog `Asset` (kind ∈ {ecom,product,lifestyle}, non-empty
`design`) transitions to `published`, `StorefrontPublish` upserts the org's commerce
store **Listing** keyed by `design` (== product slug) so its `headerImage` points at the
asset's **S3 URL** (`file` object key → `CONTENT_ASSET_PUBLIC_BASE`, default
`https://s3.hanzo.ai/hanzo-studio`). No copy, no re-host, no build step — the Asset stays
the origin, the commerce Listing is the runtime display layer karma already reads.

- ONE path, decomplected exactly like the social `Distributor`: `Storefront` is the edge
  (Hanzo Commerce), `StorefrontPublish` is the stable orchestration fired as a
  best-effort side effect of the `published` edge in `Transition` (never rolls back the
  status, never 5xxes). Non-catalog / non-`Asset` items are skipped (nil result).
- Tenant-scoped: the S2S call is `Authorization: Bearer <COMMERCE_SERVICE_TOKEN>` +
  `X-Org-Id=<org>` over the co-resident/standalone commerce transport
  (`apps/commerce/transport`) — the SAME admin S2S pattern billing/account use; commerce
  trusts `X-Org-Id` ONLY behind the service token, so every write stays on the caller's
  own store (`GET /v1/store/current` resolves it).
- Fail-closed: no `COMMERCE_SERVICE_TOKEN` (or no store yet) ⇒ `not_configured`, recorded
  on the transition result WITHOUT failing the publish. Env: `COMMERCE_SERVICE_TOKEN`,
  `CLOUD_COMMERCE_HTTP_URL` (blank ⇒ in-process when co-resident), `CONTENT_ASSET_PUBLIC_BASE`.
- Scope note: sets the single `headerImage` (what karma renders today), last catalog
  publish wins. A role→gallery `Media` fan-out (front→header, back/life→gallery) is a
  clean follow-up once the storefront renders a gallery.
