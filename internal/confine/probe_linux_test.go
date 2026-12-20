package confine_test

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The test binary is its own plugin: started by the launcher under the name
// "confine-probe" it tries to reach a network every way it knows and prints what
// each attempt returned, one "name result" per line.
const probeName = "confine-probe"
const childName = "confine-child"

func runProbe() {
	switch filepath.Base(os.Args[0]) {
	case probeName:
		probe(os.Args[1:])
	case childName:
		fmt.Println("child-tcp", dialTCP("127.0.0.1:1"))
	default:
		return
	}
	os.Exit(0)
}

func errname(err error) string {
	if err == nil {
		return "ok"
	}
	var e syscall.Errno
	if !errors.As(err, &e) {
		if strings.Contains(err.Error(), "operation not permitted") {
			return "EPERM" // a resolver error carries the text, not the number
		}
		return "other:" + err.Error()
	}
	switch e {
	case syscall.EPERM:
		return "EPERM"
	case syscall.ENOSYS:
		return "ENOSYS"
	case syscall.EBADF:
		return "EBADF"
	case syscall.ECONNREFUSED:
		return "ECONNREFUSED"
	}
	return e.Error()
}

func dialTCP(addr string) string {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if c != nil {
		c.Close()
	}
	return errname(err)
}

func rawSocket(domain, typ int) string {
	fd, err := syscall.Socket(domain, typ, 0)
	if err == nil {
		syscall.Close(fd)
	}
	return errname(err)
}

func sys(nr uintptr, a ...uintptr) string {
	var arg [6]uintptr
	copy(arg[:], a)
	_, _, e := syscall.RawSyscall6(nr, arg[0], arg[1], arg[2], arg[3], arg[4], arg[5])
	if e == 0 {
		return "ok"
	}
	return errname(e)
}

func probe(args []string) {
	out := map[string]string{}
	var mu sync.Mutex
	set := func(k, v string) { mu.Lock(); out[k] = v; mu.Unlock() }
	// args: <unix socket path> <abstract name> <sibling pid> <tcp addr>
	unixPath, abstract, sibling, tcp, sibSock := args[0], args[1], args[2], args[3], args[4]

	inherited := socketsOpen()
	t := time.Now()
	set("tcp4", dialTCP(tcp))
	set("tcp4-took-ms", fmt.Sprint(time.Since(t).Milliseconds()))
	set("tcp6", dialTCP("[::1]:1"))
	_, err := net.LookupHost("example.invalid")
	set("dns", errname(err))
	set("udp", func() string {
		c, err := net.Dial("udp", "127.0.0.1:53")
		if c != nil {
			c.Close()
		}
		return errname(err)
	}())
	set("raw", rawSocket(syscall.AF_INET, syscall.SOCK_RAW))
	set("packet", rawSocket(syscall.AF_PACKET, syscall.SOCK_RAW))
	set("netlink-route", func() string {
		fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_ROUTE)
		if err == nil {
			syscall.Close(fd)
		}
		return errname(err)
	}())
	set("netlink-other", func() string {
		fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW, syscall.NETLINK_NETFILTER)
		if err == nil {
			syscall.Close(fd)
		}
		return errname(err)
	}())
	set("vsock", rawSocket(40, syscall.SOCK_STREAM))
	set("inet-with-type-flags", rawSocket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC))
	set("unix-stream", rawSocket(syscall.AF_UNIX, syscall.SOCK_STREAM))
	set("unix-dgram", rawSocket(syscall.AF_UNIX, syscall.SOCK_DGRAM))
	c, err := net.Dial("unix", unixPath)
	if c != nil {
		c.Close()
	}
	set("unix-connect-path", errname(err))
	l, err := net.Listen("unix", unixPath+".child")
	if l != nil {
		l.Close()
	}
	set("unix-listen", errname(err))
	c, err = net.Dial("unix", "@"+abstract)
	if c != nil {
		c.Close()
	}
	set("unix-connect-abstract", errname(err))
	c, err = net.Dial("unix", sibSock)
	if c != nil {
		c.Close()
	}
	set("unix-connect-sibling-path", errname(err))

	// The ways round socket().
	set("io_uring_setup", sys(ioUringSetup, 1, 0))
	set("io_uring_enter", sys(ioUringEnter, 0, 0, 0, 0))
	set("ptrace-sibling", sys(sysPtrace, 16 /*ATTACH*/, parse(sibling), 0, 0))
	set("process_vm_readv", sys(sysPVRead, parse(sibling), 0, 0, 0, 0, 0))
	set("pidfd_getfd", sys(pidfdGetfd, 3, 3, 0))
	set("bpf", sys(sysBPF, 0, 0, 0))
	set("unshare-net", sys(sysUnshare, 0x40000000))
	set("unshare-user", sys(sysUnshare, 0x10000000))
	set("mount", sys(sysMount, 0, 0, 0, 0, 0))
	set("no_new_privs", func() string {
		r, _, _ := syscall.RawSyscall6(syscall.SYS_PRCTL, 39, 0, 0, 0, 0, 0) // PR_GET_NO_NEW_PRIVS
		return fmt.Sprint(r)
	}())
	// A second filter cannot loosen the first: an allow-all filter is accepted and changes nothing.
	allowAll := []byte{0x06, 0, 0, 0, 0, 0, 0xff, 0x7f} // ret ALLOW
	prog := struct {
		n   uint16
		_   [6]byte
		ptr unsafe.Pointer
	}{1, [6]byte{}, unsafe.Pointer(&allowAll[0])}
	_ = sys(unix.SYS_SECCOMP, 1, 0, uintptr(unsafe.Pointer(&prog)))
	set("tcp4-after-loosening", dialTCP(tcp))
	set("x32-socket", sys(0x40000000+41, 2, 1, 0)) // x32 numbers; meaningful on amd64 only
	set("clone-thread-ok", func() string {
		done := make(chan string)
		go func() { runtime.LockOSThread(); done <- "ok" }()
		return <-done
	}())

	// Every thread, not only the first: dial from many locked threads.
	var wg sync.WaitGroup
	results := make([]string, 24)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			results[i] = dialTCP(tcp)
		}()
	}
	wg.Wait()
	bad := 0
	for _, r := range results {
		if r != "EPERM" {
			bad++
		}
	}
	set("tcp4-24-threads-not-refused", fmt.Sprint(bad))

	// Anything the plugin runs inherits the block.
	self, _ := os.Executable()
	cmd := exec.Command(self)
	cmd.Args = []string{childName}
	b, err := cmd.Output()
	set("child-process", strings.TrimSpace(string(b))+fmt.Sprint(errname(err)))

	// Descriptors: what the host did not close, and what a standard stream is.
	var st syscall.Stat_t
	for fd := 0; fd <= 2; fd++ {
		if syscall.Fstat(fd, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFSOCK {
			set(fmt.Sprintf("std%d-is-socket", fd), "yes")
		}
	}
	set("inherited-sockets", fmt.Sprint(inherited))

	// A sibling's memory by /proc: opened, not a call the filter can see.
	f, err := os.Open("/proc/" + sibling + "/mem")
	if f != nil {
		f.Close()
	}
	set("proc-sibling-mem-open", errname(err))
	_, err = os.ReadDir("/proc/" + sibling + "/fd")
	set("proc-sibling-fd-list", errname(err))

	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Println(k, out[k])
	}
}

func parse(s string) uintptr {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return uintptr(n)
}

// socketsOpen counts the descriptors above 2 that are sockets.
func socketsOpen() int {
	ents, _ := os.ReadDir("/proc/self/fd")
	n := 0
	for _, e := range ents {
		if l, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(l, "socket:") && e.Name() != "0" && e.Name() != "1" && e.Name() != "2" {
			n++
		}
	}
	return n
}
