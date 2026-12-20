package confine_test

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/confine"
	"hanzo.ai/cloud/internal/session"
)

func TestMain(m *testing.M) {
	runProbe()
	os.Exit(m.Run())
}

// launcher builds cmd/confine once.
var (
	launchOnce sync.Once
	launchPath string
	launchErr  error
)

func launcher(t *testing.T) string {
	t.Helper()
	launchOnce.Do(func() {
		// A launcher built for this machine and put beside the test binary is used as
		// it is (a machine with no Go toolchain, such as an emulated one).
		if self, err := os.Executable(); err == nil {
			if p := filepath.Join(filepath.Dir(self), "confine"); fileExists(p) {
				launchPath = p
				return
			}
		}
		dir, err := os.MkdirTemp("", "confine-launcher")
		if err != nil {
			launchErr = err
			return
		}
		launchPath = filepath.Join(dir, "confine")
		if out, err := exec.Command("go", "build", "-o", launchPath, "hanzo.ai/cloud/cmd/confine").CombinedOutput(); err != nil {
			launchErr = &buildError{string(out)}
		}
	})
	if launchErr != nil {
		t.Fatalf("building the launcher: %v", launchErr)
	}
	return launchPath
}

type buildError struct{ out string }

func (e *buildError) Error() string { return e.out }

type run struct {
	got      map[string]string
	refusals []confine.Refusal
	out      string
	took     time.Duration
}

func serveAndClose(t *testing.T, l net.Listener) {
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
}

// probeRun starts the test binary as a plugin through the launcher, with a host
// listening for refusals, and listeners the plugin could reach if the block were
// not there: TCP, a unix socket by path, and one by abstract name.
func probeRun(t *testing.T, app string) run {
	t.Helper()
	l := launcher(t)
	dir, err := os.MkdirTemp("/tmp", "cf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("ZIP_RUNTIME_DIR", dir)

	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveAndClose(t, tcp)
	unixPath := filepath.Join(dir, "session.sock")
	ul, err := net.Listen("unix", unixPath)
	if err != nil {
		t.Fatal(err)
	}
	serveAndClose(t, ul)
	abstract := "confine-test-" + strconv.Itoa(os.Getpid())
	abs, err := net.Listen("unix", "@"+abstract)
	if err != nil {
		t.Fatal(err)
	}
	serveAndClose(t, abs)

	// A sibling plugin's socket, in a directory of its own, and this plugin's own.
	sibDir, ownDir := filepath.Join(dir, "sibling"), filepath.Join(dir, "own")
	for _, d := range []string{sibDir, ownDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sibSock := filepath.Join(sibDir, "s.sock")
	sl, err := net.Listen("unix", sibSock)
	if err != nil {
		t.Fatal(err)
	}
	serveAndClose(t, sl)
	t.Setenv("ZIP_ADDR", filepath.Join(ownDir, "p.sock"))

	var mu sync.Mutex
	var refusals []confine.Refusal
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	err = confine.Listen(ctx, dir,
		func(pid int, claimed string) (string, bool) { return app, true },
		func(r confine.Refusal) { mu.Lock(); refusals = append(refusals, r); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}

	self, _ := os.Executable()
	cmd := exec.Command(l, dir, self, "-", unixPath, abstract, strconv.Itoa(os.Getppid()), tcp.Addr().String(), sibSock)
	cmd.Args[0] = probeName
	// A connected TCP socket the host forgot to close, as standard input and fd 3.
	c, err := net.Dial("tcp", tcp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	f, _ := c.(*net.TCPConn).File()
	defer f.Close()
	cmd.Stdin = f
	cmd.ExtraFiles = []*os.File{f}
	start := time.Now()
	b, err := cmd.CombinedOutput()
	took := time.Since(start)
	if err != nil {
		t.Fatalf("probe: %v\n%s", err, b)
	}
	got := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, " "); ok {
			got[k] = v
		}
	}
	time.Sleep(200 * time.Millisecond) // the host's goroutines record after replying
	mu.Lock()
	defer mu.Unlock()
	return run{got: got, refusals: append([]confine.Refusal(nil), refusals...), out: string(b), took: took}
}

func TestEveryRouteToANetworkIsRefused(t *testing.T) {
	r := probeRun(t, "probe-app")
	t.Logf("\n%s", r.out)
	for _, k := range []string{"tcp4", "tcp6", "dns", "udp", "raw", "packet", "netlink-other", "vsock", "inet-with-type-flags",
		"io_uring_setup", "io_uring_enter", "ptrace-sibling", "process_vm_readv", "pidfd_getfd", "bpf",
		"unshare-net", "unshare-user", "mount", "tcp4-after-loosening"} {
		if r.got[k] != "EPERM" {
			t.Errorf("%s = %q, want EPERM", k, r.got[k])
		}
	}
	if runtime.GOARCH == "amd64" && r.got["x32-socket"] != "EPERM" {
		t.Errorf("x32 socket = %q", r.got["x32-socket"])
	}
	if r.got["no_new_privs"] != "1" {
		t.Errorf("no_new_privs = %s", r.got["no_new_privs"])
	}
	if r.got["tcp4-24-threads-not-refused"] != "0" {
		t.Errorf("%s of 24 threads reached the network", r.got["tcp4-24-threads-not-refused"])
	}
	if !strings.Contains(r.got["child-process"], "EPERM") {
		t.Errorf("a process the plugin runs is not blocked: %q", r.got["child-process"])
	}
}

func TestTheSessionStillWorks(t *testing.T) {
	r := probeRun(t, "probe-app")
	for _, k := range []string{"unix-stream", "unix-dgram", "unix-connect-path", "unix-listen", "clone-thread-ok", "netlink-route"} {
		if r.got[k] != "ok" {
			t.Errorf("%s = %q, want ok", k, r.got[k])
		}
	}
}

func TestDescriptorsAreNotInherited(t *testing.T) {
	r := probeRun(t, "probe-app")
	for _, k := range []string{"std0-is-socket", "std1-is-socket", "std2-is-socket"} {
		if r.got[k] == "yes" {
			t.Errorf("%s: a descriptor the host handed over survived", k)
		}
	}
}

func TestNoSocketSurvivesIntoThePlugin(t *testing.T) {
	r := probeRun(t, "probe-app")
	if r.got["inherited-sockets"] != "0" {
		t.Errorf("%s sockets above 2 were open when the plugin started", r.got["inherited-sockets"])
	}
}

func TestRefusalsAreFastAndNamedAndCounted(t *testing.T) {
	r := probeRun(t, "probe-app")
	if ms, _ := strconv.Atoi(r.got["tcp4-took-ms"]); ms > 100 {
		t.Errorf("a refused dial took %d ms", ms)
	}
	if len(r.refusals) == 0 {
		t.Fatal("the host heard of no refusal")
	}
	kinds := map[string]int{}
	for _, x := range r.refusals {
		if x.App != "probe-app" {
			t.Errorf("refusal names %q", x.App)
		}
		kinds[x.Kind]++
	}
	for _, k := range []string{"socket inet stream", "socket inet6 stream", "socket inet dgram", "socket netlink raw", "ptrace"} {
		if kinds[k] == 0 {
			t.Errorf("no refusal of kind %q among %v", k, kinds)
		}
	}
	// A container runtime's own profile may refuse io_uring before this filter sees
	// it: refused either way, heard only when this filter is the one that refused.
	if got := r.got["io_uring_setup"]; got == "ok" {
		t.Errorf("io_uring_setup: %q, want refused", got)
	}
	t.Logf("start and probe took %v; refusals: %v", r.took, kinds)
}

// What the block does not stop, logged as behaviour so a change in it shows.
func TestWhatItDoesNotStop(t *testing.T) {
	r := probeRun(t, "probe-app")
	t.Logf("landlock abi %d; sibling's socket file: %s", confine.ABI(), r.got["unix-connect-sibling-path"])
	t.Logf("abstract unix socket in this network namespace: %s", r.got["unix-connect-abstract"])
	t.Logf("a same-user process's /proc/<pid>/mem open: %s; its fd list: %s", r.got["proc-sibling-mem-open"], r.got["proc-sibling-fd-list"])
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestTheSessionSocketNameIsTheSessions(t *testing.T) {
	if confine.SessionSocket != session.SocketName {
		t.Fatalf("%q != %q", confine.SessionSocket, session.SocketName)
	}
}

// Where the kernel has Landlock's scoping the abstract sockets and a sibling's
// socket file are out of reach; where it has not, they are open, and the log says so.
func TestLandlockScopesWhatSeccompCannotSee(t *testing.T) {
	r := probeRun(t, "probe-app")
	abi := confine.ABI()
	if abi < 6 {
		t.Skipf("landlock abi %d: abstract sockets are open (connect: %s)", abi, r.got["unix-connect-abstract"])
	}
	if r.got["unix-connect-abstract"] != "EPERM" {
		t.Errorf("abstract unix socket: %q, want EPERM", r.got["unix-connect-abstract"])
	}
	if abi >= 9 && r.got["unix-connect-sibling-path"] != "EACCES" && r.got["unix-connect-sibling-path"] != "EPERM" {
		t.Errorf("a sibling's socket file: %q, want refused", r.got["unix-connect-sibling-path"])
	}
	if r.got["unix-connect-path"] != "ok" {
		t.Errorf("the session socket: %q", r.got["unix-connect-path"])
	}
}
