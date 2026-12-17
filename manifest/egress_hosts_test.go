package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A row names a destination the app's own code names. A host nobody reads in the
// source is a guess, and one that is not written yet would be one the app is
// refused: so every literal host in a row is found in the app's non-test source.
func TestEveryEgressHostIsNamedInTheAppsCode(t *testing.T) {
	for app, row := range Egress {
		var src strings.Builder
		for _, a := range Apps {
			if a.Name != app {
				continue
			}
			dir := filepath.Join("..", "apps", a.Pkg)
			if a.Pkg == "" {
				dir = filepath.Join("..", "apps", a.Name)
			}
			filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
					b, _ := os.ReadFile(p)
					src.Write(b)
				}
				return nil
			})
		}
		for _, h := range row.Hosts {
			if row.Tenant || strings.Contains(h, "*") {
				continue // a pattern is the policy's, not a literal in code
			}
			if !strings.Contains(src.String(), h) {
				t.Errorf("%s: %s is not named in apps/%s", app, h, app)
			}
		}
		if row.Hosts == nil && !row.Tenant {
			t.Errorf("%s: a row with no destination admits nothing; delete it", app)
		}
	}
}
