package host

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/confine"
	"hanzo.ai/cloud/internal/session"
	"hanzo.ai/cloud/manifest"
	"zap-proto.io/zip"
)

// TestSessionBootChildHelper runs inside a child process spawned by
// TestSessionIdentify_BootingDirectChildDoesNotDeadlock. It mirrors a real
// plugin's startup order (internal/host/serve.go): it dials session.sock and
// completes a synchronous RPC BEFORE binding its ZIP_ADDR socket.
func TestSessionBootChildHelper(t *testing.T) {
	if os.Getenv("HOST_SESSION_BOOT_CHILD") == "" {
		t.Skip("helper subprocess for TestSessionIdentify_BootingDirectChildDoesNotDeadlock")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := session.DialRuntime()
	if err != nil {
		t.Fatalf("DialRuntime: %v", err)
	}
	defer func() { _ = conn.Close() }()

	st, err := conn.Open(ctx, "bootping", []byte("hello-before-listen"))
	if err != nil {
		t.Fatalf("Open bootping: %v", err)
	}
	reply, err := st.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv bootping: %v", err)
	}
	_ = st.Close()
	if string(reply) != "ok:sandbox" {
		t.Fatalf("bootping reply = %q, want ok:sandbox", reply)
	}

	// Only AFTER the pre-listen session RPC succeeds do we bind ZIP_ADDR,
	// matching internal/host/serve.go (buildDeps/UseAll -> app.Listen).
	addr := zip.Addr("")
	if addr == "" {
		t.Fatal("ZIP_ADDR not set")
	}
	app := zip.New(zip.Config{AppName: "sandbox", DisableStartupMessage: true})
	app.Get("/v1/sandbox/ping", func(context.Context, *struct{}) (*struct{ OK bool }, error) {
		return &struct{ OK bool }{OK: true}, nil
	})
	if err := app.Listen(addr); err != nil {
		t.Fatalf("Listen(%s): %v", addr, err)
	}
}

func TestSessionIdentify_BootingDirectChildDoesNotDeadlock(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("session peer credentials require linux or darwin")
	}

	// Use a short /tmp dir so unix socket paths stay well under 104 bytes on macOS.
	runDir, err := os.MkdirTemp("", "hses-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	t.Setenv("ZIP_RUNTIME_DIR", runDir)

	app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
	selected := []manifest.App{{Name: "sandbox", Prefixes: []string{"/v1/sandbox"}}}
	rt := newPluginRuntime(app, selected, nil, runtimeOptions{Warm: 4})
	reg := newChildRegistry(rt)

	sockPath := filepath.Join(runDir, session.SocketName)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen session.sock: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var refusals atomic.Int64
	seenPeer := make(chan session.Peer, 1)
	srv := session.NewServer(session.Config{
		Identify: func(c session.Cred) (string, error) {
			return childOf(app, reg, c)
		},
		OnRefuse: func(pid int, err error) {
			refusals.Add(1)
		},
		IdentifyWait: 2 * time.Second,
		MaxStreams:   64,
	})
	srv.Handle("bootping", func(ctx context.Context, p session.Peer, open []byte, st *session.Stream) {
		select {
		case seenPeer <- p:
		default:
		}
		_ = st.Send(ctx, []byte("ok:"+p.App))
	})
	go func() { _ = srv.Serve(ln) }()

	// Point sandbox at this test binary running TestSessionBootChildHelper.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pluginSpec := zip.Plugin{
		Name:  "sandbox",
		Path:  exe,
		Args:  []string{"-test.run=^TestSessionBootChildHelper$"},
		Env:   []string{"HOST_SESSION_BOOT_CHILD=1"},
		Dir:   runDir,
		Lazy:  true,
		Start: 10 * time.Second,
	}
	reg.register("sandbox", pluginSpec)
	leaf, err := zip.Load(pluginSpec, "/v1/sandbox")
	if err != nil {
		t.Fatalf("zip.Load: %v", err)
	}
	app.Use(leaf)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := rt.EnsureRunning(ctx, "sandbox"); err != nil {
		t.Fatalf("EnsureRunning(sandbox) deadlocked or failed while child dialed session.sock before listen: %v", err)
	}

	select {
	case p := <-seenPeer:
		if p.App != "sandbox" {
			t.Fatalf("identified peer app = %q, want sandbox", p.App)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bootping handler never received booting child's RPC")
	}
	if n := refusals.Load(); n != 0 {
		t.Fatalf("expected 0 session refusals for legitimate booting child, got %d", n)
	}

	// Security check: an unrelated process (PPID != hostPID) must still be refused,
	// even if it executes the same binary path.
	if name, err := childOf(app, reg, session.Cred{
		PID:   999999,
		PPID:  1,
		Start: time.Now(),
		Exe:   exe,
	}); err == nil {
		t.Fatalf("non-child process (PPID=1) was accepted as %q; must be refused", name)
	}

	// Security check: a process claiming a start time before this host booted must be refused.
	if name, err := childOf(app, reg, session.Cred{
		PID:   999998,
		PPID:  os.Getpid(),
		Start: reg.hostStart.Add(-time.Hour),
		Exe:   exe,
	}); err == nil {
		t.Fatalf("pre-host process was accepted as %q; must be refused", name)
	}
}

func TestConfined_SkipsNetworkBlockWhenDirectSQLRequired(t *testing.T) {
	if confine.Platform() == confine.None {
		t.Skip("confine platform is None")
	}
	a, ok := manifest.Named("authz")
	if !ok {
		t.Fatal("missing authz app")
	}
	if manifest.Direct(a.Name) {
		t.Fatalf("expected %s to be a confined (non-Direct) app", a.Name)
	}
	raw := zip.Plugin{Name: a.Name, Path: "/authz"}

	// With CLOUD_SQL_DSN set and CLOUD_SQL_ADMIN_DSN unset, children inherit real
	// CLOUD_SQL_DSN and must be allowed to dial hanzo-sql directly.
	t.Setenv("CLOUD_SQL_DSN", "postgres://cloud:secret@sql.example.com:5432/cloud?sslmode=require")
	t.Setenv("CLOUD_SQL_ADMIN_DSN", "")
	t.Setenv("ZIP_RUNTIME_DIR", t.TempDir())
	if got := confined(a, raw); got.Path != raw.Path {
		t.Fatalf("confined() wrapped %s in %q while DirectSQLRequired=true; child cannot reach hanzo-sql directly", a.Name, got.Path)
	}

	// Once CLOUD_SQL_ADMIN_DSN is configured, SQL session brokering is ready and
	// confinement applies normally.
	t.Setenv("CLOUD_SQL_ADMIN_DSN", "postgres://admin:secret@sql.example.com:5432/cloud?sslmode=require")
	if got := confined(a, raw); got.Path != confine.Launcher() {
		t.Fatalf("confined() path = %q, want launcher %q when SQLSessionReady=true", got.Path, confine.Launcher())
	}
}
