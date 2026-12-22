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

func TestDevLoopbackAllowed_StrictAllowlist(t *testing.T) {
	t.Run("refuses unset and non-dev CLOUD_ENV even when dev flags are 1", func(t *testing.T) {
		for _, envVal := range []string{"", "mainnet", "prod", "production", "staging", "canary", "preview", "MAINNET"} {
			t.Setenv("IAM_DEV_HOST_RELATIVE", "1")
			t.Setenv("IAM_DEV_BOOTSTRAP", "1")
			t.Setenv("CLOUD_ENV", envVal)
			if DevLoopbackAllowed() {
				t.Errorf("DevLoopbackAllowed() with CLOUD_ENV=%q = true, want false", envVal)
			}
		}
	})

	t.Run("allows only explicit dev/local/test with dev flag set", func(t *testing.T) {
		for _, flag := range []string{"IAM_DEV_HOST_RELATIVE", "IAM_DEV_BOOTSTRAP"} {
			for _, envVal := range []string{"dev", "local", "test", "DEV", "Local", "TEST"} {
				t.Setenv("IAM_DEV_HOST_RELATIVE", "")
				t.Setenv("IAM_DEV_BOOTSTRAP", "")
				t.Setenv(flag, "1")
				t.Setenv("CLOUD_ENV", envVal)
				if !DevLoopbackAllowed() {
					t.Errorf("DevLoopbackAllowed() with %s=1 CLOUD_ENV=%q = false, want true", flag, envVal)
				}
			}
		}
	})

	t.Run("refuses dev/local/test when neither dev flag is 1", func(t *testing.T) {
		for _, envVal := range []string{"dev", "local", "test"} {
			t.Setenv("IAM_DEV_HOST_RELATIVE", "")
			t.Setenv("IAM_DEV_BOOTSTRAP", "0")
			t.Setenv("CLOUD_ENV", envVal)
			if DevLoopbackAllowed() {
				t.Errorf("DevLoopbackAllowed() without dev flag and CLOUD_ENV=%q = true, want false", envVal)
			}
		}
	})
}
