package edge

import (
	"strings"
	"testing"
)

func TestCORSExposeHeadersIncludesAttributionAndIsDeduplicated(t *testing.T) {
	want := []string{
		"Retry-After",
		"WWW-Authenticate",
		"X-Request-Id",
		"X-Hanzo-Served",
		"X-Routed-Model",
		"X-Hanzo-Fallback",
		"X-Hanzo-Paid-By",
	}
	seen := map[string]bool{}
	for part := range strings.SplitSeq(CORSExposeHeaders, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			t.Fatalf("empty entry in CORSExposeHeaders: %q", CORSExposeHeaders)
		}
		if seen[name] {
			t.Fatalf("duplicate header %q in CORSExposeHeaders: %q", name, CORSExposeHeaders)
		}
		seen[name] = true
	}
	for _, h := range want {
		if !seen[strings.ToLower(h)] {
			t.Errorf("CORSExposeHeaders missing %q: %q", h, CORSExposeHeaders)
		}
	}
}
