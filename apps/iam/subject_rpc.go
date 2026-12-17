// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"fmt"
	"strings"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	iamstore "hanzo.ai/iam/pkg/store"
	"zap-proto.io/zip"
)

// exposeSubject publishes one subject as IAM holds it. Mount calls it.
func exposeSubject() {
	cloud.Plane().Post("/iam/subject",
		subject,
		zip.WithOperationID(client.IAMSubject),
		zip.WithSummary("One subject as IAM holds it: whether it is held, and whether it is forbidden sign-in"))
}

// subject answers whether IAM holds a live record for in.Subject and whether it
// forbids that subject sign-in. No record, or a deleted one, is Held false. The
// platform alone may ask: a subject is an argument here, so an org-scoped caller
// could otherwise test anyone's.
func subject(ctx context.Context, in *client.SubjectIn) (*client.Lapse, error) {
	if cloud.Who(ctx).Org != authz.AdminOrg {
		return nil, zip.ErrForbidden("subject: the platform reads it")
	}
	sub := strings.TrimSpace(in.Subject)
	if sub == "" {
		return nil, zip.ErrBadRequest("subject: no subject")
	}
	db := DB()
	if db == nil {
		return nil, fmt.Errorf("subject: identity store not open in the process that owns it")
	}
	u, err := iamstore.GetUserBySubject(ctx, db, sub)
	if err != nil {
		return nil, fmt.Errorf("subject: %w", err)
	}
	if u == nil || u.IsDeleted {
		return &client.Lapse{}, nil
	}
	return &client.Lapse{Held: true, Forbidden: u.IsForbidden}, nil
}
