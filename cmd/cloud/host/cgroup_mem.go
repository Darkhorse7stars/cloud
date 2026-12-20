package host

import (
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	cgroupV2MemoryMaxPath   = "/sys/fs/cgroup/memory.max"
	cgroupV1MemoryLimitPath = "/sys/fs/cgroup/memory/memory.limit_in_bytes"
	memoryRequestEnvKey     = "CLOUD_MEMORY_REQUEST_MIB"
	goMemLimitEnvKey        = "GOMEMLIMIT"
	bytesPerMiB             = 1024 * 1024
	// cgroupUnlimitedThreshold filters kernel "no limit" sentinels (e.g.
	// cgroup v1 9223372036854771712 ~= 8 EiB).
	cgroupUnlimitedThreshold = int64(1) << 60
)

// parseCgroupMemoryLimit parses a cgroup v2 memory.max or cgroup v1
// memory.limit_in_bytes file body. Returns (bytes, true) only for a finite
// positive limit; "max", empty, malformed, <= 0, or >= 1<<60 return (0, false).
func parseCgroupMemoryLimit(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 || v >= cgroupUnlimitedThreshold {
		return 0, false
	}
	return v, true
}

// readCgroupMemoryLimitFromPaths checks cgroup v2 memory.max first and falls
// back to cgroup v1 memory.limit_in_bytes.
func readCgroupMemoryLimitFromPaths(v2Path, v1Path string) (int64, bool) {
	for _, p := range []string{v2Path, v1Path} {
		if p == "" {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if v, ok := parseCgroupMemoryLimit(string(b)); ok {
			return v, true
		}
	}
	return 0, false
}

// applyAutoMemoryDefaults auto-detects the container cgroup v2/v1 memory limit
// on Linux when CLOUD_MEMORY_REQUEST_MIB is unset so manifest.Warm(),
// manifest.MemoryBudgetBytes(), manifest.TurnPinned(), and spawned child
// processes self-tune with zero environment configuration. When GOMEMLIMIT is
// also unset, sets a soft Go memory limit at 85% of the detected cgroup limit.
func applyAutoMemoryDefaults() (detectedMiB int64, applied bool) {
	return applyAutoMemoryDefaultsWith(detectCgroupMemoryLimitBytes, debug.SetMemoryLimit)
}

func applyAutoMemoryDefaultsWith(detect func() (int64, bool), setMemLimit func(int64) int64) (int64, bool) {
	limitBytes, ok := detect()
	if !ok || limitBytes < bytesPerMiB {
		return 0, false
	}
	mib := limitBytes / bytesPerMiB
	applied := false
	if strings.TrimSpace(os.Getenv(memoryRequestEnvKey)) == "" {
		_ = os.Setenv(memoryRequestEnvKey, strconv.FormatInt(mib, 10))
		applied = true
	}
	if strings.TrimSpace(os.Getenv(goMemLimitEnvKey)) == "" && setMemLimit != nil {
		if soft := limitBytes * 85 / 100; soft > 0 {
			setMemLimit(soft)
		}
	}
	return mib, applied
}
