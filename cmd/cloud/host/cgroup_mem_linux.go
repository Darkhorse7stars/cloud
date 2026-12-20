//go:build linux

package host

// detectCgroupMemoryLimitBytes reads the container memory limit from Linux
// cgroup v2 (/sys/fs/cgroup/memory.max) with cgroup v1 fallback.
func detectCgroupMemoryLimitBytes() (int64, bool) {
	return readCgroupMemoryLimitFromPaths(cgroupV2MemoryMaxPath, cgroupV1MemoryLimitPath)
}
