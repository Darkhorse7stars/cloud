package confine

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	seccompSetModeFilter = 1
	filterTSync          = 1 << 0
	filterNewListener    = 1 << 3
	filterTSyncESRCH     = 1 << 4
)

type sockFprog struct {
	len    uint16
	_      [6]byte
	filter unsafe.Pointer
}

// Apply puts the block on this process and every thread and descendant of it, for
// good: no_new_privs, so nothing it runs can gain what the filter would stop; then
// the filter on all threads at once. It returns the notification descriptor the host
// reads refusals from, or -1 when the kernel has none, in which case the refusals
// still hold and only the host's count of them is lost.
func Apply() (listener int, err error) {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return -1, fmt.Errorf("confine: no_new_privs: %w", err)
	}
	fd, err := install(retNotify, filterTSync|filterTSyncESRCH|filterNewListener)
	if err == nil {
		return fd, nil
	}
	// A kernel that does not know a notification listener (before 5.7, or a
	// sandbox that does not provide one) takes the same filter with the refusal
	// answered in the filter.
	if !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EPERM) {
		return -1, err
	}
	if _, err := install(retErrno|uint32(unix.EPERM), filterTSync); err != nil {
		return -1, err
	}
	return -1, nil
}

func install(deny uint32, flags uintptr) (int, error) {
	p, err := program(deny)
	if err != nil {
		return -1, err
	}
	raw := marshal(p)
	prog := sockFprog{len: uint16(len(p)), filter: unsafe.Pointer(&raw[0])}
	r, _, e := unix.Syscall(unix.SYS_SECCOMP, seccompSetModeFilter, flags, uintptr(unsafe.Pointer(&prog)))
	if e != 0 {
		return -1, fmt.Errorf("confine: seccomp: %w", e)
	}
	if flags&filterNewListener == 0 {
		return -1, nil
	}
	return int(r), nil
}

// Tidy closes every descriptor above 2 except keep, and replaces a socket among 0, 1
// and 2 with /dev/null: a connection the host did not mean to hand over is not a
// way out. The launcher does it before the plugin runs.
func Tidy(keep ...int) error {
	for fd := 0; fd <= 2; fd++ {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFSOCK {
			continue
		}
		null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		err = unix.Dup2(int(null.Fd()), fd)
		null.Close()
		if err != nil {
			return err
		}
	}
	// Close ranges between the descriptors to keep.
	lo := 3
	for _, k := range sortedAbove(keep, 2) {
		if k > lo {
			if err := closeRange(lo, k-1); err != nil {
				return err
			}
		}
		lo = k + 1
	}
	return closeRange(lo, 1<<31-1)
}

func sortedAbove(in []int, floor int) []int {
	var out []int
	for _, v := range in {
		if v > floor {
			out = append(out, v)
		}
	}
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func closeRange(lo, hi int) error {
	if err := unix.CloseRange(uint(lo), uint(hi), 0); err == nil {
		return nil
	}
	// Before 5.9: close what /proc says is open.
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, e := range ents {
		var n int
		if _, err := fmt.Sscan(e.Name(), &n); err == nil && n >= lo && n <= hi {
			unix.Close(n)
		}
	}
	return nil
}
