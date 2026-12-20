package confine

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

// LauncherName is the executable that puts the block on a plugin; it sits beside
// the host.
const LauncherName = "confine"

// SessionSocket is the name of the host's session socket in the runtime directory
// (internal/session.SocketName; a test holds the two equal).
const SessionSocket = "session.sock"

// Platform is how the block holds on this platform.
func Platform() Level {
	switch runtime.GOOS {
	case "linux", "darwin":
		return Kernel
	}
	return None
}

// Launcher is where the launcher is expected: beside the running host. It is not
// looked for here; a plugin whose launcher is missing fails to start, and says so,
// rather than start without the block.
func Launcher() string {
	self, err := os.Executable()
	if err != nil {
		return LauncherName
	}
	return filepath.Join(filepath.Dir(self), LauncherName)
}

// Command is the arguments the host gives the launcher to start one plugin. src is
// the plugin's path, or the URL of a release artifact whose digest is sum; dir is
// where fetched artifacts are cached; name is what the plugin is called, as its
// argv[0] and in the host's logs.
func Command(name, dir, src, sum string, args []string) []string {
	return append([]string{dir, src, sum}, args...)
}

// Spec is what Command carried.
type Spec struct {
	Name, Dir, Src, Sum string
	Args                []string
}

// Parse reads the launcher's argv (argv[0] is the plugin's name).
func Parse(argv []string) (Spec, error) {
	if len(argv) < 4 || argv[0] == "" || argv[2] == "" {
		return Spec{}, errors.New("usage: confine <dir> <path|url> <sum> [args...]  (started by the host)")
	}
	return Spec{Name: argv[0], Dir: argv[1], Src: argv[2], Sum: argv[3], Args: argv[4:]}, nil
}

// Refusal is one call the block refused.
type Refusal struct {
	App    string // the app the host started; "unknown" when the process is not one it can name
	Kind   string // what was asked: "socket inet stream", "io_uring", "ptrace"
	Family string // address family of a refused socket, "" for other calls
}

// Recorder is told of every refusal. It must not block.
type Recorder func(Refusal)

// Identify names the app the host started as process pid. claimed is the name the
// launcher gave when it handed the process over, which counts only if the host knows
// it as an app. ok is false when the process is not one the host can name.
type Identify func(pid int, claimed string) (app string, ok bool)
