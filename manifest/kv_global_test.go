package manifest

import (
	"slices"
	"testing"
)

// The global list is what is left of the spaces whose keys are not yet built from the
// verified request. It only shrinks: every entry is a space some app owns now, it is never
// longer than it was when the default was inverted, and an app the manifest does not know
// has none.
func TestKVGlobalSpacesOnlyShrink(t *testing.T) {
	const inverted = 150
	if len(kvGlobalSpaces) > inverted {
		t.Fatalf("%d global spaces, %d when the default was inverted: the list only shrinks", len(kvGlobalSpaces), inverted)
	}
	owned := map[string]bool{}
	for _, a := range Apps {
		for _, n := range KVSpaces(a.Name) {
			owned[n] = true
		}
	}
	for _, n := range kvGlobalSpaces {
		if !owned[n] {
			t.Errorf("%q is a global space and no app owns it: drop it", n)
		}
	}
	if got := KVGlobal("an-app-nobody-listed"); len(got) != 0 {
		t.Errorf("an unknown app has global spaces %v", got)
	}
	for _, a := range Apps {
		for _, n := range KVGlobal(a.Name) {
			if !slices.Contains(KVSpaces(a.Name), n) {
				t.Errorf("%s is given global space %q it does not own", a.Name, n)
			}
		}
	}
}

func TestOnlyTheAppsThatHoldTheirOwnKVKeepItsAddress(t *testing.T) {
	t.Setenv("KV_URL", "zap+pq://kv:9653")
	t.Setenv("ZIP_RUNTIME_DIR", t.TempDir())
	for _, a := range Apps {
		got := a.kvEnv()
		if slices.Contains(kvDirectApps, a.Name) {
			if got != nil {
				t.Errorf("%s holds its own KV connection and was handed %v", a.Name, got)
			}
			continue
		}
		if len(got) != 1 || got[0] != "KV_URL="+kvMarker {
			t.Errorf("%s was handed %v, want the marker", a.Name, got)
		}
	}
	for _, n := range kvDirectApps {
		if _, ok := Named(n); !ok {
			t.Errorf("%s is listed as holding its own KV and is not an app", n)
		}
	}
}
