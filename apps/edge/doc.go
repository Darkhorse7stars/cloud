// Package edge implements the Hanzo Edge control plane at /v1/edge.
//
// Hanzo Edge is a provider-agnostic CDN and edge cache management surface for
// zones, traffic analytics, cache invalidation (purge), cache rulesets, and
// tiered caching. It is distinct from /v1/dns (provider-agnostic DNS zones and
// records over CoreDNS or external DNS backends) and /v1/ingress (in-cluster
// ingress routing).
//
// Multi-provider by design: every operation dispatches through the pluggable
// Provider interface. Credentials are loaded per-org from Hanzo KMS via
// provider.TokenFor (fail-closed, strictly tenant-isolated). Callers select an
// edge provider explicitly via ?provider=<slug> or X-Edge-Provider, or omit it
// to use the org's default connected edge provider.
package edge
