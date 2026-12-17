package platform

import (
	"context"
	"testing"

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
	if owns("ml-acme", "ml-acme") {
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
