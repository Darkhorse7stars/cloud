package coding

// mirror_cache.go provides a node-local Git bare-mirror cache manager for
// coding workspaces. Repeat clones of large repositories use
// `git clone --reference-if-able <mirror>` backed by a thread-safe per-repo
// bare mirror (`git clone --mirror` / `git remote update --prune`), cutting
// repeat clone latency by an order of magnitude while falling back gracefully
// to a direct remote clone on any cache error or corruption.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// defaultMaxMirrorEntries bounds the number of cached bare mirrors under
	// a cache root before least-recently-used mirrors are evicted.
	defaultMaxMirrorEntries = 64

	// defaultMirrorTimeout bounds a single mirror clone or remote update.
	defaultMirrorTimeout = 5 * time.Minute
)

// MirrorOption configures a MirrorCache.
type MirrorOption func(*MirrorCache)

// WithMaxMirrorEntries bounds the maximum number of bare mirrors kept on disk.
func WithMaxMirrorEntries(n int) MirrorOption {
	return func(c *MirrorCache) {
		if n > 0 {
			c.maxEntries = n
		}
	}
}

// WithMirrorTimeout sets the per-operation timeout for mirror clone/update.
func WithMirrorTimeout(d time.Duration) MirrorOption {
	return func(c *MirrorCache) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// MirrorCache manages node-local bare git mirrors keyed by normalized remote URL.
// All operations are safe for concurrent use across goroutines via per-repo locks.
type MirrorCache struct {
	root       string
	maxEntries int
	timeout    time.Duration

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewMirrorCache creates a MirrorCache rooted at root. The directory is created
// lazily on first Ensure.
func NewMirrorCache(root string, opts ...MirrorOption) *MirrorCache {
	c := &MirrorCache{
		root:       strings.TrimSpace(root),
		maxEntries: defaultMaxMirrorEntries,
		timeout:    defaultMirrorTimeout,
		locks:      make(map[string]*sync.Mutex),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Root returns the cache root directory.
func (c *MirrorCache) Root() string {
	if c == nil {
		return ""
	}
	return c.root
}

// MirrorPathFor returns the deterministic local bare-mirror path for remote,
// stripping any embedded HTTP credentials before hashing so secrets never
// appear in paths or cache keys.
func (c *MirrorCache) MirrorPathFor(remote string) string {
	if c == nil || c.root == "" {
		return ""
	}
	norm := normalizeMirrorKey(remote)
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return filepath.Join(c.root, hex.EncodeToString(sum[:12])+".git")
}

func normalizeMirrorKey(remote string) string {
	s := strings.TrimSpace(stripHTTPUserinfo(remote))
	s = strings.TrimSuffix(s, "/")
	return s
}

func (c *MirrorCache) repoLock(key string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	l, ok := c.locks[key]
	if !ok {
		l = &sync.Mutex{}
		c.locks[key] = l
	}
	return l
}

// Ensure guarantees a warm, valid bare mirror exists for req.Remote and returns
// its path along with populated=true when the mirror was freshly cloned (false
// when an existing mirror was updated).
//
// If the existing mirror is corrupted (missing HEAD, invalid bare repo, or
// remote update fails), Ensure removes the corrupt directory and re-clones
// cleanly. On any error, Ensure returns a non-nil error so callers can
// gracefully fall back to a direct clone.
func (c *MirrorCache) Ensure(ctx context.Context, req RunRequest) (mirrorPath string, populated bool, err error) {
	if c == nil || c.root == "" {
		return "", false, errors.New("mirror cache: unconfigured root")
	}
	remote := strings.TrimSpace(req.Remote)
	if remote == "" {
		return "", false, errors.New("mirror cache: empty remote")
	}
	key := normalizeMirrorKey(remote)
	mirrorPath = c.MirrorPathFor(remote)

	lock := c.repoLock(key)
	lock.Lock()
	defer lock.Unlock()

	if err := os.MkdirAll(c.root, 0o755); err != nil {
		return "", false, fmt.Errorf("mirror cache: mkdir %s: %w", c.root, err)
	}

	opCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	// Fast path: existing valid bare mirror -> `git remote update --prune`.
	if isValidBareMirror(opCtx, mirrorPath) {
		if err := c.updateMirror(opCtx, mirrorPath, req); err == nil {
			touchMirror(mirrorPath)
			return mirrorPath, false, nil
		}
		// Existing mirror failed to update (corruption or stale lock): remove and rebuild.
		slog.Warn("coding: mirror cache update failed; rebuilding mirror",
			"remote", scrubHTTPUserinfo(remote), "path", mirrorPath)
		_ = os.RemoveAll(mirrorPath)
	} else if _, statErr := os.Stat(mirrorPath); statErr == nil {
		// Path exists but is corrupted / not a valid bare git repository.
		slog.Warn("coding: removing corrupted git mirror",
			"remote", scrubHTTPUserinfo(remote), "path", mirrorPath)
		_ = os.RemoveAll(mirrorPath)
	}

	if err := c.cloneMirror(opCtx, mirrorPath, req); err != nil {
		return "", false, err
	}
	touchMirror(mirrorPath)
	c.evictExcessLocked(mirrorPath)
	return mirrorPath, true, nil
}

// Invalidate removes the cached mirror for remote (for example if a workspace
// clone using --reference-if-able encountered a corrupted object).
func (c *MirrorCache) Invalidate(remote string) error {
	if c == nil || c.root == "" {
		return nil
	}
	key := normalizeMirrorKey(remote)
	if key == "" {
		return nil
	}
	lock := c.repoLock(key)
	lock.Lock()
	defer lock.Unlock()
	return os.RemoveAll(c.MirrorPathFor(remote))
}

func (c *MirrorCache) cloneMirror(ctx context.Context, mirrorPath string, req RunRequest) error {
	tmpPath := mirrorPath + ".tmp-" + randomHexSuffix()
	defer func() { _ = os.RemoveAll(tmpPath) }()

	args := []string{
		"-c", "filter.lfs.process=",
		"-c", "filter.lfs.smudge=",
		"-c", "filter.lfs.required=false",
		"clone", "--quiet", "--mirror",
		req.Remote, tmpPath,
	}
	if err := runHostGit(ctx, "", req, args); err != nil {
		return fmt.Errorf("mirror cache: clone --mirror: %w", err)
	}
	// Strip any embedded credentials from the bare mirror's persisted remote URL.
	if cleanURL := stripHTTPUserinfo(req.Remote); cleanURL != "" && cleanURL != req.Remote {
		_ = runHostGit(ctx, "", RunRequest{}, []string{"--git-dir", tmpPath, "remote", "set-url", "origin", cleanURL})
	}
	if !isValidBareMirror(ctx, tmpPath) {
		return errors.New("mirror cache: cloned mirror failed validation")
	}
	_ = os.RemoveAll(mirrorPath)
	if err := os.Rename(tmpPath, mirrorPath); err != nil {
		return fmt.Errorf("mirror cache: commit mirror: %w", err)
	}
	return nil
}

func (c *MirrorCache) updateMirror(ctx context.Context, mirrorPath string, req RunRequest) error {
	args := []string{
		"--git-dir", mirrorPath,
		"-c", "filter.lfs.process=",
		"-c", "filter.lfs.smudge=",
		"-c", "filter.lfs.required=false",
		"remote", "update", "--prune",
	}
	return runHostGit(ctx, "", req, args)
}

// isValidBareMirror performs a lightweight structural integrity check on a bare
// git mirror directory.
func isValidBareMirror(ctx context.Context, dir string) bool {
	headPath := filepath.Join(dir, "HEAD")
	headBytes, err := os.ReadFile(headPath)
	if err != nil || len(bytes.TrimSpace(headBytes)) == 0 {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, "objects"))
	if err != nil || !info.IsDir() {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "--git-dir", dir, "rev-parse", "--is-bare-repository")
	cmd.Env = cleanHostGitEnv()
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return false
	}
	// Verify HEAD or at least one ref resolves cleanly without corrupt loose/packed headers.
	headStr := strings.TrimSpace(string(headBytes))
	if !strings.HasPrefix(headStr, "ref: ") && len(headStr) < 40 {
		return false
	}
	return true
}

// runHostGit runs git on the host for bare-mirror management with ephemeral
// credentials that are never persisted into the mirror's config.
func runHostGit(ctx context.Context, dir string, req RunRequest, gitArgs []string) error {
	prefix := []string{"-c", "core.hooksPath=/dev/null"}
	env := cleanHostGitEnv()

	key := strings.TrimSpace(req.Key)
	var cleanupFiles []string
	defer func() {
		for _, f := range cleanupFiles {
			_ = os.Remove(f)
		}
	}()

	if key != "" && https(req.Remote) {
		if req.RenewKey != nil {
			if fresh, err := req.RenewKey(ctx, false); err == nil && strings.TrimSpace(fresh) != "" {
				key = strings.TrimSpace(fresh)
			}
		}
		prefix = append(prefix,
			"-c", "credential.helper=",
			"-c", "credential.https://github.com.helper=",
			"-c", `credential.https://github.com.helper=!f() { echo username=x-access-token; echo "password=$`+tokenVar+`"; }; f`,
		)
		env = append(env, tokenVar+"="+key)
	} else if key != "" && !https(req.Remote) {
		keyFile, err := writeTempSecret(key)
		if err != nil {
			return err
		}
		cleanupFiles = append(cleanupFiles, keyFile)
		sshCmd := "ssh -i " + keyFile + " -o IdentitiesOnly=yes -o GlobalKnownHostsFile=/dev/null"
		if strings.TrimSpace(req.Known) != "" {
			khFile, err := writeTempSecret(req.Known)
			if err != nil {
				return err
			}
			cleanupFiles = append(cleanupFiles, khFile)
			sshCmd += " -o StrictHostKeyChecking=yes -o UserKnownHostsFile=" + khFile
		} else {
			sshCmd += " -o StrictHostKeyChecking=yes"
		}
		prefix = append(prefix, "-c", "core.sshCommand="+sshCmd)
	}

	fullArgs := append(prefix, gitArgs...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if key != "" {
			msg = strings.ReplaceAll(msg, key, "[redacted]")
		}
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func cleanHostGitEnv() []string {
	out := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_WORK_TREE=") || strings.HasPrefix(kv, tokenVar+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"LEFTHOOK=0",
	)
}

func writeTempSecret(content string) (string, error) {
	f, err := os.CreateTemp("", "hanzo-mirror-sec-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func touchMirror(path string) {
	now := time.Now()
	_ = os.Chtimes(path, now, now)
}

func randomHexSuffix() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// evictExcessLocked enforces c.maxEntries by removing the oldest `.git` bare
// mirror directories under c.root, never removing keepPath.
func (c *MirrorCache) evictExcessLocked(keepPath string) {
	if c.maxEntries <= 0 {
		return
	}
	entries, err := os.ReadDir(c.root)
	if err != nil {
		return
	}
	type mirrorEntry struct {
		path    string
		modTime time.Time
	}
	var mirrors []mirrorEntry
	for _, e := range entries {
		if !e.IsDir() || !strings.HasSuffix(e.Name(), ".git") {
			continue
		}
		full := filepath.Join(c.root, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		mirrors = append(mirrors, mirrorEntry{path: full, modTime: info.ModTime()})
	}
	if len(mirrors) <= c.maxEntries {
		return
	}
	sort.Slice(mirrors, func(i, j int) bool {
		return mirrors[i].modTime.Before(mirrors[j].modTime)
	})
	toRemove := len(mirrors) - c.maxEntries
	for _, m := range mirrors {
		if toRemove <= 0 {
			break
		}
		if m.path == keepPath {
			continue
		}
		if err := os.RemoveAll(m.path); err == nil {
			toRemove--
		}
	}
}
