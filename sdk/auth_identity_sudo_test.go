package cloud

import (
	"testing"
	"time"

	"hanzo.ai/authz"
)

// SuperAdmin is one predicate, and IAM states it on the row: the person lives in the
// admin org AND holds that org's admin flag (schema.User.SuperAdmin). IAM mints the
// flag as the role of the home membership, so a person of the admin org who is not its
// admin arrives as {admin, member}. Asking only for the home org admitted them, so a
// SuperAdmin demoted in IAM kept every platform gate here — billing transfer, the
// platform header the money paths trust — until their token expired.
func TestSudoNeedsTheAdminRoleOnTheHomeMembership(t *testing.T) {
	person := func(role authz.Role) *authz.Claims {
		c := &idClaims{Owner: authz.AdminOrg, Subject: "admin/ops", Issuer: testIssuer}
		c.Orgs = []authz.Membership{{Org: authz.AdminOrg, Role: role}}
		return &c.Claims
	}
	for _, role := range []authz.Role{authz.Member, "", "viewer"} {
		if sudo(person(role)) {
			t.Errorf("role %q: a person of the admin org without its admin role holds platform authority", role)
		}
	}
	for _, role := range []authz.Role{authz.Admin, authz.Owner} {
		if !sudo(person(role)) {
			t.Errorf("role %q: a SuperAdmin lost platform authority", role)
		}
	}
	// The cloud reading and the published one are one answer.
	c := machineClaims("hanzo-console", authz.AdminOrg, time.Now().Add(time.Hour))
	c.Type, c.Subject = "", "admin/z"
	for _, role := range []authz.Role{authz.Member, authz.Admin} {
		c.Orgs = []authz.Membership{{Org: authz.AdminOrg, Role: role}}
		if sudo(&c.Claims) != c.Claims.Sudo() {
			t.Errorf("role %q: sudo and authz.Claims.Sudo disagree", role)
		}
	}
}
