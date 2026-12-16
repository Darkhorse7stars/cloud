// Package captable is Hanzo Cloud's cap table service: stakeholders, share
// classes, share certificates and transfers, equity plans and option grants, SAFEs
// and convertible notes, funding rounds and investments, and the deterministic
// ownership and fully-diluted summary computed from them.
//
// It is written in Go directly over Hanzo's per-tenant storage (HIP-0106). Every
// tenant store opens lazily on first use — either as an encrypted per-tenant SQLite
// database under cloud.DataDir() or, when CLOUD_SQL_DSN is configured, as an
// isolated schema on hanzo-sql — and each request runs inside a single serialized
// transaction via dialect.BeginWrite. The engine (engine.go) is native Go over a
// store-only goja.BaseHost, which supplies the stores and runs no script:
//
//	/v1/captable/* zip routes  +  in-process facade (facade.go)
//	                         │
//	              native Go engine (engine.go)
//	                         │
//	           per-tenant store (SQLite / hanzo-sql)
//
// Every route resolves the organization from the VALIDATED cloud principal
// (principal.Org), never from a client header, and that org both selects the
// tenant database and scopes every SQL query. Every route — read or write —
// requires the platform's Admin scope (cloud.Admin: a SuperAdmin, or an admin of
// that org); a member who is neither is refused 403. Every write is also checked
// by cloud.CSRF so cross-site cookie requests are refused 403.
//
// The ledger (GET /v1/captable/ledger) is derived from this store's own rows and
// the transfers and cancellations recorded beside them, and nothing here is wired
// to a chain, so it records what was entered in this cap table and not what an
// on-chain registry holds.
//
// ACTIVATION: captable mounts under the mount-all default (empty CLOUD_ENABLE),
// serving /v1/captable/* directly in-process from first boot with no external
// sidecars, script runtimes, or separate database dependencies.
package captable
