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
	"slices"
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
	Headers            map[string][]string // copyleft kind -> files of linked packages that carry it in their header
	Allowed            string              // the allow file's reason, when it excuses this module
}

// verdict is what stops the build: a denied license named by the module's license
// file, or by the header of a file in a package the build links. The module's license
// file speaks for the module; a header speaks for its file, and a module whose
// license file says MIT can still hold a file that says LGPL.
//
// A module with no license file at all is denied too: nothing says we may ship it, and a
// reviewer reading a printed line is not a decision. The allow file excuses one, with the
// reason.
func (m module) verdict() string {
	if m.Files == 0 {
		return "no license file"
	}
	kinds := slices.Clone(m.Denied)
	var detail []string
	for _, k := range []string{"AGPL", "GPL", "LGPL"} {
		files := m.Headers[k]
		if len(files) == 0 {
			continue
		}
		if !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
		detail = append(detail, fmt.Sprintf("%d %s header files in linked packages, e.g. %s", len(files), k, files[0]))
	}
	v := strings.Join(kinds, "+")
	if len(detail) > 0 {
		v += " (" + strings.Join(detail, "; ") + ")"
	}
	return v
}

// note is what a reviewer should see about a module the build accepts: a license
// of ours that is not permissive, or one this tool cannot read.
func (m module) note() string {
	switch {
	case len(m.Reviewed) > 0:
		return strings.Join(m.Reviewed, "+")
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

// copyleftHeader names the copyleft license a source file's header grants it under.
// A mention is not a grant: the header has to say the software is free software or is
// licensed under the terms of the GNU license, or carry an SPDX tag for one.
var (
	grantsCopyleft = regexp.MustCompile(`(?is)(is free software|under the terms of the GNU|is licensed under the GNU|SPDX-License-Identifier:[^\n]*GPL)`)
	gnuAffero      = regexp.MustCompile(`(?i)GNU Affero General Public License|AGPL`)
	gnuLesser      = regexp.MustCompile(`(?i)GNU Lesser General Public License|GNU Library General Public License|LGPL`)
	gnuGeneral     = regexp.MustCompile(`(?i)GNU General Public License|GPL`)
)

const headerBytes = 3 << 10

func copyleftHeader(head []byte) string {
	if !grantsCopyleft.Match(head) {
		return ""
	}
	switch {
	case gnuAffero.Match(head):
		return "AGPL"
	case gnuLesser.Match(head):
		return "LGPL"
	case gnuGeneral.Match(head):
		return "GPL"
	}
	return ""
}

// scanPackage reads the headers of the files a package links and records the copyleft
// ones on its module.
func scanPackage(m *module, dir string, files []string) error {
	for _, f := range files {
		if f == "" {
			continue
		}
		fh, err := os.Open(filepath.Join(dir, f))
		if err != nil {
			return err
		}
		head := make([]byte, headerBytes)
		n, err := io.ReadFull(fh, head)
		fh.Close()
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return err
		}
		if k := copyleftHeader(head[:n]); k != "" {
			if m.Headers == nil {
				m.Headers = map[string][]string{}
			}
			rel, err := filepath.Rel(m.Dir, filepath.Join(dir, f))
			if err != nil {
				rel = f
			}
			m.Headers[k] = append(m.Headers[k], filepath.ToSlash(rel))
		}
	}
	return nil
}

// graph lists the modules that supply a package the patterns link.
func graph(root string, patterns []string) ([]module, error) {
	args := append([]string{"list", "-deps", "-e", "-f",
		`{{if and .Module (not .Standard) (not .Module.Main)}}{{.Module.Path}}` + "\t" + `{{.Module.Version}}` + "\t" + `{{.Module.Dir}}` + "\t" + `{{.Dir}}` + "\t" +
			`{{join .GoFiles ","}},{{join .CgoFiles ","}},{{join .CFiles ","}},{{join .HFiles ","}},{{join .SFiles ","}}{{end}}`},
		patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w\n%s", err, stderr.String())
	}
	byKey := map[string]*module{}
	var mods []*module
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		if len(f) != 5 {
			continue
		}
		key := f[0] + "@" + f[1]
		m := byKey[key]
		if m == nil {
			if f[2] == "" {
				return nil, fmt.Errorf("%s has no directory: download the module graph first", key)
			}
			read, err := read(f[0], f[1], f[2])
			if err != nil {
				return nil, err
			}
			m = &read
			byKey[key] = m
			mods = append(mods, m)
		}
		if err := scanPackage(m, f[3], strings.Split(f[4], ",")); err != nil {
			return nil, err
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	sort.Slice(mods, func(i, j int) bool { return mods[i].Path < mods[j].Path })
	out2 := make([]module, len(mods))
	for i, m := range mods {
		out2[i] = *m
	}
	return out2, nil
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

// scanLimit is the largest tracked file read whole. A TEXT file past it is a finding, not a
// pass: a file this tool cannot read cannot be told clean, and a license text pushed past a
// smaller limit by padding used to go unread. A binary file past it is not text and is
// left alone.
const scanLimit int64 = 32 << 20

// sources lists the tracked files of root that carry the AGPL, outside skip, the text
// files larger than limit, which it does not read, and how many files it read.
func sources(root string, skip []string, limit int64) (hits, unread []string, scanned int, err error) {
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, nil, 0, fmt.Errorf("git ls-files: %w", err)
	}
	for _, rel := range strings.Split(string(out), "\x00") {
		if rel == "" || skipped(rel, skip) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(root, rel))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if fi.Size() > limit {
			text, err := isText(filepath.Join(root, rel))
			if err != nil {
				return nil, nil, 0, err
			}
			if text {
				unread = append(unread, rel)
			}
			continue
		}
		text, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return nil, nil, 0, err
		}
		scanned++
		if agplText.Match(text) {
			hits = append(hits, rel)
		}
	}
	return hits, unread, scanned, nil
}

// isText reports whether the file's first bytes hold no NUL, the way git tells text from
// binary.
func isText(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, 8<<10)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	return !bytes.Contains(head[:n], []byte{0}), nil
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
	files, unread, scanned, err := sources(*root, strings.Split(*skip, ","), scanLimit)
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
	for _, f := range unread {
		blocked++
		fmt.Printf("DENY\t%s\ta text file too large to read for the AGPL\n", f)
	}
	fmt.Printf("license: %d modules checked, %d source files scanned for the AGPL, %d denied, %d to review\n", len(mods), scanned, blocked, reviewed)
	if blocked > 0 {
		os.Exit(1)
	}
}
