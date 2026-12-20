package main

import (
	"bufio"
	"flag"
	"fmt"
	"hanzo.ai/cloud/manifest"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const ledger = "egress.allow"

func main() {
	root := flag.String("root", ".", "module root")
	inventory := flag.Bool("inventory", false, "print every finding counted by app and kind, and exit 0")
	allow := flag.Bool("allow", false, "print the findings in egress.allow's format and exit 0")
	ungated := flag.Bool("ungated", false, "print the apps with no egress policy, which are not on the gate, and exit 0")
	flag.Parse()
	if *ungated {
		for _, a := range manifest.Ungated() {
			fmt.Println(a)
		}
		return
	}

	fs, err := scanTree(*root)
	if err == nil {
		var cl []Finding
		if cl, err = closure(*root); err == nil {
			fs = append(fs, cl...)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "egress:", err)
		os.Exit(2)
	}
	switch {
	case *inventory:
		inv(os.Stdout, fs)
		return
	case *allow:
		ledgerText(os.Stdout, kinds(fs))
		return
	}
	want, err := readLedger(filepath.Join(*root, ledger))
	if err != nil {
		fmt.Fprintln(os.Stderr, "egress:", err)
		os.Exit(2)
	}
	problems := compare(kinds(fs), want)
	problems = append(problems, unlisted(want)...)
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "egress:", p)
		}
		os.Exit(1)
	}
}

// unlisted is the ledger and the list of apps with a network of their own held to be
// one: a line that says an app's code dials, listens or runs a network tool is true
// only for an app that runs without the block, so an app with no network
// (manifest.Network) may not have one. Delete the line when the code is fixed, and
// the app's entry in manifest.Network with it.
func unlisted(want map[string]map[Kind]bool) []string {
	var out []string
	for _, dir := range sorted(want) {
		app, ok := appOf(dir)
		if !ok || !runsAsProcess(app) {
			continue
		}
		for _, k := range sorted(want[dir]) {
			if connects(k) && !manifest.Direct(app) {
				out = append(out, fmt.Sprintf("%s: %s is listed as something the code does, and %s has no network (it is not in manifest.Network): it would only fail. Remove the line with the code, or list the app.", dir, k, app))
			}
		}
	}
	return out
}

// runsAsProcess is whether app is one the host starts as a plugin process: the
// block starts there. An app that runs inside the host, or that no row names,
// has no process of its own to block.
func runsAsProcess(app string) bool {
	for _, a := range manifest.Apps {
		if a.Name == app {
			return !a.Embedded && !a.Coresident
		}
	}
	return false
}

// appOf is the app whose code is in dir (apps/<pkg> or plugin/<name>).
func appOf(dir string) (string, bool) {
	if p, ok := strings.CutPrefix(dir, "plugin/"); ok && !strings.Contains(p, "/") {
		return p, true
	}
	if p, ok := strings.CutPrefix(dir, "apps/"); ok && !strings.Contains(p, "/") {
		if n := manifest.NameFor(p); n != "" {
			return n, true
		}
		return p, true
	}
	return "", false
}

// connects is whether a kind is a connection the process makes, as against the
// size of what it links or how it reads a transport.
func connects(k Kind) bool {
	switch k {
	case Dial, Listen, Transport, SQL, SMTP, WS, Driver, Exec:
		return true
	}
	return false
}

// readLedger reads "<dir> <kind>..." lines; # starts a comment.
func readLedger(path string) (map[string]map[Kind]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m := map[string]map[Kind]bool{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 2 {
			return nil, fmt.Errorf("%s:%d: want \"<dir> <kind>...\"", path, n)
		}
		if m[parts[0]] == nil {
			m[parts[0]] = map[Kind]bool{}
		}
		for _, k := range parts[1:] {
			m[parts[0]][Kind(k)] = true
		}
	}
	return m, sc.Err()
}

// compare returns what differs between what is found and what the ledger allows,
// in both directions: a breach not listed is new, a listed one not found is a line
// to delete.
func compare(found, allowed map[string]map[Kind]bool) []string {
	var out []string
	for _, dir := range sorted(found) {
		for _, k := range sorted(found[dir]) {
			if !allowed[dir][k] {
				out = append(out, fmt.Sprintf("%s: %s is not allowed. A plugin makes no connection of its own: send HTTP through sdk/egress and data through its session. See cmd/egress/doc.go.", dir, k))
			}
		}
	}
	for _, dir := range sorted(allowed) {
		for _, k := range sorted(allowed[dir]) {
			if !found[dir][k] {
				out = append(out, fmt.Sprintf("%s: %s is no longer found; delete it from %s so the ledger stays the work left.", dir, k, ledger))
			}
		}
	}
	return out
}

func ledgerText(w *os.File, m map[string]map[Kind]bool) {
	for _, dir := range sorted(m) {
		ks := sorted(m[dir])
		parts := make([]string, len(ks))
		for i, k := range ks {
			parts[i] = string(k)
		}
		fmt.Fprintf(w, "%s %s\n", dir, strings.Join(parts, " "))
	}
}

// inv prints the findings counted by kind and by directory, then the exec lines.
func inv(w *os.File, fs []Finding) {
	byKind := map[Kind]map[string]int{}
	files := map[Kind]map[string]bool{}
	for _, f := range fs {
		if byKind[f.Kind] == nil {
			byKind[f.Kind], files[f.Kind] = map[string]int{}, map[string]bool{}
		}
		byKind[f.Kind][f.Dir]++
		files[f.Kind][f.File] = true
	}
	for _, k := range sorted(byKind) {
		total := 0
		for _, n := range byKind[k] {
			total += n
		}
		fmt.Fprintf(w, "%-12s %4d sites, %3d files, %3d dirs\n", k, total, len(files[k]), len(byKind[k]))
	}
	fmt.Fprintln(w)
	type row struct {
		dir string
		n   int
		ks  []string
	}
	per := map[string]*row{}
	for _, f := range fs {
		if strings.HasPrefix(string(f.Kind), "link-") {
			continue
		}
		r := per[f.Dir]
		if r == nil {
			r = &row{dir: f.Dir}
			per[f.Dir] = r
		}
		r.n++
	}
	for dir, ks := range kinds(fs) {
		if r := per[dir]; r != nil {
			for _, k := range sorted(ks) {
				if !strings.HasPrefix(string(k), "link-") {
					r.ks = append(r.ks, string(k))
				}
			}
		}
	}
	rows := make([]*row, 0, len(per))
	for _, r := range per {
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].n != rows[j].n {
			return rows[i].n > rows[j].n
		}
		return rows[i].dir < rows[j].dir
	})
	for _, r := range rows {
		fmt.Fprintf(w, "%4d  %-28s %s\n", r.n, r.dir, strings.Join(r.ks, " "))
	}
	fmt.Fprintln(w)
	cmds := map[string]int{}
	for _, f := range fs {
		if f.Kind == Exec {
			cmds[strings.TrimPrefix(f.Detail, "exec.")]++
		}
	}
	for _, c := range sorted(cmds) {
		fmt.Fprintf(w, "%4d  %s\n", cmds[c], c)
	}
	linkTotals := map[Kind]int{}
	for _, f := range fs {
		if strings.HasPrefix(string(f.Kind), "link-") {
			linkTotals[f.Kind]++
		}
	}
	fmt.Fprintln(w)
	for _, k := range sorted(linkTotals) {
		fmt.Fprintf(w, "%-12s linked by %3d plugin binaries\n", k, linkTotals[k])
	}
}
