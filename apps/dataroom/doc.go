// Package dataroom is Hanzo's clean-room native Go secure document room, trust
// centre, and Google Shared Drive sync subsystem (Apache-2.0 / MIT).
//
// It runs 100% natively in-process inside the unified hanzoai/cloud binary on the
// /v1/dataroom/* surface (HIP-0106) — zero external runtime, zero JavaScript VM,
// zero standalone pod.
//
// ARCHITECTURE. All domain logic — documents, data rooms, hierarchical folder
// memberships, shareable links with bcrypt password / email / allow-deny / expiry
// access controls, viewer sessions, per-page view analytics, the audit trail, trust
// centres, and bidirectional Google Shared Drive folder/file sync — is implemented
// natively in Go over Hanzo's per-tenant store pool (one encrypted SQLite file per
// org via cek, or one PostgreSQL schema per org when CLOUD_SQL_DSN is set), with
// one atomic write transaction per request:
//
//	native Go engine (engine.go, trust.go, drive.go) + per-tenant Schema + bcrypt
//	                                 │
//	         goja.NewBase (store-only) + object storage (cloud.S3)
//	                                 │
//	                        /v1/dataroom/* zip routes
//
// STORAGE. Document BYTES never touch the relational store or local disk: bytes
// live in the cloud object-storage client (cloud.S3 — the S3 data plane) under
// dataroom/<TenantSegment(org)>/<128 random bits>, an injective, path-safe,
// org-scoped key, and the per-tenant relational store persists only the key and the
// metadata: folder paths, share links, trust-centre records, per-page view analytics
// rows and the audit trail. A file enters through one path (store): checked, put on
// object storage, then recorded, and removed again if the row is refused.
//
// SHARE LINKS. A link is a random id that opens one room or one document through
// its gates, in the order the authenticate route documents: an archived or unknown
// link is 404, an expired one 403, then the address (required, then the deny list,
// then the allow list — a link that names an address in either list asks for one),
// then the bcrypt password. Passing them opens a viewing session; the session, not
// the link id, is what authorises bytes and page reports, and it is only as live as
// its link. The owner archives a link to close it at once — for visitors who have
// not entered and for ones already inside — and the link, its views and its trail
// stay readable.
//
// THE VIEWER. GET /view/{linkId} answers what a page needs to draw a gate and no
// more; authenticate answers the session and the room's documents (name, page
// count, size, type); each document streams as a range-safe, type-from-the-bytes
// response, as an attachment when the link allows download; and pageview reports
// the pages shown.
//
// AUDIT. Every owner action and every visitor act or refusal is one append-only row
// (audit.go): who (the validated user, or the address a visitor stated), what, what
// it was about, when, and for a refusal why. A success row is written in the
// transaction that made the change, so an action cannot commit without its record;
// refusals are written after their rollback. The owner reads it newest first, a page
// at a time, at GET /v1/dataroom/audit; view and page_view stay the analytics
// read-model beside it.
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
// links/sync, share links, analytics, the audit trail, and the trust desk — require
// a validated cloud principal (principal.Org → org) admitted by cloud.Admin (a
// SuperAdmin, or an admin of that org). A member who is neither is refused 403.
// Every write is also guarded against cross-site request forgery (cloud.CSRF).
// Public viewer routes carry no principal and resolve their org from the
// cross-tenant link index, and published trust centres resolve through the opt-in
// trust slug index.
//
// ACTIVATION. dataroom mounts under the mount-all default (empty CLOUD_ENABLE),
// serving /v1/dataroom/* from first boot.
package dataroom
