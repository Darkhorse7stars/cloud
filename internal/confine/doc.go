// Package confine is the block on a plugin's network: a plugin process may talk to
// its host over the session's unix socket and to nothing else.
//
// The host does not ask the plugin to behave. It starts every plugin through the
// launcher (cmd/confine), which puts the block on the process and then becomes the
// plugin. What the launcher sets is inherited by every thread and by every process
// the plugin starts, and nothing the plugin does can lift it.
//
// Linux. no_new_privs, then one seccomp filter on every thread. socket and
// socketpair succeed for AF_UNIX only, and socket for the routing-table netlink (read-only without privilege; Go's net package and libraries ask for it at start). io_uring, ptrace, process_vm_*, pidfd_getfd,
// kcmp, bpf, perf, userfaultfd, namespaces, mounts, kernel keyrings and modules are
// refused. A call made through a foreign ABI (32-bit, x32) is refused whole. File
// descriptors above 2 are closed before the plugin runs, and a standard descriptor
// that is a socket is replaced. A refused call returns EPERM at once and is also
// reported to the host over a seccomp notification, so the host names the app and
// counts it; if the notification cannot be had (an old kernel, a sandbox without
// it) the call is refused all the same and only the report is lost.
//
// macOS. The launcher runs the plugin under a sandbox profile that denies every
// network operation except unix sockets. Refusals are logged by the system, not
// counted by the host.
//
// Elsewhere (Windows) there is no launcher. [Refuse] makes the plugin's own default
// HTTP transport and resolver refuse. That is a courtesy that code can walk around,
// not a block, and [Platform] says so.
//
// What this cannot stop is in LLM.md: a unix socket the plugin can reach (a path in
// its filesystem, an abstract name in a shared network namespace), a descriptor
// handed to it by a process that has one, memory of a same-user process it can open
// under /proc, and the kernel itself.
package confine

// Level is how the block holds on this platform.
type Level string

const (
	// Kernel: the operating system refuses the call, whatever the plugin's code does.
	Kernel Level = "kernel"
	// Weak: the plugin's own libraries refuse; code that makes a raw call is not stopped.
	Weak Level = "weak"
	// None: nothing is blocked.
	None Level = "none"
)
