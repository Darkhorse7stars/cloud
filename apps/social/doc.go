// Package social is posting to every social account you own, now or on a schedule.
//
// An org's connected channels (X, Facebook, Instagram, LinkedIn, TikTok,
// YouTube, Threads) and the posts it publishes or schedules to them.
//
// Two entities. An account is a connected channel (the hanzoai/social stack's
// "integration": GET /public/v1/provider), and a post is content published or
// scheduled to a channel (POST /public/v1/posts {type:now|schedule, date, …}).
// Scheduling is not a third entity — it is a post with Status=="scheduled"
// carrying a future ScheduleAt.
//
// ONE PUBLISH AND SCHEDULE LIFECYCLE. This app is the only place a post is published or
// scheduled, for every org, whatever surface made it: /v1/social/posts, /v1/post, the
// social_post_* plane ops, and apps/content's distribution, which asks social over the
// plane (social_post_create with an idempotency key) instead of calling a social API of
// its own. A post exists once, here.
//
//	draft → scheduled → (publishing) → submitted → published
//	                                 ↘ failed (retryable) | rejected (edit to retry)
//
// A caller sets draft or scheduled, nothing else. submitted, published, failed and
// rejected are the provider's answer: published when the network answered with the
// live post, submitted when post.hanzo.ai accepted it for delivery (its later report,
// by poller or webhook, moves the SAME row to published or failed), failed when nothing
// went out (a missing, expired or refused credential included), rejected when the
// provider refused this post. A 2xx that names no post is a failure, never published.
//
// Repeats are safe: a create carrying an idempotencyKey the org already used returns
// that post and sends nothing; a post that has gone out cannot be edited back onto the
// schedule; the publish claim (store.ClaimForPublish) lets one caller send a post.
//
// The publish edge (publish.go) is the same for every org. An account connected through
// post.hanzo.ai (ExternalID "postiz:<integration>") is sent through the relay with the
// org's OWN relay key, read from KMS at orgs/<org>/social/postiz/POSTIZ_API_KEY acting for
// that org, so one org can never send through another's workspace. Any other account is
// sent through the provider app with the token sealed for it. Nothing is configured by
// org name; an org with no key or no deployment app gets an itemized 503, never a fake
// success. A claimed attempt runs to its answer even if the caller gives up, so an
// answer is never lost and a taken post never reset to retryable.
//
// Relay reports (poller, webhook) come from the admin workspace only, so today only
// posts sent through that workspace move from submitted to published by report. An org
// sending through its own workspace needs its own poller or webhook for that; until
// then its relay posts stay honestly submitted. An account connected through the
// provider app is answered published or failed at the send.
//
// Tenant isolation is enforced SERVER-SIDE on every request: the org is
// principal.Org(c) — the value SanitizeIdentity minted from the VALIDATED bearer
// owner claim (HIP-0026) — and NEVER a client-supplied header. Every store query
// filters WHERE org=?, so one tenant can never read or mutate another's data.
//
// Surface (all org-scoped; /v1 only):
//
//	GET    /v1/social/summary            per-org roll-up (posts/scheduled/published/accounts)
//	GET    /v1/social/providers          publish-readiness per network (+ missing creds)
//	GET    /v1/social/accounts           list accounts (?provider=)      -> {data:[…]}
//	POST   /v1/social/accounts           connect an account             -> socialAccount (201)
//	GET    /v1/social/accounts/:id       account detail                 -> socialAccount
//	PUT    /v1/social/accounts/:id       update an account              -> socialAccount
//	DELETE /v1/social/accounts/:id       disconnect an account
//	GET    /v1/social/posts              list posts (?status=)           -> {data:[…]}
//	POST   /v1/social/posts              create/schedule a post          -> socialPost (201)
//	GET    /v1/social/posts/:id          post detail                    -> socialPost
//	PUT    /v1/social/posts/:id          update a post                  -> socialPost
//	DELETE /v1/social/posts/:id          delete a post
//	POST   /v1/social/posts/:id/publish  publish a post now              -> socialPost
//
// serve.go auto-registers GET /v1/social/health (this subsystem does not set
// OwnsHealth, so the generic always-ok liveness route serves it).
package social
