// Copyright © 2026 Hanzo AI. MIT License.

package flags

import "testing"

// The two production beta sites are registered as ordinary principal switches,
// and staff coverage comes from the ONE beta.* rule in access.go (staffed) —
// not from a second list here. IAM reads these keys by the redirect host.
func TestBetas_GateSitesAreRegisteredAndStaffed(t *testing.T) {
	for _, tc := range []struct {
		key   string
		label string
	}{
		{BetaKey("bot"), "Bot"},
		{BetaKey("team"), "Team"},
	} {
		d, ok := lookupDef(tc.key)
		if !ok {
			t.Fatalf("%s is not registered; add it to Betas", tc.key)
		}
		if !d.Principal || d.Category != "Beta" || d.Label != tc.label || d.Type != TypeBool || d.Default != "false" {
			t.Fatalf("%s definition = %+v, want a Beta principal bool default false labelled %q", tc.key, d, tc.label)
		}
		if !staffed(tc.key) {
			t.Fatalf("staffed(%q) = false: a SuperAdmin would not pass the site gate", tc.key)
		}
	}
}

func TestBetas_NoDuplicateIDs(t *testing.T) {
	seen := make(map[string]struct{}, len(Betas))
	for _, b := range Betas {
		if b.ID == "" || b.Name == "" {
			t.Fatalf("invalid beta entry: %+v", b)
		}
		if _, dup := seen[b.ID]; dup {
			t.Fatalf("duplicate beta id %q in Betas", b.ID)
		}
		seen[b.ID] = struct{}{}
	}
}

func TestBetas_HIP1418CatalogBetaAppsRegisteredAndStaffed(t *testing.T) {
	hip1418BetaIDs := []string{
		"agents", "models", "memory", "search", "knowledge", "voice", "translate",
		"docs", "sheets", "slides", "pdf", "notes", "whiteboard", "forms", "publish", "reader",
		"mail", "calendar", "contacts", "tasks", "drive", "browser", "passwords", "journal", "budget",
		"image", "photo", "vector", "draw", "brand", "fonts", "assets",
		"film", "effects", "clips", "sound", "dj", "animate", "podcast", "stream", "transcribe",
		"editor", "git", "api", "database", "notebook", "deploy", "cloud",
		"auto", "jobs", "integrations", "mods", "builder", "monitor", "approvals", "scheduler",
		"crm", "commerce", "pos", "marketing", "campaigns", "social", "support", "booking", "sales",
		"projects", "hr", "recruit", "legal", "sign", "company", "captable", "fundraise",
		"accounting", "finance", "billing", "payments", "treasury", "insights", "erp", "supply", "data",
		"train", "eval", "3d", "cad", "games", "simulate", "maps",
		"cyber",
	}
	for _, id := range hip1418BetaIDs {
		key := BetaKey(id)
		d, ok := lookupDef(key)
		if !ok {
			t.Fatalf("%s is not registered; add %q to Betas", key, id)
		}
		if !d.Principal || d.Category != "Beta" || d.Type != TypeBool || d.Default != "false" {
			t.Fatalf("%s definition = %+v, want Beta principal bool default false", key, d)
		}
		if !staffed(key) {
			t.Fatalf("staffed(%q) = false", key)
		}
	}
}
