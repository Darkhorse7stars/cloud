package platform

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hanzo.ai/cloud/internal/sqltest"
)

// An org slugged like a namespace the platform derived for ANOTHER org owns
// nothing there. ml-<org> is apps/ml's per-org namespace, the same shadow as
// tenant-<org>: an org registered as `ml-acme` may neither claim acme's ML
// namespace as its directory nor read it.
func TestTheMLFamilyIsNotClaimableByName(t *testing.T) {
	if !reserved("ml-acme") {
		t.Error(`reserved("ml-acme") = false: an org slugged ml-acme could claim acme's ML namespace`)
	}
	if owns("ml-acme", "ml-acme", nil) {
		t.Error(`owns("ml-acme", "ml-acme") = true: an org read another org's ML namespace by name`)
	}
	if got := owner("ml-acme"); got != "acme" {
		t.Errorf(`owner("ml-acme") = %q, want "acme", the org it was derived for`, got)
	}
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		if got, err := resolveOrg("ml-acme", "", false); err == nil {
			t.Errorf("an org admin of ml-acme resolved to directory %q, acme's ML namespace", got)
		}
	})
}

// The delivery board, end to end: an org slugged `zen` reads none of the
// platform's zen namespace and still reads the namespace derived for it.
func TestCDConfinementShowsZenOnlyItsOwnNamespace(t *testing.T) {
	s := fakeCDService(
		cdAppObj("zen", "zen", platformProject),
		cdAppObj("zen-engine", "zen-engine", platformProject),
		cdAppObj("zen-site", "tenant-zen", "tenant-zen"),
	)
	got, err := cdApps(s, context.Background(), orgAdmin("zen"))
	if err != nil {
		t.Fatalf("cdApps: %v", err)
	}
	if len(got) != 1 || got[0].Name != "zen-site" {
		t.Fatalf("org zen read %+v, want only zen-site in tenant-zen", got)
	}
}

// stamped is a Namespace cloud created for org, carrying its hanzo.ai/org stamp.
func stamped(name, org string) *unstructured.Unstructured {
	ns := nsObj(name)
	ns.SetLabels(map[string]string{orgAnnotation: org})
	return ns
}

// A bare namespace is an org's only when cloud stamped it for that org. Named
// alike is not enough: zerocopy-app holds a platform pull secret and no org
// stamp, so an org registered as zerocopy-app reads nothing there, and neither
// does one whose namespace is unstamped or stamped for another org.
func TestABareNamespaceNeedsTheCloudStamp(t *testing.T) {
	for _, ns := range []string{"zerocopy-app", "microvm-canary"} {
		if !reserved(ns) {
			t.Errorf("reserved(%q) = false: an org registered as it would claim the platform's namespace", ns)
		}
	}
	s := fakeCDService(
		nsObj("zerocopy-app"), stamped("acme", "acme"), nsObj("globex"), stamped("initech", "acme"),
		cdAppObj("zerocopy-app", "zerocopy-app", platformProject),
		cdAppObj("acme-web", "acme", "acme"),
		cdAppObj("globex-web", "globex", "globex"),
		cdAppObj("initech-web", "initech", "initech"),
	)
	for org, want := range map[string]string{"zerocopy-app": "", "globex": "", "initech": "", "acme": "acme-web"} {
		got, err := cdApps(s, context.Background(), orgAdmin(org))
		if err != nil {
			t.Fatalf("cdApps(%s): %v", org, err)
		}
		if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || got[0].Name != want) {
			t.Errorf("org %s read %+v on the delivery board, want %q", org, got, want)
		}
	}

	all := []string{"zerocopy-app", "acme", "globex", "initech"}
	stamp := namespaceStamps(s, context.Background())
	for org, want := range map[string]string{"zerocopy-app": "", "globex": "", "initech": "", "acme": "acme"} {
		got := scopeNamespaces(all, stamp, orgAdmin(org))
		if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || got[0] != want) {
			t.Errorf("org %s was scoped to %v on the fleet board, want %q", org, got, want)
		}
	}
}
