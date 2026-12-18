package prompt

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/text"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// nameRE constrains a prompt name to a safe identifier. The name is the
// org-unique handle AND the URL path segment (/v1/prompt/:name), so this is
// the injection/traversal guard at the boundary.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// reserved names would collide with static sub-routes under /v1/prompt.
var reserved = map[string]bool{"metrics": true, "new": true, "catalog": true}

const (
	// maxContent caps a single prompt version's body (Red MED-1). Templates are
	// small; this bounds both storage and the detail-response size.
	maxContent = 64 * 1024
	// versionHistoryLimit bounds how many historical versions a detail response
	// returns (metadata only) so an unbounded append can't amplify one response.
	versionHistoryLimit = 100
)

// state is prompts's own data; shared deps live in the embedded cloud.Base.
type state struct {
	storeMu sync.Mutex
	store   *Store
	dataDir string
}

func (st *state) getStore() (*Store, error) {
	st.storeMu.Lock()
	defer st.storeMu.Unlock()
	if st.store != nil {
		return st.store, nil
	}
	if st.dataDir == "" {
		return nil, errors.New("prompt: store not configured")
	}
	opened, err := openStore(st.dataDir)
	if err != nil {
		return nil, err
	}
	st.store = opened
	return opened, nil
}

// mounted is the active service so Shutdown can release the store.
var mounted *cloud.Service[state]

// ---- HTTP response shapes (the published contract console consumes) ----

// promptMeta is the list-row shape (console PromptMeta): name + version
// numbers + taxonomy + last-updated.
type promptMeta struct {
	// Name is the prompt's org-unique handle and the URL segment it is fetched by:
	// GET /v1/prompt/<name>.
	Name string `json:"name"`
	// Type labels the template's kind, "text" unless the creator said otherwise. It
	// is the CURRENT version's type; earlier versions may carry a different one.
	Type string `json:"type"`
	// Versions lists every version NUMBER this prompt has, newest first, capped at
	// the last 100. The highest is the current one. (On a metrics row the same key
	// is a count, not a list.)
	Versions []int `json:"versions"`
	// Labels is the creator's free-form taxonomy, stored as given after trimming and
	// de-duplication. Always present, `[]` when none — never null.
	Labels []string `json:"labels"`
	// Tags is the second free-form taxonomy under the same rules as Labels. Nothing
	// in this service interprets either; they are yours to organize by.
	Tags []string `json:"tags"`
	// LastUpdatedAt is when the newest version was appended, RFC 3339 UTC. Empty
	// only if the record carries no timestamp at all.
	LastUpdatedAt string `json:"lastUpdatedAt"`
}

// promptDetail is the single-prompt shape: current content + full history.
type promptDetail struct {
	// Name is the prompt's org-unique handle and the URL segment it is addressed by.
	Name string `json:"name"`
	// Type labels the current version's kind; "text" unless the creator said
	// otherwise.
	Type string `json:"type"`
	// Prompt is the CURRENT version's template body — the only content this service
	// returns. Earlier versions are listed in versionHistory by number and date, and
	// their bodies are not served in bulk.
	Prompt string `json:"prompt"`
	// Version is the current version number, starting at 1 and incremented by one on
	// every create against an existing name.
	Version int `json:"version"`
	// Labels is the current version's free-form taxonomy. `[]` when none, never
	// null.
	Labels []string `json:"labels"`
	// Tags is the second free-form taxonomy, same rules as Labels.
	Tags []string `json:"tags"`
	// Versions is the history METADATA, newest first, capped at the last 100 — no
	// bodies, so a long history cannot inflate this response. It always includes the
	// current version as its first entry.
	Versions []versionView `json:"versionHistory"`
	// CreatedAt is when version 1 was written, RFC 3339 UTC. Appending a version
	// does not move it.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is when the current version was appended, RFC 3339 UTC. Equal to
	// createdAt for a prompt that has only ever had one version.
	UpdatedAt string `json:"lastUpdatedAt"`
}

// versionView is history METADATA only — no per-version content (Red MED-1), so
// the detail response stays small regardless of the append history.
type versionView struct {
	// Version is this revision's number, 1 for the first. Numbers are dense and
	// never reused: deleting the prompt drops the whole history with it.
	Version int `json:"version"`
	// Type is the kind this revision was written with, which may differ from the
	// current one.
	Type string `json:"type"`
	// CreatedAt is when this revision was appended, RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
}

func versionNums(vs []Version) []int {
	out := make([]int, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.Version)
	}
	return out
}

func toMeta(p Prompt, versions []int) promptMeta {
	return promptMeta{
		Name: p.Name, Type: p.Type, Versions: versions,
		Labels: nonNil(p.Labels), Tags: nonNil(p.Tags), LastUpdatedAt: text.Unix(p.UpdatedAt),
	}
}

func toDetail(p Prompt, vs []Version) promptDetail {
	hist := make([]versionView, 0, len(vs))
	for _, v := range vs {
		hist = append(hist, versionView{Version: v.Version, Type: v.Type, CreatedAt: text.Unix(v.CreatedAt)})
	}
	return promptDetail{
		Name: p.Name, Type: p.Type, Prompt: p.Content, Version: p.Version,
		Labels: nonNil(p.Labels), Tags: nonNil(p.Tags), Versions: hist,
		CreatedAt: text.Unix(p.CreatedAt), UpdatedAt: text.Unix(p.UpdatedAt),
	}
}

func nonNil(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

// Mount wires the prompts surface onto app per HIP-0106. Complex flavour: it
// holds a package-global (mounted) so Shutdown can release the store, so it
// constructs the Service value directly rather than via cloud.Use.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("prompt: nil app")
	}
	dataDir := cloud.DataDir()
	if dataDir == "" {
		return fmt.Errorf("prompt.Use:  empty DataDir")
	}
	s := &cloud.Service[state]{Base: cloud.NewBase(deps, "prompt"), State: state{dataDir: dataDir}}
	mounted = s
	routes(app, s)
	s.Log.Info("prompts mounted", "brand", s.Brand)
	return nil
}

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches the published document,
// the MCP tool list and the generated SDK — Go drops comments at compile time.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// routes registers the prompts surface. Static sub-routes are registered before
// the :name param route so a real prompt can never shadow /metrics (and
// "metrics"/"new" are reserved names).
//
// A typed op receives a context.Context and its decoded In and nothing else, so
// the validated org crosses on the context. cloud.Bridge parks it there, and the
// COMPOSER installs it, not this subsystem: the fused host once at its root
// (serve.go), and a plugin program's constructor likewise. An install here would
// hang middleware on prefixes with no routes beneath them, a program zip refuses
// to compose.
//
// The collection routes are the group's own address: an empty leaf declares
// /v1/prompt, not /v1/prompt/.
func routes(app cloud.Router, s *cloud.Service[state]) {
	o := promptOps{s: s}
	g := app.Group("/v1/prompt")
	g.Get("", o.list)
	g.Post("", o.create, zip.WithStatus(http.StatusCreated))
	g.Get("/metrics", o.metrics)
	g.Get("/catalog", o.catalog)
	g.Get("/:name", o.get)
	g.Delete("/:name", o.del)
}

// promptOps binds the service to prompts's typed ops. A TypedHandler is
// func(context.Context, *In) (*Out, error) — no parameter for the service — so it
// arrives as a RECEIVER and every op is a method value, which is also the only bound
// form cmd/zipdoc can lift prose from.
type promptOps struct{ s *cloud.Service[state] }

// promptRef addresses one prompt by name. The name is the path segment: the URL is
// the addressing authority, so it binds from there whatever else arrives.
type promptRef struct {
	// Name is the prompt to act on, from the path.
	Name string `json:"name"`
}

// promptList is the org's current prompts.
type promptList struct {
	// Data is one row per prompt the org owns, each with its version numbers and
	// taxonomy — never the template bodies.
	Data []promptMeta `json:"data"`
}

// metricList is the org's per-prompt statistics.
type metricList struct {
	// Data is one row per prompt the org owns.
	Data []metricRow `json:"data"`
}

// catalogList is the read-only starter library.
type catalogList struct {
	// Data is every starter prompt, each importable as-is with POST /v1/prompt.
	Data []CatalogEntry `json:"data"`
}

// ---- handlers ----

// promptReq creates a prompt, or appends a version to one that already exists.
//
// Named for the RECORD, not for the verb: a schema name is GLOBAL in the composed fleet
// document, so "createReq" is a name several subsystems would each mean something
// different by — and openapi.Compose refuses that outright rather than let one generated
// SDK bind whichever shape it read last. apps/git already publishes one.
type promptReq struct {
	// Name is the org-unique handle AND the URL segment the prompt is addressed by:
	// 1-64 characters matching ^[A-Za-z0-9][A-Za-z0-9._-]*$. "metrics", "new" and
	// "catalog" are reserved. A name that already exists appends a new version.
	Name string `json:"name"`
	// Type labels the template's kind; defaults to "text".
	Type string `json:"type"`
	// Prompt is the template body, capped at 64 KiB. It holds template text only —
	// never a secret.
	Prompt string `json:"prompt"`
	// Labels is free-form taxonomy, each up to 64 characters, capped at 32 entries.
	Labels []string `json:"labels"`
	// Tags is free-form taxonomy under the same bounds as Labels.
	Tags []string `json:"tags"`
}

// Create records a prompt for the caller's org and answers 201 with it. A name the
// org already uses is NOT an error and NOT an overwrite: it appends a new version,
// so the library keeps real, inspectable history and the response carries the whole
// version list. The name is also the URL segment the prompt is fetched by, which is
// why its shape is constrained and a handful of names are reserved.
//
// Example: {"name": "greeting", "prompt": "You are a helpful assistant.", "tags": ["support"]}
func (o promptOps) create(ctx context.Context, in *promptReq) (*promptDetail, error) {
	s := o.s
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	body := *in
	name := strings.TrimSpace(body.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	if reserved[strings.ToLower(name)] {
		return nil, zip.ErrBadRequest("name is reserved")
	}
	if !nameRE.MatchString(name) {
		return nil, zip.ErrBadRequest("name must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
	}
	typ := strings.TrimSpace(body.Type)
	if typ == "" {
		typ = "text"
	}
	// Cap content (Red MED-1): unbounded prompt bodies amplify the shared DB and
	// blow up the detail response. A prompt is a template, not a blob.
	if len(body.Prompt) > maxContent {
		return nil, zip.ErrBadRequest("prompt content too large (max 64KiB)")
	}
	id := mint.ID("prompt")
	now := time.Now().Unix()
	p := Prompt{
		ID: id, Org: org, Name: name, Type: typ, Content: body.Prompt,
		Labels: cleanList(body.Labels), Tags: cleanList(body.Tags), UpdatedAt: now,
	}
	st, err := s.State.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "store: %v", err)
	}
	saved, err := st.Upsert(ctx, p)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "persist: %v", err)
	}
	vs, err := st.Versions(ctx, org, name)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "versions: %v", err)
	}
	d := toDetail(saved, vs)
	return &d, nil
}

// List returns the caller org's prompt library as one row per prompt: its name,
// type, every version number it has, its taxonomy and when it last changed. The
// template bodies are deliberately absent — fetch one prompt to read its text.
func (o promptOps) list(ctx context.Context, _ *cloud.Unit) (*promptList, error) {
	s := o.s
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.State.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "store: %v", err)
	}
	rows, err := st.List(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list: %v", err)
	}
	out := make([]promptMeta, 0, len(rows))
	for _, p := range rows {
		vs, err := st.Versions(ctx, org, p.Name)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "versions: %v", err)
		}
		out = append(out, toMeta(p, versionNums(vs)))
	}
	return &promptList{Data: out}, nil
}

// Get returns one of the caller org's prompts: its CURRENT template text plus the
// metadata of every version it has had. The history carries version numbers, types
// and timestamps only — not each version's body — so a long history cannot inflate
// this response. A name the caller's org does not own is 404, whoever owns it.
//
// Example: {"name": "greeting"}
func (o promptOps) get(ctx context.Context, in *promptRef) (*promptDetail, error) {
	s := o.s
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.State.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "store: %v", err)
	}
	name := strings.TrimSpace(in.Name)
	p, err := st.Get(ctx, org, name)
	if err == errNotFound {
		return nil, zip.ErrNotFound("prompt not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get: %v", err)
	}
	vs, err := st.Versions(ctx, org, name)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "versions: %v", err)
	}
	d := toDetail(p, vs)
	return &d, nil
}

// Delete removes one of the caller org's prompts and every version of it, answering
// 204. It is scoped to the caller's org, so a name another tenant owns is the same
// 404 an unknown name gives. There is no undo: the version history goes with it.
//
// Example: {"name": "greeting"}
func (o promptOps) del(ctx context.Context, in *promptRef) (*cloud.Unit, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.s.State.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "store: %v", err)
	}
	deleted, err := st.Delete(ctx, org, strings.TrimSpace(in.Name))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "delete: %v", err)
	}
	if !deleted {
		return nil, zip.ErrNotFound("prompt not found")
	}
	return nil, nil
}

// metricRow is a real per-prompt statistic (never fabricated): the number of
// versions, taxonomy, and timestamps for the org's prompts.
type metricRow struct {
	// Name is the prompt this row is about — its org-unique handle.
	Name string `json:"name"`
	// Type is the current version's kind.
	Type string `json:"type"`
	// Versions is how many revisions the prompt has, COUNTED in the store and
	// uncapped — so it can exceed the 100 entries a list row or a detail response
	// carries. Note the type: here `versions` is a number, while on a list row it is
	// the list of version numbers.
	Versions int `json:"versions"`
	// CurrentVer is the version number served as current. It always equals
	// `versions`: numbering is dense from 1, and deleting a prompt takes its whole
	// history with it rather than leaving a gap.
	CurrentVer int `json:"currentVersion"`
	// CreatedAt is when version 1 was written, RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
	// LastUpdatedAt is when the newest version was appended, RFC 3339 UTC — the age
	// of the template you would get today.
	LastUpdatedAt string `json:"lastUpdatedAt"`
}

// Metrics returns real per-prompt statistics for the caller's org: how many versions
// each prompt has, which one is current, and when it was created and last changed.
// Every number is counted from the store — nothing here is estimated or fabricated.
func (o promptOps) metrics(ctx context.Context, _ *cloud.Unit) (*metricList, error) {
	s := o.s
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.State.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "store: %v", err)
	}
	rows, err := st.List(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "metrics: %v", err)
	}
	out := make([]metricRow, 0, len(rows))
	for _, p := range rows {
		n, err := st.CountVersions(ctx, org, p.Name)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "versions: %v", err)
		}
		out = append(out, metricRow{
			Name: p.Name, Type: p.Type, Versions: n, CurrentVer: p.Version,
			CreatedAt: text.Unix(p.CreatedAt), LastUpdatedAt: text.Unix(p.UpdatedAt),
		})
	}
	return &metricList{Data: out}, nil
}

// ---- helpers ----

// cleanList trims, drops empties, caps each element, and de-dups a taxonomy
// slice so labels/tags stay tidy identifiers.
func cleanList(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		x = strings.TrimSpace(x)
		if x == "" || len(x) > 64 || seen[x] {
			continue
		}
		seen[x] = true
		out = append(out, x)
		if len(out) >= 32 {
			break
		}
	}
	return out
}

// Shutdown closes the prompts store. Idempotent.
func Shutdown() error {
	if mounted == nil {
		return nil
	}
	mounted.State.storeMu.Lock()
	st := mounted.State.store
	mounted.State.store = nil
	mounted.State.storeMu.Unlock()
	mounted = nil
	if st == nil {
		return nil
	}
	return st.Close()
}
