package session

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerPID is the process id the kernel recorded for the other end of c.
func peerPID(c *net.UnixConn) (int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var serr error
	if err := raw.Control(func(fd uintptr) {
		u, e := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if e != nil {
			serr = e
			return
		}
		pid = int(u.Pid)
	}); err != nil {
		return 0, err
	}
	return pid, serr
}
