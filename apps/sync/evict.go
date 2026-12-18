package sync

import (
	"io/fs"
	"path/filepath"
	"time"
)

// evict.go keeps what a transfer WROTE out of the serving pod's page cache.
//
// A fetch writes a pack and its index into the transit repository, and the
// kernel keeps those pages in the pod's cgroup until pressure reclaims them —
// gigabytes after a few large syncs, charged to the process serving the API,
// for bytes nothing reads soon: the next advance negotiates against the refs
// and reads only what it needs. So once a transfer returns, the files it
// wrote are flushed and their cached pages released ([release], per platform).
//
// Only files written since the transfer began are touched, so the cost is the
// size of the transfer rather than the size of the repository.

// evict releases the cached pages of every file under dir written at or after
// since. A failure is not reported: it leaves the pages where they were, which
// the kernel reclaims on its own schedule.
func evict(dir string, since time.Time) {
	for _, p := range written(dir, since) {
		release(p)
	}
}

// written lists the files under dir whose contents changed at or after since.
func written(dir string, since time.Time) []string {
	var out []string
	_ = filepath.WalkDir(filepath.Join(dir, "objects"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil && !fi.ModTime().Before(since) {
			out = append(out, p)
		}
		return nil
	})
	return out
}
