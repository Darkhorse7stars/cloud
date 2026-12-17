package postgres

import (
	"testing"
	"time"

	link "hanzo.ai/cloud/internal/session"
	"hanzo.ai/cloud/manifest"
)

func TestPermitHoldsARequiredAppToItsRequestOrGrant(t *testing.T) {
	old := refs
	t.Cleanup(func() { refs = old })
	table := link.NewRefTable()
	refs = table
	const app = "experiment"
	if !manifest.SQLRefRequired(app) {
		t.Fatalf("%s is the app required to present a reference", app)
	}
	acme := string(table.Issue(app, link.Caller{Org: "acme", User: "u1"}, time.Minute))
	beta := string(table.Issue(app, link.Caller{Org: "beta"}, time.Minute))
	other := string(table.Issue("flag", link.Caller{Org: "acme"}, time.Minute))
	revoked := table.Issue(app, link.Caller{Org: "acme"}, time.Minute)
	table.Revoke(revoked)
	for _, c := range []struct {
		name, ns, ref string
		ok            bool
	}{
		{"its own org", "org/acme", acme, true},
		{"another org's store", "org/acme", beta, false},
		{"its user's store", "user/u1", acme, true},
		{"another user's store", "user/u2", acme, false},
		{"no reference at all", "org/acme", "", false},
		{"a reference issued to another app", "org/acme", other, false},
		{"a reference after its request ended", "org/acme", string(revoked), false},
		{"an invented reference", "org/acme", "0123456789abcdef", false},
		{"a grant the app holds", "org/acme", "system:migrate", true},
		{"a grant the app does not hold", "org/acme", "system:everything", false},
		{"the platform store, no request", "system", "", true},
		{"the platform store, a request", "system", acme, true},
	} {
		if err := permit(app, c.ns, c.ref); (err == nil) != c.ok {
			t.Errorf("%s: permit = %v, want ok=%v", c.name, err, c.ok)
		}
	}
	if err := permit("flag", "system", ""); err != nil {
		t.Errorf("an app not yet required keeps working: %v", err)
	}
}
