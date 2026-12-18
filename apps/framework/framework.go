package framework

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/entitlement"
	"hanzo.ai/cloud/client/iam"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"hanzo.ai/doctype"
	engine "hanzo.ai/framework"
	"zap-proto.io/zip"
)

// openEngine is the engine over db, on whichever engine db is on.
func openEngine(db *sql.DB, dir string, log luxlog.Logger) (*engine.Engine, error) {
	return engine.Open(engine.Config{
		Dir:      dir,
		OpenDB:   func(string) (*sql.DB, error) { return db, nil },
		Postgres: dialect.Of(db).Postgres(),
		Logger:   log,
	})
}

// state is this subsystem's data: the engine it mounted.
// engines is one DocType database per org, opened on first use and keyed by the
// org's namespace — the same cloud.OrgStore every other per-tenant subsystem uses.
// The engine holds one file; cloud decides there is one PER ORG, which is what
// makes tenancy physical instead of an `org` column on every query.
type state struct {
	engines *cloud.OrgStore[*engine.Engine]
}

// mounted is the active service. It exists so Shutdown can close the engine and
// so the in-process API below (which the app lanes call with no request in
// hand) can reach it — the composition root is the right place for that global,
// not the engine.
var mounted *cloud.Service[state]

// Mount wires the framework surface onto app per HIP-0106.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("framework: nil app")
	}
	if cloud.DataDir() == "" {
		return fmt.Errorf("framework.Use:  empty DataDir")
	}
	log := luxlog.Default().New("subsystem", "framework")

	// One database PER ORG, at {DataDir}/orgs/{org}/framework.db. Encryption at
	// rest, the single-connection cap and the durability discipline all come from
	// cloud.OrgStore; the engine takes an opener rather than importing any of it,
	// so the same engine runs unencrypted in a test or a standalone app.
	base := cloud.NewBase(deps, "framework")
	engines := cloud.NewOrgStore(base, "framework", func(db *sql.DB) (*engine.Engine, error) {
		return openEngine(db, cloud.DataDir(), log)
	})

	s := &cloud.Service[state]{Base: base, State: state{engines: engines}}
	mounted = s
	serveLane()

	g := app.Group(prefix)
	g.Use(zip.H(roles))
	g.Use(zip.H(elective))

	// No identity middleware here. Every operation reads the caller from the
	// request itself (caller / callerOf below), which is what each of the six
	// seams that reach an op carries — a route is only one of them, and middleware
	// reaches only that one.
	//
	// cloud.Bridge is likewise not installed here. Whoever composes the program
	// installs it once at the root, after the identity check that mints the
	// validated org and before any subsystem registers a route (serve.go), because
	// that order is a property of the whole program and no subsystem can assert it
	// for itself.

	o := ops{s: s}

	// A DocType is addressed as module.kind, in ONE segment: an address is one
	// value, so it is one path parameter and an SDK method takes one argument for
	// it rather than two halves a caller has to reassemble. The DOCUMENT keeps its
	// own segment after it.
	//
	// The dot is also what keeps the static routes below unambiguous. They carry
	// none, so no address can be mistaken for one and no DocType name has to be
	// reserved to stop it — which is why there is no reserved-name list any more.
	g.Get("/summary", o.summary)

	g.Get("/doctypes", o.listDocTypes)
	g.Post("/doctypes", o.createDocType, zip.WithStatus(http.StatusCreated))
	g.Get("/doctypes/:name", o.getDocType)
	g.Put("/doctypes/:name", o.replaceDocType)
	g.Delete("/doctypes/:name", o.deleteDocType)

	g.Get("/modules", o.listModules)
	g.Get("/modules/:module", o.getModule)
	g.Post("/modules/:module/install", o.installModule)

	// GENERIC metadata-driven document surface.
	//
	// The two WRITES stay raw handlers, and deliberately: their request body IS
	// the document's own field data — a flat JSON object whose properties the
	// DocType defines at run time. A typed op's schema is REFLECTED off its In
	// type, and no Go struct both accepts that body verbatim and describes it, so
	// typing them would publish a request schema naming the two path segments and
	// nothing else — an SDK method that cannot send a document.
	//
	// That takes THREE properties of zip, and any one alone converts nothing:
	// DECLARE an open object (`map[string]any` projects `additionalProperties:
	// {"type":"object"}` — every field VALUE an object), BIND the URL onto one
	// (bindURL returns early unless the In is a struct), and carry the bound
	// params OUTSIDE the body namespace (an open-object In can only receive them
	// AS body keys, where a create body's `name` already means the requested
	// document name). A schema that lies is worse than the route-only entry these
	// two carry, so they convert together or not at all. rawRoutes and
	// TestOpenObjectRefusalStillHolds (ops_projection_test.go) check that.
	g.Get("/:doctype", o.listDocuments)
	g.Raw(http.MethodPost, "/:doctype", cloud.Handle(s, createDocument))
	g.Get("/:doctype/:name", o.getDocument)
	g.Raw(http.MethodPut, "/:doctype/:name", cloud.Handle(s, updateDocument))
	g.Delete("/:doctype/:name", o.deleteDocument)
	g.Post("/:doctype/:name/submit", o.submitDocument)
	g.Post("/:doctype/:name/cancel", o.cancelDocument)

	log.Info("framework mounted", "brand", cloud.Brand())
	return nil
}

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches the published document
// and the MCP tool list — Go drops comments at compile time. Run by `make describe`.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// The prose for the two document WRITES, declared beside the wire fact that keeps
// them raw (the note in Mount, and rawRoutes in ops_projection_test.go).
//
// zipdoc lifts prose off a typed op's doc comment; these two are not typed ops, so
// there is nothing for it to lift and openapi.Describe is the client. rawRoutes
// measured what staying raw costs — "route-only entries: path parameters, no
// requestBody, no responses, no prose". The first two are the schema half and wait
// on zip; the prose half does not, and leaving it unpaid publishes the two calls a
// document surface exists FOR as an operationId and nothing else.
//
// The descriptions carry what the missing requestBody would otherwise have said —
// that the body is the document's own field data — because that sentence is the
// whole reason an SDK user cannot read the shape off the schema.
func init() {
	spec.Describe("/v1/framework/:doctype", http.MethodPost,
		"Create one document of a DocType, from that DocType's own fields.",
		"The body is the DOCUMENT'S field data: a flat JSON object whose properties are the "+
			"fieldnames the DocType declares, not a fixed envelope. That is why this operation "+
			"publishes no request schema — the shape is metadata the DocType defines at run time, "+
			"and no Go struct both accepts it verbatim and describes it, so nothing is asserted "+
			"rather than something false.\n\n"+
			"The engine validates and coerces every field against the DocType, runs the "+
			"before_insert and before_save hooks (either may reject the write), stores the "+
			"document, then runs the after hooks. It answers 201 with the stored document: the "+
			"field data plus the managed envelope — `name`, `doctype`, `docstatus`, `createdAt`, "+
			"`updatedAt`. A Password field comes back as a fixed redaction marker and is dropped "+
			"when empty; its stored value is never returned by this or any other read on this "+
			"surface.\n\n"+
			"`name` in the body is the REQUESTED DOCUMENT NAME, not a data field. A DocType with "+
			"an autoname rule names the document itself and ignores it; a prompt-named DocType "+
			"takes it. This collision is also why the two path segments cannot be folded into the "+
			"body, and so why the route stays untyped.\n\n"+
			"Scoped to the org of the validated principal, and the engine's own permission "+
			"calculus decides the rest: the caller needs create rights on this DocType through a "+
			"role it holds, or a platform admin bit. A caller with no validated principal reaches "+
			"the engine as the zero Caller and is refused before any store is opened — a forged "+
			"org header alone buys nothing.\n\n"+
			"A DocType declared Single has exactly ONE document per org, so this writes that one "+
			"instance instead of adding a row. The body is size-bounded by the engine, the same "+
			"bound on every host.")

	spec.Describe("/v1/framework/:doctype/:name", http.MethodPut,
		"Replace a draft document's field data wholesale.",
		"PUT semantics: the stored field data BECOMES the body, so a field the body omits is not "+
			"left at its previous value. The body is the document's own field data — the same "+
			"metadata-defined open object the create takes, and the same reason this operation "+
			"publishes no request schema.\n\n"+
			"Only a DRAFT can be edited. A document that has been submitted or cancelled is "+
			"immutable and the write is refused as a conflict, so the submit lifecycle cannot be "+
			"bypassed by a plain update — cancel it first, and note that a cancelled document can "+
			"be deleted but never re-submitted or re-edited. The engine validates the new data "+
			"against the DocType, runs before_save (which may reject), writes, then runs the after "+
			"hooks, and answers 200 with the stored document plus its managed envelope, Password "+
			"fields redacted.\n\n"+
			"The document name in the path is percent-decoded before it is matched, so a name "+
			"containing a space is addressed as it is stored. An unknown DocType or document is "+
			"not found, and the same answer covers a document that exists in another tenant: the "+
			"org comes from the validated principal and is part of the store key, so a caller "+
			"cannot learn that another org's document exists. Write rights on the DocType are "+
			"required, decided by the engine's permission calculus.\n\n"+
			"For a Single DocType the path name is ignored — there is one instance per org and "+
			"this writes it.")
}

// Shutdown closes the engine. Idempotent.
func Shutdown() error {
	if mounted == nil {
		return nil
	}
	err := mounted.State.engines.CloseAll()
	mounted = nil
	return err
}

// ---- the boundary ----

// caller turns a validated request principal into an engine Caller. THE ONE
// derivation, asked by every operation here and by the two raw handlers.
//
// principal.Org returns an org only for a VALIDATED principal (a gateway- or
// BFF-minted X-User-Id from a verified IAM credential), so a forged X-Org-Id with
// no validated principal yields nothing and the engine is handed the zero Caller.
//
// A CALLER NAMES SOMEBODY, and principal.Org is what makes that true: it turns on
// the validated USER claim as well as the org, and answers no when the user is
// blank. So an org here always arrives with a person attached, and this reads the
// user rather than re-deciding it — the rule lives in one place, and a second copy
// of it would only be two implementations that happen to agree.
//
// It matters because the engine keys role grants by user and claims an unowned
// org for its first caller. A caller with an org and no name would take that
// one-shot claim for the empty string, which nobody holds and nobody can revoke,
// since revoking takes the very role the row absorbed.
//
// TRIMMED AND CLONED, in that order and for two reasons: trimmed so the value
// written to fw_roles is the value principal.Org validated, and cloned because
// c.User() is a zero-copy view into the reused fasthttp request buffer while the
// engine writes this into a store.
func caller(c *zip.Ctx) engine.Caller {
	org, ok := principal.Org(c)
	if !ok {
		return engine.Caller{}
	}
	// IsAdmin stays false for everyone. A tenant's documents are an org resource,
	// so the one check of HIP-0527 §2 decides them: a role in the org, or a
	// SuperAdmin IAM's assume re-minted into it — which IAM's roles op answers as
	// that org's System Manager. A SuperAdmin who only named the org holds nothing.
	return engine.Caller{
		Org:   org,
		User:  strings.Clone(strings.TrimSpace(c.User())),
		Roles: granted(c),
	}
}

// grants is where the middleware parks the caller's roles for the rest of the
// request. The key is a package type so nothing else can collide with it.
type grants struct{}

// granted reads the roles resolved once for this request.
//
// An unresolved read leaves this empty, which denies everything a role would have
// allowed. That is the direction to fail: a member briefly seeing less than they
// should is recoverable, and the alternative grants what IAM did not.
func granted(c *zip.Ctx) []string {
	if v, ok := c.Context().Value(grants{}).([]string); ok {
		return v
	}
	return nil
}

// roles resolves the caller's IAM roles ONCE per request and parks them.
//
// Once, because callerOf runs at fifteen sites in this file and each would
// otherwise cross the plane. It never refuses: a caller with no roles is a caller
// the engine denies on its own terms, which is a permission answer rather than a
// transport one.
func roles(c *zip.Ctx) error {
	org, ok := principal.Org(c)
	if !ok || org == "" {
		return c.Next()
	}
	// The USER rides too: whose roles these are is the question. So do the two
	// bits the identity boundary minted from the token — the SuperAdmin rule and
	// the role its signed `orgs` names for this org — which is how IAM's roles op
	// tells a SuperAdmin assumed into the org from one who only named it.
	who := zip.WithCaller(c.Context(), zip.Caller{
		Org: org, User: strings.Clone(strings.TrimSpace(c.User())),
		Admin: principal.Super(c), OrgAdmin: principal.IsOrgAdmin(c),
	})
	ctx, cancel := context.WithTimeout(plane.For(who, org), wait)
	defer cancel()
	got, err := iam.IAMRoles(ctx)
	if err != nil {
		c.Log().Warn("framework: no roles resolved for this caller", "org", org, "err", err)
		return c.Next()
	}
	c.SetContext(context.WithValue(c.Context(), grants{}, got.Roles))
	return c.Next()
}

// callerOf is caller() reached from a typed op, which holds a context rather than
// a request. Same derivation, one place.
//
// IT READS THE REQUEST, and that is the point. A typed op is reached by six seams
// — the REST route, MCP, the call plane, the graph, the CLI and Here — and only
// the first passes through any middleware, so identity parked by a route cannot
// be read by the other five. The request itself is what every seam that has one
// carries, and the identity boundary has already authenticated whoever is
// calling by the time any of them reach an op.
//
// FAIL CLOSED where there is no request: a CLI LocalInvoke has none, so it gets
// the zero Caller and every op here refuses.
func callerOf(ctx context.Context) engine.Caller {
	c, ok := cloud.Request(ctx)
	if !ok {
		return engine.Caller{}
	}
	return caller(c)
}

// fail maps an engine error to the HTTP status its Code means. The engine
// decides WHAT a failure is; this decides how THIS transport says it. Every
// handler funnels through here, so no route can answer a different status for
// the same condition.
func fail(err error, notFound string) error {
	switch engine.Classify(err) {
	case engine.CodeForbidden:
		return zip.ErrForbidden(strings.TrimPrefix(err.Error(), "framework: "))
	case engine.CodeNotFound:
		if notFound == "" {
			notFound = "not found"
		}
		return zip.ErrNotFound(notFound)
	case engine.CodeConflict:
		return zip.Errorf(http.StatusConflict, "%s", err.Error())
	case engine.CodeInvalid:
		return zip.ErrBadRequest(err.Error())
	case engine.CodeRejected:
		return zip.Errorf(http.StatusUnprocessableEntity, "%s", err.Error())
	default:
		return zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
}

// decodeSeg trims a URL path segment. It does NOT decode, because the router
// already did: MEASURED, "a%25b" arrives as "a%b", "a%20b" as "a b" and
// "a%2Fb" as "a/b", for a bound field and for c.Param alike — fasthttp
// normalises the URI below the level of Fiber's UnescapePath knob, which zip
// leaves unset. So a segment naming a record with reserved characters — a space
// ("Sales Invoice", "System Manager") — is already the stored spelling here.
//
// A SECOND decode is not a no-op on the two spellings that matter: a name
// holding a literal percent would stop matching anything, and a double-encoded
// one would resolve to a different name. TrimSpace mirrors the engine's naming
// rules.
//
// It is a function of the SEGMENT, not of the request, because two readers need
// it: pathParam for the raw handlers and the typed ops for the value zip's
// bindURL wrote onto their In. One rule, two readers — never two rules.
func decodeSeg(raw string) string { return strings.TrimSpace(raw) }

// pathParam reads a URL path parameter, already decoded by the router.
func pathParam(c *zip.Ctx, name string) string { return decodeSeg(c.Param(name)) }

// addressed is the DocType a raw handler's URL names, read through the same one
// rule the typed ops use.
func addressed(c *zip.Ctx) (ID, error) { return address(c.Param("doctype")) }

// body binds a document request body through the engine's size guard, so every
// host enforces the same bound.
func body(c *zip.Ctx) (map[string]any, error) {
	m, err := engine.BindDocument(c.Body())
	if err != nil {
		return nil, fail(err, "")
	}
	return m, nil
}

// ---- the typed ops ----
//
// ops binds the mounted service so every op can be a METHOD VALUE: a
// TypedHandler is func(context.Context, *In) (*Out, error) — no parameter for
// the service — and a method value is also the only bound form cmd/zipdoc can
// lift prose from. It carries STATE and no logic: each op resolves its Caller
// and calls the one engine operation it names, exactly as the raw handler did.
type ops struct{ s *cloud.Service[state] }

// ---- DocType registry ----

// docTypeRef addresses one DocType by its address in the URL.
type docTypeRef struct {
	// Name is the DocType's ADDRESS — "module.name", e.g. "kb.page". A name
	// containing a space ("erp.Sales Invoice") arrives percent-encoded and is
	// decoded before it is matched against the stored one.
	Name string `json:"name"`
}

// id is the DocType this path names, or the refusal an unreadable address earns.
//
// THE ONE PLACE an address becomes an identity on this surface: every op asks
// here, so a malformed one is refused once, with one answer, instead of reaching
// the store as half a key.
func (r docTypeRef) id() (ID, error) { return address(r.Name) }

// address reads a path segment as a DocType address.
//
// NOT FOUND, not bad request: a segment that is not an address names a DocType
// that cannot exist, which is the same answer as one that merely does not, and
// two answers here would tell a stranger which of the two they had found.
func address(seg string) (ID, error) {
	id, err := ParseID(decodeSeg(seg))
	if err != nil {
		return ID{}, zip.ErrNotFound("doctype not found")
	}
	return id, nil
}

// docTypeList is a page of DocType definitions.
type docTypeList struct {
	// Data is every DocType defined in the caller's org.
	Data []DocType `json:"data"`
}

// createDocType defines a DocType in the caller's org: the metadata that gives a
// document surface its fields, its naming rule, whether it has a submit/cancel
// lifecycle, and which role may do what to it. Manager-only — on a fresh org the
// first caller to administer it is seeded as its System Manager, after which
// only a System Manager (or a platform admin) may define. Answers 201.
//
// Example: {"name": "Task", "module": "Projects", "autoname": "TASK-.#####", "fields": [{"fieldname": "subject", "fieldtype": "Data", "reqd": true}]}
func (o ops) createDocType(ctx context.Context, in *DocType) (*DocType, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	saved, err := eng.DefineDocType(ctx, callerOf(ctx), *in)
	if err != nil {
		return nil, fail(err, "")
	}
	return &saved, nil
}

// listDocTypes returns every DocType defined in the caller's org. Another
// tenant's definitions are never included: the org is part of the store key.
func (o ops) listDocTypes(ctx context.Context, _ *cloud.Unit) (*docTypeList, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	rows, err := eng.ListDocTypes(ctx, callerOf(ctx))
	if err != nil {
		return nil, fail(err, "")
	}
	return &docTypeList{Data: rows}, nil
}

// getDocType returns one DocType definition — its fields, naming rule,
// permissions and lifecycle flags. Scoped to the caller's org, so another
// tenant's DocType of the same name is simply not found.
//
// Example: {"name": "Projects.Task"}
func (o ops) getDocType(ctx context.Context, in *docTypeRef) (*DocType, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	id, err := in.id()
	if err != nil {
		return nil, err
	}
	dt, err := eng.DocTypeOf(ctx, callerOf(ctx), id)
	if err != nil {
		return nil, fail(err, "doctype not found")
	}
	return &dt, nil
}

// replaceDocType replaces a DocType definition wholesale (PUT semantics): the
// stored definition becomes the body. The name in the URL is authoritative over
// the body's, and documents already stored under the DocType are left intact.
// Manager-only.
//
// Example: {"name": "Projects.Task", "fields": [{"fieldname": "subject", "fieldtype": "Data"}]}
func (o ops) replaceDocType(ctx context.Context, in *DocType) (*DocType, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	id, err := address(in.Name)
	if err != nil {
		return nil, err
	}
	saved, err := eng.ReplaceDocType(ctx, callerOf(ctx), id, *in)
	if err != nil {
		return nil, fail(err, "doctype not found")
	}
	return &saved, nil
}

// deleteDocType removes a DocType and every document stored under it. The
// definition and its data go together — a document with no schema can be neither
// validated nor read back — so there is no undo. Manager-only. Answers 204.
//
// Example: {"name": "Projects.Task"}
func (o ops) deleteDocType(ctx context.Context, in *docTypeRef) (*cloud.Unit, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	id, err := in.id()
	if err != nil {
		return nil, err
	}
	if err := eng.DeleteDocType(ctx, callerOf(ctx), id); err != nil {
		return nil, fail(err, "doctype not found")
	}
	return nil, nil
}

// ---- Modules (app-lane fixtures) ----

// moduleRef addresses one app lane by the module name in the URL.
type moduleRef struct {
	// Module is the lane's registered name ("cms", "erp"), from the path.
	Module string `json:"module"`
}

// moduleList is a page of the app lanes this deployment carries.
type moduleList struct {
	// Data is every module compiled into this binary, with the DocTypes it installs
	// and whether the caller's org has turned it on.
	Data []module `json:"data"`
}

// module is one lane as this org sees it. Catalog and state come back together:
// read from two endpoints they can be read at two instants, and the console draws
// a switch for a module that is gone.
type module struct {
	engine.ModuleInfo
	// Enabled is whether this org has turned the module on. A module that is off
	// answers 404 on every DocType it owns (elective.go).
	Enabled bool `json:"enabled"`
}

// listModules returns every app lane compiled into this deployment and the
// DocTypes each one installs. It describes the BINARY, not the org: what a given
// org has actually installed is the per-module state below.
func (o ops) listModules(ctx context.Context, _ *cloud.Unit) (*moduleList, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	mods, err := eng.Modules(ctx, callerOf(ctx))
	if err != nil {
		return nil, fail(err, "")
	}
	out := make([]module, 0, len(mods))
	for _, m := range mods {
		// One question per module, through the op the refusal asks — a batch read
		// would be a second answer to disagree with. Unanswerable reports NOT
		// enabled, matching what the refusal will do.
		on, err := entitlement.EntitlementHolds(ctx, &client.ProductIn{Product: m.Module})
		out = append(out, module{ModuleInfo: m, Enabled: err == nil && on.On})
	}
	return &moduleList{Data: out}, nil
}

// getModule returns one app lane's install state for the caller's org: the
// DocTypes the lane declares, and which of them already exist in the org. That
// is the honest "set up" versus "installed" answer a console renders.
//
// Example: {"module": "cms"}
func (o ops) getModule(ctx context.Context, in *moduleRef) (*engine.ModuleState, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	st, err := eng.ModuleOf(ctx, callerOf(ctx), in.Module)
	if err != nil {
		return nil, fail(err, "unknown module: "+in.Module)
	}
	return &st, nil
}

// installModule creates an app lane's DocTypes in the caller's org. Idempotent:
// a DocType the org already has is reported as existing and never replaced. It
// only grows, by the fields the lane now declares and the stored definition
// lacks (reported as grown), so re-installing is how a lane's new fields reach an
// org that installed it earlier. Manager-only.
//
// Example: {"module": "cms"}
func (o ops) installModule(ctx context.Context, in *moduleRef) (*engine.Install, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	res, err := eng.InstallModule(ctx, callerOf(ctx), in.Module)
	if err != nil {
		return nil, fail(err, "unknown module: "+in.Module)
	}
	return &res, nil
}

// ---- Documents ----

// docView is a document as it goes over the wire: its own field data overlaid
// with the managed envelope keys (name, doctype, docstatus, createdAt,
// updatedAt), Password fields replaced by a fixed redaction marker. It is an
// OPEN object because the field set is metadata — the DocType defines it at run
// time — so there is no fixed list of properties to declare.
type docView map[string]any

// documentList is a page of one DocType's documents.
type documentList struct {
	// Data is the matching documents, newest-updated first unless order_by said
	// otherwise, each projected to the requested fields plus the envelope keys.
	Data []docView `json:"data"`
	// Next is the opaque keyset cursor for the next page; empty on the last.
	Next string `json:"next,omitempty"`
	// Total is the true count of matching documents for this org+doctype.
	Total int64 `json:"total"`
}

// docRef addresses one document: its DocType's address, then the document's own
// name in its own segment.
type docRef struct {
	// DocType is the document's DocType, by ADDRESS — "module.name", from the path.
	DocType string `json:"doctype"`
	// Name is the document's name — its key within the DocType — from the path.
	// A name containing a space arrives percent-encoded and is decoded before it
	// is matched against the stored one.
	Name string `json:"name"`
}

// id is the DocType this document belongs to.
func (r docRef) id() (ID, error) { return address(r.DocType) }

// listDocumentsIn lists one DocType's documents. Every filter rides in the URL.
type listDocumentsIn struct {
	// DocType is the DocType to list, by ADDRESS — "module.name", from the path.
	DocType string `json:"doctype"`
	// Filters is a JSON object of equality matches, e.g. {"priority":"High"}.
	// Every key must be a field the DocType declares (or the managed name /
	// docstatus); an undeclared one is refused rather than silently ignored.
	Filters string `json:"filters"`
	// Fields projects the response to a subset — a JSON array ["a","b"] or a
	// comma list "a,b". The envelope keys are always returned.
	Fields string `json:"fields"`
	// OrderBy is "<field> [asc|desc]". Empty means most-recently-updated first.
	OrderBy string `json:"order_by"`
	// Limit caps the rows returned. Anything that is not a positive integer
	// leaves the engine's default in place.
	Limit string `json:"limit"`
	// Cursor is an opaque keyset cursor from a previous page's `next`. Empty
	// means the first page.
	Cursor string `json:"cursor,omitempty"`
}

// id is the DocType being listed.
func (in listDocumentsIn) id() (ID, error) { return address(in.DocType) }

// listDocuments returns the caller org's documents of one DocType, filtered,
// ordered and projected by the query. The DocType is resolved FIRST — through
// the same permission gate the list itself uses — because the query is validated
// against its schema: a filter, sort or field name the DocType does not declare
// is refused rather than reaching the store.
//
// Example: {"doctype": "Projects.Task", "filters": "{\"priority\":\"High\"}", "order_by": "estimate asc", "limit": "20", "cursor": "..."}
func (o ops) listDocuments(ctx context.Context, in *listDocumentsIn) (*documentList, error) {
	cl := callerOf(ctx)
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	id, err := in.id()
	if err != nil {
		return nil, err
	}
	dt, err := eng.DocTypeOf(ctx, cl, id)
	if err != nil {
		return nil, fail(err, "doctype not found")
	}
	opts, fields, err := engine.ParseListQuery(&dt, engine.ListQuery{
		Filters: in.Filters,
		Fields:  in.Fields,
		OrderBy: in.OrderBy,
		Limit:   in.Limit,
		Cursor:  in.Cursor,
	})
	if err != nil {
		return nil, fail(err, "")
	}
	docs, err := eng.ListDocuments(ctx, cl, id, opts)
	if err != nil {
		return nil, fail(err, "doctype not found")
	}
	out := make([]docView, 0, len(docs))
	var last engine.After
	for _, d := range docs {
		out = append(out, d.Wire(fields))
		last = engine.After{UpdatedAt: d.UpdatedAt, Name: d.Name}
	}
	next := ""
	if len(out) == opts.Limit && (last.UpdatedAt != 0 || last.Name != "") {
		next = frameworkListCursor(opts.OrderField, opts.Desc, last)
	}
	total, err := eng.Store().CountDocuments(ctx, cl.Org, id)
	if err != nil {
		return nil, fail(err, "")
	}
	return &documentList{Data: out, Next: next, Total: int64(total)}, nil
}

func frameworkListCursor(order string, desc bool, after engine.After) string {
	if order == "" {
		order = "updated_at"
	}
	shape := struct {
		Order     string
		Desc      bool
		UpdatedAt int64
		Name      string
	}{Order: order, Desc: desc, UpdatedAt: after.UpdatedAt, Name: after.Name}
	b, _ := json.Marshal(shape)
	return base64.URLEncoding.WithPadding(base64.NoPadding).EncodeToString(b)
}

// getDocument returns one document by name, with Password fields redacted.
//
// Example: {"doctype": "Projects.Task", "name": "TASK-00001"}
func (o ops) getDocument(ctx context.Context, in *docRef) (*docView, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	id, err := in.id()
	if err != nil {
		return nil, err
	}
	doc, err := eng.GetDocument(ctx, callerOf(ctx), id, decodeSeg(in.Name))
	if err != nil {
		return nil, fail(err, "document not found")
	}
	v := docView(doc.Wire(nil))
	return &v, nil
}

// deleteDocument removes one document, after its on_trash hooks agree. A
// SUBMITTED document cannot be deleted — cancel it first. Answers 204.
//
// Example: {"doctype": "Projects.Task", "name": "TASK-00001"}
func (o ops) deleteDocument(ctx context.Context, in *docRef) (*cloud.Unit, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	id, err := in.id()
	if err != nil {
		return nil, err
	}
	err = eng.DeleteDocument(ctx, callerOf(ctx), id, decodeSeg(in.Name))
	if err != nil {
		return nil, fail(err, "document not found")
	}
	return nil, nil
}

// submitDocument moves a draft to submitted (docstatus 0 → 1) after its
// on_submit hooks agree. A submitted document is IMMUTABLE: further writes and
// deletes are refused until it is cancelled. Only a submittable DocType has this
// lifecycle; any other docstatus is an illegal transition.
//
// Example: {"doctype": "Projects.Task", "name": "TASK-00001"}
func (o ops) submitDocument(ctx context.Context, in *docRef) (*docView, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	id, err := in.id()
	if err != nil {
		return nil, err
	}
	doc, err := eng.Submit(ctx, callerOf(ctx), id, decodeSeg(in.Name))
	if err != nil {
		return nil, fail(err, "document not found")
	}
	v := docView(doc.Wire(nil))
	return &v, nil
}

// cancelDocument moves a submitted document to cancelled (docstatus 1 → 2) after
// its on_cancel hooks agree. Cancelling is terminal — a cancelled document
// cannot be re-submitted — but it CAN then be deleted.
//
// Example: {"doctype": "Projects.Task", "name": "TASK-00001"}
func (o ops) cancelDocument(ctx context.Context, in *docRef) (*docView, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	id, err := in.id()
	if err != nil {
		return nil, err
	}
	doc, err := eng.Cancel(ctx, callerOf(ctx), id, decodeSeg(in.Name))
	if err != nil {
		return nil, fail(err, "document not found")
	}
	v := docView(doc.Wire(nil))
	return &v, nil
}

// summaryView is how much of the DocType surface one org uses. It restates
// engine.Summary rather than exporting it because a SCHEMA NAME is fleet-global:
// "Summary" is already apps/marketing's, and one name with two shapes binds
// whichever an SDK generator read last (openapi/compose_test.go refuses it).
type summaryView struct {
	// DocTypes is how many DocTypes the org has defined.
	DocTypes int `json:"doctypes"`
	// Documents is how many documents exist across them.
	Documents int `json:"documents"`
}

// summary reports how much of the DocType surface the caller's org uses: how
// many DocTypes it has defined, and how many documents exist across them.
func (o ops) summary(ctx context.Context, _ *cloud.Unit) (*summaryView, error) {
	eng, err := engineFor(o.s, ctx)
	if err != nil {
		return nil, fail(err, "")
	}
	sum, err := eng.Summary(ctx, callerOf(ctx))
	if err != nil {
		return nil, fail(err, "")
	}
	return &summaryView{DocTypes: sum.DocTypes, Documents: sum.Documents}, nil
}

// ---- the two raw document writes ----
//
// Their body is the document's own field data, whose shape is METADATA rather
// than a Go type — see the note in Mount for why they are not ops.

func createDocument(s *cloud.Service[state], c *zip.Ctx) error {
	in, err := body(c)
	if err != nil {
		return err
	}
	eng, err := engineOfService(s, caller(c).Org)
	if err != nil {
		return fail(err, "")
	}
	id, err := addressed(c)
	if err != nil {
		return err
	}
	doc, err := eng.CreateDocument(c.Context(), caller(c), id, in)
	if err != nil {
		return fail(err, "doctype not found")
	}
	return c.JSON(http.StatusCreated, doc.Wire(nil))
}

func updateDocument(s *cloud.Service[state], c *zip.Ctx) error {
	in, err := body(c)
	if err != nil {
		return err
	}
	eng, err := engineOfService(s, caller(c).Org)
	if err != nil {
		return fail(err, "")
	}
	id, err := addressed(c)
	if err != nil {
		return err
	}
	doc, err := eng.UpdateDocument(c.Context(), caller(c), id, pathParam(c, "name"), in)
	if err != nil {
		return fail(err, "document not found")
	}
	return c.JSON(http.StatusOK, doc.Wire(nil))
}

// ---- in-process API for first-party producers ----
//
// The app lanes (knowledge's connector sync, content's generator, help's ticket
// intake) create documents off-request, inside the trust boundary. They call
// these with an org they have ALREADY resolved via principal.Org and vouch, as
// first-party Go, that the write belongs to that tenant. Every store operation
// is still physically scoped by that org.
//
// They are thin forwards to the mounted engine so a lane needs no engine handle
// and no second import. The pipeline is the engine's, so an off-request create
// runs the SAME validation and lifecycle hooks an HTTP create does.

func engineOf(org string) (*engine.Engine, error) {
	if mounted == nil || mounted.State.engines == nil {
		return nil, fmt.Errorf("framework: not mounted")
	}
	return engineOfService(mounted, org)
}

// engineFor is the ONE way an op reaches a database: it names it through the
// caller's validated org, so "which file does this request touch" has one answer
// from one input.
func engineFor(s *cloud.Service[state], ctx context.Context) (*engine.Engine, error) {
	return engineOfService(s, callerOf(ctx).Org)
}

func engineOfService(s *cloud.Service[state], org string) (*engine.Engine, error) {
	// The caller check comes FIRST, because naming a database is now the first
	// thing an op does and an unvalidated caller has no database to name. The
	// engine asks this same question with this same sentence; asking it here keeps
	// the answer a 403 rather than the namespace package's 500.
	if org == "" {
		return nil, fmt.Errorf("%w: valid principal required", engine.ErrForbidden)
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, err
	}
	return s.State.engines.For(ns)
}

// Ingest creates a document from already-trusted field data, running the full
// validate + lifecycle-hook pipeline.
func Ingest(ctx context.Context, org string, id ID, data map[string]any, requestedName string) (Ingested, error) {
	if mounted == nil {
		return remoteIngest(ctx, org, id, data, requestedName)
	}
	e, err := engineOf(org)
	if err != nil {
		return Ingested{}, err
	}
	return e.Ingest(ctx, org, id, data, requestedName)
}

// UpdateData replaces an existing draft document's data, running before_save +
// after_save — the in-process twin of the HTTP PUT.
func UpdateData(ctx context.Context, org string, id ID, name string, data map[string]any) error {
	if mounted == nil {
		return remoteUpdate(ctx, org, id, name, data)
	}
	e, err := engineOf(org)
	if err != nil {
		return err
	}
	return e.UpdateData(ctx, org, id, name, data)
}

// Delete removes a document after running the on_trash gate hooks.
func Delete(ctx context.Context, org string, id ID, name string) error {
	if mounted == nil {
		return remoteDelete(ctx, org, id, name)
	}
	e, err := engineOf(org)
	if err != nil {
		return err
	}
	return e.Delete(ctx, org, id, name)
}

// Get returns one document by name in (org, id).
func Get(ctx context.Context, org string, id ID, name string) (Document, error) {
	if mounted == nil {
		return remoteGet(ctx, org, id, name)
	}
	e, err := engineOf(org)
	if err != nil {
		return Document{}, err
	}
	return e.Get(ctx, org, id, name)
}

// Search is the in-process, org-scoped document list.
func Search(ctx context.Context, org string, id ID, filters map[string]string, limit int) ([]Document, error) {
	if mounted == nil {
		return remoteSearch(ctx, org, id, filters, limit)
	}
	e, err := engineOf(org)
	if err != nil {
		return nil, err
	}
	return e.Search(ctx, org, id, filters, limit)
}

// Among is Search's question asked of a SET: each named field must hold one of
// the values named for it, and the window is cut from what matches. It is what a
// tenant's own estate asks — the rows at these sites, in these states. Equality
// asks one value at a time, so a set asked that way is a window per value merged
// after the fact, which is not the caller's window and not one query.
func Among(ctx context.Context, org string, id ID, among map[string][]string, limit int) ([]Document, error) {
	if mounted == nil {
		return remoteAmong(ctx, org, id, among, limit)
	}
	e, err := engineOf(org)
	if err != nil {
		return nil, err
	}
	return e.Among(ctx, org, id, among, limit)
}

// Names is the list asked for identity alone: WHICH documents match, by name,
// without their field data. A caller that needs the set a filter picks out — the
// sites under contract to one customer — otherwise pays the JSON of every
// document to learn a name the row already carries.
func Names(ctx context.Context, org string, id ID, filters map[string]string, limit int) ([]string, error) {
	if mounted == nil {
		return remoteNames(ctx, org, id, filters, limit)
	}
	e, err := engineOf(org)
	if err != nil {
		return nil, err
	}
	return e.Names(ctx, org, id, filters, limit)
}

// FindByField returns the name of the first document whose `field` equals
// `value`, or "" if none.
func FindByField(ctx context.Context, org string, id ID, field, value string) (string, error) {
	if mounted == nil {
		return remoteFind(ctx, org, id, field, value)
	}
	e, err := engineOf(org)
	if err != nil {
		return "", err
	}
	return e.FindByField(ctx, org, id, field, value)
}

// Installed reports whether the DocType `id` exists in `org`.
//
// Neither this nor ModuleInstalled opens a store to answer. An always-on fixture
// is compiled into the binary and resolves for every org with no install at all,
// so it answers before any store is named; anything else exists only where the
// org already has one. engineOf CREATES the file when there is none, and asking
// a question about an org must not be how that org comes to have a store — a
// route whose org an unauthenticated caller supplies (the public face of a
// tenant, addressed as /tenant/{org}) would otherwise leave a database behind
// per name invented, and answer the difference between a name that has one and a
// name that does not.
func Installed(ctx context.Context, org string, id ID) bool {
	if mounted == nil {
		return remoteInstalled(ctx, org, id)
	}
	if _, on := doctype.AlwaysOn(id); on {
		return true
	}
	if !holds(org) {
		return false
	}
	e, err := engineOf(org)
	if err != nil {
		return false
	}
	return e.Installed(ctx, org, id)
}

// ModuleInstalled reports whether a module's content model resolves for `org`,
// on the same terms as Installed.
func ModuleInstalled(ctx context.Context, org, module string) bool {
	if mounted == nil {
		return remoteModule(ctx, org, module)
	}
	if slices.Contains(doctype.AlwaysOnModules(), module) {
		return true
	}
	if !holds(org) {
		return false
	}
	e, err := engineOf(org)
	if err != nil {
		return false
	}
	return e.ModuleInstalled(ctx, org, module)
}

// holds reports whether this deployment already has the org's DocType store,
// without opening one.
func holds(org string) bool {
	if mounted == nil || mounted.State.engines == nil {
		return false
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return false
	}
	return mounted.State.engines.Has(ns)
}

// AcquireLease takes an exclusive, TTL-bounded lease on (org, key) — the
// cross-process interlock a non-idempotent side effect (the content lane's
// channel fan-out, an activation's own reference) serializes on.
func AcquireLease(ctx context.Context, org, key string, ttl, wait time.Duration) (Lease, bool, error) {
	if mounted == nil {
		return remoteLease(ctx, org, key, ttl, wait)
	}
	e, err := engineOf(org)
	if err != nil {
		return nil, false, err
	}
	lease, held, err := e.AcquireLease(ctx, org, key, ttl, wait)
	if err != nil || !held {
		return nil, false, err
	}
	return lease, true, nil
}
