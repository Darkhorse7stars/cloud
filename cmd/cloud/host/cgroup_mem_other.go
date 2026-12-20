//go:build !linux

package host

// detectCgroupMemoryLimitBytes is a no-op outside Linux (Darwin/Windows);
// callers fall back cleanly to CLOUD_MEMORY_REQUEST_MIB or manifest defaults.
func detectCgroupMemoryLimitBytes() (int64, bool) {
	return 0, false
}
