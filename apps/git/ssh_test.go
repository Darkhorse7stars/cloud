package git

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

// TestGitKeysRetiredGone proves /v1/git/keys fails closed with HTTP 410 Gone
// directing callers to /v1/iam/ssh/ca and never creates a legacy ssh_keys.db.
func TestGitKeysRetiredGone(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		dataDir := mounted.Load().State.dataDir

		cases := []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodPost, "/v1/git/keys", map[string]any{"title": "laptop", "key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKey test@local"}},
			{http.MethodGet, "/v1/git/keys", nil},
			{http.MethodDelete, "/v1/git/keys/key_deadbeef", nil},
		}
		for _, tc := range cases {
			code, body := do(t, app, tc.method, tc.path, "acme", tc.body)
			if code != http.StatusGone {
				t.Fatalf("%s %s = %d (%s), want 410 Gone", tc.method, tc.path, code, body)
			}
			if !strings.Contains(string(body), "/v1/iam/ssh/ca") {
				t.Fatalf("%s %s body = %s, want pointer to /v1/iam/ssh/ca", tc.method, tc.path, body)
			}
		}

		// No legacy ssh_keys.db file may be created under the data directory.
		err := filepath.WalkDir(dataDir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.Contains(d.Name(), "ssh_keys") {
				t.Errorf("unexpected legacy bare-key database created at %s", path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk dataDir: %v", err)
		}
	})
}
