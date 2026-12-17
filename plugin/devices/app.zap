# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package devices

struct Account {
    ID          text       @0
    Provider    text       @8
    Kind        text       @16
    Label       text       @24
    Fingerprint text       @32
    Created     text       @40
    Classes     list<text> @48
    SourceID    text       @56
    Instance    text       @64
    State       text       @72
    Plan        text       @80
    Shared      list<bool> @88
    Models      list<text> @96
    ShareScope  text       @104
    Owned       bool       @112
    OwnerLabel  text       @120
}

struct AccountDeleted {
    ID      text @0
    Deleted bool @8
}

struct AccountList {
    Accounts list<bytes> @0
}

struct AccountNew {
    Provider   text @0
    Kind       text @8
    Label      text @16
    Value      text @24
    ShareScope text @32
}

struct AccountQuery {
    Scope text @0
}

struct AccountRef {
    ID text @0
}

struct AccountShare {
    ID         text @0
    ShareScope text @8
}

struct Device {
    ID               text        @0
    Kind             text        @8
    Name             text        @16
    OS               text        @24
    Arch             text        @32
    Version          text        @40
    State            text        @48
    Routable         bool        @56
    LastSeen         text        @64
    LinkedAt         text        @72
    Zap              text        @80
    ShareScope       text        @88
    Owned            bool        @96
    OwnerLabel       text        @104
    Fleet            bool        @112
    ExecutionClasses list<text>  @120
    Accelerator      text        @128
    MemoryGB         i64         @136
    Providers        list<bytes> @144
}

struct DeviceLink {
    Kind             text       @0
    Name             text       @8
    OS               text       @16
    Arch             text       @24
    Version          text       @32
    Key              text       @40
    Zap              text       @48
    ExecutionClasses list<text> @56
    Accelerator      text       @64
    MemoryGB         i64        @72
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
    Kind           text @0
    State          text @8
    Scope          text @16
    ExecutionClass text @24
}

struct DeviceRef {
    ID text @0
}

struct DeviceRevoked {
    ID      text @0
    Revoked bool @8
}

struct DeviceShare {
    ID         text @0
    ShareScope text @8
}

struct FleetRevoke {
    IDs list<text> @0
}

struct FleetRevoked {
    Revoked list<text> @0
    Missing list<text> @8
}

struct SourceBeat {
    ID   text @0
    Beat text @8
    Sig  text @16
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
    # Removes one of the signed-in person's own provider keys. KMS is
    # asked to delete the secret first and the row goes only after it has; if KMS
    # cannot, the answer is 502 and the account stays. Another person's id is 404. A
    # login cannot be deleted here: it goes when the person logs out on its source.
    delete_devices_accounts_by_id(req: AccountRef) returns (rep: AccountDeleted)
    # Unlinks one of the caller's own devices, or, for an org admin acting
    # in their own org, one of the org's fleet devices, and drops its active routing
    # state so nothing dispatches to it. A revoked key cannot link again. An
    # application token is refused: every seat of a fleet holds the same one.
    delete_devices_by_id(req: DeviceRef) returns (rep: DeviceRevoked)
    # Ends a run's hold on a login instance, so the next run can start
    # before the lease lapses. Only the person who holds the lease can release it; any
    # other lease or source is 404.
    delete_devices_by_id_dispatch_by_lease(req: SourceLease) returns (rep: SourceReleased)
    # Returns the caller's active linked devices, newest heartbeat first.
    # For a person, `scope=team` or `scope=all` also includes non-revoked devices in
    # the same org whose `share_scope` is `team` or `org`, and the org's fleet devices
    # (filtering out unshared providers). An application lists only the devices it
    # linked. Does not include cloud compute VMs or provider API keys.
    get_devices(req: DeviceQuery) returns (rep: DeviceList)
    # Returns provider accounts with the route class each may run under:
    # keys sealed into KMS, and logins/local AI engines reported by linked sources.
    # With `scope=team` or `scope=all`, it also includes same-org accounts explicitly
    # shared with the team/org (`owned: false`), never returning any secret values.
    get_devices_accounts(req: AccountQuery) returns (rep: AccountList)
    # Returns one of the caller's own linked devices (including a revoked
    # one whose state reads `revoked`). A person may also read an active same-org
    # device its owner shared with the team/org, and an active fleet device of the
    # org. Another person's private or revoked device and an unknown id answer the
    # same 404.
    get_devices_by_id(req: DeviceRef) returns (rep: Device)
    # Totals the signed-in person's own reported usage by source,
    # provider, model, day or user between two days, with their latest snapshot per
    # source and provider. An org admin asking by=user gets every person's totals in
    # the org (key is the person's subject) and nothing else of theirs: no source,
    # snapshot, plan or label of another person is readable, and a SuperAdmin has no
    # extra read. For anyone else by=user is their own single row.
    get_devices_usage(req: UsageQuery) returns (rep: UsageView)
    # Updates the opt-in sharing scope (`private`, `devices`, `team`, or
    # `org`) of one of the signed-in person's own KMS-sealed API key accounts. Strictly
    # owner-only: another person's account answers 404. Never exposes key values. Audited.
    patch_devices_accounts_by_id_share(req: AccountShare) returns (rep: Account)
    # Sets the opt-in sharing scope (`private`, `devices`, `team`, or `org`)
    # of one of the signed-in person's own active devices. Strictly owner-only: another
    # person's device answers 404. Audited.
    patch_devices_by_id_share(req: DeviceShare) returns (rep: Device)
    # Links a device to the caller, or refreshes the device that already
    # holds the same ed25519 device key and answers with its existing id. A person's
    # token links a personal device (desktop, mobile, tablet, browser, cli, or node);
    # the org's application identity links a fleet node the org owns, and links only
    # kind `node`. Identity comes from the validated token, never the body. A person
    # holds at most 25 active devices and links 10 new ones an hour; the org's fleet
    # holds at most 1024 and links 128 an hour.
    post_devices(req: DeviceLink) returns (rep: DeviceLinked)
    # Seals a provider API key into KMS and records a reference to it.
    # KMS keeps the value at kms://orgs/<org>/users/<person>/providers/<provider>/<id>;
    # the row keeps that path, the label and a fingerprint, and nothing else. The value
    # is in no response, log, trace or audit field, and not even the owner can read it
    # back: the gateway resolves it at call time. Only `kind: "key"` is accepted, for a
    # provider that takes a key.
    post_devices_accounts(req: AccountNew) returns (rep: Account)
    # Looks up where a session may run on a linked device and takes
    # the exclusive lease for it; it is the lookup the /v1/dev execution field calls,
    # and frames then flow to the device, not through cloud. It grants when:
    # - the caller owns the device (desktop login with `desktop` class, or desktop/cli
    # `local_ai` engine with `local_ai` class), OR
    # - the caller is a validated member of the SAME org and the owner explicitly
    # shared the device and provider with the `team` or `org`.
    # Cross-org callers and non-owners targeting `private`, `devices`, or revoked
    # devices answer 404 (fail-closed). Every grant and refusal is audited with both
    # caller subject and device owner. A refusal carries `code`: revoked (410),
    # class (403), no_endpoint, offline, not_ready, not_shared (409/403), busy (409).
    post_devices_by_id_dispatch(req: SourceDispatch) returns (rep: SourceRoute)
    # Records that a device is alive and what its providers can do, and
    # answers the interval and usage level. The beat document is signed by the device
    # key, so a stolen token alone cannot impersonate it or rewrite what it reports: a
    # bad or missing signature is 401. A revoked device is answered 410 and should stop
    # beating; its key cannot link again. A device is online for 90 seconds after a
    # beat; beats closer than 10 seconds are refused 429. A fleet device advertises no
    # zap. Providers are state only and carry no token, email or key material.
    post_devices_by_id_heartbeat(req: SourceBeat) returns (rep: SourceBeatReply)
    # Revokes up to 1024 of the org's fleet devices at once, for an org
    # admin acting in their own org; anyone else is 403. Each revoked key cannot link
    # again, and each revoke is audited. An id that names no fleet device of the org
    # is answered in missing, never as another person's device.
    post_devices_revoke(req: FleetRevoke) returns (rep: FleetRevoked)
}

# ---------------------------------------------------------------------
# 14 op(s) here. What follows is what this schema does not carry.
#
# opaque (5) — crosses, arrives without its name:
#   AccountList.Accounts  device.Account (list element)
#   Device.Providers  device.SourceProvider (list element)
#   DeviceList.Devices  device.Device (list element)
#   UsageView.Rows  device.UsageRow (list element)
#   UsageView.Snapshots  device.ProviderUsage (list element)
