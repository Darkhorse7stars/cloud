package release

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// dirFS serves a materialised release straight from its directory.
//
// The bytes live in files, not on the Go heap: a request is an open(2) of a local
// file, which the kernel answers from its page cache. That cache is shared by
// every process on the node that reads the same directory and is reclaimable
// under memory pressure, so a console of ~100 MB costs the process nothing it
// cannot give back, and a request still never touches the object store.
//
// The files are *os.File, so they seek: http.ServeContent answers a range or a
// conditional GET without buffering the body. A file's ModTime is the object's
// own LastModified from the store (set when the release was written), so two
// processes serving the same release agree and a client's cached copy survives a
// rollout.
//
// Directories are not served. Open on a directory misses, which is exactly what
// the console handler wants: a request for a directory is not a file, and falls
// through to the SPA shell. So does any name that is not a plain slash-separated
// path inside the release.
type dirFS string

// Open implements fs.FS.
func (d dirFS) Open(name string) (fs.File, error) {
	miss := &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	if name == "." || !validName(name) {
		return nil, miss
	}
	f, err := os.Open(filepath.Join(string(d), filepath.FromSlash(name)))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, miss
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: errors.Unwrap(err)}
	}
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		_ = f.Close()
		return nil, miss
	}
	return f, nil
}

// validName is a name a release can hold: a clean, slash-separated, relative path
// with no separator or volume syntax of any host OS in it. The same rule gates
// what is written, so nothing can be named that cannot be read, and nothing can
// escape the release directory on Windows or Unix.
func validName(name string) bool {
	return fs.ValidPath(name) && !strings.ContainsAny(name, `\:`)
}

// compile-time assertion: dirFS is an fs.FS.
var _ fs.FS = dirFS("")
