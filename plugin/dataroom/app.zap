# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package dataroom

struct dataroomAddDocument {
    SizedIn    bytes @0
    DocumentId text  @8
    FolderPath text  @16
    ID         text  @24
    OrderIndex text  @32
}

struct dataroomAuditPage {
    Events list<bytes> @0
    Next   text        @8
}

struct dataroomAuditQuery {
    Cursor text @0
    Limit  i64  @8
    Link   text @16
}

struct dataroomCreate {
    SizedIn     bytes @0
    Description text  @8
    Name        text  @16
}

struct dataroomDocumentOne {
    Document bytes @0
}

struct dataroomDocuments {
    Documents list<bytes> @0
}

struct dataroomDriveLinkIn {
    SizedIn  bytes @0
    DriveId  text  @8
    FolderId text  @16
    ID       text  @24
    Name     text  @32
    SyncMode text  @40
}

struct dataroomDriveLinkOut {
    DriveId       text @0
    FolderId      text @8
    IsSharedDrive bool @16
    MirroredFiles i64  @24
    SyncMode      text @32
    WebViewLink   text @40
}

struct dataroomDriveStatusOut {
    DataroomId    text      @0
    DriveId       text      @8
    FolderId      text      @16
    IsSharedDrive bool      @24
    LastSyncedAt  list<i64> @32
    Linked        bool      @40
    SyncMode      text      @48
    SyncedDocs    i64       @56
    TotalDocs     i64       @64
    WebViewLink   text      @72
}

struct dataroomDriveSyncIn {
    SizedIn   bytes @0
    Direction text  @8
    ID        text  @16
}

struct dataroomDriveSyncOut {
    DataroomId   text @0
    DriveId      text @8
    FolderId     text @16
    LastSyncedAt i64  @24
    Pulled       i64  @32
    Pushed       i64  @40
    Skipped      i64  @48
    Updated      i64  @56
    WebViewLink  text @64
}

struct dataroomLinkCreate {
    SizedIn         bytes      @0
    AllowDownload   text       @8
    AllowList       list<text> @16
    DataroomId      text       @24
    DenyList        list<text> @32
    DocumentId      text       @40
    EmailProtected  text       @48
    EnableWatermark text       @56
    ExpiresAt       text       @64
    Name            text       @72
    Password        text       @80
}

struct dataroomLinkOne {
    Link bytes @0
}

struct dataroomLinkStats {
    LinkId         text        @0
    Pages          list<bytes> @8
    TotalPageViews i64         @16
    TotalViews     i64         @24
}

struct dataroomLinks {
    Links list<bytes> @0
}

struct dataroomLiveness {
    Service text @0
    Status  text @8
}

struct dataroomMembership {
    DataroomDocumentId text       @0
    DataroomId         text       @8
    DocumentId         text       @16
    FolderPath         list<text> @24
}

struct dataroomRef {
    ID text @0
}

struct dataroomRoomOne {
    Dataroom bytes @0
}

struct dataroomRooms {
    Datarooms list<bytes> @0
}

struct dataroomStats {
    DataroomId     text        @0
    Links          list<bytes> @8
    TotalPageViews i64         @16
    TotalViews     i64         @24
}

struct documentRef {
    ID text @0
}

struct linkRef {
    LinkID text @0
}

struct roomStatsRef {
    DataroomID text @0
}

struct slugRef {
    Slug text @0
}

struct trustAsk {
    SizedIn bytes @0
    Accept  bool  @8
    Email   text  @16
    Item    text  @24
    Party   text  @32
    Reason  text  @40
    Slug    text  @48
}

struct trustAsked {
    ID    text @0
    State text @8
}

struct trustDecision {
    SizedIn bytes @0
    Days    i64   @8
    ID      text  @16
    Note    text  @24
}

struct trustDesk {
    Grants    list<bytes> @0
    Items     list<bytes> @8
    Name      text        @16
    Nda       text        @24
    Published bool        @32
    Requests  list<bytes> @40
    Slug      text        @48
}

struct trustEdit {
    SizedIn   bytes      @0
    Body      list<text> @8
    Document  list<text> @16
    Framework list<text> @24
    ID        text       @32
    Name      list<text> @40
    Retired   list<bool> @48
    Summary   list<text> @56
    Tier      list<text> @64
}

struct trustGranted {
    Delivery  text @0
    ExpiresAt i64  @8
    Link      text @16
    State     text @24
}

struct trustItemView {
    Attester  text @0
    Body      text @8
    CreatedAt i64  @16
    Document  text @24
    Framework text @32
    ID        text @40
    Kind      text @48
    Name      text @56
    Retired   bool @64
    Summary   text @72
    Tier      text @80
    UpdatedAt i64  @88
}

struct trustPage {
    Items list<bytes> @0
    Name  text        @8
    Nda   text        @16
    Slug  text        @24
}

struct trustPublish {
    SizedIn   bytes @0
    Attester  text  @8
    Body      text  @16
    Document  text  @24
    Framework text  @32
    Kind      text  @40
    Name      text  @48
    Summary   text  @56
    Tier      text  @64
}

struct trustRefused {
    State text @0
}

struct trustRosters {
    Centers list<bytes> @0
}

struct trustSettings {
    SizedIn bytes @0
    Name    text  @8
    Nda     text  @16
    Publish bool  @24
    Slug    text  @32
}

interface dataroom {
    # Lists every published trust centre in the deployment with the size of its
    # queue — the platform's view of who is running one and who is leaving people
    # waiting.
    # It is the ONE cross-tenant read in this subsystem and it is refused to anyone who
    # is not a SuperAdmin: owner == "admin", principal.Super, the same predicate every
    # other subsystem asks. An org's own admin is a different, org-scoped fact and does
    # not pass here — reading it as platform authority is how one customer comes to see
    # every other customer's queue.
    # It counts and does not read: no item, request, address or grant of any org's
    # crosses into the answer.
    get_admin_dataroom_trust() returns (rep: trustRosters)
    # Rolls up every share link pointing at one data room:
    # session and page-view totals for the room, plus the per-page breakdown for each
    # link beneath it.
    # A room id outside the caller's own tenant store is not found. Only links that
    # NAME the room are counted — a link created over a single document contributes
    # nothing here, even when that document also sits in the room.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    get_dataroom_analytics_dataroom_by_dataroomid(req: roomStatsRef) returns (rep: dataroomStats)
    # Reports how one share link was actually read: total viewing
    # sessions, total page views, and per page the view count, the summed dwell
    # measure and its average.
    # The link is resolved in the caller's OWN tenant store, so another org's link id
    # is not found — knowing a link id is enough to OPEN the room it shares, and
    # never enough to read who has been reading it.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    get_dataroom_analytics_link_by_linkid(req: linkRef) returns (rep: dataroomLinkStats)
    # Reads the caller org's audit trail, newest first: every action the
    # owner took (rooms, documents, share links, Drive links and syncs, trust-centre
    # decisions) and everything done through a share link — each session opened, each
    # page read, each document opened or downloaded, and each refusal on the way, with
    # the reason: an archived or expired link, an address the lists turned away, a
    # wrong password, a document asked for through a link that does not reach it.
    # Each event carries who did it and when. An owner's actor is the validated user;
    # a visitor's is the address they stated, which is unverified. A password that was
    # tried is never recorded, only that it was wrong.
    # Read it a page at a time: `next` is the cursor of the following, older page and
    # is empty on the last. `link` narrows it to one share link, which is how to see
    # everyone who tried one. Events are only ever added: no route changes or removes
    # one, and a retired link's events stay. The trail begins when the org's store
    # first served this version — earlier sessions are counted by the analytics but
    # were not logged here.
    # The trail is read in the caller's own tenant store only, so another org's events
    # are unreachable. Only a SuperAdmin or an admin of the org may call it; a member
    # who is neither is refused 403.
    get_dataroom_audit(req: dataroomAuditQuery) returns (rep: dataroomAuditPage)
    # Returns every data room in the caller org's own store, newest
    # first, with its short public id, name, description and timestamps.
    # Documents are not included — a room's contents come from reading the single
    # room.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    get_dataroom_datarooms() returns (rep: dataroomRooms)
    # Returns the Google Drive link metadata, Shared Drive URL, and
    # sync status for one data room.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    get_dataroom_datarooms_by_id_drive(req: dataroomRef) returns (rep: dataroomDriveStatusOut)
    # Returns every document in the caller org's own store, newest
    # first — name, opaque storage key, content type, page count, size and
    # timestamps.
    # Tenant isolation is the per-org store itself: there is one SQLite file per org
    # and the org is never a parameter, so no input the caller controls can address
    # another tenant's documents. Metadata only — the bytes come from the file route.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    get_dataroom_documents() returns (rep: dataroomDocuments)
    # Reads one of the caller org's documents — its name, opaque storage
    # key, content type, page count, size and timestamps.
    # The lookup runs in the caller's own tenant store, so an id belonging to another
    # org is not found exactly like one that never existed. Metadata only: the bytes
    # are a separate read.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    get_dataroom_documents_by_id(req: documentRef) returns (rep: dataroomDocumentOne)
    # Reports that the data room subsystem is up.
    # It answers before the store opens, holds no state and touches no store, so it
    # stays true in exactly the situation an operator is probing for. It says nothing
    # about whether a room can be OPENED — that is what the room operations answer —
    # because a liveness probe that fails on a dependency takes a working process out
    # of rotation.
    get_dataroom_health() returns (rep: dataroomLiveness)
    # Returns every live share link in the caller org's own store,
    # newest first, with the controls a visitor will meet: whether an address is
    # required, whether a password is set, the allow and deny lists, whether download
    # is permitted, and when the link expires.
    # Archived links are omitted entirely. A link reports only THAT a password is
    # set — the stored form is a bcrypt hash and no route returns it.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    get_dataroom_links() returns (rep: dataroomLinks)
    # Answers the caller org's OWN trust centre: its settings, every item it
    # holds in both tiers, the requests waiting on it, and the grants it has made.
    # The org is the caller's, taken from the validated bearer and from nothing else,
    # so this op cannot be pointed at another tenant — there is no field for one. An
    # org that has never opened a centre reads back an empty one rather than an error,
    # because having no trust centre is an ordinary state and this is the read that
    # tells you so.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    get_dataroom_trust() returns (rep: trustDesk)
    # Answers an org's public trust centre: its name, the text a party must
    # accept to ask for a document, and every item it publishes.
    # An item is either available NOW — the things the org states itself, its policies,
    # its filled questionnaires, its subprocessor list, its knowledge base — or
    # available ON REQUEST, which is everything an independent auditor put their name
    # to. Both are listed by name and kind, so a reader can see WHAT exists before
    # asking for it; only the second withholds the content.
    # No principal is involved and none is accepted: the org is resolved from the
    # address, which answers only for a centre its owner has published. An address
    # nobody publishes at is not found, the same answer an unpublished one gets.
    get_dataroom_trust_center_by_slug(req: slugRef) returns (rep: trustPage)
    # Changes an item on the caller org's trust centre — replace its file with a
    # newer edition, move it between public and gated, rewrite what it says, or retire
    # it — and answers with the item as it now stands.
    # Retiring is the withdrawal: the item leaves the public centre immediately and can
    # no longer be granted, while grants already made over it stand, because a release
    # that happened is part of the record and un-happening it in the record would be a
    # lie. Restoring is the same call with retired false.
    # Moving an item an independent auditor signed to the public tier is refused, and
    # refused by the database rather than only here. Only an admin of the org may call
    # it, and the item is resolved in that org's own store, so another org's id is not
    # found.
    patch_dataroom_trust_artifacts_by_id(req: trustEdit) returns (rep: trustItemView)
    # Opens a new data room for the caller org and answers with it,
    # including the short public id it is addressed by.
    # `name` is required; without it the call is refused and the tenant store is
    # untouched, because a dispatch answering 4xx rolls its transaction back. A new
    # room holds no documents and is reachable by NOBODY until a share link is
    # created over it — opening a room and granting access are two separate acts, so
    # a room cannot leak by existing.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    post_dataroom_datarooms(req: dataroomCreate) returns (rep: dataroomRoomOne)
    # Puts an already-uploaded document into one of the caller
    # org's data rooms and answers with the new membership id.
    # It ATTACHES, it never uploads: the bytes must already be stored, so the usual
    # order is upload the document, then add it to the room. Both the room and the
    # document must exist in the caller's own store — either missing is not found —
    # and a document already in the room is refused as a conflict rather than
    # duplicated.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    post_dataroom_datarooms_by_id_documents(req: dataroomAddDocument) returns (rep: dataroomMembership)
    # Provisions a dedicated Google Shared Drive for the data room
    # (falling back cleanly to a named Drive folder if the account cannot create Shared
    # Drives) or links an existing Drive folder/Shared Drive, mirrors any existing
    # dataroom folders and files up to Drive, and returns the Drive link metadata.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    post_dataroom_datarooms_by_id_drive_link(req: dataroomDriveLinkIn) returns (rep: dataroomDriveLinkOut)
    # Runs bidirectional folder-preserving sync between a data room
    # and its linked Google Shared Drive or folder.
    # Pulling lists the full remote Drive folder tree, auto-exports Google Docs, Slides,
    # and Sheets to PDF, stores bytes in object storage, and records dataroom memberships
    # with preserved folder paths (skipping unchanged files idempotently). Pushing uploads
    # local-only dataroom files up to Drive inside their matching subfolders.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    post_dataroom_datarooms_by_id_drive_sync(req: dataroomDriveSyncIn) returns (rep: dataroomDriveSyncOut)
    # Grants access: it mints a public share link over one data
    # room (`dataroomId`) or one document (`documentId`) — one of the two is
    # required — and answers with the link, whose `id` is the token a visitor opens
    # it with.
    # This is how a party is let in. The controls are declared HERE and enforced on
    # the viewer surface: `password` is hashed with bcrypt before storage and is
    # never readable back, `emailProtected` (on by default) makes a visitor state an
    # address, `allowList`/`denyList` narrow which addresses pass, `allowDownload`
    # (off by default) governs downloads, and `expiresAt` closes the link. The target
    # room or document must exist in the caller's own store or it is not found.
    # Creating a link also writes dataroom's ONE cross-tenant row: the link id to
    # owning org mapping an anonymous visitor is routed through. That write is part
    # of the operation — if it fails the call is 500 — so a link that no visitor
    # could open is never handed back as usable.
    # The address a visitor later states is recorded UNVERIFIED, so a link gated only
    # by email is openable by anyone the link reaches. Use a password for a link that
    # must not travel.
    # A list that is not an array of strings is refused 400 and no link is made: a
    # list that was silently dropped would admit everyone. A link that names an address
    # in either list asks for an address whatever `emailProtected` says.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    post_dataroom_links(req: dataroomLinkCreate) returns (rep: dataroomLinkOne)
    # Retires a share link: it stops opening at once, for a
    # visitor who has not yet entered and for one who is already inside, and it leaves
    # the list of live links.
    # The link is kept, not deleted. The views it collected still count in the
    # analytics and the trail that names it still reads, so retiring a link never
    # rewrites who was let in through it. Archiving a link that is already archived
    # answers the same and records nothing a second time. A link id outside the
    # caller's own tenant store is not found.
    # Only a SuperAdmin or an admin of the org may call it; a member who is neither is
    # refused 403.
    post_dataroom_links_by_linkid_archive(req: linkRef) returns (rep: dataroomLinkOne)
    # Puts an item on the caller org's trust centre and answers with it.
    # The item is GATED unless it says otherwise, so a kind nobody has thought of yet
    # arrives private and someone has to release it deliberately — that default is what
    # keeps an auditor's report from becoming readable because a field went unset. An
    # item whose attester is "auditor" cannot be public at all: the database refuses the
    # pair, so no path through this API can publish one.
    # A file is optional and is uploaded FIRST, through POST /v1/dataroom/documents,
    # then named here — the data room is the one place bytes enter, so a trust centre
    # document is an ordinary data-room document and inherits its storage, its grants
    # and its page-by-page access record. A gated item that has a file is added to the
    # org's release room, which is what lets a party be granted the whole gated tier in
    # one link.
    # Only an admin of the org may call it.
    post_dataroom_trust_artifacts(req: trustPublish) returns (rep: trustItemView)
    # Records a request to read what an independent auditor signed, and
    # answers with its id.
    # The org that owns the centre decides. Nothing is released here and no link is
    # minted: this writes the ask down, which is the whole promise the form makes.
    # The write is the answer — a request that could not be stored is an error, never
    # a receipt, so a form can never appear to have been sent and be gone.
    # `email` is required and is the ONLY address the eventual grant will admit, so an
    # address the asker cannot read is an ask that cannot be answered. Where the centre
    # states an NDA, `accept` must be true and the text in force is recorded verbatim
    # against the request.
    # Asking twice for the same thing from the same address is the SAME ask: the second
    # answers with the first's id rather than opening a second row, which is also what
    # keeps an anonymous endpoint from filling a tenant's store.
    post_dataroom_trust_center_by_slug_requests(req: trustAsk) returns (rep: trustAsked)
    # Answers a request by opening access: it mints a share link over what was
    # asked for, addressed to the address that asked and closing at expiry, records the
    # decision, and mails the asker.
    # The link is NEVER a public URL. It carries the asker's address on its allow list,
    # so forwarding it to somebody else does not open it, and it expires. What the
    # party then does with it — which document, which page, for how long — is recorded
    # by the data room's own view tracking and audit trail, which is where the access
    # record for this release lives; the trust centre keeps no log of its own.
    # A request that was already answered is refused rather than answered twice, so a
    # second click cannot mint a second link. Only an admin of the org may call it, and
    # the request is resolved in that org's own store, so another org's request id is
    # not found — which is also what stops one org deciding another's queue.
    # Mail is best effort and the grant does not depend on it: a deployment that sends
    # no mail still records the grant and says so in `delivery`, so the approver knows
    # to pass the address on themselves.
    post_dataroom_trust_requests_by_id_grant(req: trustDecision) returns (rep: trustGranted)
    # Answers a request by declining it, recording who declined and why.
    # Nothing is released and no link is minted. The refusal STAYS on the record beside
    # the ask — a request that was turned down is part of the access record exactly as
    # one that was granted is, and deleting it would leave a queue that only ever shows
    # the decisions somebody liked.
    # A request that was already answered is refused rather than answered twice. Only an
    # admin of the org may call it, and the request is resolved in that org's own store,
    # so another org's request id is not found.
    post_dataroom_trust_requests_by_id_refuse(req: trustDecision) returns (rep: trustRefused)
    # SetCenter opens, publishes or withdraws the caller org's trust centre and answers
    # with the centre as it now stands.
    # Publishing requires a name and an address, and the address must be free: another
    # org already answering there is a conflict, never a takeover. Withdrawing closes
    # the public endpoint only — items, grants and the access record are untouched, so
    # an org can go quiet and come back without losing anything.
    # Only an admin of the org may call it. The org is the caller's own, so there is no
    # field naming one and no way to point this at another tenant.
    put_dataroom_trust(req: trustSettings) returns (rep: trustDesk)
}

# ---------------------------------------------------------------------
# 24 op(s) here. What follows is what this schema does not carry.
#
# dropped (10) — the value does not cross, and nothing fails:
#   dataroomAddDocument.SizedIn  goja.SizedIn  (empty message)
#   dataroomCreate.SizedIn  goja.SizedIn  (empty message)
#   dataroomDriveLinkIn.SizedIn  goja.SizedIn  (empty message)
#   dataroomDriveSyncIn.SizedIn  goja.SizedIn  (empty message)
#   dataroomLinkCreate.SizedIn  goja.SizedIn  (empty message)
#   trustAsk.SizedIn  goja.SizedIn  (empty message)
#   trustDecision.SizedIn  goja.SizedIn  (empty message)
#   trustEdit.SizedIn  goja.SizedIn  (empty message)
#   trustPublish.SizedIn  goja.SizedIn  (empty message)
#   trustSettings.SizedIn  goja.SizedIn  (empty message)
#
# blocked (1) — the op is absent; the field has no wire form:
#   get_dataroom_datarooms_by_id  dataroomRoomDetailOne.Dataroom  dataroom.dataroomRoomDetail  (reaches one)
#
# opaque (24) — crosses, arrives without its name:
#   dataroomAddDocument.SizedIn  goja.SizedIn
#   dataroomAuditPage.Events  dataroom.dataroomAuditEvent (list element)
#   dataroomCreate.SizedIn  goja.SizedIn
#   dataroomDocumentOne.Document  dataroom.dataroomDocument
#   dataroomDocuments.Documents  dataroom.dataroomDocument (list element)
#   dataroomDriveLinkIn.SizedIn  goja.SizedIn
#   dataroomDriveSyncIn.SizedIn  goja.SizedIn
#   dataroomLinkCreate.SizedIn  goja.SizedIn
#   dataroomLinkOne.Link  dataroom.dataroomLink
#   dataroomLinkStats.Pages  dataroom.dataroomPageStat (list element)
#   dataroomLinks.Links  dataroom.dataroomLink (list element)
#   dataroomRoomOne.Dataroom  dataroom.dataroomRoom
#   dataroomRooms.Datarooms  dataroom.dataroomRoom (list element)
#   dataroomStats.Links  dataroom.dataroomLinkStats (list element)
#   trustAsk.SizedIn  goja.SizedIn
#   trustDecision.SizedIn  goja.SizedIn
#   trustDesk.Grants  dataroom.trustGrantView (list element)
#   trustDesk.Items  dataroom.trustItemView (list element)
#   trustDesk.Requests  dataroom.trustAskView (list element)
#   trustEdit.SizedIn  goja.SizedIn
#   trustPage.Items  dataroom.trustItem (list element)
#   trustPublish.SizedIn  goja.SizedIn
#   trustRosters.Centers  dataroom.trustRoster (list element)
#   trustSettings.SizedIn  goja.SizedIn
