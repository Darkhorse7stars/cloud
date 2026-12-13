# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package edge

struct ProvidersOut {
    Default   text        @0
    Providers list<bytes> @8
}

struct Result {
    Provider text  @0
    Data     bytes @8
}

struct analyticsIn {
    Zone       text @0
    Provider   text @8
    Since      text @16
    Until      text @24
    Continuous text @32
}

struct cacheRulesPutIn {
    Zone     text        @0
    Provider text        @8
    Rules    list<bytes> @16
}

struct purgeIn {
    Zone       text       @0
    Provider   text       @8
    Everything bool       @16
    Files      list<text> @24
}

struct tieredCacheSetIn {
    Zone          text @0
    Provider      text @8
    Value         text @16
    SmartTopology bool @24
}

struct zoneRef {
    Zone     text @0
    Provider text @8
}

struct zonesIn {
    Provider  text @0
    Page      text @8
    PerPage   text @16
    Name      text @24
    Status    text @32
    Order     text @40
    Direction text @48
}

interface edge {
    # Lists registered Hanzo Edge provider adapters and reports which
    # ones have KMS credentials connected for the caller's org. Any org member may read.
    get_edge_providers() returns (rep: ProvidersOut)
    # Lists the edge zones visible to the org's configured edge provider.
    # Any org member may read. DNS record management remains on /v1/dns.
    get_edge_zones(req: zonesIn) returns (rep: Result)
    # Reads one edge zone from the org's configured edge provider. Any org
    # member may read.
    get_edge_zones_by_zone(req: zoneRef) returns (rep: Result)
    # Reads traffic and cache analytics for an edge zone. Any org
    # member may read.
    get_edge_zones_by_zone_analytics(req: analyticsIn) returns (rep: Result)
    # Reads a zone's active edge cache ruleset. Any org member
    # may read.
    get_edge_zones_by_zone_cache_rules(req: zoneRef) returns (rep: Result)
    # Reads a zone's tiered edge caching setting. Any org
    # member may read.
    get_edge_zones_by_zone_tiered_cache(req: zoneRef) returns (rep: Result)
    # Toggles tiered edge caching (or smart topology) on a zone
    # using the org's KMS-sealed edge credentials. Requires org admin.
    patch_edge_zones_by_zone_tiered_cache(req: tieredCacheSetIn) returns (rep: Result)
    # Invalidates edge cache entries for a zone (either purge_everything
    # or up to 30 explicit file URLs) using the org's KMS-sealed edge provider
    # credentials. Requires org admin.
    post_edge_zones_by_zone_purge(req: purgeIn) returns (rep: Result)
    # Replaces a zone's edge cache ruleset using the org's
    # KMS-sealed edge credentials. Validates every rule fail-closed before calling
    # the provider. Requires org admin.
    put_edge_zones_by_zone_cache_rules(req: cacheRulesPutIn) returns (rep: Result)
}

# ---------------------------------------------------------------------
# 9 op(s) here. What follows is what this schema does not carry.
#
# opaque (2) — crosses, arrives without its name:
#   ProvidersOut.Providers  edge.ProviderStatus (list element)
#   cacheRulesPutIn.Rules  edge.CacheRule (list element)
#
# renamed (4) — spelled differently here than on every other surface:
#   get_edge_zones_by_zone_cache-rules  ->  get_edge_zones_by_zone_cache_rules
#   get_edge_zones_by_zone_tiered-cache  ->  get_edge_zones_by_zone_tiered_cache
#   patch_edge_zones_by_zone_tiered-cache  ->  patch_edge_zones_by_zone_tiered_cache
#   put_edge_zones_by_zone_cache-rules  ->  put_edge_zones_by_zone_cache_rules
