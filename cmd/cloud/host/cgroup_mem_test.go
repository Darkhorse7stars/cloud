package host

import (
	"os"
	"path/filepath"
	"testing"

	"hanzo.ai/cloud/manifest"
)

func TestParseCgroupMemoryLimit(t *testing.T) {
	cases := []struct {
		raw    string
		want   int64
		wantOK bool
	}{
		{"6442450944\n", 6442450944, true},
		{"  8589934592  ", 8589934592, true},
		{"max\n", 0, false},
		{"", 0, false},
		{"0", 0, false},
		{"-1024", 0, false},
		{"not-a-number", 0, false},
		{"9223372036854771712", 0, false}, // cgroup v1 unlimited sentinel
	}
	for _, tc := range cases {
		got, ok := parseCgroupMemoryLimit(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("parseCgroupMemoryLimit(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestReadCgroupMemoryLimitFromPaths(t *testing.T) {
	dir := t.TempDir()
	v2 := filepath.Join(dir, "memory.max")
	v1 := filepath.Join(dir, "memory.limit_in_bytes")

	// cgroup v2 finite limit takes precedence.
	if err := os.WriteFile(v2, []byte("4294967296\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v1, []byte("2147483648\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := readCgroupMemoryLimitFromPaths(v2, v1)
	if !ok || got != 4294967296 {
		t.Fatalf("v2 finite => (%d, %v), want (4294967296, true)", got, ok)
	}

	// cgroup v2 "max" falls back cleanly to cgroup v1 finite limit.
	if err := os.WriteFile(v2, []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok = readCgroupMemoryLimitFromPaths(v2, v1)
	if !ok || got != 2147483648 {
		t.Fatalf("v2 max + v1 finite => (%d, %v), want (2147483648, true)", got, ok)
	}

	// Both unlimited => (0, false).
	if err := os.WriteFile(v1, []byte("9223372036854771712\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := readCgroupMemoryLimitFromPaths(v2, v1); ok || got != 0 {
		t.Fatalf("both unlimited => (%d, %v), want (0, false)", got, ok)
	}
}

func TestApplyAutoMemoryDefaults(t *testing.T) {
	t.Run("populates_request_and_gomemlimit_when_unset", func(t *testing.T) {
		t.Setenv(memoryRequestEnvKey, "")
		t.Setenv(goMemLimitEnvKey, "")

		var capturedSoft int64
		eightGiB := int64(8) * 1024 * 1024 * 1024
		mib, applied := applyAutoMemoryDefaultsWith(
			func() (int64, bool) { return eightGiB, true },
			func(v int64) int64 { capturedSoft = v; return v },
		)
		if !applied || mib != 8192 {
			t.Fatalf("got (mib=%d, applied=%v), want (8192, true)", mib, applied)
		}
		if got := os.Getenv(memoryRequestEnvKey); got != "8192" {
			t.Fatalf("CLOUD_MEMORY_REQUEST_MIB=%q, want 8192", got)
		}
		if wantSoft := eightGiB * 85 / 100; capturedSoft != wantSoft {
			t.Fatalf("soft GOMEMLIMIT=%d, want %d", capturedSoft, wantSoft)
		}
		if got := manifest.MemoryBudgetBytes(); got != eightGiB {
			t.Fatalf("manifest.MemoryBudgetBytes()=%d, want %d", got, eightGiB)
		}
	})

	t.Run("preserves_explicit_env_overrides", func(t *testing.T) {
		t.Setenv(memoryRequestEnvKey, "4096")
		t.Setenv(goMemLimitEnvKey, "3GiB")

		var called bool
		mib, applied := applyAutoMemoryDefaultsWith(
			func() (int64, bool) { return 8 * 1024 * 1024 * 1024, true },
			func(v int64) int64 { called = true; return v },
		)
		if applied || mib != 8192 {
			t.Fatalf("explicit env must not be overwritten: mib=%d applied=%v", mib, applied)
		}
		if got := os.Getenv(memoryRequestEnvKey); got != "4096" {
			t.Fatalf("CLOUD_MEMORY_REQUEST_MIB=%q, want 4096", got)
		}
		if called {
			t.Fatal("SetMemoryLimit must not run when GOMEMLIMIT is explicitly set")
		}
	})

	t.Run("fallback_when_cgroup_unavailable", func(t *testing.T) {
		t.Setenv(memoryRequestEnvKey, "")
		t.Setenv(goMemLimitEnvKey, "")

		mib, applied := applyAutoMemoryDefaultsWith(
			func() (int64, bool) { return 0, false },
			func(int64) int64 { t.Fatal("SetMemoryLimit must not run without cgroup limit"); return 0 },
		)
		if applied || mib != 0 {
			t.Fatalf("no cgroup => (0, false), got (%d, %v)", mib, applied)
		}
		if got := os.Getenv(memoryRequestEnvKey); got != "" {
			t.Fatalf("CLOUD_MEMORY_REQUEST_MIB must remain unset, got %q", got)
		}
	})
}
