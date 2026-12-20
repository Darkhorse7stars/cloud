package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/internal/driver/oidc"
	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/internal/driver/relay"
	"hanzo.ai/cloud/internal/session"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/coord"
	"zap-proto.io/zip"
)

// childStreams bounds the streams one child holds open on its session. A pooled
// database connection in a child is a stream, so this is its pool sizes summed, not a
// count of server connections (those are bounded by the app's share).
const childStreams = 1024

// childBoot is how long the host waits to recognise a connecting child: it connects to
// open its stores while it boots, and zip records it as running when it is ready.
const childBoot = 2 * time.Minute

type childSpec struct {
	dir string
	sum string
}

// childRegistry records the resolved executable paths of every plugin this host
// mounts so session.Identify can recognise a booting direct child (PPID == host)
// across Linux and Darwin (including custom CLOUD_<NAME>_BIN and staged binaries)
// while zip is still waiting for the child to bind its ZIP_ADDR socket.
type childRegistry struct {
	hostPID   int
	hostStart time.Time
	rt        *pluginRuntime

	mu     sync.RWMutex
	byExe  map[string][]string
	byName map[string]childSpec
}

func newChildRegistry(rt *pluginRuntime) *childRegistry {
	return &childRegistry{
		hostPID:   os.Getpid(),
		hostStart: time.Now(),
		rt:        rt,
		byExe:     map[string][]string{},
		byName:    map[string]childSpec{},
	}
}

func evalPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return filepath.Clean(p)
}

func (r *childRegistry) register(name string, p zip.Plugin) {
	if r == nil || name == "" || p.Addr != "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byName[name] = childSpec{dir: p.Dir, sum: p.Sum}
	addExe := func(raw string) {
		exe := evalPath(raw)
		if exe == "" {
			return
		}
		if !slices.Contains(r.byExe[exe], name) {
			r.byExe[exe] = append(r.byExe[exe], name)
		}
	}
	if p.Path != "" {
		addExe(p.Path)
	}
	if p.URL != "" && p.Sum != "" {
		cacheDir := p.Dir
		if cacheDir == "" {
			cacheDir = os.TempDir()
		}
		addExe(filepath.Join(cacheDir, "zip-plugins", p.Sum))
	}
}

// startSession serves the children's session: the one local connection each plugin
// child has to this host, and the services on it. A child is named by the process the
// kernel says is on the socket, matched to the process zip started for it, so it is
// never a claim the child makes. The listener closes with ctx.
func startSession(ctx context.Context, app *zip.App, co *coord.Coord, refs *session.RefTable, reg *childRegistry) error {
	dir := strings.TrimSpace(os.Getenv("ZIP_RUNTIME_DIR"))
	if dir == "" {
		return errors.New("session: no runtime directory")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, session.SocketName)
	_ = os.Remove(path) // a socket file outlives the process that bound it
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	hostDir := ""
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		hostDir = filepath.Dir(exe)
	}
	hostStart := time.Now()
	srv := session.NewServer(session.Config{
		Refs: refs,
		Identify: func(c session.Cred) (string, error) {
			if name, err := childOf(app, reg, c); err == nil {
				return name, nil
			} else if name, ok := bootChildOf(c, hostDir, hostStart); ok {
				return name, nil
			} else {
				return "", err
			}
		},
		OnRefuse: func(pid int, err error) {
			app.Logger().Warn("session: connection refused", "pid", pid, "err", err)
		},
		// A child opens its stores while it boots, before zip records it as running.
		IdentifyWait: childBoot,
		MaxStreams:   childStreams,
	})
	postgres.Serve(srv, refs)
	oidc.Serve(srv, nil, nil)
	if b, bus := co.Backing(); b != nil {
		relay.New(b, bus, co.Prefix(), manifest.KVSpaces, manifest.KVGlobal).Serve(srv)
	}
	if err := startConfine(ctx, app, dir, app.Logger()); err != nil {
		_ = ln.Close()
		return fmt.Errorf("confine: %w", err)
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// startSlack is how far a process's start may be from when zip records starting it: the
// two clocks are read a moment apart, and a process that reuses a dead child's id starts
// long after.
const startSlack = 5 * time.Second

// childOf is the app zip started as the process c. The id must match the one zip holds
// for a running child AND the process must have started when zip says it started that
// child, so a later process that was given a dead child's id is nobody. While a child is
// still booting (before zip publishes it as Running), a kernel-attested direct child
// whose executable matches a plugin mounted on this host is also identified.
func childOf(app *zip.App, reg *childRegistry, c session.Cred) (string, error) {
	running := map[string]bool{}
	for _, s := range app.Plugins() {
		if !s.Running {
			continue
		}
		running[s.Name] = true
		if s.PID != c.PID {
			continue
		}
		if d := c.Start.Sub(s.Since); d < -startSlack || d > startSlack {
			return "", fmt.Errorf("session: process %d did not start when %s was started", c.PID, s.Name)
		}
		return s.Name, nil
	}
	if reg != nil {
		if name, ok := reg.identifyBooting(c, running); ok {
			return name, nil
		}
	}
	return "", fmt.Errorf("session: process %d is not a child of this host", c.PID)
}

func (r *childRegistry) identifyBooting(c session.Cred, running map[string]bool) (string, bool) {
	if r.hostPID <= 0 || c.PPID != r.hostPID {
		return "", false
	}
	if !c.Start.IsZero() && c.Start.Before(r.hostStart.Add(-startSlack)) {
		return "", false
	}
	exe := evalPath(c.Exe)
	if exe == "" {
		return "", false
	}

	r.mu.RLock()
	cands := append([]string(nil), r.byExe[exe]...)
	if len(cands) == 0 {
		// Staged binary from zip.openVerified: <dir>/zip-*/<name>.bin
		base := filepath.Base(exe)
		parent := filepath.Base(filepath.Dir(exe))
		if strings.HasPrefix(parent, "zip-") && strings.HasSuffix(base, ".bin") {
			name := strings.TrimSuffix(base, ".bin")
			if spec, ok := r.byName[name]; ok {
				root := spec.dir
				if root == "" {
					root = os.TempDir()
				}
				if evalPath(filepath.Dir(filepath.Dir(exe))) == evalPath(root) {
					cands = []string{name}
				}
			}
		}
	}
	r.mu.RUnlock()

	if len(cands) == 1 {
		return cands[0], true
	}
	if len(cands) > 1 {
		if booting := r.rt.Booting(); len(booting) > 0 {
			var match []string
			for _, name := range cands {
				if slices.Contains(booting, name) {
					match = append(match, name)
				}
			}
			if len(match) == 1 {
				return match[0], true
			}
		}
		var cold []string
		for _, name := range cands {
			if !running[name] {
				cold = append(cold, name)
			}
		}
		if len(cold) == 1 {
			return cold[0], true
		}
	}
	return "", false
}
