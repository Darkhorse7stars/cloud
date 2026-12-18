//go:build !linux

package sync

// release is a no-op where the kernel offers no way to drop a file's cached
// pages; the serving pod runs Linux.
func release(string) {}
