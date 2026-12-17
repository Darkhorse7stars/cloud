// Package kube states which Kubernetes namespaces belong to an org.
//
// An org reaches a namespace only because the platform DERIVED it for that org:
// tenant-<org> is its PaaS namespace (apps/platform, apps/provisioning) and
// ml-<org> its ML namespace (apps/ml). A namespace that merely shares an org's
// name is not that org's. zen, zoo, team, enso and hanzo are platform namespaces
// whatever an org is slugged, and a rule that matched the bare name, or an
// `<org>-` prefix, handed them to whoever registered the slug first.
//
// A name is read as the namespace derived for ONE org, so ml-acme-foo is org
// acme-foo's, never org acme's project foo. apps/ml composes ml-<org>-<project>
// for a non-default project, and that name collides with another org's default
// namespace; no rule over the name can tell the two apart, so none is attempted.
package kube

import "strings"

const (
	tenant = "tenant-"
	ml     = "ml-"
)

// Tenant is the PaaS namespace the platform derives for an already-sanitized
// org slug.
func Tenant(org string) string { return tenant + org }

// Owner returns the org a derived namespace was made for, or "" when ns is in
// no derived family.
func Owner(ns string) string {
	for _, family := range []string{tenant, ml} {
		if org, found := strings.CutPrefix(ns, family); found {
			return org
		}
	}
	return ""
}

// Owns reports whether ns is a namespace the platform derived for org. org is
// an already-sanitized slug; an empty org owns nothing.
func Owns(ns, org string) bool { return org != "" && Owner(ns) == org }

// Derived reports whether ns is in a family the platform derives per org. Such a
// name already belongs to the org it was derived for, so no org may claim it as
// its own directory by registering it as a slug.
func Derived(ns string) bool {
	return strings.HasPrefix(ns, tenant) || strings.HasPrefix(ns, ml)
}
