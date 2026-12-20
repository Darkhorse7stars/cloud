package host

import (
	"testing"
)

func TestParseProcPPID(t *testing.T) {
	cases := []struct {
		name string
		stat string
		want int
		ok   bool
	}{
		{"normal", "165 (compute) S 1 1 1 0 -1 4194304", 1, true},
		{"comm with parens and spaces", "42 (my (app) v2) R 77 77 1", 77, true},
		{"missing rparen", "165 compute S 1", 0, false},
		{"zero ppid", "1 (cloud) S 0 1", 0, false},
		{"truncated", "165 (x) S", 0, false},
	}
	for _, tc := range cases {
		got, ok := parseProcPPID(tc.stat)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("%s: got (%d, %v), want (%d, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestMatchSpawnedApp(t *testing.T) {
	if name, ok := matchSpawnedApp("compute"); !ok || name != "compute" {
		t.Fatalf("expected spawned app compute to match, got (%q, %v)", name, ok)
	}
	if name, ok := matchSpawnedApp("not-a-real-app"); ok {
		t.Fatalf("expected unknown app to fail, got (%q, %v)", name, ok)
	}
	if name, ok := matchSpawnedApp("confine"); ok {
		t.Fatalf("expected launcher confine to fail, got (%q, %v)", name, ok)
	}
}
