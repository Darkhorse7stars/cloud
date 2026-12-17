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

// ONE SUBJECT AS IAM HOLDS IT, FOR THE PLATFORM ALONE: a live person is held, a
// forbidden one is held and forbidden, a deleted one and one IAM never had are
// not held, and a caller in any other org is refused.
func TestASubjectIsReadByThePlatformAlone(t *testing.T) {
	db := rolesStore(t)
	const goneSub = "6f6f6f6f-0000-4000-8000-000000000006"
	gone := orm.New[iamschema.User](db)
	gone.Id, gone.Owner, gone.Name, gone.IsDeleted = goneSub, "agency", "gone", true
	gone.SetId("agency/gone")
	if err := gone.CreateCtx(context.Background()); err != nil {
		t.Fatalf("seed deleted user: %v", err)
	}

	for _, org := range []string{"hanzo", "agency", ""} {
		ctx := zip.WithCaller(context.Background(), zip.Caller{User: zSub, Org: org, Admin: true})
		if _, err := subject(ctx, &client.SubjectIn{Subject: joshSub}); err == nil {
			t.Errorf("a caller in %q read a subject", org)
		}
	}

	platform := zip.WithCaller(context.Background(), zip.Caller{Org: authz.AdminOrg})
	for sub, want := range map[string]client.Lapse{
		joshSub:                                {Held: true},
		barredSub:                              {Held: true, Forbidden: true},
		goneSub:                                {},
		"7a7a7a7a-0000-4000-8000-000000000007": {},
	} {
		got, err := subject(platform, &client.SubjectIn{Subject: sub})
		if err != nil || got == nil || *got != want {
			t.Errorf("subject(%s) = %+v, %v; want %+v", sub, got, err, want)
		}
	}
	if _, err := subject(platform, &client.SubjectIn{Subject: " "}); err == nil {
		t.Error("an empty subject was answered")
	}
}
