package kube

import "testing"

func TestOwnsOnlyWhatWasDerivedForTheOrg(t *testing.T) {
	for _, c := range []struct {
		ns, org string
		want    bool
	}{
		{"tenant-acme", "acme", true},
		{"ml-acme", "acme", true},
		{"ml-acme--foo", "acme", true},
		// A namespace that shares the org's name is not the org's.
		{"zen", "zen", false},
		{"zoo", "zoo", false},
		{"team", "team", false},
		{"enso", "enso", false},
		{"hanzo", "hanzo", false},
		// Nor is anything under an `<org>-` prefix.
		{"zen-gateway", "zen", false},
		{"tenant-acme", "tenant", false},
		{"ml-acme", "ml", false},
		{"tenant-acme-foo", "acme", false},
		{"ml-acme-foo", "acme", false},
		// acme's project is never read as another org's.
		{"ml-acme--foo", "acme-foo", false},
		// An empty org owns nothing, not even the bare family prefix.
		{"tenant-", "", false},
		{"ml---foo", "", false},
		{"", "", false},
	} {
		if got := Owns(c.ns, c.org); got != c.want {
			t.Errorf("Owns(%q, %q) = %v, want %v", c.ns, c.org, got, c.want)
		}
	}
}

func TestOwnerReadsBackTheOrgAndProject(t *testing.T) {
	for ns, want := range map[string][2]string{
		"tenant-acme":      {"acme", "default"},
		"ml-acme":          {"acme", "default"},
		"ml-acme-foo":      {"acme-foo", "default"},
		"ml-acme--foo":     {"acme", "foo"},
		"ml-acme--foo-bar": {"acme", "foo-bar"},
		"ml-acme--a--b":    {"acme", "a--b"},
		"ml-acme--":        {"", ""},
		"ml---foo":         {"", ""},
		"tenant-":          {"", ""},
		"zen":              {"", ""},
		"mlops":            {"", ""},
		"tenants":          {"", ""},
	} {
		if org, project := Owner(ns); org != want[0] || project != want[1] {
			t.Errorf("Owner(%q) = (%q, %q), want (%q, %q)", ns, org, project, want[0], want[1])
		}
	}
}

// The collision the single hyphen allowed: org acme's project foo and org
// acme-foo's default project were both ml-acme-foo.
func TestMLIsInjective(t *testing.T) {
	project, _ := ML("acme", "foo")
	def, _ := ML("acme-foo", "default")
	if project == def {
		t.Fatalf("org acme's project foo and org acme-foo's default are both %q", project)
	}
	for _, c := range []struct{ org, project string }{
		{"acme", ""}, {"acme", "default"}, {"acme", "foo"}, {"acme-foo", ""},
		{"acme", "foo-bar"}, {"acme-foo", "bar"}, {"acme", "a--b"}, {"a", "b--c"},
	} {
		ns, ok := ML(c.org, c.project)
		if !ok {
			t.Fatalf("ML(%q, %q) refused", c.org, c.project)
		}
		org, project := Owner(ns)
		want := c.project
		if want == "" {
			want = "default"
		}
		if org != c.org || project != want {
			t.Errorf("ML(%q, %q) = %q reads back as (%q, %q)", c.org, c.project, ns, org, project)
		}
	}
	// An org holding the delimiter would read back as another org's project.
	for _, org := range []string{"acme--foo", ""} {
		if ns, ok := ML(org, ""); ok {
			t.Errorf("ML(%q) = %q, want refused", org, ns)
		}
	}
}

func TestDerivedCoversEveryFamily(t *testing.T) {
	for _, ns := range []string{"tenant-acme", "tenant-maxpower", "ml-acme", "ml-acme--foo"} {
		if !Derived(ns) {
			t.Errorf("Derived(%q) = false, want true", ns)
		}
	}
	for _, ns := range []string{"acme", "zen", "mlops", "tenants", "hanzo"} {
		if Derived(ns) {
			t.Errorf("Derived(%q) = true, want false", ns)
		}
	}
}
