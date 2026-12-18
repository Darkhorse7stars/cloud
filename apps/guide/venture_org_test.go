package guide

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// A studio's venture keeps its checklist in <studio>--<slug> and names no other
// org: a member of studio acme cannot point a venture at org victim, so victim's
// curriculum is never written by acme.
func TestAVentureNamesNoOtherOrg(t *testing.T) {
	app := newApp(t)
	r := req(t, app, http.MethodPost, "/v1/guide/ventures", "acme", map[string]any{
		"slug": "x", "ventureOrg": "victim", "playbook": "venture",
	})
	if r.Code != http.StatusForbidden || !strings.Contains(string(r.Body), "acme--x") {
		t.Fatalf("create naming victim: %d (%s), want 403 naming acme--x", r.Code, r.Body)
	}
	victim, err := storeFor(mounted.State.stores, "victim")
	if err != nil {
		t.Fatal(err)
	}
	if _, custom, err := victim.GetCurriculum(context.Background()); err != nil || custom {
		t.Fatalf("victim curriculum custom=%v err=%v: acme wrote it", custom, err)
	}

	r = req(t, app, http.MethodPost, "/v1/guide/ventures", "acme", map[string]any{"slug": "x"})
	if r.Code != http.StatusOK {
		t.Fatalf("create: %d (%s)", r.Code, r.Body)
	}
	if v := decode[VentureRecord](t, r.Body); v.VentureOrg != "acme--x" {
		t.Fatalf("ventureOrg %q, want acme--x", v.VentureOrg)
	}

	// An org whose name holds the delimiter opens no ventures: a--b's venture c
	// would be studio a's venture b--c.
	if r := req(t, app, http.MethodPost, "/v1/guide/ventures", "a--b", map[string]any{"slug": "c"}); r.Code != http.StatusForbidden {
		t.Fatalf("create in a--b: %d (%s), want 403", r.Code, r.Body)
	}
}

// A venture written before the store was derived, naming another org, is never
// read: its studio gets 403 on read, export and resume, and listing it shows
// none of victim's progress.
func TestAVentureNamingAnotherOrgIsNeverRead(t *testing.T) {
	app := newApp(t)
	ctx := context.Background()
	next := decode[overviewView](t, req(t, app, http.MethodGet, "/v1/guide", "victim", nil).Body).Progress.Next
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
		if r := req(t, app, c.method, c.path, "acme", c.body); r.Code != http.StatusForbidden {
			t.Errorf("%s: %d (%s), want 403", c.name, r.Code, r.Body)
		}
	}
	victim, err := storeFor(mounted.State.stores, "victim")
	if err != nil {
		t.Fatal(err)
	}
	if _, custom, err := victim.GetCurriculum(ctx); err != nil || custom {
		t.Fatalf("victim curriculum custom=%v err=%v: the resume wrote it", custom, err)
	}

	list := decode[ventureList](t, req(t, app, http.MethodGet, "/v1/guide/ventures", "acme", nil).Body)
	if len(list.Ventures) != 1 || list.Ventures[0].Progress.Done != 0 {
		t.Fatalf("list = %+v, want the record with none of victim's progress", list.Ventures)
	}
	folio := decode[portfolioView](t, req(t, app, http.MethodGet, "/v1/guide/portfolio", "acme", nil).Body)
	if len(folio.Ventures) != 1 || folio.Ventures[0].Progress.Done != 0 {
		t.Fatalf("portfolio = %+v, want the record with none of victim's progress", folio.Ventures)
	}
}
