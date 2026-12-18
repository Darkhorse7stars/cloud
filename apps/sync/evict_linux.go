package sync

import (
	"os"

	"golang.org/x/sys/unix"
)

// release writes path's dirty pages out, then asks the kernel to drop them.
// POSIX_FADV_DONTNEED skips pages still dirty, hence the sync first.
func release(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	if unix.Fdatasync(int(f.Fd())) == nil {
		_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
	}
}
