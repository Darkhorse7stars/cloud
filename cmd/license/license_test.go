package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		denied     []string
		reviewed   []string
		permitted  []string
	}{
		{"agpl", "GNU AFFERO GENERAL PUBLIC LICENSE\nVersion 3, 19 November 2007", []string{"AGPL"}, nil, nil},
		{"gpl", "GNU GENERAL PUBLIC LICENSE\nVersion 3", []string{"GPL"}, nil, nil},
		{"lgpl names itself and not the gpl", "GNU LESSER GENERAL PUBLIC LICENSE\n... the GNU General Public License ...", []string{"LGPL"}, nil, nil},
		{"sspl", "Server Side Public License\nVERSION 1", []string{"SSPL"}, nil, nil},
		{"busl", "Business Source License 1.1", []string{"BUSL"}, nil, nil},
		{"lux is reviewed, not denied", "Lux Ecosystem License\nVersion 1.2", nil, []string{"Lux"}, nil},
		{"mit", "MIT License\n\nPermission is hereby granted, free of charge, to any person", nil, nil, []string{"MIT"}},
		{"apache", "Apache License\n Version 2.0, January 2004", nil, nil, []string{"Apache-2.0"}},
		{"bsd", "Redistribution and use in source and binary forms, with or without", nil, nil, []string{"BSD"}},
		{"dual", "Licensed under either of Apache License, Version 2.0 or Permission is hereby granted, free of charge", nil, nil, []string{"Apache-2.0", "MIT"}},
		{"isc wrapped across a line", "Permission to use, copy, modify, and distribute this software for any\npurpose with or without fee", nil, nil, []string{"ISC"}},
		{"short dual statement", "Licensed under either of MIT (https://opensource.org/licenses/MIT) or\nApache-2.0 (https://www.apache.org/licenses/LICENSE-2.0) at your option.", nil, nil, []string{"MIT-or-Apache-2.0"}},
		{"nothing", "all rights reserved", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, r, p := classify([]byte(tc.text))
			if !slices.Equal(d, tc.denied) || !slices.Equal(r, tc.reviewed) || !slices.Equal(p, tc.permitted) {
				t.Fatalf("denied %v reviewed %v permitted %v; want %v %v %v", d, r, p, tc.denied, tc.reviewed, tc.permitted)
			}
		})
	}
}

func TestReadModule(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m, err := read("x/none", "v1", dir)
	if err != nil || m.verdict() != "no license file" {
		t.Fatalf("empty module: verdict %q %v; a module the build links with no license file is denied unless the allow file excuses it", m.verdict(), err)
	}
	write("LICENSE", "custom terms nobody recognizes")
	if m, _ = read("x/odd", "v1", dir); m.verdict() != "" || m.note() != "unrecognized license" {
		t.Fatalf("odd license: verdict %q note %q", m.verdict(), m.note())
	}
	write("LICENSE-MIT", "Permission is hereby granted, free of charge")
	write("LICENSE-APACHE", "Apache License\nVersion 2.0")
	if m, _ = read("x/dual", "v1", dir); m.verdict() != "" || m.note() != "" || !slices.Equal(m.Permitted, []string{"Apache-2.0", "MIT"}) {
		t.Fatalf("dual license: verdict %q note %q %v", m.verdict(), m.note(), m.Permitted)
	}
	write("COPYING", "GNU AFFERO GENERAL PUBLIC LICENSE")
	if m, _ = read("x/agpl", "v1", dir); m.verdict() != "AGPL" {
		t.Fatalf("a module carrying the AGPL must be denied even beside a permissive file: %q", m.verdict())
	}
}

func TestAllowFile(t *testing.T) {
	got, err := parseAllow(strings.NewReader("# standing exceptions\n\nx/mod a reason\n"), "license.allow")
	if err != nil || got["x/mod"] != "a reason" {
		t.Fatalf("parseAllow: %v %v", got, err)
	}
	if _, err := parseAllow(strings.NewReader("x/mod\n"), "license.allow"); err == nil {
		t.Fatal("an exception without a reason must be refused")
	}
}

func TestSources(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	put := func(rel, text string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q")
	put("a/clean.go", "package a\n")
	put("b/COPYING", "GNU AFFERO GENERAL PUBLIC LICENSE\nVersion 3")
	put("c/header.ts", "// SPDX-License-Identifier: AGPL-3.0-or-later\n")
	put("cmd/license/fixture.txt", "GNU AFFERO GENERAL PUBLIC LICENSE")
	put("untracked/x.txt", "GNU AFFERO GENERAL PUBLIC LICENSE")
	run("add", "a", "b", "c", "cmd")

	hits, unread, scanned, err := sources(dir, []string{"cmd/license"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"b/COPYING", "c/header.ts"}
	if !slices.Equal(hits, want) || len(unread) != 0 || scanned != 3 {
		t.Fatalf("hits %v unread %v scanned %d; want %v and 3 (skipped and untracked files are not read)", hits, unread, scanned, want)
	}
}

// A file is judged whole, and a text file too large to read is a finding rather than a
// pass: a 2.2 MB file that opened with the AGPL's title used to be skipped for its size,
// and so would a license text pushed past the old limit by padding.
func TestSourcesJudgeWhatIsLargeAndNeverSkipItQuietly(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	put := func(rel string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, rel), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	was := maxScan
	maxScan = 4 << 20
	t.Cleanup(func() { maxScan = was })
	pad := bytes.Repeat([]byte("x"), 3<<20)
	run("init", "-q")
	put("late.txt", append(slices.Clone(pad), "GNU AFFERO GENERAL PUBLIC LICENSE"...))      // the title past the old 2 MiB
	put("early.txt", append([]byte("GNU AFFERO GENERAL PUBLIC LICENSE\n"), pad...))         // the title first
	put("clean.txt", pad)                                                                   // large and clean: read, and passes
	put("huge.txt", bytes.Repeat([]byte("y"), int(maxScan)+1))                              // text past what is read: a finding
	put("huge.bin", append([]byte{0, 1, 2}, bytes.Repeat([]byte{0xff}, int(maxScan)+1)...)) // binary past it: not text, not a finding
	run("add", ".")

	hits, unread, scanned, err := sources(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"early.txt", "late.txt"}; !slices.Equal(hits, want) {
		t.Fatalf("hits %v, want %v", hits, want)
	}
	if want := []string{"huge.txt"}; !slices.Equal(unread, want) {
		t.Fatalf("unread %v, want %v: a text file too large to read is neither clean nor skipped", unread, want)
	}
	if scanned != 3 {
		t.Fatalf("scanned %d files, want 3 (the two large hits and the clean one)", scanned)
	}
}

func TestCopyleftHeader(t *testing.T) {
	for _, tc := range []struct{ name, head, want string }{
		{"lgpl grant", "// This file is part of the x library.\n//\n// The x library is free software: you can redistribute it and/or modify\n// it under the terms of the GNU Lesser General Public License as published by", "LGPL"},
		{"gpl grant", "// x is free software; you can redistribute it under the terms of the GNU General Public License", "GPL"},
		{"agpl grant", "// Licensed under the terms of the GNU Affero General Public License, version 3", "AGPL"},
		{"spdx tag", "// SPDX-License-Identifier: AGPL-3.0-or-later", "AGPL"},
		{"a mention is not a grant", "// This package detects the GNU General Public License in a header.", ""},
		{"permissive", "// Copyright The Go Authors. Use of this source code is governed by a BSD-style license", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := copyleftHeader([]byte(tc.head)); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// A module whose license file is permissive is denied for a copyleft file in a package the
// build links, and the verdict names the file.
func TestScanPackage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("// The library is free software under the terms of the GNU Lesser General Public License\npackage a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("// MIT\npackage a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := module{Path: "x/m", Dir: dir, Files: 1, Permitted: []string{"MIT"}}
	if err := scanPackage(&m, dir, []string{"a.go", "b.go", ""}); err != nil {
		t.Fatal(err)
	}
	if v := m.verdict(); !strings.HasPrefix(v, "LGPL (1 LGPL header files in linked packages, e.g. a.go)") {
		t.Fatalf("verdict %q", v)
	}
	clean := module{Path: "x/c", Dir: dir, Files: 1, Permitted: []string{"MIT"}}
	if err := scanPackage(&clean, dir, []string{"b.go"}); err != nil || clean.verdict() != "" {
		t.Fatalf("a clean package must not be denied: %q %v", clean.verdict(), err)
	}
}
