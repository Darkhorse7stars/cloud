package iam

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ONE CLIENT_CREDENTIALS MINT. IAM answers a grant that asks no scope with the
// application's whole declared list, and this deployment's application declares
// the forge's write scopes, so a second construction of the grant is a second
// chance to mint a forge administrator by omission. Every one goes through
// ClientCredentials, which asks MachineScope; this file is the only other place
// the package is named.
func TestEveryClientCredentialsMintIsClientCredentials(t *testing.T) {
	root := filepath.Join("..", "..")
	var offenders []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "vendor" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if rel == filepath.Join("sdk", "iam", "url.go") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(string(b), `"golang.org/x/oauth2/clientcredentials"`) {
			offenders = append(offenders, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if len(offenders) > 0 {
		t.Errorf("these build a client_credentials grant themselves instead of iam.ClientCredentials: %v", offenders)
	}
}
