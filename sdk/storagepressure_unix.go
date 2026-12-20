//go:build !windows

package cloud

import "syscall"

func fsCapacity(target string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(target, &st); err != nil {
		return 0, 0, err
	}
	return st.Bavail * uint64(st.Bsize), st.Blocks * uint64(st.Bsize), nil
}
