package manifest

import (
	"slices"
	"strings"
	"testing"
)

// The list of apps that still have a network of their own only shrinks: its length
// is the ceiling, the ceiling is lowered by hand when an app leaves, and a longer
// list fails here. An app that needs a destination is given an egress row, or a
// service on the session; it is not added to the list.
func TestTheListOfAppsWithANetworkOnlyShrinks(t *testing.T) {
	if len(Network) > ceiling {
		t.Fatalf("%d apps have a network of their own, the ceiling is %d: a new app has no network. Give it an Egress row, or the host service it needs.", len(Network), ceiling)
	}
	if len(Network) < ceiling {
		t.Fatalf("%d apps are listed and the ceiling is still %d: lower the ceiling in network.go to %d", len(Network), ceiling, len(Network))
	}
}

func TestEveryListedAppIsAProcessThatNeedsSomethingNamed(t *testing.T) {
	services := []string{ViaEgress, ViaSQL, ViaKV, ViaDatastore, ViaObject, ViaBus, ViaMail, ViaGit, ViaHost}
	byName := map[string]App{}
	for _, a := range Apps {
		byName[a.Name] = a
	}
	for name, r := range Network {
		a, ok := byName[name]
		switch {
		case !ok:
			t.Errorf("%s is listed and is not an app", name)
		case a.Embedded || a.Coresident:
			t.Errorf("%s runs inside the host, not as a process the block starts; it has no line here", name)
		}
		if !slices.Contains(services, r.Via) {
			t.Errorf("%s: %q is not a host service", name, r.Via)
		}
		if r.Owner == "" || strings.ContainsAny(r.Owner, " \t") {
			t.Errorf("%s: %q is not an owner's login; every exemption names who answers for removing it", name, r.Owner)
		}
		if len(r.To) == 0 {
			t.Errorf("%s: says what it waits for and not what it dials", name)
		}
		if _, ok := Egress[name]; ok {
			t.Errorf("%s has an egress policy; it no longer needs a line here", name)
		}
	}
}
