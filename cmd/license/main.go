package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// A rule names a license by a phrase its text always carries. The GPL family is
// matched on the upper-case title, which is how the licenses print it; the LGPL
// body refers to "the GNU General Public License" in mixed case and must not
// read as a GPL.
type rule struct {
	id   string
	kind kind
	re   *regexp.Regexp
}

// kind is what a license means for the build. A denied license fails it. A license
// under review is printed on every run and does not: it is not copyleft, but it is
// not one of our own lines either, and someone has to be able to see it.
type kind int

const (
	permitted kind = iota
	deny
	review
)

var rules = []rule{
	{"AGPL", deny, regexp.MustCompile(`GNU AFFERO GENERAL PUBLIC LICENSE|SPDX-License-Identifier:[^\n]*AGPL`)},
	{"SSPL", deny, regexp.MustCompile(`Server Side Public License`)},
	{"BUSL", deny, regexp.MustCompile(`Business Source License`)},
	{"LGPL", deny, regexp.MustCompile(`GNU LESSER GENERAL PUBLIC LICENSE|GNU LIBRARY GENERAL PUBLIC LICENSE`)},
	{"GPL", deny, regexp.MustCompile(`GNU GENERAL PUBLIC LICENSE`)},
	{"Lux", review, regexp.MustCompile(`Lux Ecosystem License`)},
	{"Apache-2.0", permitted, regexp.MustCompile(`(?i)Apache License,?\s+Version 2\.0`)},
	{"MIT", permitted, regexp.MustCompile(`(?i)Permission is hereby granted, free of charge`)},
	{"BSD", permitted, regexp.MustCompile(`(?i)Redistribution and use in source and binary forms`)},
	{"ISC", permitted, regexp.MustCompile(`(?i)Permission to use, copy, modify, and(/or)? distribute this software for any\s+purpose`)},
	{"MPL-2.0", permitted, regexp.MustCompile(`Mozilla Public License,? (Version|v\.?) ?2\.0`)},
	{"MIT-or-Apache-2.0", permitted, regexp.MustCompile(`(?is)licensed under either of\s+MIT\b.{0,120}\bor\s+Apache-2\.0`)},
	{"Unlicense", permitted, regexp.MustCompile(`This is free and unencumbered software released into the public domain`)},
	{"CC0", permitted, regexp.MustCompile(`CC0 1\.0 Universal|Creative Commons Zero`)},
	{"0BSD", permitted, regexp.MustCompile(`Zero-Clause BSD|BSD Zero Clause`)},
	{"Zlib", permitted, regexp.MustCompile(`(?i)This software is provided 'as-is', without any express or implied warranty`)},
	{"BSL-1.0", permitted, regexp.MustCompile(`Boost Software License`)},
	{"BlueOak", permitted, regexp.MustCompile(`Blue Oak Model License`)},
}

// licenseFile is a file at a module root that states the module's license.
var licenseFile = regexp.MustCompile(`(?i)^(licen[cs]e|copying|unlicen[cs]e)([-._].*)?$`)

// classify names every license the text carries, by what it means for the build.
func classify(text []byte) (denied, reviewed, ok []string) {
	for _, r := range rules {
		if !r.re.Match(text) {
			continue
		}
		switch r.kind {
		case deny:
			denied = append(denied, r.id)
		case review:
			reviewed = append(reviewed, r.id)
		default:
			ok = append(ok, r.id)
		}
	}
	return denied, reviewed, ok
}

// module is one entry of the linked module graph and what its license says.
type module struct {
	Path, Version, Dir string
	Denied, Reviewed   []string
	Permitted          []string
	Files              int
	Allowed            string // the allow file's reason, when it excuses this module
}

// verdict is what stops the build: a denied license, and nothing else.
func (m module) verdict() string { return strings.Join(m.Denied, "+") }

// note is what a reviewer should see about a module the build accepts: a license
// of ours that is not permissive, no license at all, or one this tool cannot read.
func (m module) note() string {
	switch {
	case len(m.Reviewed) > 0:
		return strings.Join(m.Reviewed, "+")
	case m.Files == 0:
		return "no license file"
	case len(m.Permitted) == 0 && len(m.Denied) == 0:
		return "unrecognized license"
	}
	return ""
}

// read answers the license of the module in dir.
func read(path, version, dir string) (module, error) {
	m := module{Path: path, Version: version, Dir: dir}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return m, fmt.Errorf("%s@%s: %w", path, version, err)
	}
	seenD, seenR, seenP := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !licenseFile.MatchString(e.Name()) {
			continue
		}
		text, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return m, err
		}
		m.Files++
		d, r, p := classify(text)
		for _, id := range d {
			if !seenD[id] {
				seenD[id] = true
				m.Denied = append(m.Denied, id)
			}
		}
		for _, id := range r {
			if !seenR[id] {
				seenR[id] = true
				m.Reviewed = append(m.Reviewed, id)
			}
		}
		for _, id := range p {
			if !seenP[id] {
				seenP[id] = true
				m.Permitted = append(m.Permitted, id)
			}
		}
	}
	return m, nil
}

// graph lists the modules that supply a package the patterns link.
func graph(root string, patterns []string) ([]module, error) {
	args := append([]string{"list", "-deps", "-e", "-f",
		`{{if and .Module (not .Standard) (not .Module.Main)}}{{.Module.Path}}` + "\t" + `{{.Module.Version}}` + "\t" + `{{.Module.Dir}}{{end}}`},
		patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w\n%s", err, stderr.String())
	}
	seen := map[string]bool{}
	var mods []module
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		if len(f) != 3 || seen[f[0]+"@"+f[1]] {
			continue
		}
		seen[f[0]+"@"+f[1]] = true
		if f[2] == "" {
			return nil, fmt.Errorf("%s@%s has no directory: download the module graph first", f[0], f[1])
		}
		m, err := read(f[0], f[1], f[2])
		if err != nil {
			return nil, err
		}
		mods = append(mods, m)
	}
	sort.Slice(mods, func(i, j int) bool { return mods[i].Path < mods[j].Path })
	return mods, sc.Err()
}

// allowed parses the allow file: `<module path> <reason>` per line, `#` comments.
func allowed(file string) (map[string]string, error) {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseAllow(f, file)
}

func parseAllow(r io.Reader, name string) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		path, reason, ok := strings.Cut(line, " ")
		if reason = strings.TrimSpace(reason); !ok || reason == "" {
			return nil, fmt.Errorf("%s:%d: %q needs a reason after the module path", name, n, path)
		}
		out[path] = reason
	}
	return out, sc.Err()
}

// A tracked file that carries the AGPL's title or an SPDX tag naming it is code
// from a project we cannot ship.
var agplText = regexp.MustCompile(`GNU AFFERO GENERAL PUBLIC LICENSE|SPDX-License-Identifier:[^\n]*AGPL`)

const maxScan = 2 << 20

// sources lists the tracked files of root that carry the AGPL, outside skip, and
// how many files it read.
func sources(root string, skip []string) (hits []string, scanned int, err error) {
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, 0, fmt.Errorf("git ls-files: %w", err)
	}
	for _, rel := range strings.Split(string(out), "\x00") {
		if rel == "" || skipped(rel, skip) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(root, rel))
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxScan {
			continue
		}
		text, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return nil, 0, err
		}
		scanned++
		if agplText.Match(text) {
			hits = append(hits, rel)
		}
	}
	return hits, scanned, nil
}

func skipped(rel string, skip []string) bool {
	for _, s := range skip {
		if s != "" && (rel == s || strings.HasPrefix(rel, strings.TrimSuffix(s, "/")+"/")) {
			return true
		}
	}
	return false
}

func main() {
	allow := flag.String("allow", "license.allow", "file of `<module path> <reason>` exceptions, relative to -root")
	root := flag.String("root", ".", "the module root to check")
	skip := flag.String("skip", "cmd/license", "comma-separated paths the source scan leaves out")
	flag.Parse()
	patterns := flag.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}

	excuse, err := allowed(filepath.Join(*root, *allow))
	if err != nil {
		fmt.Fprintln(os.Stderr, "license:", err)
		os.Exit(2)
	}
	mods, err := graph(*root, patterns)
	if err != nil {
		fmt.Fprintln(os.Stderr, "license:", err)
		os.Exit(2)
	}
	files, scanned, err := sources(*root, strings.Split(*skip, ","))
	if err != nil {
		fmt.Fprintln(os.Stderr, "license:", err)
		os.Exit(2)
	}

	blocked, reviewed := 0, 0
	for i := range mods {
		mods[i].Allowed = excuse[mods[i].Path]
		if v := mods[i].verdict(); v != "" {
			status := "DENY"
			if mods[i].Allowed != "" {
				status = "ALLOWED (" + mods[i].Allowed + ")"
			} else {
				blocked++
			}
			fmt.Printf("%s\t%s@%s\t%s\n", status, mods[i].Path, mods[i].Version, v)
		} else if n := mods[i].note(); n != "" {
			reviewed++
			fmt.Printf("REVIEW\t%s@%s\t%s\n", mods[i].Path, mods[i].Version, n)
		}
	}
	for _, f := range files {
		blocked++
		fmt.Printf("DENY\t%s\tcarries the AGPL\n", f)
	}
	fmt.Printf("license: %d modules checked, %d source files scanned for the AGPL, %d denied, %d to review\n", len(mods), scanned, blocked, reviewed)
	if blocked > 0 {
		os.Exit(1)
	}
}
