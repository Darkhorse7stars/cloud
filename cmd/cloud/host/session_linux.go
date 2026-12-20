//go:build linux

package host

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/internal/session"
)

// bootChildOf identifies a plugin child that connected to session.sock during startup,
// before zip finishes waiting for its listener and publishes it in app.Plugins().
//
// Security invariant: never trusts any claim from the peer. The kernel must attest ALL
// three facts:
//  1. SO_PEERCRED PID has ppid == os.Getpid() in /proc/<pid>/stat (literally forked by this host).
//  2. /proc/<pid>/exe resolves to a binary inside hostDir whose basename is a spawned manifest app.
//  3. The process started at or after this host started (within startSlack).
func bootChildOf(c session.Cred, hostDir string, hostStart time.Time) (string, bool) {
	if c.PID <= 0 || hostDir == "" {
		return "", false
	}
	if !c.Start.IsZero() && c.Start.Before(hostStart.Add(-startSlack)) {
		return "", false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(c.PID) + "/stat")
	if err != nil {
		return "", false
	}
	ppid, ok := parseProcPPID(string(b))
	if !ok || ppid != os.Getpid() {
		return "", false
	}
	exe, err := os.Readlink("/proc/" + strconv.Itoa(c.PID) + "/exe")
	if err != nil {
		return "", false
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	if filepath.Dir(exe) != hostDir {
		return "", false
	}
	return matchSpawnedApp(filepath.Base(exe))
}
