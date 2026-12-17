package iam

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// ONE WAY TO MINT A MACHINE TOKEN AT IAM. IAM answers a machine grant that asks
// no scope with the application's whole declared list, and this deployment's
// application declares the forge's write scopes, so every construction of a grant
// is a chance to mint a forge administrator by omission. A client_credentials
// grant is built by ClientCredentials alone, which asks MachineScope; a workload
// (jwt-bearer) grant by package secret alone, which refuses to ask none.
//
// The only other client_credentials forms in the tree go to other identity
// providers, and each is named here with the one it goes to.
func TestEveryMachineMintIsTheOneConstruction(t *testing.T) {
	root := filepath.Join("..", "..")
	elsewhere := map[string]string{
		filepath.Join("apps", "provider", "teams_events.go"): "Microsoft identity platform, scope api.botframework.com/.default",
		filepath.Join("apps", "provider", "payments.go"):     "PayPal's own OAuth endpoint, to verify a merchant's key",
	}
	grants := []struct {
		what  string
		home  string
		found *regexp.Regexp
	}{
		{"imports the clientcredentials package", filepath.Join("sdk", "iam", "url.go"), regexp.MustCompile(`"golang\.org/x/oauth2/clientcredentials"`)},
		{"builds a client_credentials grant by hand", filepath.Join("sdk", "iam", "url.go"), regexp.MustCompile(`"grant_type"\s*:\s*\{\s*"client_credentials"\s*\}|"grant_type",\s*"client_credentials"|grant_type=client_credentials`)},
		{"builds a workload (jwt-bearer) grant", filepath.Join("secret", "secret.go"), regexp.MustCompile(`"urn:ietf:params:oauth:grant-type:jwt-bearer"`)},
	}
	offenders := map[string][]string{}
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
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		for _, g := range grants {
			if rel != g.home && g.found.Match(b) && (g.home != filepath.Join("sdk", "iam", "url.go") || elsewhere[rel] == "") {
				offenders[g.what] = append(offenders[g.what], rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	for what, files := range offenders {
		// The test stand plays IAM and reads the grant it is sent; it mints nothing.
		files = slices.DeleteFunc(files, func(f string) bool { return f == filepath.Join("sdk", "forgetest", "forgetest.go") })
		if len(files) > 0 {
			t.Errorf("these %s instead of using the one construction: %v", what, files)
		}
	}
}
