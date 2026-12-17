package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/internal/session"
	"zap-proto.io/zip"
)

// childStreams bounds the streams one child holds open on its session. A pooled
// database connection in a child is a stream, so this is its pool sizes summed, not a
// count of server connections (those are bounded by the app's share).
const childStreams = 1024

// startSession serves the children's session: the one local connection each plugin
// child has to this host, and the services on it. A child is named by the process the
// kernel says is on the socket, matched to the process zip started for it, so it is
// never a claim the child makes. The listener closes with ctx.
func startSession(ctx context.Context, app *zip.App) error {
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
	srv := session.NewServer(session.Config{
		Identify:   func(pid int) (string, error) { return childOf(app, pid) },
		MaxStreams: childStreams,
	})
	postgres.Serve(srv)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// childOf is the app zip started as process pid.
func childOf(app *zip.App, pid int) (string, error) {
	for _, s := range app.Plugins() {
		if s.Running && s.PID == pid {
			return s.Name, nil
		}
	}
	return "", fmt.Errorf("session: process %d is not a child of this host", pid)
}
