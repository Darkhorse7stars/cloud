# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package devices

struct Device {
    ID        text        @0
    Kind      text        @8
    Name      text        @16
    OS        text        @24
    Arch      text        @32
    Version   text        @40
    State     text        @48
    Routable  bool        @56
    LastSeen  text        @64
    LinkedAt  text        @72
    Zap       text        @80
    Providers list<bytes> @88
}

struct DeviceLink {
    Kind    text @0
    Name    text @8
    OS      text @16
    Arch    text @24
    Version text @32
    Key     text @40
    Zap     text @48
}

struct DeviceLinked {
    ID       text @0
    Interval i64  @8
    Level    text @16
}

struct DeviceList {
    Devices list<bytes> @0
    Online  i64         @8
    Total   i64         @16
}

struct DeviceQuery {
    Kind  text @0
    State text @8
}

struct DeviceRef {
    ID text @0
}

struct DeviceRevoked {
    ID      text @0
    Revoked bool @8
}

struct SourceBeat {
    ID        text        @0
    At        text        @8
    Version   text        @16
    Zap       text        @24
    Providers list<bytes> @32
    Busy      i64         @40
    Sig       text        @48
}

struct SourceBeatReply {
    Interval i64  @0
    Level    text @8
    Revoked  bool @16
}

struct SourceDispatch {
    ID       text @0
    Provider text @8
    Instance text @16
}

struct SourceLease {
    ID    text @0
    Lease text @8
}

struct SourceReleased {
    Lease    text @0
    Released bool @8
}

struct SourceRoute {
    Zap      text @0
    Provider text @8
    Instance text @16
    Lease    text @24
    Expires  text @32
}

struct UsageQuery {
    By   text @0
    From text @8
    To   text @16
}

struct UsageView {
    Rows      list<bytes> @0
    Snapshots list<bytes> @8
}

interface devices {
    # Unlinks one of the signed-in person's own devices and drops its
    # active routing state so nothing dispatches to it.
    delete_devices_by_id(req: DeviceRef) returns (rep: DeviceRevoked)
    # Ends a run's hold on a login instance, so the next run can start
    # before the lease lapses. Only the person who holds the lease can release it; any
    # other lease or source is 404.
    delete_devices_by_id_dispatch_by_lease(req: SourceLease) returns (rep: SourceReleased)
    # Returns all active linked personal devices belonging to the
    # signed-in person (desktops, phones, tablets, browsers, and CLIs), newest
    # heartbeat first. Does not include cloud compute VMs or provider API keys.
    get_devices(req: DeviceQuery) returns (rep: DeviceList)
    # Returns one of the signed-in person's own linked devices, including
    # a revoked one whose state reads `revoked`. Another person's id and an unknown
    # id answer the same 404.
    get_devices_by_id(req: DeviceRef) returns (rep: Device)
    # Totals the signed-in person's own reported usage by source,
    # provider, model, day or user between two days, with their latest snapshot per
    # source and provider. An org admin asking by=user gets every person's totals in
    # the org (key is the person's subject) and nothing else of theirs: no source,
    # snapshot, plan or label of another person is readable, and a SuperAdmin has no
    # extra read. For anyone else by=user is their own single row.
    get_devices_usage(req: UsageQuery) returns (rep: UsageView)
    # Links a personal device (desktop, mobile, tablet, browser, or cli)
    # to the signed-in person, or refreshes the device that already holds the same
    # ed25519 device key and answers with its existing id.
    post_devices(req: DeviceLink) returns (rep: DeviceLinked)
    # Looks up where a session may run on one of the caller's own linked
    # desktops and takes the lease for it; it is the lookup the /v1/dev execution field
    # calls, and frames then flow from the browser to the desktop, not through cloud. It
    # grants only when the caller owns the source (another person's is 404, with no
    # admin or SuperAdmin path), the source is not revoked, is a desktop with a ZAP
    # endpoint and a heartbeat in the last 90 seconds, the login instance is `ready`
    # and shared, the provider's classes include `desktop`, and no live lease holds the
    # instance (one run per login at a time, 15 minutes). Every grant and refusal is
    # audited. A refusal carries `code`: revoked (410), class (403), no_endpoint,
    # offline, not_ready, not_shared, busy (409).
    post_devices_by_id_dispatch(req: SourceDispatch) returns (rep: SourceRoute)
    # Records that a source is alive and what its providers can do, and
    # answers the interval and usage level. The beat is signed by the source's device
    # key, so a stolen token alone cannot impersonate it: a bad or missing signature is
    # 401. A revoked source is answered 410 and should forget the link. A source is
    # online for 90 seconds after a beat; beats closer than 10 seconds are refused 429.
    # Providers are state only and carry no token, email or key material.
    post_devices_by_id_heartbeat(req: SourceBeat) returns (rep: SourceBeatReply)
}

# ---------------------------------------------------------------------
# 8 op(s) here. What follows is what this schema does not carry.
#
# opaque (5) — crosses, arrives without its name:
#   Device.Providers  source.SourceProvider (list element)
#   DeviceList.Devices  source.Device (list element)
#   SourceBeat.Providers  source.SourceProvider (list element)
#   UsageView.Rows  source.UsageRow (list element)
#   UsageView.Snapshots  source.ProviderUsage (list element)
