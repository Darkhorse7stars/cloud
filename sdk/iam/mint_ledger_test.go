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
	"strconv"
	"strings"
	"testing"
)

const (
	clientGrant = "client_credentials"
	bearerGrant = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	// readGrant is a declared grant read back: whatever it holds is then a value
	// in hand to build a grant with.
	readGrant = "a declared grant type, read back"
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
// builds none. An import of one of this module's packages resolves to its real
// declarations, so an exported constant holding a grant (iam.ClientGrant) is
// computed where another package reads it; and a file allowed to hold a grant
// may not hand it out — as an exported constant or variable, or as what an
// exported function returns. What the ledger cannot see is a grant assembled
// at run time from pieces no one of which names it; that is left to review.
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
	module := modulePath(t, filepath.Join(root, "go.mod"))
	tr := newTree()
	for dir, files := range dirs {
		byPkg := map[string][]*ast.File{}
		for _, path := range files {
			f, err := parser.ParseFile(tr.fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				continue
			}
			byPkg[f.Name.Name] = append(byPkg[f.Name.Name], f)
		}
		rel, _ := filepath.Rel(root, dir)
		path := strings.TrimSuffix(module+"/"+filepath.ToSlash(rel), "/.")
		// The importable package of a directory is its largest one that is not
		// main; a file kept out of the build by a tag may name another.
		importable := ""
		for name, pkg := range byPkg {
			if name != "main" && (importable == "" || len(pkg) > len(byPkg[importable])) {
				importable = name
			}
		}
		for name, pkg := range byPkg {
			key := path
			if name != importable {
				key = path + "@" + name
			}
			tr.files[key] = pkg
		}
	}
	offenders := map[string][]string{}
	for key, files := range tr.files {
		_, info := tr.check(key)
		for _, g := range grantsIn(tr.fset, files, info) {
			rel, _ := filepath.Rel(root, g.file)
			home := rel == home[g.grant] || rel == stand || (g.grant == clientGrant && elsewhere[rel] != "")
			switch {
			case home && !g.exposed:
				continue
			case home:
				rel += " (exports it)"
			}
			offenders[g.grant] = append(offenders[g.grant], rel)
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
		"escaped value":      `v.Set("grant_type", "client%5Fcredentials")`,
		"escaped key":        `body := "grant%5Ftype=client_credentials"`,
		"escaped body":       `body := "grant%5ftype%3dclient%5fcredentials"`,
		"escaped twice":      `body := "grant_type=client%255Fcredentials"`,
		"bearer dash":        `v.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt%2Dbearer")`,
		"field read back":    `x := struct{ GrantTypes []string }{GrantTypes: []string{"client_credentials"}}; v.Set("grant_type", x.GrantTypes[0])`,
		"declaration reused": `app.GrantTypes = []string{"client_credentials"}; v.Set("grant_type", app.GrantTypes[0])`,
		"declaration joined": `body := "grant_type=" + strings.Join(app.GrantTypes, "")`,
		"map key read back":  `m := map[string][]string{"grantTypes": {"client_credentials"}}; v.Set("grant_type", m["grantTypes"][0])`,
		"scalar under key":   `x := map[string]string{"grantTypes": "client_credentials"}; _ = x`,
		"computed list":      `g := "client_" + grant; x := map[string]any{"grantTypes": []string{g}}; _ = x`,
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
		if got := grantsInSource(t, imp, ""); !slices.Contains(got, found{"p.go", grant, false}) {
			t.Errorf("importing %s is not seen as a %s grant: %v", imp, grant, got)
		}
	}
	for name, stmt := range map[string]string{
		"a declaration":  `app.GrantTypes = []string{"authorization_code", "client_credentials"}`,
		"a field":        `x := struct{ GrantTypes []string }{GrantTypes: []string{"client_credentials"}}`,
		"a body to IAM":  `x := map[string]any{"grantTypes": []string{"client_credentials"}}`,
		"an elided list": `x := map[string][]string{"grantTypes": {"client_credentials"}}`,
		"a sentence":     `err := fmt.Errorf("usage is recorded by an application (IAM client_credentials)")`,
		"another grant":  `v.Set("grant_type", "authorization_code")`,
		"another enum":   `ok := o.Grant == "CLIENT_CREDENTIALS"`,
		"no grant named": `v.Set("grant_type", grant)`,
	} {
		if got := grantsInSource(t, "", stmt); len(got) != 0 {
			t.Errorf("%s: %s is read as a grant: %v", name, stmt, got)
		}
	}
}

// A grant another package of this module exports is a grant where it is read:
// its import resolves to its source, so the constant is computed at the call.
func TestTheLedgerReadsAGrantAcrossPackages(t *testing.T) {
	const g = "hanzo.ai/cloud/g"
	lib := "package g\nconst ClientGrant = \"client_credentials\"\nconst Prefix = \"urn:ietf:params:oauth:grant-type:\"\nconst Key = \"grant_type\"\n"
	for name, stmt := range map[string]string{
		"an exported constant": `v.Set("grant_type", g.ClientGrant)`,
		"a constant built on":  `v.Set(g.Key, g.Prefix+"jwt-bearer")`,
		"a form of its pieces": `body := g.Key + "=" + g.ClientGrant`,
	} {
		src := "package p\nimport (\"net/url\"\n\"hanzo.ai/cloud/g\")\nvar v url.Values\nfunc f() {\n" + stmt + "\n_ = body\n}\nvar body string\n"
		if got := grantsInTree(t, map[string]string{"p": src, g: lib}, "p"); !slices.ContainsFunc(got, func(f found) bool { return f.file == "p.go" }) {
			t.Errorf("%s: %s is not seen as a grant in the package that reads it: %v", name, stmt, got)
		}
	}
}

// A file allowed to hold a grant does not hand it out: an exported constant or
// variable holding it, or an exported function or method returning it, is
// exposed. Holding it unexported and building with it is not.
func TestAHomeExportsNoGrant(t *testing.T) {
	const head = "package p\nimport \"net/url\"\nvar v url.Values\nconst bearerGrant = \"urn:ietf:params:oauth:grant-type:jwt-bearer\"\ntype T struct{}\n"
	for name, decl := range map[string]string{
		"an exported constant": `const ClientGrant = "client_credentials"`,
		"an exported variable": `var BearerGrant = bearerGrant`,
		"one of several names": `const a, B = 1, bearerGrant`,
		"a function's result":  `func Grant() string { return bearerGrant }`,
		"a method's result":    `func (T) Grant() string { return "client_credentials" }`,
		"a form it returns":    `func Body() string { return "grant_type=client_credentials" }`,
	} {
		got := grantsInTree(t, map[string]string{"p": head + decl + "\n"}, "p")
		if !slices.ContainsFunc(got, func(f found) bool { return f.exposed }) {
			t.Errorf("%s: %s is not seen as handing the grant out: %v", name, decl, got)
		}
	}
	for name, decl := range map[string]string{
		"an unexported constant": `const clientGrant = "client_credentials"`,
		"built with, not handed": `func Mint() string { v.Set("grant_type", bearerGrant); return v.Encode() }`,
		"an unexported function": `func grant() string { return bearerGrant }`,
		"a closure's own return": `func Mint() string { f := func() string { return bearerGrant }; v.Set("grant_type", f()); return "" }`,
	} {
		got := grantsInTree(t, map[string]string{"p": head + decl + "\n"}, "p")
		if slices.ContainsFunc(got, func(f found) bool { return f.exposed }) {
			t.Errorf("%s: %s is read as handing the grant out: %v", name, decl, got)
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
	return grantsInTree(t, map[string]string{"p": src}, "p")
}

// grantsInTree is what grantsIn finds in the package at path of a tree whose
// packages are srcs (import path → the source of its one file, <base>.go), each
// import of one of them resolved to its source.
func grantsInTree(t *testing.T, srcs map[string]string, path string) []found {
	t.Helper()
	tr := newTree()
	for p, src := range srcs {
		f, err := parser.ParseFile(tr.fset, filepath.Base(p)+".go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		tr.files[p] = []*ast.File{f}
	}
	_, info := tr.check(path)
	return grantsIn(tr.fset, tr.files[path], info)
}

// found is one grant a file builds; exposed is that it hands the grant out, as
// the value of an exported constant or variable or the result of an exported
// function, so another package holds it without naming it.
type found struct {
	file, grant string
	exposed     bool
}

// tree is the module's own packages by import path, in one file set, each
// type-checked once and on demand: an import of one of them resolves to its
// real declarations, so a constant another package exports is computed where it
// is read. Every other import resolves to an empty package (stub).
type tree struct {
	fset  *gotoken.FileSet
	files map[string][]*ast.File
	pkgs  map[string]*types.Package
	infos map[string]*types.Info
}

func newTree() *tree {
	return &tree{fset: gotoken.NewFileSet(), files: map[string][]*ast.File{},
		pkgs: map[string]*types.Package{}, infos: map[string]*types.Info{}}
}

func (tr *tree) Import(path string) (*types.Package, error) {
	if _, ok := tr.files[path]; !ok {
		return stub{}.Import(path)
	}
	pkg, _ := tr.check(path)
	return pkg, nil
}

// check type-checks the package at path, once; a type error does not stop it. A
// package still being checked is a cycle, which Go forbids, and reads as empty.
func (tr *tree) check(path string) (*types.Package, *types.Info) {
	if pkg, seen := tr.pkgs[path]; seen {
		if pkg == nil {
			pkg, _ = stub{}.Import(path)
		}
		return pkg, tr.infos[path]
	}
	tr.pkgs[path] = nil
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	conf := types.Config{Importer: tr, Error: func(error) {}}
	pkg, _ := conf.Check(path, tr.fset, tr.files[path], info)
	if pkg == nil {
		pkg, _ = stub{}.Import(path)
	}
	tr.pkgs[path], tr.infos[path] = pkg, info
	return pkg, info
}

// modulePath is the module go.mod declares.
func modulePath(t *testing.T, gomod string) string {
	t.Helper()
	b, err := os.ReadFile(gomod)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if m, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(m)
		}
	}
	t.Fatalf("%s declares no module", gomod)
	return ""
}

// libraries build a grant themselves: importing one is a construction of it.
var libraries = map[string]string{
	"golang.org/x/oauth2/clientcredentials": clientGrant,
	"golang.org/x/oauth2/jwt":               bearerGrant,
}

// grantsIn is every grant one package builds: each string the type checker
// computes that names a grant, once percent-decoded, outside a GrantTypes
// declaration; each read of a declaration; and each import of a library that
// builds one, read with info, the package's types as tree computed them. Each
// is exposed when it is the value of an exported constant or variable or the
// result of an exported function or method.
func grantsIn(fset *gotoken.FileSet, files []*ast.File, info *types.Info) []found {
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
		s = strings.TrimSpace(decoded(s)) // grant names are case-sensitive (RFC 6749 §4.4.2)
		switch {
		case s == clientGrant || strings.Contains(s, "grant_type="+clientGrant):
			return clientGrant
		case strings.Contains(s, bearerGrant):
			return bearerGrant
		}
		return ""
	}
	// names reports whether e names an application's grant types: a GrantTypes
	// field, or the grantTypes key of a body sent to IAM.
	names := func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.Ident:
			return e.Name == "GrantTypes"
		case *ast.SelectorExpr:
			return e.Sel.Name == "GrantTypes"
		}
		k, ok := value(e)
		return ok && (strings.EqualFold(k, "grantTypes") || strings.EqualFold(k, "grant_types"))
	}
	// list reports whether e is a list of grant names fixed in the source
	// ([]string{"client_credentials"}, or {"client_credentials"} where the type is
	// elided): the one shape a declaration takes. A scalar, or a list holding
	// anything computed at run time, is not one.
	list := func(e ast.Expr) bool {
		cl, ok := e.(*ast.CompositeLit)
		if !ok {
			return false
		}
		strs := false
		if tv, ok := info.Types[cl]; ok && tv.Type != nil {
			if sl, ok := tv.Type.Underlying().(*types.Slice); ok {
				b, ok := sl.Elem().Underlying().(*types.Basic)
				strs = ok && b.Kind() == types.String
			}
		} else if at, ok := cl.Type.(*ast.ArrayType); ok {
			id, ok := at.Elt.(*ast.Ident)
			strs = ok && id.Name == "string"
		}
		if !strs {
			return false
		}
		for _, el := range cl.Elts {
			if _, ok := value(el); !ok {
				return false
			}
		}
		return true
	}
	var out []found
	// walk records every grant under n; exposed says each is handed out, and
	// exported that a return under n is an exported function's.
	var walk func(file string, n ast.Node, exposed, exported bool)
	walk = func(file string, n ast.Node, exposed, exported bool) {
		ast.Inspect(n, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ImportSpec:
				if g := libraries[strings.Trim(n.Path.Value, "\"`")]; g != "" {
					out = append(out, found{file, g, false})
				}
				return false
			case *ast.FuncLit:
				walk(file, n.Body, exposed, false) // its returns are its own
				return false
			case *ast.ReturnStmt:
				if exported && !exposed {
					for _, r := range n.Results {
						walk(file, r, true, exported)
					}
					return false
				}
			case *ast.KeyValueExpr:
				// A declaration: that an application holds these grants.
				if names(n.Key) && list(n.Value) {
					return false
				}
			case *ast.AssignStmt:
				if len(n.Lhs) == 1 && len(n.Rhs) == 1 && names(n.Lhs[0]) && list(n.Rhs[0]) {
					return false
				}
			case *ast.Field:
				return false // a struct tag or a field's type names nothing built
			case ast.Expr:
				// Anywhere else a declaration is read back, and what it holds is in
				// hand: x.GrantTypes[0], m["grantTypes"], a scalar under the key.
				if names(n) {
					out = append(out, found{file, readGrant, exposed})
					return false
				}
				if s, ok := value(n); ok {
					if g := grant(s); g != "" {
						out = append(out, found{file, g, exposed})
					}
					return false
				}
			}
			return true
		})
	}
	for _, f := range files {
		file := fset.Position(f.Pos()).Filename
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					walk(file, sp, ok && slices.ContainsFunc(vs.Names, (*ast.Ident).IsExported), false)
				}
			case *ast.FuncDecl:
				walk(file, d, false, d.Name.IsExported())
			}
		}
	}
	return out
}

// decoded is s with every %XX escape decoded, again while a pass decodes one
// (client%255Fcredentials is escaped twice): a form body is read decoded, so an
// escape spells the same grant.
func decoded(s string) string {
	for range 4 {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			if s[i] == '%' && i+2 < len(s) {
				if c, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					b.WriteByte(byte(c))
					i += 2
					continue
				}
			}
			b.WriteByte(s[i])
		}
		if b.String() == s {
			break
		}
		s = b.String()
	}
	return s
}

// stub resolves every import to an empty package of that path.
type stub struct{}

func (stub) Import(path string) (*types.Package, error) {
	p := types.NewPackage(path, filepath.Base(path))
	p.MarkComplete()
	return p, nil
}
