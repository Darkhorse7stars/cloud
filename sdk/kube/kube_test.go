package kube

import "testing"

func TestOwnsOnlyWhatWasDerivedForTheOrg(t *testing.T) {
	for _, c := range []struct {
		ns, org string
		want    bool
	}{
		{"tenant-acme", "acme", true},
		{"ml-acme", "acme", true},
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
		// An empty org owns nothing, not even the bare family prefix.
		{"tenant-", "", false},
		{"", "", false},
	} {
		if got := Owns(c.ns, c.org); got != c.want {
			t.Errorf("Owns(%q, %q) = %v, want %v", c.ns, c.org, got, c.want)
		}
	}
}

func TestOwnerReadsOnlyTheDerivedFamilies(t *testing.T) {
	for ns, want := range map[string]string{
		"tenant-acme": "acme",
		"ml-acme":     "acme",
		"ml-acme-foo": "acme-foo",
		"zen":         "",
		"hanzo":       "",
		"mlops":       "",
		"tenants":     "",
	} {
		if got := Owner(ns); got != want {
			t.Errorf("Owner(%q) = %q, want %q", ns, got, want)
		}
	}
}

func TestDerivedCoversEveryFamily(t *testing.T) {
	for _, ns := range []string{"tenant-acme", "tenant-maxpower", "ml-acme", "ml-acme-foo"} {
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
