package confine

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Landlock is the kernel's own scoping of what a process may reach, and it is
// stricter than the seccomp filter where it exists: a filter cannot read the
// address a connect() names, so it cannot tell an abstract unix socket (shared
// with every process in the network namespace, the machine's own included under
// hostNetwork), or a socket file in someone else's directory, from the session.
//
//	ABI 6 (Linux 6.12): scope abstract unix sockets and signals to the process's own
//	      domain. A plugin cannot connect to an abstract socket made outside it, and
//	      cannot signal the host or a sibling.
//	ABI 9: a pathname unix socket is connected only if a rule grants it. The one rule
//	      is the host's session socket.
const (
	llCreateVersion   = 1 << 0
	llRulePathBeneath = 1

	llScopeAbstractUnix = 1 << 0
	llScopeSignal       = 1 << 1
	llResolveUnix       = 1 << 16
)

type llRuleset struct {
	handledFS  uint64
	handledNet uint64
	scoped     uint64
}

type llPathBeneath struct {
	allowed uint64
	parent  int32
	_       [4]byte
}

// Scope is what Scope reports: the Landlock ABI the kernel has (0 for none) and
// what was put on the process.
type Scope struct {
	ABI      int
	Abstract bool // abstract unix sockets outside the plugin cannot be reached
	Signals  bool // the plugin cannot signal a process outside it
	Paths    bool // a pathname unix socket other than the session's cannot be reached
}

// ABI is the kernel's Landlock version, 0 when there is none.
func ABI() int {
	v, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, llCreateVersion)
	if e != 0 {
		return 0
	}
	return int(v)
}

// Landlock restricts this process, and what it starts, as far as the kernel's
// Landlock goes: nothing on a kernel without it. allow are the unix socket files, or the directories of them, the plugin may
// connect to: the host's session socket and the plugin's own directory. It needs no_new_privs, which Apply sets.
func Landlock(allow ...string) (Scope, error) {
	s := Scope{ABI: ABI()}
	if s.ABI < 6 {
		return s, nil
	}
	rs := llRuleset{scoped: llScopeAbstractUnix | llScopeSignal}
	s.Abstract, s.Signals = true, true
	if s.ABI >= 9 {
		rs.handledFS = llResolveUnix
		s.Paths = true
	}
	fd, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&rs)), unsafe.Sizeof(rs), 0)
	if e != 0 {
		return Scope{ABI: s.ABI}, e
	}
	defer unix.Close(int(fd))
	if s.Paths {
		for _, p := range allow {
			f, err := os.OpenFile(p, unix.O_PATH, 0)
			if err != nil {
				continue // a path that is not there grants nothing
			}
			rule := llPathBeneath{allowed: llResolveUnix, parent: int32(f.Fd())}
			_, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, llRulePathBeneath, uintptr(unsafe.Pointer(&rule)), 0, 0, 0)
			f.Close()
			if e != 0 {
				return Scope{ABI: s.ABI}, e
			}
		}
	}
	if _, _, e := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); e != 0 {
		return Scope{ABI: s.ABI}, e
	}
	return s, nil
}
