// Package dataroom is Hanzo's clean-room native Go secure document room, trust
// centre, and Google Shared Drive sync subsystem (Apache-2.0 / MIT).
//
// It runs 100% natively in-process inside the unified hanzoai/cloud binary on the
// /v1/dataroom/* surface (HIP-0106) — zero external runtime, zero JavaScript VM,
// zero standalone pod.
//
// ARCHITECTURE. All domain logic — documents, data rooms, hierarchical folder
// memberships, shareable links with bcrypt password / email / allow-deny / expiry
// access controls, viewer sessions, per-page view analytics, trust centres, and
// bidirectional Google Shared Drive folder/file sync — is implemented natively in
// Go over Hanzo's per-tenant store pool (one encrypted SQLite file per org via
// cek, or one PostgreSQL schema per org when CLOUD_SQL_DSN is set), with one
// atomic write transaction per request:
//
//	native Go engine (engine.go, trust.go, drive.go) + per-tenant Schema + bcrypt
//	                                 │
//	          goja.NewBase (store-only) + object storage (deps.VFS)
//	                                 │
//	                        /v1/dataroom/* zip routes
//
// STORAGE. Document BYTES never touch the relational store or local disk: bytes
// live in the cloud object-storage client (deps.VFS — the S3 data plane) keyed by
// an injective org-scoped opaque prefix (`dataroom/<TenantSegment>/<randKey>`),
// and the per-tenant relational store persists only metadata, folder paths, share
// links, trust-centre records, and per-page view-analytics rows.
//
// GOOGLE SHARED DRIVE SYNC. Each data room can be linked to a dedicated Google
// Shared Drive (with automatic fallback to a named Drive folder when the caller's
// Google account lacks Workspace Shared Drive creation permission) or to an
// existing Drive folder/Shared Drive. Bidirectional sync preserves folder trees
// in both directions, auto-exporting Google Docs, Slides, and Sheets to PDF into
// object storage and tracking Drive file IDs + modification times for idempotent
// re-syncs.
//
// AUTH. Admin routes — every read and every write of documents, rooms, Drive
// links/sync, share links, analytics, and the trust desk — require a validated
// cloud principal (principal.Org → org) admitted by cloud.Admin (a SuperAdmin, or
// an admin of that org). A member who is neither is refused 403. Every write is
// also guarded against cross-site request forgery (cloud.CSRF). Public viewer
// routes carry no principal and resolve their org from the cross-tenant link
// index, and published trust centres resolve through the opt-in trust slug index.
//
// ACTIVATION. dataroom mounts under the mount-all default (empty CLOUD_ENABLE),
// serving /v1/dataroom/* from first boot.
package dataroom
