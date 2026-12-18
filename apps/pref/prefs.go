package pref

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// maxDoc bounds a stored preference document. Preferences are a handful of small
// scalars; the bound exists so a client cannot turn a personal, unaudited row
// into general-purpose storage.
const maxDoc = 16 * 1024

// maxKeys bounds how many distinct preference keys one user may hold, for the
// same reason.
const maxKeys = 128

type service struct {
	storeMu sync.Mutex
	store   *Store
	dataDir string
	log     luxlog.Logger
}

func (s *service) getStore() (*Store, error) {
	s.storeMu.Lock()
	defer s.storeMu.Unlock()
	if s.store != nil {
		return s.store, nil
	}
	if s.dataDir == "" {
		return nil, errors.New("pref: store not configured")
	}
	st, err := openStore(s.dataDir)
	if err != nil {
		return nil, err
	}
	s.store = st
	return st, nil
}

var mounted *service

// prefsView is the wire shape. Doc is passed through verbatim as raw JSON — the
// server does not interpret a preference's meaning, only its shape, so a surface
// can add a key without a server change.
type prefsView struct {
	// Prefs is the caller's preference document: an opaque JSON object whose keys
	// the surfaces own, returned verbatim. `{}` when nothing has been saved.
	Prefs json.RawMessage `json:"prefs"`
	// UpdatedAt is when the document was last written, unix seconds. Absent when
	// nothing has been saved.
	UpdatedAt int64 `json:"updatedAt,omitempty"`
}

// Mount registers the prefs surface on app per HIP-0106.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("pref: nil app")
	}
	log := luxlog.Default().New("subsystem", "pref")
	dataDir := cloud.DataDir()
	if dataDir == "" {
		return fmt.Errorf("pref.Use:  empty DataDir")
	}
	s := &service{dataDir: dataDir, log: log}
	mounted = s

	routes(app, s)
	expose(s)

	log.Info("prefs surface mounted", "prefix", "/v1/pref", "brand", cloud.Brand())
	return nil
}

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches the published document
// and the MCP tool list — Go drops comments at compile time.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// The prose for the one operation here that cannot be a typed op. GetPrefs is a
// typed op and zipdoc lifts its doc comment; PATCH stays an untyped handler (see
// routes for why), so there is no comment for anything to lift and the published
// document would carry an operationId and nothing else — an SDK method and a CLI
// command that cannot explain themselves. Declared through the same registry
// Register uses, so it renders only while the router actually serves the route.
func init() {
	spec.Describe("/v1/pref", http.MethodPatch,
		"Save the preference keys your surface owns, leaving every other key alone",
		"Merges a JSON object key-wise into the signed-in caller's OWN preference "+
			"document and answers with the whole document after the merge, so a surface "+
			"saves `theme` without having to send back the `density` another surface owns. "+
			"The merge is SHALLOW and the key space is open: an unnamed key is left "+
			"untouched, a named key is replaced whole, and a key sent with a `null` value "+
			"is DELETED. The subject is the `<owner>/<name>` identity built from the "+
			"validated credential and is the mandatory predicate on the write, so there is "+
			"no path to another user's preferences — not for an org admin, not for a "+
			"platform SuperAdmin. Fails closed: no validated principal is 403; an empty "+
			"body or a literal `null` is 400; and a patch or a resulting document over "+
			"16 KiB or 128 keys is 413.")
}

// routes is the ONE place the surface is wired, so a test drives the same router
// the binary serves rather than a reconstruction of it.
func routes(app cloud.Router, s *service) {
	// A typed op receives only a context, so the request facts its signature drops
	// reach it from that context. Whoever composes the app parks them there, at the
	// root, ahead of every leaf; this surface installs no middleware of its own. One
	// that it installed for itself could only hang on a /v1/pref node, and both
	// leaves below register through the root, so that node would carry middleware
	// over an empty subtree and zip refuses to compose it.

	g := app.Group("/v1/pref")
	g.Get("", prefsOps{s: s}.getPrefs)

	// PATCH stays an UNTYPED handler, and it is the one route here that cannot be
	// typed without moving the wire. Three facts of its contract are unreachable
	// from a typed op, each of them live:
	//
	//   - the 16 KiB REQUEST-BYTE cap (maxDoc, enforced in decodePatch) answers 413.
	//     zip decodes the body before the handler and cloud's global BodyLimit is far
	//     larger, so a 17 KiB patch that answers 413 today would answer 200.
	//   - an EMPTY body answers 400 and a literal `null` body answers 400
	//     (decodePatch). zip's op.invoke SKIPS the decode for an empty body, and
	//     `null` decodes into a nil map without error, so both would become a
	//     successful no-op merge.
	//   - the patch's key space is OPEN — any key, and a null VALUE deletes its key
	//     (mergeDoc). The only In that carries that is map[string]any, whose
	//     typeName is "" so zip's hasRequestBody publishes NO request body at all:
	//     the document would describe a PATCH that takes nothing.
	//
	// Typing it needs a zip that can declare a byte-capped, body-REQUIRED op over an
	// open object. Until then this route is the escape hatch, deliberately.
	g.Raw(http.MethodPatch, "", s.patchPrefs)
}

// prefsOps is the receiver the prefs ops hang off. A method value is the only bound
// form cmd/zipdoc can lift prose from, so ops are methods and not closures.
type prefsOps struct{ s *service }

// Shutdown releases the prefs store. Idempotent.
func Shutdown(_ context.Context) error {
	if mounted == nil {
		return nil
	}
	mounted.storeMu.Lock()
	st := mounted.store
	mounted.store = nil
	mounted.storeMu.Unlock()
	var err error
	if st != nil {
		err = st.Close()
	}
	mounted = nil
	return err
}

// subject resolves the preference OWNER — the isolation KEY — for a VALIDATED
// principal only. Fails closed for an unvalidated request: with no verified
// identity there is no "own" document to read, so there is nothing to serve.
//
// The key is the CANONICAL `<owner>/<name>` identity, the same form IAM parses
// and clients/account's resolveCaller builds — never the bare X-User-Id. The
// bare name is NOT unique across orgs: `hanzo/z` and `admin/z` are two different
// people, and keying on `z` alone would hand one of them the other's document.
// A user with no org yet (first-run, pre-onboarding) keys on the bare name, which
// is correct for exactly as long as they have no org to be qualified by.
//
// Both halves are bounded before use, so an oversized forged header can never
// become a giant primary key.
func (s *service) subject(c *zip.Ctx) (string, bool) {
	if !principal.Validated(c) {
		return "", false
	}
	return key(c.Org(), c.User())
}

// key is the preference OWNER built from an org and a person: `<owner>/<name>`,
// or the bare name for a person with no org. It is the one statement of the key,
// read by the HTTP surface and by the plane op alike, so a run reads the document
// its person saved and no other.
func key(org, user string) (string, bool) {
	name := strings.TrimSpace(user)
	if name == "" || len(name) > principal.MaxOrgLen {
		return "", false
	}
	owner := strings.TrimSpace(org)
	if owner == "" || len(owner) > principal.MaxOrgLen {
		return name, true
	}
	return owner + "/" + name, true
}

// subjectFrom resolves the preference OWNER for a typed op. It IS subject — the
// same two validated claims, read through the request cloud.Bridge parked, because
// the key is `<owner>/<name>` and principal.OrgFrom carries only the owner half.
// Fails closed off the HTTP path, where there is no principal and so no "own"
// document to serve.
func (s *service) subjectFrom(ctx context.Context) (string, bool) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return "", false
	}
	return s.subject(c)
}

// GetPrefs returns the signed-in caller's OWN preference document — the theme,
// density and pinned nav that follow them across every Hanzo surface. There is no
// path to another user's preferences: not for an org admin, not for a platform
// SuperAdmin, because the subject is built from the validated credential and is the
// mandatory predicate on the read. A caller who has never saved anything gets an
// empty document at 200, never a 404, so the user menu always renders.
func (o prefsOps) getPrefs(ctx context.Context, _ *cloud.Unit) (*prefsView, error) {
	s := o.s
	subject, ok := s.subjectFrom(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	st, err := s.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get prefs: %v", err)
	}
	p, err := st.Get(ctx, subject)
	if err == errNotFound {
		// Never written any — an honest empty document. NOT a 404: "I have no
		// preferences yet" is a successful answer, and the menu must render.
		return &prefsView{Prefs: json.RawMessage(`{}`)}, nil
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get prefs: %v", err)
	}
	return &prefsView{Prefs: json.RawMessage(p.Doc), UpdatedAt: p.UpdatedAt}, nil
}

func (s *service) patchPrefs(c *zip.Ctx) error {
	subject, ok := s.subject(c)
	if !ok {
		return principal.Refused(c)
	}
	patch, err := decodePatch(c.Body(), maxDoc, maxKeys)
	if err != nil {
		return err
	}
	st, err := s.getStore()
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "save prefs: %v", err)
	}
	p, err := st.Merge(c.Context(), subject, patch, time.Now().Unix())
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "save prefs: %v", err)
	}
	return c.JSON(http.StatusOK, prefsView{Prefs: json.RawMessage(p.Doc), UpdatedAt: p.UpdatedAt})
}
