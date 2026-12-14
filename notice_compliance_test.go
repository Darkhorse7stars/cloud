package cloud_test

import (
	"bytes"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func TestLicenseAndNoticeFilesPresent(t *testing.T) {
	required := []string{
		"LICENSE",
		"LICENSE-APACHE",
		"LICENSE-MIT",
		"NOTICE",
		"THIRD_PARTY_NOTICES.md",
	}
	for _, name := range required {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Errorf("required compliance file %q missing or unreadable: %v", name, err)
			continue
		}
		if len(bytes.TrimSpace(data)) == 0 {
			t.Errorf("required compliance file %q is empty", name)
		}
	}
}

func TestNoAGPLModulesInGoMod(t *testing.T) {
	forbidden := []string{
		"github.com/hanzoai/dataroom",
		"github.com/hanzoai/esign",
		"github.com/hanzoai/captable",
		"github.com/carmel/gooxml",
		"github.com/hanzoai/otel-collector",
		"github.com/ethereum/go-ethereum",
	}
	for _, manifest := range []string{"go.mod", "go.sum"} {
		data, err := os.ReadFile(manifest)
		if err != nil {
			t.Fatalf("read %s: %v", manifest, err)
		}
		content := string(data)
		for _, mod := range forbidden {
			if strings.Contains(content, mod) {
				t.Errorf("%s contains forbidden AGPL/GPL module %q; clean-room native apps must not re-introduce it", manifest, mod)
			}
		}
	}
}

func TestNoO11yEnterpriseImports(t *testing.T) {
	root := filepath.Join("apps", "o11y")
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected %s directory to exist: %v", root, err)
	}

	forbiddenPrefixes := []string{
		"hanzo.ai/o11y/ee",
		"hanzo.ai/o11y/cmd/enterprise",
	}

	fset := token.NewFileSet()
	checkedFiles := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		checkedFiles++
		f, parseErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if parseErr != nil {
			t.Errorf("parse %s: %v", path, parseErr)
			return nil
		}
		for _, imp := range f.Imports {
			impPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				continue
			}
			for _, prefix := range forbiddenPrefixes {
				if impPath == prefix || strings.HasPrefix(impPath, prefix+"/") {
					t.Errorf("%s imports forbidden non-OSS o11y enterprise package %q", path, impPath)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if checkedFiles == 0 {
		t.Fatalf("no .go files found under %s", root)
	}
}

func isRootNoticeFile(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".go") {
		return false
	}
	return lower == "notice" || lower == "notice.txt" || lower == "notice.md"
}

func TestUpstreamNoticesReferenced(t *testing.T) {
	noticeBytes, err := os.ReadFile("NOTICE")
	if err != nil {
		t.Fatalf("read NOTICE: %v", err)
	}
	noticeText := string(noticeBytes)
	noticeLower := strings.ToLower(noticeText)

	cmd := exec.Command("go", "list", "-deps", "-f", "{{if .Module}}{{.Module.Path}}\t{{.Module.Dir}}{{end}}", "./cmd/cloud/...")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps ./cmd/cloud/... failed: %v\n%s", err, string(out))
	}

	modDirs := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		modPath := strings.TrimSpace(parts[0])
		modDir := strings.TrimSpace(parts[1])
		if modPath == "" || modPath == "hanzo.ai/cloud" || modDir == "" {
			continue
		}
		modDirs[modPath] = modDir
	}
	if len(modDirs) == 0 {
		t.Fatal("go list returned zero dependency modules for ./cmd/cloud/...")
	}

	modPaths := make([]string, 0, len(modDirs))
	for p := range modDirs {
		modPaths = append(modPaths, p)
	}
	sort.Strings(modPaths)

	noticeMods := 0
	for _, modPath := range modPaths {
		entries, readErr := os.ReadDir(modDirs[modPath])
		if readErr != nil {
			t.Errorf("read module dir for %s (%s): %v", modPath, modDirs[modPath], readErr)
			continue
		}
		hasNotice := false
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if isRootNoticeFile(e.Name()) {
				hasNotice = true
				break
			}
		}
		if !hasNotice {
			continue
		}
		noticeMods++
		if !strings.Contains(noticeLower, strings.ToLower(modPath)) {
			t.Errorf("compiled module %q carries a root NOTICE file, but is not referenced in root NOTICE", modPath)
		}
	}
	if noticeMods == 0 {
		t.Fatal("expected at least one compiled module carrying a root NOTICE file; found 0")
	}
	t.Logf("verified %d compiled modules with upstream NOTICE files across %d total dependency modules", noticeMods, len(modPaths))
}
