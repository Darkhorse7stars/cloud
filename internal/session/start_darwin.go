package session

import (
	"time"

	"golang.org/x/sys/unix"
)

// procStart is when process pid started.
func procStart(pid int) (time.Time, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return time.Time{}, err
	}
	t := k.Proc.P_starttime
	return time.Unix(int64(t.Sec), int64(t.Usec)*1000), nil
}
