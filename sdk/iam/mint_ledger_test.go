package iam

import (
	"go/ast"
	"go/constant"
	"go/parser"
	gotoken "go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	clientGrant = "client_credentials"
	bearerGrant = "urn:ietf:params:oauth:grant-type:jwt-bearer"
)

// ONE WAY TO MINT A MACHINE TOKEN AT IAM. IAM answers a machine grant that asks
// no scope with the application's whole declared list, and this deployment's
// application declares the forge's write scopes, so every construction of a grant
// is a chance to mint a forge administrator by omission. A client_credentials
// grant is built by ClientCredentials alone, which asks MachineScope; a workload
// (jwt-bearer) grant by package secret alone, which refuses to ask none.
//
// The rule is deny by default, by value: any string the type checker can
// compute (a literal, a concatenation, a constant) that is the client_credentials
// grant, or a form body naming it, or that holds the jwt-bearer grant, is a
// construction of it, wherever it sits — a url.Values key, a Set, a
// fmt.Sprintf argument, a strings.Join element, a struct field's value, a
// variable holding the key, a form body, a url-escaped body. So is importing a
// library that builds one (golang.org/x/oauth2/clientcredentials,
// golang.org/x/oauth2/jwt). Declaring that an application holds a grant
// (GrantTypes: {"client_credentials"}, or "grantTypes" in a body sent to IAM) is
// the one place the name may appear elsewhere; a sentence that mentions a grant
// builds none. What the ledger cannot see is a grant assembled at run time from
// pieces no one of which names it; that is left to review.
//
// The only other client_credentials forms in the tree go to other identity
// providers, and each is named here with the one it goes to.
func TestEveryMachineMintIsTheOneConstruction(t *testing.T) {
	root := filepath.Join("..", "..")
	elsewhere := map[string]string{
		filepath.Join("apps", "provider", "teams_events.go"): "Microsoft identity platform, scope api.botframework.com/.default",
		filepath.Join("apps", "provider", "payments.go"):     "PayPal's own OAuth endpoint, to verify a merchant's key",
	}
	home := map[string]string{
		clientGrant: filepath.Join("sdk", "iam", "url.go"),
		bearerGrant: filepath.Join("secret", "secret.go"),
	}
	// The test stand plays IAM and reads the grant it is sent; it mints nothing.
	stand := filepath.Join("sdk", "forgetest", "forgetest.go")

	dirs := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "vendor" || d.Name() == "node_modules" || d.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			dirs[filepath.Dir(path)] = append(dirs[filepath.Dir(path)], path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	offenders := map[string][]string{}
	for _, files := range dirs {
		fset := gotoken.NewFileSet()
		byPkg := map[string][]*ast.File{}
		for _, path := range files {
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				continue
			}
			byPkg[f.Name.Name] = append(byPkg[f.Name.Name], f)
		}
		for _, pkg := range byPkg {
			for _, g := range grantsIn(fset, pkg) {
				rel, _ := filepath.Rel(root, g.file)
				if rel == home[g.grant] || rel == stand || (g.grant == clientGrant && elsewhere[rel] != "") {
					continue
				}
				offenders[g.grant] = append(offenders[g.grant], rel)
			}
		}
	}
	for grant, files := range offenders {
		slices.Sort(files)
		t.Errorf("these build a %s grant instead of using the one construction: %v", grant, slices.Compact(files))
	}
	for _, f := range []string{"url.go"} {
		b, err := os.ReadFile(f)
		if err != nil || !strings.Contains(string(b), `"golang.org/x/oauth2/clientcredentials"`) {
			t.Fatalf("%s no longer holds the one client_credentials construction", f)
		}
	}
}

// The ledger reads a grant whatever it is spelled as: every shape a hand-built
// grant has taken, and the ones a review would miss, are caught, and declaring
// that an application holds a grant is not.
func TestTheLedgerReadsAGrantNotItsSpelling(t *testing.T) {
	built := map[string]string{
		"url.Values literal": `v := url.Values{"grant_type": []string{"client_credentials"}}`,
		"short literal":      `v := url.Values{"grant_type": {"client_credentials"}}`,
		"Set":                `v.Set("grant_type", "client_credentials")`,
		"constants":          `const g, k = "client_" + "credentials", "grant" + "_type"; v.Add(k, g)`,
		"form body":          `body := "scope=openid&grant_type=client_credentials"`,
		"bearer split":       `v.Set("grant_type", "urn:ietf:params:oauth:grant-type:"+"jwt-bearer")`,
		"bearer anywhere":    `const assertion = "urn:ietf:params:oauth:" + "grant-type:jwt-bearer"`,
		"bearer escaped":     `body := "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer"`,
		"struct field":       `r := struct{ GrantType string }{}; _ = map[string]string{"grant_type": "client_credentials"}`,
		"Sprintf":            `body := fmt.Sprintf("grant_type=%s", "client_credentials")`,
		"bearer Sprintf":     `body := fmt.Sprintf("grant_type=%s", "urn:ietf:params:oauth:grant-type:jwt-bearer")`,
		"key in a variable":  `k := "grant_type"; v.Set(k, "client_credentials")`,
		"strings.Join":       `body := strings.Join([]string{"grant_type", "client_credentials"}, "=")`,
		"json-tag struct":    `body := struct{ G string ` + "`json:\"grant_type\"`" + ` }{G: "client_credentials"}`,
		"tagged assignment":  `var b struct{ G string }; b.G = "client_credentials"`,
	}
	for name, stmt := range built {
		if got := grantsInSource(t, "", stmt); len(got) == 0 {
			t.Errorf("%s: %s is not seen as a grant", name, stmt)
		}
	}
	for imp, grant := range map[string]string{
		"golang.org/x/oauth2/clientcredentials": clientGrant,
		"golang.org/x/oauth2/jwt":               bearerGrant,
	} {
		if got := grantsInSource(t, imp, ""); !slices.Contains(got, found{"p.go", grant}) {
			t.Errorf("importing %s is not seen as a %s grant: %v", imp, grant, got)
		}
	}
	for name, stmt := range map[string]string{
		"a declaration":  `app.GrantTypes = []string{"authorization_code", "client_credentials"}`,
		"a field":        `x := struct{ GrantTypes []string }{GrantTypes: []string{"client_credentials"}}`,
		"a body to IAM":  `x := map[string]any{"grantTypes": []string{"client_credentials"}}`,
		"a sentence":     `err := fmt.Errorf("usage is recorded by an application (IAM client_credentials)")`,
		"another grant":  `v.Set("grant_type", "authorization_code")`,
		"no grant named": `v.Set("grant_type", grant)`,
	} {
		if got := grantsInSource(t, "", stmt); len(got) != 0 {
			t.Errorf("%s: %s is read as a grant: %v", name, stmt, got)
		}
	}
}

func grantsInSource(t *testing.T, imp, stmt string) []found {
	t.Helper()
	src := "package p\nimport (\n\"fmt\"\n\"net/url\"\n\"strings\"\n"
	if imp != "" {
		src += "_ \"" + imp + "\"\n"
	}
	src += ")\nvar _, _ = fmt.Sprint, strings.Join\nvar v url.Values\nvar grant string\nvar app struct{ GrantTypes []string }\nfunc f() {\n" + stmt + "\n}\n"
	fset := gotoken.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	return grantsIn(fset, []*ast.File{f})
}

type found struct{ file, grant string }

// libraries build a grant themselves: importing one is a construction of it.
var libraries = map[string]string{
	"golang.org/x/oauth2/clientcredentials": clientGrant,
	"golang.org/x/oauth2/jwt":               bearerGrant,
}

// grantsIn is every grant one package builds: each string the type checker
// computes that names a grant, outside a GrantTypes declaration, and each import
// of a library that builds one. Imports resolve to empty packages, so what it
// computes is what the package's own source fixes; a type error elsewhere does
// not stop it.
func grantsIn(fset *gotoken.FileSet, files []*ast.File) []found {
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	conf := types.Config{
		Importer: stub{},
		Error:    func(error) {},
	}
	_, _ = conf.Check(files[0].Name.Name, fset, files, info)
	value := func(e ast.Expr) (string, bool) {
		tv, ok := info.Types[e]
		if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
			if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == gotoken.STRING {
				return constant.StringVal(constant.MakeFromLiteral(lit.Value, lit.Kind, 0)), true
			}
			return "", false
		}
		return constant.StringVal(tv.Value), true
	}
	grant := func(s string) string {
		switch {
		case s == clientGrant || strings.Contains(s, "grant_type="+clientGrant):
			return clientGrant
		case strings.Contains(s, bearerGrant) || strings.Contains(strings.ToLower(s), "grant-type%3ajwt-bearer"):
			return bearerGrant
		}
		return ""
	}
	// declares reports whether e names an application's grant types (a GrantTypes
	// field, or the grantTypes key of a body sent to IAM): the one place a grant
	// is named without being built.
	declares := func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.Ident:
			return e.Name == "GrantTypes"
		case *ast.SelectorExpr:
			return e.Sel.Name == "GrantTypes"
		}
		k, ok := value(e)
		return ok && (strings.EqualFold(k, "grantTypes") || strings.EqualFold(k, "grant_types"))
	}
	var out []found
	for _, f := range files {
		file := fset.Position(f.Pos()).Filename
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ImportSpec:
				if g := libraries[strings.Trim(n.Path.Value, "\"`")]; g != "" {
					out = append(out, found{file, g})
				}
				return false
			case *ast.KeyValueExpr:
				if declares(n.Key) {
					return false
				}
			case *ast.AssignStmt:
				if len(n.Lhs) == 1 && declares(n.Lhs[0]) {
					return false
				}
			case *ast.Field:
				return false // a struct tag or a field's type names nothing built
			case ast.Expr:
				if s, ok := value(n); ok {
					if g := grant(s); g != "" {
						out = append(out, found{file, g})
					}
					return false
				}
			}
			return true
		})
	}
	return out
}

// stub resolves every import to an empty package of that path.
type stub struct{}

func (stub) Import(path string) (*types.Package, error) {
	p := types.NewPackage(path, filepath.Base(path))
	p.MarkComplete()
	return p, nil
}
