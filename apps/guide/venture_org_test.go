package guide

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// ventureStoreAt opens the store studio's venture slug keeps, as ventureStore
// lays it out.
func ventureStoreAt(t *testing.T, studio, slug string) *Store {
	t.Helper()
	st, err := mounted.State.stores.For(principal.MustOrgNamespace(studio, slug))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// iamHolds answers orgHeld for the test: IAM holds exactly the orgs named.
func iamHolds(t *testing.T, names ...string) {
	t.Helper()
	prev := orgHeld
	orgHeld = func(_ context.Context, name string) (bool, error) { return slices.Contains(names, name), nil }
	t.Cleanup(func() { orgHeld = prev })
}

// progressOf is org's own guide progress, read through /v1/guide.
func progressOf(t *testing.T, app *zip.App, org string) progressView {
	t.Helper()
	r := req(t, app, http.MethodGet, "/v1/guide", org, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("%s reads its guide: %d (%s)", org, r.Code, r.Body)
	}
	return decode[overviewView](t, r.Body).Progress
}

// ventureProgress is studio's venture slug's progress, read through its portfolio.
func ventureProgress(t *testing.T, app *zip.App, studio, slug string) progressView {
	t.Helper()
	r := req(t, app, http.MethodGet, "/v1/guide/ventures/"+slug, studio, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("%s reads venture %s: %d (%s)", studio, slug, r.Code, r.Body)
	}
	return decode[VentureRecord](t, r.Body).Progress
}

// A venture's store is no org's guide: the org acme--x, through its own
// /v1/guide, neither sees nor completes acme's venture x, and a studio holding
// the delimiter keeps its ventures apart from the studio its name extends.
func TestAVentureStoreIsNoOrgsGuide(t *testing.T) {
	app := newApp(t)
	ctx := t.Context()
	if r := req(t, app, http.MethodPost, "/v1/guide/ventures", "acme", map[string]any{"slug": "x", "playbook": "venture"}); r.Code != http.StatusOK {
		t.Fatalf("acme creates venture x: %d (%s)", r.Code, r.Body)
	}
	own := progressOf(t, app, "acme--x")
	if own.Next == "studio-org" {
		t.Fatalf("acme--x's guide reads venture x's checklist: %+v", own)
	}
	if r := req(t, app, http.MethodPost, "/v1/guide/steps/"+own.Next+"/done", "acme--x", nil); r.Code != http.StatusOK {
		t.Fatalf("acme--x marks %q: %d (%s)", own.Next, r.Code, r.Body)
	}
	if v := ventureProgress(t, app, "acme", "x"); v.Done != 0 || v.Next != "studio-org" {
		t.Fatalf("venture x progress %+v after acme--x marked its own step, want done=0 next=studio-org", v)
	}
	if err := ventureStoreAt(t, "acme", "x").SetState(ctx, "studio-org", StateDone, "manual", "", 1); err != nil {
		t.Fatal(err)
	}
	if got := progressOf(t, app, "acme--x"); got.Done != 1 {
		t.Fatalf("acme--x progress %+v after venture x moved, want its own done=1", got)
	}

	// Studio a--b's venture c and studio a's venture b--c are two stores.
	for _, c := range []struct{ studio, slug string }{{"a--b", "c"}, {"a", "b--c"}} {
		if r := req(t, app, http.MethodPost, "/v1/guide/ventures", c.studio, map[string]any{"slug": c.slug, "playbook": "venture"}); r.Code != http.StatusOK {
			t.Fatalf("%s creates venture %s: %d (%s)", c.studio, c.slug, r.Code, r.Body)
		}
	}
	if err := ventureStoreAt(t, "a--b", "c").SetState(ctx, "studio-org", StateDone, "manual", "", 1); err != nil {
		t.Fatal(err)
	}
	if v := ventureProgress(t, app, "a", "b--c"); v.Done != 0 {
		t.Fatalf("a's venture b--c progress %+v, want 0: it reads a--b's venture c", v)
	}

	// A request naming a store has nothing to name it with: victim is never written.
	if r := req(t, app, http.MethodPost, "/v1/guide/ventures", "acme", map[string]any{"slug": "y", "ventureOrg": "victim"}); r.Code != http.StatusOK {
		t.Fatalf("acme creates venture y: %d (%s)", r.Code, r.Body)
	}
	victim, err := storeFor(mounted.State.stores, "victim")
	if err != nil {
		t.Fatal(err)
	}
	if _, custom, err := victim.GetCurriculum(ctx); err != nil || custom {
		t.Fatalf("victim curriculum custom=%v err=%v: acme wrote it", custom, err)
	}
}

// A venture kept under the org store <studio>--<slug> moves into its studio's
// namespace on first read, sealed notes and ledger included, and that org store
// is emptied of it. The move happens once.
func TestALegacyVentureStoreMovesOnce(t *testing.T) {
	app := newApp(t)
	iamHolds(t)
	ctx := t.Context()
	_, raw, err := resolvePlaybookChoice("venture")
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := storeFor(mounted.State.stores, "acme--x")
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.SetCurriculum(ctx, raw, 1); err != nil {
		t.Fatal(err)
	}
	if err := legacy.SetState(ctx, "studio-org", StateDone, "manual", "kickoff held", 2); err != nil {
		t.Fatal(err)
	}
	if err := legacy.AddAction(ctx, ActionRecord{ID: "act-1", StepID: "studio-org", Tool: "content.draft", OK: true, CreatedAt: 3}); err != nil {
		t.Fatal(err)
	}
	acme, err := storeFor(mounted.State.stores, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := acme.SaveVenture(ctx, VentureRecord{Slug: "x", VentureOrg: "acme--x", StudioOrg: "acme", Title: "x", Stage: "intake", Status: "active"}); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if v := ventureProgress(t, app, "acme", "x"); v.Done != 1 || v.Next != "venture-intake" {
			t.Fatalf("venture x progress %+v, want done=1 next=venture-intake", v)
		}
	}
	moved := ventureStoreAt(t, "acme", "x")
	rows, err := moved.States(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rows["studio-org"].Note != "kickoff held" {
		t.Fatalf("moved note %q, want kickoff held", rows["studio-org"].Note)
	}
	if acts, err := moved.ListActions(ctx, 10); err != nil || len(acts) != 1 || acts[0].ID != "act-1" {
		t.Fatalf("moved ledger %+v err=%v, want act-1 once", acts, err)
	}
	if _, custom, err := moved.GetCurriculum(ctx); err != nil || !custom {
		t.Fatalf("moved curriculum custom=%v err=%v", custom, err)
	}

	if rows, err := legacy.States(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("acme--x keeps progress %v err=%v", rows, err)
	}
	if acts, err := legacy.ListActions(ctx, 10); err != nil || len(acts) != 0 {
		t.Fatalf("acme--x keeps ledger %+v err=%v", acts, err)
	}
	if _, custom, err := legacy.GetCurriculum(ctx); err != nil || custom {
		t.Fatalf("acme--x keeps curriculum custom=%v err=%v", custom, err)
	}
	if rec, _, err := acme.GetVenture(ctx, "x"); err != nil || rec.VentureOrg != "" {
		t.Fatalf("record still names %q err=%v", rec.VentureOrg, err)
	}
	if got := progressOf(t, app, "acme--x"); got.Done != 0 {
		t.Fatalf("acme--x progress %+v, want none of venture x's", got)
	}
}

// A venture written naming another org's store is served from its own store and
// never reads, moves or writes that org's; the record keeps naming it, for an
// operator.
func TestAVentureNamingAnotherOrgIsNeverRead(t *testing.T) {
	app := newApp(t)
	ctx := t.Context()
	next := progressOf(t, app, "victim").Next
	if r := req(t, app, http.MethodPost, "/v1/guide/steps/"+next+"/done", "victim", nil); r.Code != http.StatusOK {
		t.Fatalf("victim marks %q: %d (%s)", next, r.Code, r.Body)
	}
	acme, err := storeFor(mounted.State.stores, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := acme.SaveVenture(ctx, VentureRecord{Slug: "x", VentureOrg: "victim", StudioOrg: "acme", Title: "x", Stage: "intake", Status: "active"}); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name         string
		method, path string
		body         any
	}{
		{"read", http.MethodGet, "/v1/guide/ventures/x", nil},
		{"export", http.MethodPost, "/v1/guide/ventures/x/lifecycle", map[string]any{"action": "export"}},
		{"resume", http.MethodPost, "/v1/guide/ventures", map[string]any{"slug": "x", "playbook": "venture"}},
	} {
		r := req(t, app, c.method, c.path, "acme", c.body)
		if r.Code != http.StatusOK {
			t.Fatalf("%s: %d (%s)", c.name, r.Code, r.Body)
		}
	}
	if v := ventureProgress(t, app, "acme", "x"); v.Done != 0 {
		t.Fatalf("venture x progress %+v, want none of victim's", v)
	}
	victim, err := storeFor(mounted.State.stores, "victim")
	if err != nil {
		t.Fatal(err)
	}
	if _, custom, err := victim.GetCurriculum(ctx); err != nil || custom {
		t.Fatalf("victim curriculum custom=%v err=%v: the resume wrote it", custom, err)
	}
	if got := progressOf(t, app, "victim"); got.Done != 1 {
		t.Fatalf("victim progress %+v, want its own step kept", got)
	}
	if rec, _, err := acme.GetVenture(ctx, "x"); err != nil || rec.VentureOrg != "victim" {
		t.Fatalf("record names %q err=%v, want victim kept", rec.VentureOrg, err)
	}
}

// A venture's "acted" steps read the venture's own action ledger, never the
// ledger of the org acme--x.
func TestAVentureAutoDetectsFromItsOwnLedger(t *testing.T) {
	app := newApp(t)
	ctx := t.Context()
	if r := req(t, app, http.MethodPost, "/v1/guide/ventures", "acme", map[string]any{"slug": "x", "playbook": "venture"}); r.Code != http.StatusOK {
		t.Fatalf("acme creates venture x: %d (%s)", r.Code, r.Body)
	}
	other, err := storeFor(mounted.State.stores, "acme--x")
	if err != nil {
		t.Fatal(err)
	}
	ran := ActionRecord{ID: "act-1", StepID: "studio-org", Tool: "post_v1_guide_ventures", OK: true, CreatedAt: 1}
	if err := other.AddAction(ctx, ran); err != nil {
		t.Fatal(err)
	}
	if v := ventureProgress(t, app, "acme", "x"); v.Done != 0 {
		t.Fatalf("venture x progress %+v from acme--x's ledger, want 0", v)
	}
	if err := ventureStoreAt(t, "acme", "x").AddAction(ctx, ran); err != nil {
		t.Fatal(err)
	}
	if v := ventureProgress(t, app, "acme", "x"); v.Done == 0 {
		t.Fatalf("venture x progress %+v, want its own ledger's run detected", v)
	}
}

// legacyStore is an old venture store under org name, holding the venture
// playbook with one step done under a note, and one action; studio's record slug
// names it.
// SaveVenture plants v as venture v.Slug's whole record, the way a build before
// this one left it.
func (s *Store) SaveVenture(ctx context.Context, v VentureRecord) error {
	_, err := s.WriteVenture(ctx, v.Slug, func(cur *VentureRecord, _ bool) error { *cur = v; return nil })
	return err
}

func legacyStore(t *testing.T, name, studio, slug string) *Store {
	t.Helper()
	ctx := t.Context()
	old, err := storeFor(mounted.State.stores, name)
	if err != nil {
		t.Fatal(err)
	}
	_, raw, err := resolvePlaybookChoice("venture")
	if err != nil {
		t.Fatal(err)
	}
	if err := old.SetCurriculum(ctx, raw, 1); err != nil {
		t.Fatal(err)
	}
	if err := old.SetState(ctx, "studio-org", StateDone, "manual", "kept", 2); err != nil {
		t.Fatal(err)
	}
	if err := old.AddAction(ctx, ActionRecord{ID: "act-" + slug, StepID: "studio-org", Tool: "content.draft", Args: `{"brief":"private"}`, OK: true, CreatedAt: 3}); err != nil {
		t.Fatal(err)
	}
	st, err := storeFor(mounted.State.stores, studio)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveVenture(ctx, VentureRecord{Slug: slug, VentureOrg: name, StudioOrg: studio, Title: slug, Stage: "intake", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	return old
}

// stays checks a move did not happen: old keeps its step and action, the
// venture's own store holds neither, and studio's record still names old.
func stays(t *testing.T, old *Store, studio, slug, name string) {
	t.Helper()
	ctx := t.Context()
	if rows, err := old.States(ctx); err != nil || rows["studio-org"].Note != "kept" {
		t.Fatalf("%s lost its step: %v err=%v", name, rows, err)
	}
	if acts, err := old.ListActions(ctx, 10); err != nil || len(acts) != 1 {
		t.Fatalf("%s lost its ledger: %+v err=%v", name, acts, err)
	}
	moved := ventureStoreAt(t, studio, slug)
	if rows, err := moved.States(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("venture %s/%s took %v err=%v", studio, slug, rows, err)
	}
	if acts, err := moved.ListActions(ctx, 10); err != nil || len(acts) != 0 {
		t.Fatalf("venture %s/%s took ledger %+v err=%v", studio, slug, acts, err)
	}
	st, err := storeFor(mounted.State.stores, studio)
	if err != nil {
		t.Fatal(err)
	}
	if rec, _, err := st.GetVenture(ctx, slug); err != nil || rec.VentureOrg != name {
		t.Fatalf("record names %q err=%v, want %s kept", rec.VentureOrg, err, name)
	}
}

// When IAM holds an org named <studio>--<slug>, the old store is that org's own
// guide: reading or exporting the venture copies nothing, empties nothing, and
// serves the venture's own store.
func TestAnIAMOrgsOwnGuideIsNeverMoved(t *testing.T) {
	app := newApp(t)
	iamHolds(t, "p--s")
	old := legacyStore(t, "p--s", "p", "s")
	if v := ventureProgress(t, app, "p", "s"); v.Done != 0 {
		t.Fatalf("venture p/s progress %+v, want its own empty store", v)
	}
	exp := req(t, app, http.MethodPost, "/v1/guide/ventures/s/lifecycle", "p", map[string]any{"action": "export"})
	if exp.Code != http.StatusOK || strings.Contains(string(exp.Body), "private") {
		t.Fatalf("export: %d (%s), want 200 without p--s's ledger", exp.Code, exp.Body)
	}
	stays(t, old, "p", "s", "p--s")
	if got := progressOf(t, app, "p--s"); got.Done != 1 {
		t.Fatalf("p--s own progress %+v, want done=1", got)
	}
}

// When IAM cannot say whether an org holds the name, nothing moves and the
// record keeps its marker; the next read, once IAM answers, moves it.
func TestAVentureMovesOnlyOnceIAMAnswers(t *testing.T) {
	app := newApp(t)
	prev := orgHeld
	orgHeld = func(context.Context, string) (bool, error) { return false, errors.New("iam unreachable") }
	t.Cleanup(func() { orgHeld = prev })
	old := legacyStore(t, "acme--x", "acme", "x")
	if v := ventureProgress(t, app, "acme", "x"); v.Done != 0 {
		t.Fatalf("venture x progress %+v while IAM is out, want 0", v)
	}
	stays(t, old, "acme", "x", "acme--x")

	iamHolds(t)
	if v := ventureProgress(t, app, "acme", "x"); v.Done != 1 {
		t.Fatalf("venture x progress %+v once IAM answers, want 1", v)
	}
}

// A venture whose studio or slug holds the delimiter moves by the name its own
// record stored, unless another studio's venture names the same store: then
// neither moves, and both records keep it for an operator.
func TestADelimiterVentureMovesByItsMarker(t *testing.T) {
	app := newApp(t)
	iamHolds(t)
	old := legacyStore(t, "acme--b--c", "acme", "b--c")
	if v := ventureProgress(t, app, "acme", "b--c"); v.Done != 1 {
		t.Fatalf("venture acme/b--c progress %+v, want its moved step", v)
	}
	if rows, err := old.States(t.Context()); err != nil || len(rows) != 0 {
		t.Fatalf("acme--b--c keeps %v err=%v", rows, err)
	}

	// Studio x's venture y--z and studio x--y's venture z both name x--y--z.
	shared := legacyStore(t, "x--y--z", "x", "y--z")
	st, err := storeFor(mounted.State.stores, "x--y")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveVenture(t.Context(), VentureRecord{Slug: "z", VentureOrg: "x--y--z", StudioOrg: "x--y", Title: "z", Stage: "intake", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ studio, slug string }{{"x", "y--z"}, {"x--y", "z"}} {
		if v := ventureProgress(t, app, c.studio, c.slug); v.Done != 0 {
			t.Fatalf("venture %s/%s progress %+v, want 0", c.studio, c.slug, v)
		}
		stays(t, shared, c.studio, c.slug, "x--y--z")
	}
}

// forget deletes only what copyFrom copied: a step rewritten and an action
// added in between stay in the old store.
func TestForgetKeepsWhatChangedSinceTheCopy(t *testing.T) {
	newApp(t)
	ctx := t.Context()
	old := legacyStore(t, "acme--x", "acme", "x")
	if err := old.SetState(ctx, "venture-intake", StateDone, "manual", "copied", 4); err != nil {
		t.Fatal(err)
	}
	c, err := ventureStoreAt(t, "acme", "x").copyFrom(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.SetState(ctx, "studio-org", StateDone, "manual", "rewritten", 5); err != nil {
		t.Fatal(err)
	}
	if err := old.AddAction(ctx, ActionRecord{ID: "late", StepID: "studio-org", Tool: "content.draft", OK: true, CreatedAt: 6}); err != nil {
		t.Fatal(err)
	}
	if err := old.forget(ctx, c); err != nil {
		t.Fatal(err)
	}
	rows, err := old.States(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows["studio-org"].Note != "rewritten" {
		t.Fatalf("old store keeps %v, want only the rewritten step", rows)
	}
	if acts, err := old.ListActions(ctx, 10); err != nil || len(acts) != 1 || acts[0].ID != "late" {
		t.Fatalf("old ledger %+v err=%v, want only the late action", acts, err)
	}
}

// A studio member without a seat on a venture neither exports it, changes its
// members or status, resumes it, nor sees it in the portfolio; a seat-holder
// does all of that on their own venture.
func TestAnUnseatedMemberReachesNoVenture(t *testing.T) {
	app := newApp(t)
	ctx := t.Context()
	for _, slug := range []string{"mine", "theirs"} {
		if r := req(t, app, http.MethodPost, "/v1/guide/ventures", "acme", map[string]any{"slug": slug, "sponsor": "acme/lead"}); r.Code != http.StatusOK {
			t.Fatalf("create %s: %d (%s)", slug, r.Code, r.Body)
		}
	}
	if r := req(t, app, http.MethodPost, "/v1/guide/ventures/mine/lifecycle", "acme", map[string]any{"action": "assign_member", "member": "acme/seat"}); r.Code != http.StatusOK {
		t.Fatalf("assign seat to mine: %d (%s)", r.Code, r.Body)
	}
	seat := map[string]string{"X-Org-Id": "acme", "X-User-Id": "acme/seat", "Content-Type": "application/json"}
	as := func(method, path, body string) httpResult {
		return reqRaw(t, app, method, path, seat, []byte(body))
	}

	for _, c := range []struct{ name, method, path, body string }{
		{"export", http.MethodPost, "/v1/guide/ventures/theirs/lifecycle", `{"action":"export"}`},
		{"assign", http.MethodPost, "/v1/guide/ventures/theirs/lifecycle", `{"action":"assign_member","member":"acme/seat"}`},
		{"revoke", http.MethodPost, "/v1/guide/ventures/theirs/lifecycle", `{"action":"revoke_member","member":"acme/lead"}`},
		{"pause", http.MethodPost, "/v1/guide/ventures/theirs/lifecycle", `{"action":"pause"}`},
		{"resume", http.MethodPost, "/v1/guide/ventures", `{"slug":"theirs","title":"renamed"}`},
	} {
		if r := as(c.method, c.path, c.body); r.Code != http.StatusForbidden {
			t.Errorf("%s on theirs: %d (%s), want 403", c.name, r.Code, r.Body)
		}
	}
	acme, err := storeFor(mounted.State.stores, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if v, _, err := acme.GetVenture(ctx, "theirs"); err != nil || len(v.Setup.Members) != 0 || v.Status != "active" || v.Title != "theirs" {
		t.Fatalf("theirs changed: %+v err=%v", v, err)
	}

	folio := decode[portfolioView](t, as(http.MethodGet, "/v1/guide/portfolio", "").Body)
	if folio.TotalVentures != 1 || len(folio.Ventures) != 1 || folio.Ventures[0].Slug != "mine" {
		t.Fatalf("seat's portfolio = %d %+v, want only mine", folio.TotalVentures, folio.Ventures)
	}
	if r := as(http.MethodPost, "/v1/guide/ventures/mine/lifecycle", `{"action":"export"}`); r.Code != http.StatusOK {
		t.Fatalf("seat exports mine: %d (%s)", r.Code, r.Body)
	}
	if r := as(http.MethodPost, "/v1/guide/ventures", `{"slug":"mine"}`); r.Code != http.StatusOK {
		t.Fatalf("seat resumes mine: %d (%s)", r.Code, r.Body)
	}
}

// as sends one request as person user of studio acme, holding no admin bit.
func as(t *testing.T, app *zip.App, user, method, path, body string) httpResult {
	t.Helper()
	h := map[string]string{"X-Org-Id": "acme", "X-User-Id": user, "Content-Type": "application/json"}
	return reqRaw(t, app, method, path, h, []byte(body))
}

// create makes venture body in studio acme as its admin.
func create(t *testing.T, app *zip.App, path string, body map[string]any) {
	t.Helper()
	if r := req(t, app, http.MethodPost, path, "acme", body); r.Code != http.StatusOK {
		t.Fatalf("acme %s %v: %d (%s)", path, body, r.Code, r.Body)
	}
}

// A revoked subject holds no seat, whatever role the record gives it: a revoked
// sponsor or owner neither reads nor exports.
func TestRevocationOutranksEveryRole(t *testing.T) {
	app := newApp(t)
	create(t, app, "/v1/guide/ventures", map[string]any{"slug": "v", "sponsor": "acme/lead", "owner": "acme/own"})
	for _, who := range []string{"acme/lead", "acme/own"} {
		create(t, app, "/v1/guide/ventures/v/lifecycle", map[string]any{"action": "revoke_member", "member": who})
		if r := as(t, app, who, http.MethodGet, "/v1/guide/ventures/v", ""); r.Code != http.StatusForbidden {
			t.Errorf("revoked %s reads v: %d, want 403", who, r.Code)
		}
		if r := as(t, app, who, http.MethodPost, "/v1/guide/ventures/v/lifecycle", `{"action":"export"}`); r.Code != http.StatusForbidden {
			t.Errorf("revoked %s exports v: %d, want 403", who, r.Code)
		}
	}
}

// A resume never changes a venture's sponsor, owner or seats, so a seat-holder
// cannot name itself sponsor and stays revocable; only the studio's admin or the
// venture's sponsor or owner assigns and revokes seats.
func TestAResumeNeverChangesSeats(t *testing.T) {
	app := newApp(t)
	create(t, app, "/v1/guide/ventures", map[string]any{"slug": "v", "sponsor": "acme/lead", "owner": "acme/lead"})
	create(t, app, "/v1/guide/ventures/v/lifecycle", map[string]any{"action": "assign_member", "member": "acme/seat"})
	if r := as(t, app, "acme/seat", http.MethodPost, "/v1/guide/ventures", `{"slug":"v","sponsor":"acme/seat","owner":"acme/seat","members":["acme/friend"]}`); r.Code != http.StatusOK {
		t.Fatalf("seat resumes v: %d (%s)", r.Code, r.Body)
	}
	acme, err := storeFor(mounted.State.stores, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if v, _, err := acme.GetVenture(t.Context(), "v"); err != nil || v.Sponsor != "acme/lead" || v.Owner != "acme/lead" || !slices.Equal(v.Setup.Members, []string{"acme/seat"}) {
		t.Fatalf("resume changed seats: %+v err=%v", v, err)
	}
	for _, action := range []string{`{"action":"assign_member","member":"acme/friend"}`, `{"action":"revoke_member","member":"acme/lead"}`} {
		if r := as(t, app, "acme/seat", http.MethodPost, "/v1/guide/ventures/v/lifecycle", action); r.Code != http.StatusForbidden {
			t.Errorf("seat %s: %d, want 403", action, r.Code)
		}
	}
	if r := as(t, app, "acme/lead", http.MethodPost, "/v1/guide/ventures/v/lifecycle", `{"action":"revoke_member","member":"acme/seat"}`); r.Code != http.StatusOK {
		t.Fatalf("sponsor revokes seat: %d (%s)", r.Code, r.Body)
	}
	if r := as(t, app, "acme/seat", http.MethodGet, "/v1/guide/ventures/v", ""); r.Code != http.StatusForbidden {
		t.Errorf("revoked seat reads v: %d, want 403", r.Code)
	}
	if r := as(t, app, "acme/lead", http.MethodGet, "/v1/guide/ventures/v", ""); r.Code != http.StatusOK {
		t.Errorf("sponsor reads v: %d, want 200", r.Code)
	}
}

// Seats are per venture: seating one venture closes no other, a venture naming
// no seat is open to every member, and the studio's org admin holds every seat.
func TestSeatsArePerVentureAndTheAdminHoldsThemAll(t *testing.T) {
	app := newApp(t)
	create(t, app, "/v1/guide/ventures", map[string]any{"slug": "a"})
	if r := as(t, app, "acme/mallory", http.MethodPost, "/v1/guide/ventures", `{"slug":"c","members":["acme/mallory"]}`); r.Code != http.StatusOK {
		t.Fatalf("mallory creates c: %d (%s)", r.Code, r.Body)
	}
	if r := as(t, app, "acme/bob", http.MethodGet, "/v1/guide/ventures/a", ""); r.Code != http.StatusOK {
		t.Errorf("bob reads open a: %d, want 200", r.Code)
	}
	if r := as(t, app, "acme/bob", http.MethodGet, "/v1/guide/ventures/c", ""); r.Code != http.StatusForbidden {
		t.Errorf("bob reads seated c: %d, want 403", r.Code)
	}
	admin := map[string]string{"X-Org-Id": "acme", "X-User-Id": "acme/admin", "X-User-IsOrgAdmin": "true", "Content-Type": "application/json"}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/guide/ventures/c", ""},
		{http.MethodPost, "/v1/guide/ventures/c/lifecycle", `{"action":"assign_member","member":"acme/bob"}`},
	} {
		if r := reqRaw(t, app, c.method, c.path, admin, []byte(c.body)); r.Code != http.StatusOK {
			t.Errorf("org admin %s %s: %d (%s), want 200", c.method, c.path, r.Code, r.Body)
		}
	}
}

// A seat is a subject matched exactly: a bare name admits no namesake in
// another home org, and case never folds.
func TestASeatIsAnExactSubject(t *testing.T) {
	app := newApp(t)
	create(t, app, "/v1/guide/ventures", map[string]any{"slug": "v", "members": []string{"lead"}})
	create(t, app, "/v1/guide/ventures", map[string]any{"slug": "u", "members": []string{"acme/lead"}})
	for _, c := range []struct{ user, slug string }{{"beta/lead", "v"}, {"LEAD", "u"}, {"lead", "u"}} {
		if r := as(t, app, c.user, http.MethodGet, "/v1/guide/ventures/"+c.slug, ""); r.Code != http.StatusForbidden {
			t.Errorf("%s reads %s: %d, want 403", c.user, c.slug, r.Code)
		}
	}
	if r := as(t, app, "acme/lead", http.MethodGet, "/v1/guide/ventures/u", ""); r.Code != http.StatusOK {
		t.Errorf("acme/lead reads u: %d, want 200", r.Code)
	}
}

// A person whose credential names no stable subject holds no seat: not the
// studio's, and not an open venture's.
func TestAPersonWithNoStableSubjectHoldsNoSeat(t *testing.T) {
	app := newAppWith(t, zip.Handler(func(c *zip.Ctx) error {
		if u := c.Header("X-User-Id"); u != "" {
			principal.Mint(c, principal.Principal{Org: c.Header("X-Org-Id"), User: u, Kind: principal.Person, Stable: false})
		}
		return c.Continue()
	}))
	as(t, app, "creator", http.MethodPost, "/v1/guide/ventures", `{"slug":"open"}`)
	as(t, app, "creator", http.MethodPost, "/v1/guide/ventures", `{"slug":"private","members":["acme/lead"]}`)
	for _, slug := range []string{"open", "private"} {
		if r := as(t, app, "anyone", http.MethodGet, "/v1/guide/ventures/"+slug, ""); r.Code != http.StatusForbidden {
			t.Errorf("no stable subject reads %s: %d, want 403", slug, r.Code)
		}
	}
	if folio := decode[portfolioView](t, as(t, app, "anyone", http.MethodGet, "/v1/guide/portfolio", "").Body); folio.TotalVentures != 0 {
		t.Errorf("no stable subject sees %d ventures, want 0", folio.TotalVentures)
	}
}

// A venture read waits on IAM no longer than iamBudget, and then serves the
// venture without moving it.
func TestAMoveWaitsOnIAMNoLongerThanItsBudget(t *testing.T) {
	app := newApp(t)
	prev := orgHeld
	orgHeld = func(ctx context.Context, _ string) (bool, error) { <-ctx.Done(); return false, ctx.Err() }
	t.Cleanup(func() { orgHeld = prev })
	old := legacyStore(t, "acme--x", "acme", "x")
	start := time.Now()
	ventureProgress(t, app, "acme", "x")
	if took := time.Since(start); took > iamBudget+time.Second {
		t.Fatalf("venture read took %v while IAM hung, budget %v", took, iamBudget)
	}
	stays(t, old, "acme", "x", "acme--x")
}

// What the venture's own store gained while its move waited is newer than the
// old store's rows and stands when the move runs.
func TestRowsWrittenWhileTheMoveWaitsStand(t *testing.T) {
	app := newApp(t)
	ctx := t.Context()
	prev := orgHeld
	orgHeld = func(context.Context, string) (bool, error) { return false, errors.New("iam unreachable") }
	t.Cleanup(func() { orgHeld = prev })
	legacyStore(t, "acme--x", "acme", "x")
	ventureProgress(t, app, "acme", "x")
	if err := ventureStoreAt(t, "acme", "x").SetState(ctx, "studio-org", StateSkipped, "manual", "written while waiting", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	iamHolds(t)
	ventureProgress(t, app, "acme", "x")
	rows, err := ventureStoreAt(t, "acme", "x").States(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := rows["studio-org"]; got.Note != "written while waiting" || got.State != StateSkipped {
		t.Fatalf("studio-org after the move = %+v, want the newer row", got)
	}
}

// No write to a venture lands between another write's read and its save: a
// revocation made while a lifecycle write is in flight waits for it, lands on
// what it saved, and stands.
func TestAVentureWriteWaitsForTheOneInFlight(t *testing.T) {
	newApp(t)
	ctx := t.Context()
	acme, err := storeFor(mounted.State.stores, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := acme.SaveVenture(ctx, VentureRecord{Slug: "v", StudioOrg: "acme", Title: "v", Stage: "intake", Status: "active",
		Setup: VentureSetupState{Members: []string{"acme/seat"}}}); err != nil {
		t.Fatal(err)
	}
	read, release := make(chan struct{}), make(chan struct{})
	paused, revoked := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := acme.WriteVenture(ctx, "v", func(v *VentureRecord, _ bool) error {
			close(read)
			<-release
			v.Status = "paused"
			return nil
		})
		paused <- err
	}()
	<-read
	go func() {
		_, err := acme.WriteVenture(ctx, "v", func(v *VentureRecord, _ bool) error {
			v.Setup.Members = removeMember(v.Setup.Members, "acme/seat")
			v.Setup.RevokedMembers = mergeEvidence(v.Setup.RevokedMembers, []string{"acme/seat"})
			return nil
		})
		revoked <- err
	}()
	select {
	case err := <-revoked:
		t.Fatalf("a write landed between another's read and its save (%v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-paused; err != nil {
		t.Fatal(err)
	}
	if err := <-revoked; err != nil {
		t.Fatal(err)
	}
	v, _, err := acme.GetVenture(ctx, "v")
	if err != nil || v.Status != "paused" || slices.Contains(v.Setup.Members, "acme/seat") || !slices.Contains(v.Setup.RevokedMembers, "acme/seat") {
		t.Fatalf("venture after both writes: status %q members %v revoked %v (%v)", v.Status, v.Setup.Members, v.Setup.RevokedMembers, err)
	}
}

// Seat edits made at once all land; none is lost to another's save.
func TestSeatEditsMadeAtOnceAllLand(t *testing.T) {
	app := newApp(t)
	create(t, app, "/v1/guide/ventures", map[string]any{"slug": "v", "sponsor": "acme/lead"})
	const n = 16
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			r := req(t, app, http.MethodPost, "/v1/guide/ventures/v/lifecycle", "acme", map[string]any{"action": "assign_member", "member": fmt.Sprintf("acme/m%d", i)})
			if r.Code != http.StatusOK {
				t.Errorf("assign acme/m%d: %d (%s)", i, r.Code, r.Body)
			}
		})
	}
	wg.Wait()
	acme, err := storeFor(mounted.State.stores, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if v, _, err := acme.GetVenture(t.Context(), "v"); err != nil || len(v.Setup.Members) != n {
		t.Fatalf("%d of %d seats landed: %v (%v)", len(v.Setup.Members), n, v.Setup.Members, err)
	}
}

// A lead restores a member it revoked; a revoked sponsor or owner only the
// studio's admin restores.
func TestOnlyTheAdminRestoresARevokedLead(t *testing.T) {
	app := newApp(t)
	create(t, app, "/v1/guide/ventures", map[string]any{"slug": "v", "sponsor": "acme/lead", "owner": "acme/own", "members": []string{"acme/seat"}})
	create(t, app, "/v1/guide/ventures/v/lifecycle", map[string]any{"action": "revoke_member", "member": "acme/lead"})
	if r := as(t, app, "acme/own", http.MethodPost, "/v1/guide/ventures/v/lifecycle", `{"action":"assign_member","member":"acme/lead"}`); r.Code != http.StatusForbidden {
		t.Errorf("owner restores the sponsor the admin revoked: %d, want 403", r.Code)
	}
	if r := as(t, app, "acme/lead", http.MethodGet, "/v1/guide/ventures/v", ""); r.Code != http.StatusForbidden {
		t.Errorf("revoked sponsor reads: %d, want 403", r.Code)
	}
	for _, action := range []string{"revoke_member", "assign_member"} {
		if r := as(t, app, "acme/own", http.MethodPost, "/v1/guide/ventures/v/lifecycle", `{"action":"`+action+`","member":"acme/seat"}`); r.Code != http.StatusOK {
			t.Fatalf("owner %s acme/seat: %d (%s)", action, r.Code, r.Body)
		}
	}
	if r := as(t, app, "acme/seat", http.MethodGet, "/v1/guide/ventures/v", ""); r.Code != http.StatusOK {
		t.Errorf("member the owner restored reads: %d, want 200", r.Code)
	}
	create(t, app, "/v1/guide/ventures/v/lifecycle", map[string]any{"action": "assign_member", "member": "acme/lead"})
	if r := as(t, app, "acme/lead", http.MethodGet, "/v1/guide/ventures/v", ""); r.Code != http.StatusOK {
		t.Errorf("sponsor the admin restored reads: %d, want 200", r.Code)
	}
}

// One request waits on IAM at most iamBudget for every legacy venture it opens
// together, not iamBudget for each.
func TestARequestWaitsOnIAMOnceForAllItsVentures(t *testing.T) {
	app := newApp(t)
	prev := orgHeld
	orgHeld = func(ctx context.Context, _ string) (bool, error) { <-ctx.Done(); return false, ctx.Err() }
	t.Cleanup(func() { orgHeld = prev })
	for i := range 6 {
		legacyStore(t, fmt.Sprintf("acme--l%d", i), "acme", fmt.Sprintf("l%d", i))
	}
	for _, path := range []string{"/v1/guide/ventures", "/v1/guide/portfolio"} {
		start := time.Now()
		if r := req(t, app, http.MethodGet, path, "acme", nil); r.Code != http.StatusOK {
			t.Fatalf("%s: %d (%s)", path, r.Code, r.Body)
		}
		if took := time.Since(start); took > 3*iamBudget {
			t.Errorf("%s took %v while IAM hung over 6 legacy ventures, budget %v", path, took, iamBudget)
		}
	}
}

// A lead clears a revocation a lead made; one the studio's admin made only the
// admin clears, and a lead's revocation never replaces the admin's.
func TestOnlyTheAdminClearsItsOwnRevocation(t *testing.T) {
	app := newApp(t)
	create(t, app, "/v1/guide/ventures", map[string]any{"slug": "v", "sponsor": "acme/lead", "owner": "acme/own", "members": []string{"acme/m", "acme/n"}})
	create(t, app, "/v1/guide/ventures/v/lifecycle", map[string]any{"action": "revoke_member", "member": "acme/m"})
	if r := as(t, app, "acme/lead", http.MethodPost, "/v1/guide/ventures/v/lifecycle", `{"action":"revoke_member","member":"acme/m"}`); r.Code != http.StatusOK {
		t.Fatalf("sponsor revokes again: %d (%s)", r.Code, r.Body)
	}
	for _, lead := range []string{"acme/lead", "acme/own"} {
		if r := as(t, app, lead, http.MethodPost, "/v1/guide/ventures/v/lifecycle", `{"action":"assign_member","member":"acme/m"}`); r.Code != http.StatusForbidden {
			t.Errorf("%s restores a member the admin revoked: %d, want 403", lead, r.Code)
		}
	}
	if r := as(t, app, "acme/m", http.MethodGet, "/v1/guide/ventures/v", ""); r.Code != http.StatusForbidden {
		t.Errorf("member the admin revoked reads: %d, want 403", r.Code)
	}
	if r := as(t, app, "acme/lead", http.MethodPost, "/v1/guide/ventures/v/lifecycle", `{"action":"revoke_member","member":"acme/n"}`); r.Code != http.StatusOK {
		t.Fatalf("sponsor revokes acme/n: %d (%s)", r.Code, r.Body)
	}
	if r := as(t, app, "acme/own", http.MethodPost, "/v1/guide/ventures/v/lifecycle", `{"action":"assign_member","member":"acme/n"}`); r.Code != http.StatusOK {
		t.Errorf("owner restores a member the sponsor revoked: %d, want 200", r.Code)
	}
	create(t, app, "/v1/guide/ventures/v/lifecycle", map[string]any{"action": "assign_member", "member": "acme/m"})
	for _, m := range []string{"acme/m", "acme/n"} {
		if r := as(t, app, m, http.MethodGet, "/v1/guide/ventures/v", ""); r.Code != http.StatusOK {
			t.Errorf("restored %s reads: %d, want 200", m, r.Code)
		}
	}
}

// Of creates of one slug made at once, one makes the venture and enrolls its
// playbook; a create refused a seat on it enrolls none.
func TestOnlyTheAdmittedCreateEnrollsItsPlaybook(t *testing.T) {
	app := newApp(t)
	base, ok := brandBlueprint("venture")
	if !ok {
		t.Fatal("no venture playbook")
	}
	var wg sync.WaitGroup
	for i := range 12 {
		u := fmt.Sprintf("acme/u%d", i)
		bp := base
		bp.Version = "race-" + u
		doc, err := json.Marshal(bp)
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(map[string]any{"slug": "race", "sponsor": u, "playbook": string(doc)})
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() { as(t, app, u, http.MethodPost, "/v1/guide/ventures", string(body)) })
	}
	wg.Wait()
	acme, err := storeFor(mounted.State.stores, "acme")
	if err != nil {
		t.Fatal(err)
	}
	v, _, err := acme.GetVenture(t.Context(), "race")
	if err != nil {
		t.Fatal(err)
	}
	raw, _, err := ventureStoreAt(t, "acme", "race").GetCurriculum(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != v.PlaybookVersion || v.PlaybookVersion != "race-"+v.Sponsor {
		t.Fatalf("venture store enrolled %q; the record's sponsor is %s, its playbook %q", got.Version, v.Sponsor, v.PlaybookVersion)
	}
}
