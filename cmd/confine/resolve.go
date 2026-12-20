package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"hanzo.ai/cloud/internal/confine"
)

// resolve is the file to run: spec.Src itself, or the artifact it names by URL,
// fetched once and kept under its digest (the same cache zip keeps, so a digest is
// downloaded once whichever way a plugin is started).
func resolve(s confine.Spec) (string, error) {
	if !strings.HasPrefix(s.Src, "https://") && !strings.HasPrefix(s.Src, "http://") {
		return s.Src, nil
	}
	if s.Sum == "" || s.Sum == "-" {
		return "", fmt.Errorf("%s: a download with no digest is not run", s.Name)
	}
	if len(s.Sum) != 64 || strings.Trim(s.Sum, "0123456789abcdef") != "" {
		return "", fmt.Errorf("%s: %q is not a sha256 digest", s.Name, s.Sum)
	}
	cache := filepath.Join(s.Dir, "zip-plugins")
	if s.Dir == "" {
		cache = filepath.Join(os.TempDir(), "zip-plugins")
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return "", err
	}
	final := filepath.Join(cache, s.Sum)
	if _, err := os.Stat(final); err == nil {
		return final, nil // named by its digest: verified when it was put there
	}
	resp, err := http.Get(s.Src)
	if err != nil {
		return "", fmt.Errorf("%s: fetch: %w", s.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: fetch: %s", s.Name, resp.Status)
	}
	tmp, err := os.CreateTemp(cache, s.Name+"-*.part")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != s.Sum {
		return "", fmt.Errorf("%s: sha256 %s does not match %s: not run", s.Name, got, s.Sum)
	}
	if err := os.Chmod(tmp.Name(), 0o700); err != nil {
		return "", err
	}
	return final, os.Rename(tmp.Name(), final)
}
