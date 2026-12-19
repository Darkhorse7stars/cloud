// Copyright © 2026 Hanzo AI. MIT License.

package profile

import (
	"slices"
	"strings"
	"testing"

	"hanzo.ai/cloud/manifest"
)

func names(apps []manifest.App) []string {
	out := make([]string, len(apps))
	for i, a := range apps {
		out[i] = a.Name
	}
	return out
}

func TestResolve(t *testing.T) {
	catalog := []manifest.App{
		{Name: "pubsub"}, {Name: "kms"}, {Name: "iam"}, {Name: "base"}, {Name: "o11y"},
		{Name: "commerce"}, {Name: "s3"}, {Name: "project"}, {Name: "task"},
		{Name: "event"}, {Name: "settings"}, {Name: "sandbox"}, {Name: "ai"},
	}
	coreSet := []string{"kms", "iam", "base", "o11y", "s3", "project", "task", "event", "settings", "ai"}
	fullSet := names(catalog)

	for _, tc := range []struct {
		name    string
		p       Profile
		spec    string
		want    []string
		wantErr string
	}{
		{name: "core", p: Core, want: coreSet},
		{name: "full", p: Full, want: fullSet},
		{name: "core plus one", p: Core, spec: "+commerce", want: []string{"kms", "iam", "base", "o11y", "commerce", "s3", "project", "task", "event", "settings", "ai"}},
		{name: "full minus two", p: Full, spec: "-sandbox, -pubsub", want: []string{"kms", "iam", "base", "o11y", "commerce", "s3", "project", "task", "event", "settings", "ai"}},
		{name: "deltas both ways", p: Core, spec: "+sandbox -o11y", want: []string{"kms", "iam", "base", "s3", "project", "task", "event", "settings", "sandbox", "ai"}},
		{name: "explicit list replaces profile, catalog order", p: Full, spec: "ai,iam kms", want: []string{"kms", "iam", "ai"}},
		{name: "explicit list ignores core", p: Core, spec: "pubsub", want: []string{"pubsub"}},
		{name: "duplicates are idempotent", p: Core, spec: "+commerce,+commerce", want: []string{"kms", "iam", "base", "o11y", "commerce", "s3", "project", "task", "event", "settings", "ai"}},
		{name: "remove absent is a no-op", p: Core, spec: "-commerce", want: coreSet},
		{name: "blank spec", p: Core, spec: " , ", want: coreSet},
		{name: "unknown profile", p: Profile(9), wantErr: "unknown profile"},
		{name: "zero profile", p: 0, wantErr: "unknown profile"},
		{name: "unknown plugin in list", p: Core, spec: "iam,nope", wantErr: `unknown plugin "nope"`},
		{name: "unknown plugin in delta", p: Full, spec: "-nope", wantErr: `unknown plugin "nope"`},
		{name: "empty delta", p: Full, spec: "+", wantErr: `unknown plugin ""`},
		{name: "mixed list and delta", p: Core, spec: "iam,+s3", wantErr: "mixes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Resolve(catalog, tc.p, tc.spec)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Resolve error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if !slices.Equal(names(got), tc.want) {
				t.Fatalf("Resolve = %v, want %v", names(got), tc.want)
			}
		})
	}
}

func TestResolveCoreNeedsItsRows(t *testing.T) {
	if _, err := Resolve([]manifest.App{{Name: "iam"}}, Core, ""); err == nil || !strings.Contains(err.Error(), "catalog does not carry") {
		t.Fatalf("core over a catalog missing its rows: err = %v", err)
	}
}

func TestResolveDoesNotAliasCatalog(t *testing.T) {
	catalog := []manifest.App{{Name: "kms"}, {Name: "iam"}}
	got, err := Resolve(catalog, Full, "")
	if err != nil {
		t.Fatal(err)
	}
	got[0].Name = "changed"
	if catalog[0].Name != "kms" {
		t.Fatal("Resolve returned a slice aliasing the catalog")
	}
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		in   string
		def  Profile
		want Profile
		err  bool
	}{
		{"", Core, Core, false},
		{"", Full, Full, false},
		{"core", Full, Core, false},
		{" FULL ", Core, Full, false},
		{"lite", Core, 0, true},
	} {
		got, err := Parse(tc.in, tc.def)
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("Parse(%q, %s) = %s, %v; want %s, err=%v", tc.in, tc.def, got, err, tc.want, tc.err)
		}
	}
}

// TestCoreRowsExist pins the core set to the real catalog: every name is a
// row, and kms — the custody broker — stays out of process.
func TestCoreRowsExist(t *testing.T) {
	apps, err := Resolve(manifest.Apps, Core, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != len(core) {
		t.Fatalf("core resolved %d rows, want %d", len(apps), len(core))
	}
	for _, a := range apps {
		if a.Name == "kms" && a.Embedded {
			t.Fatal("kms must stay out of process")
		}
	}
}
