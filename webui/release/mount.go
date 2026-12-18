package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
)

// A release is materialised ONCE per node, into a directory named for its prefix
// under the console root. The prefix ends in the release id, so the name IS the
// release: a process that finds the directory complete serves it and fetches
// nothing, whichever process wrote it.
//
// A directory is complete or absent, never partial. It is written under a
// temporary name beside it, every file synced and its size checked against the
// listing, and only then renamed into place — one atomic step, so a crash leaves
// a temporary directory (ignored, and removed once it is old) and never a bundle
// with files missing. Two processes materialising the same release at once each
// write their own temporary directory; the rename of one wins and the other
// discards its copy and uses the winner's.

const (
	// tmpPrefix marks a directory still being written. A release directory's name is
	// hex, so the two can never be confused.
	tmpPrefix = ".tmp-"

	// idle is how long a release directory may go unused before another process may
	// remove it. A process serving a release touches its directory at least every
	// `touch`, so a directory inside this window may belong to a sibling that has
	// not yet moved on.
	idle = 15 * time.Minute

	// touch is how often a process serving a release marks its directory as in use.
	touch = time.Minute

	// abandoned is how old a temporary directory must be to be someone's crash and
	// not someone's download. A mount is bounded by mountTimeout, far below this.
	abandoned = time.Hour
)

// root is the directory every release of this console lives under.
func (s *Source) root() string {
	if s.cfg.Dir != "" {
		return s.cfg.Dir
	}
	return filepath.Join(env.DataDir(), "console")
}

// dirName is the directory a release occupies under the root.
func dirName(prefix string) string {
	sum := sha256.Sum256([]byte(prefix))
	return hex.EncodeToString(sum[:12])
}

// mount returns the bundle for prefix: the one already on disk if it is complete,
// otherwise one materialised from the store.
func (s *Source) mount(ctx context.Context, bucket, prefix string) (*bundle, error) {
	root := s.root()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("console release %s: %w", prefix, err)
	}
	dir := filepath.Join(root, dirName(prefix))
	b, err := open(dir, prefix)
	if err != nil {
		// A directory that exists and is not a console cannot be a half-written one
		// (rename is atomic), so it is something else's damage. It is replaced.
		if _, serr := os.Stat(dir); serr == nil {
			if rerr := os.RemoveAll(dir); rerr != nil {
				return nil, fmt.Errorf("console release %s: unusable directory: %w", prefix, errors.Join(err, rerr))
			}
		}
		b, err = materialise(ctx, s.store, bucket, prefix, root, dir)
		if err != nil {
			return nil, err
		}
	}
	mark(dir)
	b.touched.Store(time.Now().UnixNano())
	return b, nil
}

// open is the bundle in a complete release directory, or an error saying why it
// is not one.
func open(dir, prefix string) (*bundle, error) {
	var files int
	var total int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files++
		total += info.Size()
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("console release %s: %w", prefix, err)
	}
	if err := shell(dir, prefix, files); err != nil {
		return nil, err
	}
	return &bundle{prefix: prefix, files: files, bytes: total, dir: dir, fsys: dirFS(dir)}, nil
}

// shell checks the bundle has the SPA shell. It is the fallback for every
// client-side route, so a bundle without one is not a console. Caught here, where
// the prefix can be named, rather than at the first deep link that 404s.
func shell(dir, prefix string, objects int) error {
	if info, err := os.Stat(filepath.Join(dir, "index.html")); err != nil || info.IsDir() {
		return fmt.Errorf("console release %s: no index.html (%d objects) — not a console bundle", prefix, objects)
	}
	return nil
}

// durable says whether a mount syncs each file before the rename, so a power
// loss cannot leave a complete-looking directory of empty files. macOS is the
// exception: its fsync is a full device flush, ~5 ms a file, which turns a
// 2,000-file release into a ten-second mount on a developer's machine. A process
// crash is covered everywhere by the rename alone, because the page cache
// outlives the process.
var durable = runtime.GOOS != "darwin"

// readers is how many objects a mount fetches at once.
const readers = 32

// materialise writes every object under a release prefix into a new directory and
// renames it to final.
//
// A partial read is an ERROR, not a smaller bundle: half a console is worse than
// none, because it renders. The listing is the same strict directory listing the
// publish path uses (trailing slash, recursive), so a sibling prefix that merely
// shares a name stem can never be pulled in; each object's byte count must equal
// the size the listing gave it.
//
// The objects are fetched `readers` at a time and streamed to disk, so a mount
// holds a copy buffer per reader and not the release. One at a time, a release of
// 1,735 small files took ~45s against an object store answering each in ~25ms,
// which no boot budget holds; in parallel it is the listing plus a second or two.
func materialise(ctx context.Context, store object.Store, bucket, prefix, root, final string) (*bundle, error) {
	type entry struct {
		key, rel string
		size     int64
		mod      time.Time
	}
	var objects []entry
	for obj, err := range store.List(ctx, bucket, object.List{Prefix: prefix + "/"}) {
		if err != nil {
			return nil, fmt.Errorf("console release %s: list: %w", prefix, err)
		}
		rel := strings.TrimPrefix(obj.Key, prefix+"/")
		if rel == "" || strings.HasSuffix(rel, "/") {
			continue // the prefix placeholder / a directory marker carries no bytes
		}
		if !validName(rel) {
			return nil, fmt.Errorf("console release %s: object %q is not a path a bundle can hold", prefix, rel)
		}
		objects = append(objects, entry{key: obj.Key, rel: rel, size: obj.Size, mod: obj.Modified})
	}

	tmp, err := os.MkdirTemp(root, tmpPrefix)
	if err != nil {
		return nil, fmt.Errorf("console release %s: %w", prefix, err)
	}
	built := false
	defer func() {
		if !built {
			_ = os.RemoveAll(tmp)
		}
	}()

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(readers)
	for _, o := range objects {
		g.Go(func() error {
			if err := fetch(gctx, store, bucket, o.key, filepath.Join(tmp, filepath.FromSlash(o.rel)), o.size, o.mod); err != nil {
				return fmt.Errorf("console release %s: %s: %w", prefix, o.rel, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	if err := shell(tmp, prefix, len(objects)); err != nil {
		return nil, err
	}
	if err := syncTree(tmp); err != nil {
		return nil, fmt.Errorf("console release %s: sync: %w", prefix, err)
	}

	if err := os.Rename(tmp, final); err != nil {
		// Another process renamed first. Its directory is the release; ours is a
		// duplicate. Anything else is a real failure.
		if b, oerr := open(final, prefix); oerr == nil {
			return b, nil
		}
		return nil, fmt.Errorf("console release %s: publish: %w", prefix, err)
	}
	built = true
	syncDir(root)
	return open(final, prefix)
}

// fetch streams one object to path, checks its length against the listing, sets
// the file's mtime to the object's LastModified, and syncs it.
func fetch(ctx context.Context, store object.Store, bucket, key, path string, size int64, mod time.Time) error {
	body, err := store.Open(ctx, bucket, key, object.Get{})
	if err != nil {
		return fmt.Errorf("get: %w", err)
	}
	defer body.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, body)
	if err == nil && n != size {
		err = fmt.Errorf("read %d bytes, listing says %d", n, size)
	}
	if err == nil && !mod.IsZero() {
		err = os.Chtimes(path, mod, mod)
	}
	if err == nil && durable {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// syncTree flushes every directory under dir, so the names written are as durable
// as the files. Where a directory cannot be opened for sync (Windows), the files'
// own sync is what there is.
func syncTree(dir string) error {
	if !durable {
		return nil
	}
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			syncDir(p)
		}
		return err
	})
}

func syncDir(p string) {
	if d, err := os.Open(p); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// mark records that a directory is in use now. Best effort: it only protects the
// directory from a sibling's cleanup, and a failure means the next mark tries again.
func mark(dir string) {
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
}

// prune removes what no process needs: release directories other than `keep`
// that nobody has marked in `idle`, and temporary directories abandoned by a
// crash. An open file survives its directory's removal on Unix; on Windows the
// removal fails for a directory still open and is retried at the next swap.
func prune(root string, keep ...string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	now := time.Now()
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(root, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		age := now.Sub(info.ModTime())
		switch {
		case strings.HasPrefix(e.Name(), tmpPrefix):
			if age > abandoned {
				_ = os.RemoveAll(p)
			}
		case age > idle && !contains(keep, p):
			_ = os.RemoveAll(p)
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
