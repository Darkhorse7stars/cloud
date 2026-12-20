package session

import (
	"bytes"
	"time"

	"golang.org/x/sys/unix"
)

// procInfo returns when process pid started, its kernel-attested parent pid,
// and its executable path from the Darwin kernel.
func procInfo(pid int) (time.Time, int, string, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return time.Time{}, 0, "", err
	}
	t := k.Proc.P_starttime
	start := time.Unix(int64(t.Sec), int64(t.Usec)*1000)
	ppid := int(k.Eproc.Ppid)
	return start, ppid, procExeDarwin(pid), nil
}

// procExeDarwin extracts the kernel-recorded executable path from
// KERN_PROCARGS2 (4-byte argc followed by the NUL-terminated exec_path).
func procExeDarwin(pid int) string {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) <= 4 {
		return ""
	}
	rest := raw[4:]
	if i := bytes.IndexByte(rest, 0); i > 0 {
		return string(rest[:i])
	}
	return ""
}
