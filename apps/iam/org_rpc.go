// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"fmt"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	iamstore "hanzo.ai/iam/pkg/store"
	"zap-proto.io/zip"
)

// exposeOrg publishes whether IAM holds an org by name. Mount calls it.
func exposeOrg() {
	cloud.Plane().Post("/iam/org",
		org,
		zip.WithOperationID(client.IAMOrg),
		zip.WithSummary("Whether IAM holds a live org by one exact name"))
}

// org answers whether IAM holds a live org named exactly in.Name. No row, or a
// deleted one, is Held false. The platform alone may ask: the name is an
// argument, so an org-scoped caller could otherwise probe which orgs exist.
func org(ctx context.Context, in *client.OrgIn) (*client.Org, error) {
	if cloud.Who(ctx).Org != authz.AdminOrg {
		return nil, zip.ErrForbidden("org: the platform reads it")
	}
	if in.Name == "" {
		return nil, zip.ErrBadRequest("org: no name")
	}
	db := DB()
	if db == nil {
		return nil, fmt.Errorf("org: identity store not open in the process that owns it")
	}
	o, err := iamstore.GetOrganizationByName(ctx, db, in.Name)
	if err != nil {
		return nil, fmt.Errorf("org: %w", err)
	}
	return &client.Org{Held: o != nil && !o.Deleted}, nil
}
