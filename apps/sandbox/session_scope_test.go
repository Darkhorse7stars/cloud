package sandbox

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/audit"
	"zap-proto.io/zip"
)

func TestPlatformSessionBelongsOnlyToItsOwner(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, s := minting(t)
		rec, err := audit.Open(t.TempDir(), "audit-sandbox", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rec.Close() })
		s.State.audit = rec
		code, body := as(t, app, dave, http.MethodPost, "/v1/sandbox", `{"class":"dev","project":"ops"}`)
		if code != http.StatusCreated {
			t.Fatalf("create: %d %s", code, body)
		}
		var m Sandbox
		if err := json.Unmarshal(body, &m); err != nil || m.ID == "" {
			t.Fatalf("lease: %v", err)
		}
		path := "/v1/sandbox/" + m.ID
		for _, user := range []member{alice, carol, {user: "operator2", super: true}, {user: dave.user}, {user: dave.user, orgAdmin: true}, {user: dave.user, super: true, unkeyed: true}} {
			if slices.Contains(listed(t, app, user), m.ID) {
				t.Errorf("visible to %+v", user)
			}
			for _, tc := range []struct{ method, suffix, body string }{
				{http.MethodGet, "", ""},
				{http.MethodPost, "/exec", `{"argv":["true"]}`},
				{http.MethodPost, "/terminal/ticket", ""},
				{http.MethodPost, "/pause", ""},
				{http.MethodPost, "/resume", ""},
				{http.MethodDelete, "", ""},
			} {
				if got, _ := as(t, app, user, tc.method, path+tc.suffix, tc.body); got != http.StatusNotFound {
					t.Errorf("%+v %s %s: %d", user, tc.method, tc.suffix, got)
				}
			}
		}
		orgAdmin := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: carol.user, OrgAdmin: true})
		got, err := planeAttach(orgAdmin, &client.AttachIn{Project: "ops"})
		if err != nil || got.ID != "" {
			t.Fatalf("attachment leaked to org admin: %v %v", got, err)
		}
		if !slices.Contains(listed(t, app, dave), m.ID) {
			t.Fatal("owner cannot list session")
		}
		if got, _ := as(t, app, dave, http.MethodPost, path+"/exec", `{"argv":["true"]}`); got != http.StatusOK {
			t.Fatalf("owner exec: %d", got)
		}
		if got, _ := as(t, app, dave, http.MethodPost, path+"/pause", ""); got != http.StatusOK {
			t.Fatalf("pause: %d", got)
		}
		if got, _ := as(t, app, carol, http.MethodPost, path+"/resume", ""); got != http.StatusNotFound {
			t.Fatalf("cross-owner resume: %d", got)
		}
		if got, _ := as(t, app, dave, http.MethodPost, path+"/resume", ""); got != http.StatusOK {
			t.Fatalf("owner resume: %d", got)
		}
		st, err := storeFor(s, "acme")
		if err != nil {
			t.Fatal(err)
		}
		row, err := st.Get(context.Background(), "acme", m.ID)
		if err != nil || row.Actor != dave.user {
			t.Fatalf("lost owner: %v", err)
		}
		if got, _ := as(t, app, carol, http.MethodPost, path+"/terminal/ticket", ""); got != http.StatusNotFound {
			t.Fatalf("cross-owner ticket after resume: %d", got)
		}
	})
}

func TestSessionScopeIsImmutableAcrossRoleChanges(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, s := owning(t)
		m := leaseAs(t, app, alice)
		promoted := member{user: alice.user, super: true}
		code, _ := as(t, app, promoted, http.MethodPost, "/v1/sandbox/lease", `{"id":"`+m.ID+`","class":"exec"}`)
		if code != http.StatusConflict {
			t.Errorf("shared session upgrade: %d", code)
		}
		st, err := storeFor(s, "acme")
		if err != nil {
			t.Fatal(err)
		}
		for _, scope := range []string{"legacy", "unknown"} {
			if _, err := st.db.Exec("UPDATE sandbox SET session_scope=$1 WHERE id=$2", scope, m.ID); err != nil {
				t.Fatal(err)
			}
			for _, user := range []member{carol, dave, alice} {
				want := user == alice && scope == "legacy"
				if visible := slices.Contains(listed(t, app, user), m.ID); visible != want {
					t.Errorf("%s %s listed=%v", scope, user.user, visible)
				}
				got, _ := as(t, app, user, http.MethodGet, "/v1/sandbox/"+m.ID, "")
				if (got == http.StatusOK) != want {
					t.Errorf("%s %s lookup=%d", scope, user.user, got)
				}
			}
		}
	})
}
