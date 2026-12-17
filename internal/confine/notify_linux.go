package confine

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// SocketName is the host's socket the launcher hands a plugin's notification
// descriptor to, in the runtime directory beside the session socket.
const SocketName = "confine.sock"

// Refusal is one call the block refused.
type Refusal struct {
	App    string // the app the host started; "unknown" when the process is not one it can name
	Kind   string // what was asked: "socket inet stream", "io_uring", "ptrace"
	Family string // address family of a refused socket, "" for other calls
}

// Recorder is told of every refusal. It must not block.
type Recorder func(Refusal)

// Identify names the app the host started as process pid; ok is false when it is
// not (yet) known as one.
type Identify func(pid int) (app string, ok bool)

// seccomp_notif and seccomp_notif_resp.
type notif struct {
	id    uint64
	pid   uint32
	flags uint32
	nr    int32
	arch  uint32
	ip    uint64
	args  [6]uint64
}

type notifResp struct {
	id    uint64
	val   int64
	errno int32
	flags uint32
}

var (
	ioctlRecv = uintptr(unix.SECCOMP_IOCTL_NOTIF_RECV)
	ioctlSend = uintptr(unix.SECCOMP_IOCTL_NOTIF_SEND)
)

// Listen serves the launchers' hand-over on dir/confine.sock until ctx ends. Each
// plugin gets one goroutine that answers its refusals with EPERM the moment they
// arrive and reports them; a plugin that exits ends its goroutine, and so does a
// plugin that never made a refusable call, at its exit.
func Listen(ctx context.Context, dir string, who Identify, rec Recorder) error {
	path := filepath.Join(dir, SocketName)
	_ = os.Remove(path)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}
	go func() { <-ctx.Done(); ln.Close() }()
	go func() {
		for {
			c, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			go receive(c, who, rec)
		}
	}()
	return nil
}

// receive takes the descriptor and the sender's process id from one launcher.
func receive(c *net.UnixConn, who Identify, rec Recorder) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(4))
	_, oobn, _, _, err := c.ReadMsgUnix(buf, oob)
	if err != nil {
		return
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) != 1 {
		return
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 {
		for _, fd := range fds {
			unix.Close(fd)
		}
		return
	}
	pid, err := peerPID(c)
	if err != nil {
		unix.Close(fds[0])
		return
	}
	serve(os.NewFile(uintptr(fds[0]), "seccomp-notify"), pid, who, rec)
}

func peerPID(c *net.UnixConn) (int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var serr error
	if err := raw.Control(func(fd uintptr) {
		u, e := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		pid, serr = int(u.Pid), e
	}); err != nil {
		return 0, err
	}
	return pid, serr
}

// serve answers one plugin's refusals. The ioctl blocks until a call is refused or
// the plugin is gone, so it has a thread of its own; every reply is immediate.
func serve(f *os.File, pid int, who Identify, rec Recorder) {
	go func() {
		defer f.Close()
		fd := f.Fd() // blocking mode: the read below waits in the kernel
		var app string
		for {
			var n notif
			if err := ioctl(fd, ioctlRecv, unsafe.Pointer(&n)); err != nil {
				if errors.Is(err, syscall.EINTR) {
					continue
				}
				return // the plugin is gone
			}
			resp := notifResp{id: n.id, errno: -int32(unix.EPERM)}
			_ = ioctl(fd, ioctlSend, unsafe.Pointer(&resp))
			if app == "" {
				app = name(pid, who)
			}
			rec(Refusal{App: app, Kind: describe(n), Family: family(n)})
		}
	}()
}

func ioctl(fd, req uintptr, p unsafe.Pointer) error {
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, fd, req, uintptr(p)); e != 0 {
		return e
	}
	return nil
}

// name asks the host which app is process pid. The process is listening a moment
// after it starts, which is when the host records it as running, so a refusal made
// before that waits for the answer a little.
func name(pid int, who Identify) string {
	for i := 0; i < 20; i++ {
		if app, ok := who(pid); ok {
			return app
		}
		time.Sleep(50 * time.Millisecond)
	}
	return "unknown"
}

func family(n notif) string {
	if n.nr == sysSocket || n.nr == sysSocketpair {
		return familyName(int(int32(n.args[0])))
	}
	return ""
}

func describe(n notif) string {
	if n.arch != nativeArch || (x32 != 0 && uint32(n.nr)&x32 != 0) {
		return "foreign abi"
	}
	switch uint32(n.nr) {
	case sysSocket, sysSocketpair:
		return "socket " + familyName(int(int32(n.args[0]))) + " " + sockType(int(int32(n.args[1])))
	case sysClone:
		return "namespace"
	}
	for _, r := range names {
		if r.nr == uint32(n.nr) {
			return r.name
		}
	}
	return "other"
}

func familyName(f int) string {
	switch f {
	case unix.AF_INET:
		return "inet"
	case unix.AF_INET6:
		return "inet6"
	case unix.AF_NETLINK:
		return "netlink"
	case unix.AF_PACKET:
		return "packet"
	case unix.AF_VSOCK:
		return "vsock"
	}
	return "other"
}

func sockType(t int) string {
	switch t & 0xf {
	case unix.SOCK_STREAM:
		return "stream"
	case unix.SOCK_DGRAM:
		return "dgram"
	case unix.SOCK_RAW:
		return "raw"
	}
	return "other"
}
