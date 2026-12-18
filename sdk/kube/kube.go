// Package kube states which Kubernetes namespaces belong to an org.
//
// An org reaches a namespace only because the platform DERIVED it for that org:
// tenant-<org> is its PaaS namespace (apps/platform, apps/provisioning) and
// ml-<org> its ML namespace (apps/ml), ml-<org>--<project> for a project other
// than the default. A namespace that merely shares an org's name is not that
// org's. zen, zoo, team, enso and hanzo are platform namespaces whatever an org
// is slugged, and a rule that matched the bare name, or an `<org>-` prefix,
// handed them to whoever registered the slug first.
//
// THE DELIMITER IS WHAT MAKES THE ML MAP INJECTIVE. An org slug is lowercase
// letters, digits and inner hyphens, so a single hyphen cannot separate it from
// a project: org acme's project foo and org acme-foo's default were both
// ml-acme-foo. `--` separates them, and an org that holds it gets no derived ML
// namespace. An org slug never starts or ends with a hyphen, and IAM refuses a
// NEW org whose name holds `--` (hanzoai/iam#95), so for every org that derives
// an ML namespace the FIRST `--` after the family prefix is the delimiter and the
// project after it reads back exactly, whatever it contains. An org that already
// holds `--` derives none, but a namespace made for it before the delimiter,
// ml-<a>--<b>, still reads back as org a's project b.
package kube

import (
	"strings"

	"hanzo.ai/cloud/sdk/principal"
)

const (
	tenant = "tenant-"
	ml     = "ml-"

	// Delimiter separates an org from what the platform derives inside it: a
	// project in an ML namespace, a venture in apps/guide's store.
	Delimiter = "--"
)

// Tenant is the PaaS namespace the platform derives for an already-sanitized
// org slug.
func Tenant(org string) string { return tenant + org }

// ML is the ML namespace the platform derives for an org's project: ml-<org>
// for the default project, ml-<org>--<project> for any other. ok is false for
// an org that is empty or holds the Delimiter, which has no derived ML
// namespace: its name would read back as another org's project.
func ML(org, project string) (ns string, ok bool) {
	if org == "" || strings.Contains(org, Delimiter) {
		return "", false
	}
	if principal.IsDefaultProject(project) {
		return ml + org, true
	}
	return ml + org + Delimiter + project, true
}

// Owner returns the org and project a derived namespace was made for, or two
// empty strings when ns is no derivation. A namespace with no project segment
// is the org's default project.
func Owner(ns string) (org, project string) {
	if rest, found := strings.CutPrefix(ns, tenant); found && rest != "" {
		return rest, principal.DefaultProject
	}
	rest, found := strings.CutPrefix(ns, ml)
	if !found {
		return "", ""
	}
	org, project, found = strings.Cut(rest, Delimiter)
	switch {
	case org == "" || found && project == "":
		return "", ""
	case !found:
		return org, principal.DefaultProject
	}
	return org, project
}

// Owns reports whether ns is a namespace the platform derived for org. org is
// an already-sanitized slug; an empty org owns nothing.
func Owns(ns, org string) bool {
	owner, _ := Owner(ns)
	return org != "" && owner == org
}

// Derived reports whether ns is in a family the platform derives per org. Such a
// name already belongs to the org it was derived for, so no org may claim it as
// its own directory by registering it as a slug.
func Derived(ns string) bool {
	return strings.HasPrefix(ns, tenant) || strings.HasPrefix(ns, ml)
}
