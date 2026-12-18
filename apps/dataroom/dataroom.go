package dataroom

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/internal/magic"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/object"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// maxBody caps a JSON request body (document BYTES use the separate upload path).
const maxBody = 1 << 20 // 1 MiB

// maxUpload caps a document upload. Datarooms hold decks/PDFs, not media libraries.
const maxUpload = 64 << 20 // 64 MiB

// blobStore is the object-storage client the data room stores and reads document
// bytes on. cloud.S3 (Hanzo's S3 data plane) satisfies it — never the local disk.
type blobStore interface {
	Put(ctx context.Context, key string, payload []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	Delete(ctx context.Context, key string) error
}

// state is dataroom's own data; shared deps live in the embedded cloud.Base,
// reached as s.Log.
type state struct {
	host         *engine
	index        *linkIndex
	blob         blobStore
	driveFactory driveFactoryFunc
	// domain is the deployment's own public API host, which the trust centre puts
	// in the mail that carries a grant. A grant's address has to be absolute — it
	// is read in somebody else's mail client, not in a page of ours.
	domain string
}

// mounted is the active service so Shutdown can release the per-tenant stores.
var mounted *cloud.Service[state]

// Use mounts the data room, resolving the object store the deployment gives it.
//
// The store used to arrive as a field on Deps, resolved once for the whole fleet
// whether or not a given subsystem stored a byte. It is built here instead,
// because building it is free and because a subsystem that is handed another
// subsystem's handle is a subsystem that cannot be read on its own.
//
// The store is the ONLY thing separating this from useWith, which is what the
// tests drive: the resolution is the deployment's, the behaviour is the app's,
// and neither has to pretend to be the other.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("dataroom: nil app")
	}
	return useWith(app, deps, cloud.S3(luxlog.Default()))
}

// useWith wires the /v1/dataroom/* surface onto app (HIP-0106) over the object
// store it is given.
func useWith(app cloud.Router, deps cloud.Deps, s3 object.Blobs) error {
	// A local child logger for the fallible pre-construction setup (the health-only
	// degrade paths return before the Service value exists). NewBase derives the
	// same "subsystem"=dataroom child for the mounted service below.
	log := luxlog.Default().New("subsystem", "dataroom")
	if cloud.DataDir() == "" {
		return fmt.Errorf("dataroom.Use:  empty DataDir")
	}

	dataroom := app.Group("/v1/dataroom")
	// /v1/dataroom/health always answers, with no auth, and is registered BEFORE any
	// fallible setup, so liveness never depends on the store, the link index or
	// object storage. It is a typed op on this group; the rest of the surface is
	// mounted by routes once all three are open, and an open that fails returns
	// early — so a probe registered after them would not exist in exactly the case
	// an operator is probing for.
	dataroom.Get("/health", probeOps{}.health)

	host, err := newEngine(cloud.DataDir())
	if err != nil {
		log.Error("dataroom store failed to open — serving health-only (cloud stays up)", "err", err)
		return nil
	}
	index, err := openLinkIndex(cloud.DataDir())
	if err != nil {
		log.Error("dataroom link index failed — serving health-only (cloud stays up)", "err", err)
		return nil
	}
	if s3 == nil {
		log.Error("no object store — document byte storage unavailable; serving health-only")
		return nil
	}

	s := &cloud.Service[state]{Base: cloud.NewBase(deps, "dataroom"), State: state{
		host: host, index: index, blob: s3, driveFactory: defaultDriveFactory, domain: "https://" + cloud.Domain(),
	}}
	mounted = s
	routes(app, s)

	log.Info("dataroom mounted in-process (native Go + per-tenant Base)",
		"prefix", "/v1/dataroom", "brand", cloud.Brand(), "env", cloud.Env())
	return nil
}

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches the published document
// and the MCP tool list — Go drops comments at compile time. Run by `make describe`.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// routes wires the /v1/dataroom/* route table onto the engine's route names, in
// TWO planes over one dispatch.
//
// Every JSON route on the admin surface is a TYPED op, so it carries In/Out types
// and reaches the document, the MCP tool list, the CLI and the generated SDKs
// (typed.go holds the models and the prose). A refusal keeps the data room's own
// {"error": …} bytes, carried by the shared goja.BundleErr.
//
// The rest stay untyped, and each has a reason in the WIRE. The upload takes the
// file itself as the raw body and the /file routes answer with a byte stream,
// which no In/Out pair describes. The three /view/* viewer routes carry no
// principal — their tenant comes from the public link index — so they have no
// validated org a typed op could read, and they are the surface a visitor's
// browser drives rather than one an agent calls. Health answers before any of
// this exists.
func routes(app cloud.Router, s *cloud.Service[state]) {
	g := app.Group("/v1/dataroom")
	// Bridge FIRST: a typed op receives only a context, so the validated org
	// reaches it by being parked there — never as an In field, which is
	// caller-supplied and would be a cross-tenant read the caller asserted for
	// itself. fiber runs middleware in registration order, so this must precede
	// the leaves below.
	g.Use(cloud.Bridge())
	// Then the data room's own envelope: a typed op that must answer the engine's
	// {"error": …} returns a goja.BundleErr (the kit shared with the other native
	// planes), and this writes those bytes back verbatim. Also before the leaves,
	// for the same registration-order reason.
	g.Use(goja.Envelope())
	// Then what every answer here says about being kept. See held.
	g.Use(held())

	// --- admin surface, typed (validated principal → org) --------------------
	//
	// Declared on the GROUP, so each op's path is the prefix composed with its
	// leaf — the same composition the router does, and the identity every
	// projection keys on. cmd/zipdoc resolves the prefix the same way, so the doc
	// comments reach the document and the MCP tool list.
	o := ops{s: s}
	g.Get("/documents", o.listDocuments)
	g.Get("/documents/:id", o.getDocument)
	g.Get("/datarooms", o.listDatarooms)
	g.Post("/datarooms", o.createDataroom)
	g.Get("/datarooms/:id", o.getDataroom)
	g.Post("/datarooms/:id/documents", o.addDataroomDocument)
	g.Post("/datarooms/:id/drive/link", o.linkDataroomDrive)
	g.Post("/datarooms/:id/drive/sync", o.syncDataroomDrive)
	g.Get("/datarooms/:id/drive", o.getDataroomDrive)
	g.Get("/links", o.listDataroomLinks)
	g.Post("/links", o.createDataroomLink)
	g.Post("/links/:linkId/archive", o.archiveDataroomLink)
	g.Get("/audit", o.listAudit)
	g.Get("/analytics/link/:linkId", o.getLinkAnalytics)
	g.Get("/analytics/dataroom/:dataroomId", o.getDataroomAnalytics)

	// --- admin surface, untyped: the bytes ------------------------------------
	// The file IS the body on the way in and a stream on the way out; there is no
	// In/Out pair for that, and inventing a base64 envelope would change the wire.
	g.Raw(http.MethodPost, "/documents", cloud.Handle(s, uploadDocument))
	g.Raw(http.MethodGet, "/documents/:id/file", cloud.Handle(s, adminDownload))

	// --- trust centre ---------------------------------------------------------
	//
	// Three audiences under one prefix, each with its own gate (trust_typed.go).
	// `center` is a LITERAL segment beside `artifacts` and `requests`, so the
	// public address `/trust/center/:slug` can never be confused with a managed
	// route — without it a centre published as "requests" would shadow the queue.
	//
	// The two SuperAdmin-only and the six org-scoped ops each ask their own gate,
	// because a typed op is also an MCP tool and an internal-plane op and both
	// invoke it with no route to hang middleware on. `cloud.Gate(cloud.Super)` on the platform
	// group is the routed endpoint's first refusal, so a non-SuperAdmin sending an
	// unparseable body is told about authority rather than about JSON.
	g.Get("/trust", o.readDesk)
	g.Put("/trust", o.setCenter)
	g.Post("/trust/artifacts", o.publish)
	g.Patch("/trust/artifacts/:id", o.amend)
	g.Post("/trust/requests/:id/grant", o.grant)
	g.Post("/trust/requests/:id/refuse", o.refuse)
	g.Get("/trust/center/:slug", o.readCenter)
	g.Post("/trust/center/:slug/requests", o.askCenter)

	// The one cross-tenant read, on its own gated group at the operator's depth.
	// It carries its OWN Bridge: a group is a separate app and Use is scoped to the
	// app it was called on, so the one installed above reaches nothing here — and
	// without it the op would find no request, read no attested SuperAdmin, and
	// refuse the very caller it is for.
	platform := app.Group("/v1/admin/dataroom", cloud.Gate(cloud.Super))
	platform.Use(cloud.Bridge())
	platform.Use(held())
	platform.Get("/trust", o.roster)

	// A public item's bytes. Untyped for the same reason the two admin file routes
	// are: the answer is a byte stream under the document's own content type, and
	// no In/Out pair describes one.
	g.Raw(http.MethodGet, "/trust/center/:slug/file/:item", cloud.Handle(s, trustFile))

	// --- viewer surface (public; org resolved from the link index) -----------
	// No principal reaches these: the visitor is whoever holds the link id, and
	// the org is resolved from the link index, so tenantOf has nothing to read.
	g.Raw(http.MethodGet, "/view/:linkId", viewer(s, "view.link", false))
	g.Raw(http.MethodPost, "/view/:linkId/authenticate", viewer(s, "view.authenticate", true))
	g.Raw(http.MethodPost, "/view/:linkId/pageview", viewer(s, "view.recordPage", true))
	g.Raw(http.MethodGet, "/view/:linkId/document/:documentId/file", cloud.Handle(s, viewerDownload))
}

// The prose for the routes that are NOT typed ops — the upload, the two file
// streams, and the four public viewer routes. A typed op's prose is lifted from
// its handler's doc comment by zipdoc instead (typed.go, zipdoc_gen.go), so an op
// described here as well would be the same fact written in two places, and a
// second source can only be stale or accidentally correct; openapi.Describe
// panics on a duplicate, which is that rule enforced rather than remembered.
//
// Declared through the same registry the projector reads, keyed by the fiber
// pattern verbatim, so prose renders only while the router actually serves the
// route and every consumer of the document — the generated SDKs, the spec-derived
// CLI — carries it. Without it these routes publish an operationId and nothing
// else, which is all an untyped route can publish: it reaches no MCP tool at all.
func init() {
	spec.Describe("/v1/dataroom/health", http.MethodGet,
		"Liveness of the dataroom subsystem",
		"Answers {service, status} unconditionally — no principal, no tenant. It is "+
			"registered BEFORE the store, the link index and the object-storage client are "+
			"opened, so it keeps answering when any of those fail and the subsystem degrades to "+
			"health-only. That is the point, and the limit: a 200 here says the process is alive, "+
			"never that a data room can be read or written.")

	// --- admin surface (validated principal → org) ---------------------------
	spec.Describe("/v1/dataroom/documents", http.MethodPost,
		"Upload a document's bytes and record it",
		"Takes the file ITSELF as the raw request body — not a JSON envelope, not multipart — "+
			"stores it on the object-storage client, and records the metadata row, answering with "+
			"the new document. `?name=` names it (default \"document\"), the request's Content-Type "+
			"is recorded as the document's mime type, and `?numPages=` is optional. That recorded "+
			"type is metadata the owner sees; what the file is later SERVED as is read from the "+
			"bytes.\n\n"+
			"Requires a validated principal that is a SuperAdmin or an admin of the org; 401 "+
			"without one, 403 for a member who is neither. An empty body is 400 and anything over "+
			"64 MiB is 413 — a data room holds decks and PDFs, not a media library. A "+
			"deployment's edge refuses a body over its own limit (16 MiB unless the operator "+
			"raises it) before this route runs, so that is the ceiling a client meets first. A "+
			"name or type the store cannot hold (a NUL byte, bytes that are not UTF-8) is 400, "+
			"answered before anything is stored.\n\n"+
			"The storage key is 128 random bits under the tenant's own key prefix, minted before "+
			"the bytes are written: if the system's randomness is unavailable the upload fails "+
			"500 rather than fall back to a predictable key that could overwrite another "+
			"document's bytes. A storage write that fails is 502 and no metadata row is recorded, "+
			"so a document never exists without its file; and if the row cannot be recorded the "+
			"stored bytes are removed again. The document row holds the key and the byte count "+
			"and nothing of the file.")

	spec.Describe("/v1/dataroom/documents/:id/file", http.MethodGet,
		"Download a document's bytes as its owner",
		"Streams the stored file back under the type read from its BYTES — a raster image or "+
			"a PDF renders in place, and anything else is served as application/octet-stream with "+
			"an attachment disposition, so a stored file never executes as markup in this origin. "+
			"Every response carries nosniff, which keeps the declared type binding.\n\n"+
			"Requires a validated principal that is a SuperAdmin or an admin of the org; 401 "+
			"without one, 403 for a member who is neither, and the document is resolved in the "+
			"caller's own tenant store, so another org's id is a 404. This is the OWNER's path "+
			"and applies no link gate at all — the per-link password, email and download controls "+
			"live on the viewer surface, not here. Bytes that cannot be fetched from object "+
			"storage are 502, never a truncated or empty file.\n\n"+
			"A single `Range: bytes=…` is honoured (206 with Content-Range; 416 past the end) and "+
			"every answer says `Accept-Ranges: bytes`. `?download=1` serves the file as an "+
			"attachment named for the document.")

	spec.Describe("/v1/dataroom/trust/center/:slug/file/:item", http.MethodGet,
		"Read a public trust-centre item's bytes",
		"Streams the file behind an item a trust centre publishes openly — a policy, a filled "+
			"questionnaire, a knowledge-base attachment — under the type read from its bytes: a "+
			"picture or a PDF renders in place, anything else downloads inert.\n\n"+
			"No principal and no link: these are the things an org states about itself, so they "+
			"are served to anyone who asks. The narrowing is in the lookup rather than in a "+
			"check: the item must be public, must not be retired, and must belong to a centre its "+
			"owner has published, so an item released only on request is NOT FOUND here rather "+
			"than refused — the same answer an id that never existed gets, which is what stops "+
			"this reporting what the released-on-request tier holds.\n\n"+
			"Bytes that cannot be fetched from object storage are 502, never a truncated file. A "+
			"single `Range: bytes=…` is honoured, as on the owner's download.")

	spec.Describe("/v1/dataroom/view/:linkId", http.MethodGet,
		"What a share link's visitor sees before authenticating",
		"Answers the pre-auth face of a link to anyone holding its id: what a page needs to "+
			"draw its gate and nothing behind it. That is the link's id, name and type, whether "+
			"an address is required (`emailProtected` — true for any link that names an address "+
			"in its allow or deny list), whether a password is set (`hasPassword`), whether it "+
			"has expired, whether download and the viewer watermark are on, and the name and "+
			"description of the room behind it — or, for a single-document link, that document's "+
			"name and page count. It never carries the password or its hash, an address list, a "+
			"storage key or a timestamp.\n\n"+
			"No principal is involved: the owning org is resolved from the link id through "+
			"dataroom's one cross-tenant routing table, and an unknown or archived link is a 404.\n\n"+
			"A link with no gate at all — no address, no password, not expired — is open to "+
			"anyone who holds it, and for that link only the face also lists the room's documents "+
			"and folder tree, which is exactly what authenticating would answer. Every other link "+
			"keeps them behind the authenticate step. An expired link is REPORTED as expired here "+
			"rather than refused, so a visitor learns why the next step will fail; nothing about "+
			"the password beyond its existence is disclosed.")

	spec.Describe("/v1/dataroom/view/:linkId/authenticate", http.MethodPost,
		"Pass a share link's gates and open a viewing session",
		"Clears the link's access controls and answers with the viewing session — a `viewId`, "+
			"whether download is permitted, and the documents behind the link — which every later "+
			"viewer call is authorised by.\n\n"+
			"No principal: the visitor is whoever holds the link id, and the org is resolved from "+
			"it. The gates run in a fixed order and each is a flat refusal, never a hint. An "+
			"archived or unknown link is 404 and an expired one 403. An address that is given but "+
			"is not an address is 400. A missing address on a link that asks for one — "+
			"`emailProtected`, or any link that names an address in a list — is 401. An address "+
			"on the deny list is 403, checked BEFORE the allow list so deny always wins. An "+
			"address the allow list does not admit is 403 — an EMPTY allow list admits everyone, "+
			"so a link with no list enforces the email gate alone. A wrong or absent password is "+
			"401, decided against the stored bcrypt hash, and last: an address the lists turn "+
			"away is refused before the password is looked at.\n\n"+
			"The address is taken as stated and recorded UNVERIFIED: it names a viewer for "+
			"analytics and repeat visits from it reuse one viewer record, but it proves nothing "+
			"about who is on the other end. A link gated only by email is openable by anyone the "+
			"link reaches.\n\n"+
			"Every attempt is written to the org's audit trail (GET /v1/dataroom/audit) with the "+
			"address as stated and, for a refusal, the reason — never the password tried.")

	spec.Describe("/v1/dataroom/view/:linkId/pageview", http.MethodPost,
		"Record one page-view against an open viewing session",
		"Appends a single per-page analytics event — {viewId, pageNumber, documentId, "+
			"versionNumber, duration} — and answers with its id. These events are what the "+
			"owner's analytics count.\n\n"+
			"No principal: the `viewId` from the authenticate step IS the authorisation, and it "+
			"must belong to THIS link or the call is 404, so a session opened on one link cannot "+
			"write events onto another. A session is only as live as its link: once the link is "+
			"archived (404) or has expired (403) it reports nothing. `pageNumber` is required and "+
			"counts from 1 (400 otherwise); `documentId` falls back to the document the link "+
			"names, and `duration` is the caller's own dwell measure, summed per page by "+
			"analytics.\n\n"+
			"Events are additive: the same page reported twice is two views, which is the "+
			"metric's whole point.")

	spec.Describe("/v1/dataroom/view/:linkId/document/:documentId/file", http.MethodGet,
		"Read a document's bytes as an authorised link visitor",
		"Streams a document's bytes to a visitor holding an open viewing session, under the "+
			"type read from those bytes: a picture or a PDF renders in place, anything else "+
			"downloads inert. That served `Content-Type` is the authority on what the file is; "+
			"the `contentType` in the document list is what the uploader recorded.\n\n"+
			"No principal: `?viewId=` from the authenticate step is the authorisation and must "+
			"belong to this link, or the call is 403 — holding the link id alone gets no bytes — "+
			"and it stops working the moment the link is archived (404) or expires (403). The "+
			"document must be reachable THROUGH this link (a member of the room the link opens, "+
			"or the single document the link names), so a visitor cannot walk to an unrelated "+
			"document by guessing an id; anything else is a 404, as is an unknown or archived "+
			"link. Bytes that cannot be fetched from object storage are 502.\n\n"+
			"`?download=1` additionally requires the link's `allowDownload` and is 403 when the "+
			"owner did not permit it, and when it is allowed the file comes as an attachment "+
			"named for the document. Without the parameter an authorised visitor is served the file "+
			"for in-place viewing, and the link's terms decide which bytes: where downloads are "+
			"not allowed a file that can only be downloaded (anything but a PDF or a picture) is "+
			"403, and where the watermark is on a PDF is served stamped with the reader's address, "+
			"the date and the link, for every read and every range of it — the stored bytes never "+
			"leave — and a file that cannot carry a stamp is 403.\n\n"+
			"The stream is range-safe, which is what a PDF viewer needs: every answer says "+
			"`Accept-Ranges: bytes`, a single `Range: bytes=…` is answered 206 with its "+
			"`Content-Range`, a range that starts past the end is 416, and a malformed or "+
			"multi-part range is ignored and the whole file is sent. Reading a file is written to "+
			"the audit trail once per session, when its first byte is served whatever range asked "+
			"for it; the ranges fetched after it are the same read.")
}

// === who manages the data room ===============================================

// tenantOf resolves the org an untyped admin route acts in, for a caller the
// platform's Admin scope admits (cloud.Admin: a SuperAdmin, or an admin of that
// org): 401 without a validated principal, 403 for a member who is neither.
func tenantOf(c *zip.Ctx) (string, error) {
	org, ok := principal.Org(c)
	if !ok {
		return "", principal.Refused(c)
	}
	if !cloud.Admin.Admits(cloud.AuthorityOf(c)) {
		return "", cloud.Admin.Refusal()
	}
	return org, nil
}

// manage is tenantOf for a typed op, which holds a context. cloud.AuthorityIn
// reads the authority off the request cloud.Bridge parked and fails closed off
// the request path.
func manage(ctx context.Context) (string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", err
	}
	if !cloud.Admin.Admits(cloud.AuthorityIn(ctx)) {
		return "", cloud.Admin.Refusal()
	}
	return org, nil
}

// change is manage for a typed op that changes something: the change must be the
// caller's own request (cloud.CSRF), not one a page carried with their cookie.
func change(ctx context.Context) (string, error) {
	if err := cloud.CSRF(ctx); err != nil {
		return "", err
	}
	return manage(ctx)
}

// === viewer dispatch (public; org via the link index) ========================

func viewer(s *cloud.Service[state], route string, readBody bool) zip.Handler {
	return func(c *zip.Ctx) error {
		linkID := c.Param("linkId")
		org, ok, err := s.State.index.org(linkID)
		if err != nil {
			s.Log.Error("dataroom link index read failed", "err", err)
			return zip.Errorf(http.StatusInternalServerError, "link resolution failed")
		}
		if !ok {
			return zip.ErrNotFound("link not found")
		}
		body, err := decodeBody(c, readBody)
		if err != nil {
			return err
		}
		return write(s, c, org, route, map[string]string{"linkId": linkID}, nil, body)
	}
}

// === object-storage client (document bytes) ====================================

// uploadDocument stores the request body (the file bytes) on the object-storage
// client, then records the metadata row through the engine's documents.create
// route. The file is the raw request body; ?name= names it, Content-Type carries
// the mime type, ?numPages= is optional.
func uploadDocument(s *cloud.Service[state], c *zip.Ctx) error {
	if err := cloud.CSRF(c.Context()); err != nil {
		return err
	}
	org, err := tenantOf(c)
	if err != nil {
		return err
	}
	resp, err := store(c.Context(), s.Log, s.State, org, c.Query("name"), c.Header("Content-Type"), c.Query("numPages"), c.Fiber().Body())
	if err != nil {
		return err
	}
	c.SetHeader("Content-Type", "application/json")
	return c.Bytes(resp.Status, resp.Body)
}

// blobKey is the object-store key of a new file in org's own prefix. The prefix is
// the SAME injective, path-safe goja.TenantSegment the per-tenant store's name
// uses — never the raw org, which could carry a '/' and traverse the key namespace
// and would drift from the store's own encoding. The rest is 128 random bits, so
// no two files share a key.
func blobKey(org string) (string, error) {
	rk, err := randKey()
	if err != nil {
		return "", err
	}
	return "dataroom/" + goja.TenantSegment(org) + "/" + rk, nil
}

// store is the one way a file enters the data room, for the upload route and for
// Ingest alike: check the request, put the bytes on object storage under the org's
// own key prefix, then record the document row that names the key. Nothing the
// caller sent is stored before it has been checked, so a refused upload leaves no
// file behind; and the row is written after the bytes, so a document never exists
// without its file. If the row cannot be written the bytes are removed again.
//
// The answer is the engine's own (status, body) for the new document, or an error
// that carries the HTTP status of what went wrong before the engine was reached.
func store(ctx context.Context, log luxlog.Logger, st state, org, name, contentType, pages string, data []byte) (*goja.Response, error) {
	if len(data) == 0 {
		return nil, zip.ErrBadRequest("empty body: send the file bytes as the request body")
	}
	if len(data) > maxUpload {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "document too large")
	}
	if name = strings.TrimSpace(name); name == "" {
		name = "document"
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	// Text the store cannot hold is refused in the data room's own envelope, as the
	// engine would refuse it — but here, before the bytes are stored, not after.
	if err := dialect.Text(name, contentType, pages); err != nil {
		return nil, refusal(http.StatusBadRequest, err.Error())
	}
	key, err := blobKey(org)
	if err != nil {
		log.Error("dataroom: crypto/rand unavailable", "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "storage key generation failed")
	}
	if err := st.blob.Put(ctx, key, data); err != nil {
		log.Error("dataroom storage put failed", "err", err)
		return nil, zip.Errorf(http.StatusBadGateway, "document storage unavailable")
	}
	body := map[string]any{"name": name, "fileKey": key, "contentType": contentType, "fileSize": len(data)}
	if pages != "" {
		body["numPages"] = pages
	}
	resp, err := st.host.Dispatch(ctx, org, goja.BaseRequest{Route: "documents.create", Body: body})
	if err != nil || resp.Status != http.StatusOK {
		if delErr := st.blob.Delete(ctx, key); delErr != nil {
			log.Error("dataroom: stored bytes of a refused document were not removed", "key", key, "err", delErr)
		}
	}
	if err != nil {
		log.Error("dataroom dispatch failed", "route", "documents.create", "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "dataroom dispatch failed")
	}
	return resp, nil
}

// adminDownload streams a document's bytes to an authenticated owner.
func adminDownload(s *cloud.Service[state], c *zip.Ctx) error {
	org, err := tenantOf(c)
	if err != nil {
		return err
	}
	resp, err := s.State.host.Dispatch(c.Context(), org, goja.BaseRequest{
		Route: "documents.file", Params: map[string]string{"id": c.Param("id")},
	})
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "dataroom dispatch failed")
	}
	return streamFile(s, c, org, resp)
}

// viewerDownload streams a document's bytes to an authorised viewer.
func viewerDownload(s *cloud.Service[state], c *zip.Ctx) error {
	linkID := c.Param("linkId")
	org, ok, err := s.State.index.org(linkID)
	if err != nil || !ok {
		return zip.ErrNotFound("link not found")
	}
	resp, err := s.State.host.Dispatch(c.Context(), org, goja.BaseRequest{
		Route:  "view.file",
		Params: map[string]string{"linkId": linkID, "documentId": c.Param("documentId")},
		Query:  map[string]string{"viewId": c.Query("viewId"), "download": c.Query("download")},
	})
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "dataroom dispatch failed")
	}
	return streamFile(s, c, org, resp)
}

// streamFile turns a {fileKey,name} engine result into a byte stream from object
// storage. A non-200 result (404/403) passes through as JSON.
//
// The served type is the one magic reads out of the STORED BYTES, never the
// contentType recorded at upload — that is the uploader's own word, and this origin
// is api.hanzo.ai, where a response served as markup runs beside every console and
// reads whatever that console holds. So a document renders in place only when its
// bytes say picture or PDF; everything else leaves inert, as application/octet-stream
// under an attachment disposition. nosniff keeps the declared type binding, so a PDF
// that is also valid markup is still only a PDF. A request that says ?download=1
// gets the attachment disposition, with the document's name as the filename, for any
// type.
//
// The stream honours a single HTTP Range (and says so with Accept-Ranges), so a PDF
// viewer can fetch the pages it shows rather than the whole file.
func streamFile(s *cloud.Service[state], c *zip.Ctx, org string, resp *goja.Response) error {
	if resp.Status != http.StatusOK {
		c.SetHeader("Content-Type", "application/json")
		return c.Bytes(resp.Status, resp.Body)
	}
	var f struct {
		FileKey string `json:"fileKey"`
		Name    string `json:"name"`
		// NoDownload and Watermark are the viewer link's terms, set only on a read through
		// one: nothing that can only be downloaded is served where downloads are not
		// allowed, and a watermark is stamped into the PDF before a byte of it leaves.
		NoDownload bool   `json:"noDownload"`
		Watermark  string `json:"watermark"`
		// Read is the visitor's read to record when, and only when, bytes are served.
		Read *reading `json:"read"`
	}
	if err := json.Unmarshal(resp.Body, &f); err != nil || f.FileKey == "" {
		return zip.Errorf(http.StatusInternalServerError, "malformed file reference")
	}
	data, err := s.State.blob.Get(c.Context(), f.FileKey)
	if err != nil {
		s.Log.Error("dataroom storage get failed", "key", f.FileKey, "err", err)
		return zip.Errorf(http.StatusBadGateway, "document storage unavailable")
	}
	c.SetHeader("X-Content-Type-Options", "nosniff")
	c.SetHeader("Accept-Ranges", "bytes")
	var etag string // the validator of the bytes about to be served
	kind := magic.Type(data)
	if kind == "" {
		kind = "application/octet-stream"
	}
	if f.NoDownload && kind == "application/octet-stream" {
		c.SetHeader("Content-Type", "application/json")
		return c.Bytes(http.StatusForbidden, []byte(`{"error":"this link does not allow downloads, and this file can only be downloaded"}`))
	}
	if f.Watermark != "" {
		if kind != "application/pdf" {
			c.SetHeader("Content-Type", "application/json")
			return c.Bytes(http.StatusForbidden, []byte(`{"error":"this link is watermarked, and this file cannot carry a watermark"}`))
		}
		marked, err := stampedCopyOf(c.Context(), data, f.Watermark)
		if err != nil {
			s.Log.Error("dataroom watermark failed", "key", f.FileKey, "err", err)
			return zip.Errorf(http.StatusBadGateway, "the document could not be watermarked")
		}
		data, etag = marked.pdf, marked.etag // a ranged read slices the stamped copy, never the stored bytes
	}
	if etag == "" {
		sum := sha256.Sum256(data)
		etag = `"` + hex.EncodeToString(sum[:16]) + `"`
	}
	from, to, ranged, satisfiable := byteRange(c.Header("Range"), c.Header("If-Range"), etag, len(data))
	if !satisfiable {
		c.SetHeader("Content-Range", "bytes */"+strconv.Itoa(len(data)))
		c.SetHeader("Content-Type", "application/json")
		return c.Bytes(http.StatusRequestedRangeNotSatisfiable, []byte(`{"error":"range not satisfiable"}`))
	}
	// Every refusal is behind us: these bytes are going out, so the read is written down now,
	// and if it cannot be, nothing is sent.
	if f.Read != nil {
		if err := s.State.host.Tx(c.Context(), org, func(tx *sql.Tx) error { return recordRead(c.Context(), tx, *f.Read) }); err != nil {
			s.Log.Error("dataroom read not recorded in the audit trail", "err", err)
			return zip.Errorf(http.StatusInternalServerError, "the read could not be recorded")
		}
	}
	c.SetHeader("ETag", etag)
	c.SetHeader("Content-Type", kind)
	if kind == "application/octet-stream" || wantsDownload(c.Query("download")) {
		c.SetHeader("Content-Disposition", disposition(f.Name))
	}
	if ranged {
		c.SetHeader("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to-1, len(data)))
		return c.Bytes(http.StatusPartialContent, data[from:to])
	}
	return c.Bytes(http.StatusOK, data)
}

// byteRange reads a Range header over a body of size bytes and answers the slice
// [from, to) to send, whether the request was ranged, and whether it can be
// satisfied. Only a single `bytes=` range is honoured; anything else — no header,
// another unit, several ranges, or a malformed spec — is ignored and the whole body is
// sent, which RFC 9110 lets a server do. A range that starts at or past the end is the
// one refusal: 416.
//
// If-Range makes the range conditional on the body being the one the client already
// holds: it must be the strong validator etag, byte for byte. Anything else, a changed
// tag, a weak one, or a date, which this stream has no Last-Modified to match, means the
// client's copy is not this one, so the whole body is sent.
func byteRange(header, ifRange, etag string, size int) (from, to int, ranged, satisfiable bool) {
	whole := func() (int, int, bool, bool) { return 0, size, false, true }
	spec, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return whole()
	}
	if ifRange = strings.TrimSpace(ifRange); ifRange != "" && (etag == "" || ifRange != etag) {
		return whole()
	}
	lo, hi, ok := strings.Cut(spec, "-")
	if !ok {
		return whole()
	}
	lo, hi = strings.TrimSpace(lo), strings.TrimSpace(hi)
	if lo == "" { // the last hi bytes
		n, err := strconv.Atoi(hi)
		if err != nil || n < 0 {
			return whole()
		}
		if n == 0 || size == 0 {
			return 0, 0, true, false
		}
		return size - min(n, size), size, true, true
	}
	first, err := strconv.Atoi(lo)
	if err != nil || first < 0 {
		return whole()
	}
	last := size - 1
	if hi != "" {
		if last, err = strconv.Atoi(hi); err != nil || last < first {
			return whole()
		}
	}
	if first >= size {
		return 0, 0, true, false
	}
	return first, min(last, size-1) + 1, true, true
}

// disposition names the download without letting the name reach the wire raw:
// mime.FormatMediaType quotes and percent-encodes, so a name carrying a line break
// or a quote becomes a parameter value rather than a second header. Only the last
// path segment is offered, and a name that survives neither is simply omitted —
// a bare attachment is complete on its own.
func disposition(name string) string {
	base := path.Base(strings.TrimSpace(name))
	if base == "." || base == "/" {
		return "attachment"
	}
	if d := mime.FormatMediaType("attachment", map[string]string{"filename": base}); d != "" {
		return d
	}
	return "attachment"
}

// write dispatches one engine route on the tenant's store (one transaction per
// request) and writes {status, body}.
func write(s *cloud.Service[state], c *zip.Ctx, org, route string, params, query map[string]string, body any) error {
	resp, err := s.State.host.Dispatch(c.Context(), org, goja.BaseRequest{
		Route: route, Params: params, Query: query, Body: body,
	})
	if err != nil {
		s.Log.Error("dataroom dispatch failed", "route", route, "err", err)
		return zip.Errorf(http.StatusInternalServerError, "dataroom dispatch failed")
	}
	c.SetHeader("Content-Type", "application/json")
	return c.Bytes(resp.Status, resp.Body)
}

// held says this answer is one reader's and is not to be kept. Every answer this
// subsystem writes carries it, because every one of them is a tenant's own
// material and all of them are authorised by state that MOVES: a link is revoked,
// its password changed, a viewing session closed, a trust item retired, a centre
// withdrawn. A copy held by a shared cache would go on answering under the
// permission that has already been taken back, and the viewer routes are reached
// with no principal at all — a link id is the whole of the caller's identity, so
// the URL alone is enough for a cache to key on and hand to the next visitor.
//
// ON THE GROUP, which is what makes "every answer" true. A typed op returns its
// Out and touches no response at all — the twenty typed ops answer through
// ops.call and ops.run (typed.go) — so a header written where the byte stream and
// the untyped relay write theirs reached those two paths and nothing else,
// leaving /documents, /datarooms, /trust and /links free for anyone to store.
// /links is the one that matters most: it answers with the link ids, which are
// the whole of a visitor's credential on the viewer surface. Every route this
// subsystem serves hangs off one of its two groups, so one registration on each
// carries all of them.
//
// Before the leaf rather than after it, so a refusal is as unstorable as an
// answer: a 403 from the viewer surface is keyed by the same link id and shaped
// by the same tenant as the bytes it withholds.
//
// Vary names the credentials the SAME address answers differently under: an owner
// reading /documents/:id/file and another org reading the identical URL get
// different bytes, so a cache that stores anyway must still not cross them.
//
// It is APPENDED and never assigned. Vary is a LIST, and the edge has already
// named Origin on it by the time a request arrives here: every CORS answer
// depends on Origin, including the one that carries no CORS header at all
// (middleware_edge.go). SetHeader overwrites, so assigning drops that and lets a
// shared cache hand one origin the answer computed for another. fiber's Vary
// appends and is idempotent, which is what that middleware uses for the same
// reason.
func held() zip.Handler {
	return func(c *zip.Ctx) error {
		c.SetHeader("Cache-Control", "private, no-store")
		c.Fiber().Vary("Authorization", "Cookie")
		return c.Continue()
	}
}

// decodeBody decodes a JSON request body when readBody is set (bounded by maxBody).
func decodeBody(c *zip.Ctx, readBody bool) (any, error) {
	if !readBody {
		return nil, nil
	}
	raw := c.Fiber().Body()
	if len(raw) > maxBody {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var body any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, zip.ErrBadRequest("invalid JSON body")
	}
	return body, nil
}

// randKey returns 128 bits of crypto/rand as hex — the opaque object-store key
// suffix. A crypto/rand failure is unrecoverable and MUST fail the upload rather
// than degrade to a zero/predictable key (which could overwrite another
// document's bytes); the caller turns the error into a 500.
func randKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("dataroom: crypto/rand unavailable: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// Shutdown closes the per-tenant stores and the link index.
func Shutdown(context.Context) error {
	if mounted == nil {
		return nil
	}
	var firstErr error
	if mounted.State.host != nil {
		if err := mounted.State.host.Close(); err != nil {
			firstErr = err
		}
	}
	if mounted.State.index != nil {
		if err := mounted.State.index.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	mounted = nil
	return firstErr
}

// probeOps carries the liveness probe. It holds NOTHING, which is the point: the
// probe must answer before the store, the index and the object store exist, so it
// can depend on none of them.
type probeOps struct{}

// dataroomLiveness is what the probe answers. It is a constant shape — the route
// reports that this process is up and serving, and deliberately reports nothing
// about the engine or the store, because a probe that failed on a dependency would
// take the whole subsystem out of rotation over a data room nobody is reading.
type dataroomLiveness struct {
	// Service names the subsystem answering, so a probe response is attributable
	// when several are collected together.
	Service string `json:"service"`
	// Status is `ok`. This probe has no degraded answer by design: it reports
	// process liveness and nothing that could be false while the process serves.
	Status string `json:"status"`
}

// Health reports that the data room subsystem is up.
//
// It answers before the store opens, holds no state and touches no store, so it
// stays true in exactly the situation an operator is probing for. It says nothing
// about whether a room can be OPENED — that is what the room operations answer —
// because a liveness probe that fails on a dependency takes a working process out
// of rotation.
func (probeOps) health(context.Context, *noProbeInput) (*dataroomLiveness, error) {
	return &dataroomLiveness{Service: "dataroom", Status: "ok"}, nil
}

// noProbeInput is the In of an op that reads nothing off the wire.
type noProbeInput struct{}
