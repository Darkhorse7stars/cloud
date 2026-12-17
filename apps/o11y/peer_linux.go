package o11y

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerCred is the process and user the kernel recorded for the other end of c.
func peerCred(c *net.UnixConn) (pid, uid int, err error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var serr error
	if err := raw.Control(func(fd uintptr) {
		u, e := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if e != nil {
			serr = e
			return
		}
		pid, uid = int(u.Pid), int(u.Uid)
	}); err != nil {
		return 0, 0, err
	}
	return pid, uid, serr
}
