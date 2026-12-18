// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"testing"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	iamschema "hanzo.ai/iam/pkg/schema"
	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

// AN ORG BY EXACT NAME, FOR THE PLATFORM ALONE: a live org is held, a deleted
// one, another spelling and a name IAM never had are not, and a caller in any
// other org is refused.
func TestAnOrgIsReadByThePlatformAlone(t *testing.T) {
	db := rolesStore(t)
	for name, deleted := range map[string]bool{"acme--x": false, "gone": true} {
		o := orm.New[iamschema.Organization](db)
		o.Owner, o.Name, o.Deleted = authz.AdminOrg, name, deleted
		o.SetId(authz.AdminOrg + "/" + name)
		if err := o.CreateCtx(context.Background()); err != nil {
			t.Fatalf("seed org %s: %v", name, err)
		}
	}

	for _, caller := range []string{"hanzo", "acme--x", ""} {
		ctx := zip.WithCaller(context.Background(), zip.Caller{User: zSub, Org: caller, Admin: true})
		if _, err := org(ctx, &client.OrgIn{Name: "acme--x"}); err == nil {
			t.Errorf("a caller in %q read an org", caller)
		}
	}

	platform := zip.WithCaller(context.Background(), zip.Caller{Org: authz.AdminOrg})
	for name, want := range map[string]bool{"acme--x": true, "gone": false, "ACME--X": false, "acme": false} {
		got, err := org(platform, &client.OrgIn{Name: name})
		if err != nil || got == nil || got.Held != want {
			t.Errorf("org(%q) = %+v, %v; want held %v", name, got, err, want)
		}
	}
	if _, err := org(platform, &client.OrgIn{}); err == nil {
		t.Error("an empty name was answered")
	}
}
