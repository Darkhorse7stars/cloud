// Copyright © 2026 Hanzo AI. MIT License.

// Package profile selects which catalog rows one Cloud process runs.
//
// The catalog (manifest.Apps) says what every app is. Composition (the
// cmd/cloud/core and cmd/cloud/full packages) says which in-process plugins a
// binary links. Selection, here, says which rows this process mounts and starts:
// a pure, total function of the catalog, a closed Profile and an operator spec.
// A row that is not selected is never mounted, never started — Eager rows
// included — and its prefixes answer 404 not_enabled from the host.
package profile

import (
	"fmt"
	"slices"
	"strings"

	"hanzo.ai/cloud/manifest"
)

// Profile is the base set of rows a process runs before CLOUD_PLUGINS adjusts it.
type Profile uint8

const (
	// Core is identity, data, storage, inference, observability, events,
	// durable tasks, projects and settings, plus kms as the out-of-process
	// custody broker those apps resolve keys through.
	Core Profile = iota + 1
	// Full is every row in the catalog.
	Full
)

// core is the Core profile's rows. kms stays a child process: the host hands
// the master key reference to the kms child alone.
var core = []string{"kms", "iam", "base", "o11y", "s3", "project", "task", "event", "settings", "ai"}

// CoreNames returns the Core profile's row names.
func CoreNames() []string { return slices.Clone(core) }

// String is the profile's CLOUD_PROFILE spelling.
func (p Profile) String() string {
	switch p {
	case Core:
		return "core"
	case Full:
		return "full"
	}
	return fmt.Sprintf("profile(%d)", uint8(p))
}

// Parse reads a CLOUD_PROFILE value. Empty is def; any other unknown value is
// an error.
func Parse(s string, def Profile) (Profile, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return def, nil
	case "core":
		return Core, nil
	case "full":
		return Full, nil
	}
	return 0, fmt.Errorf("profile: unknown CLOUD_PROFILE %q (want core or full)", s)
}

// Resolve returns the catalog rows p and spec select, in catalog order.
//
// spec is CLOUD_PLUGINS: empty keeps the profile's set; a list of bare names
// replaces it; a list of +name / -name entries adds to or removes from it.
// Entries are separated by commas or whitespace. Mixing bare names with deltas,
// an unknown profile, or a name the catalog does not carry is an error.
func Resolve(catalog []manifest.App, p Profile, spec string) ([]manifest.App, error) {
	known := make(map[string]bool, len(catalog))
	for _, a := range catalog {
		known[a.Name] = true
	}
	on := map[string]bool{}
	switch p {
	case Core:
		for _, name := range core {
			if !known[name] {
				return nil, fmt.Errorf("profile: core names %q, which the catalog does not carry", name)
			}
			on[name] = true
		}
	case Full:
		for name := range known {
			on[name] = true
		}
	default:
		return nil, fmt.Errorf("profile: unknown profile %s", p)
	}

	entries := strings.FieldsFunc(spec, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	var bare, delta bool
	for _, e := range entries {
		if e[0] == '+' || e[0] == '-' {
			delta = true
		} else {
			bare = true
		}
	}
	if bare && delta {
		return nil, fmt.Errorf("profile: CLOUD_PLUGINS %q mixes a list with +/- deltas", spec)
	}
	if bare {
		on = map[string]bool{}
	}
	for _, e := range entries {
		name, add := e, true
		switch e[0] {
		case '+':
			name = e[1:]
		case '-':
			name, add = e[1:], false
		}
		if !known[name] {
			return nil, fmt.Errorf("profile: CLOUD_PLUGINS names unknown plugin %q", name)
		}
		if add {
			on[name] = true
		} else {
			delete(on, name)
		}
	}

	out := make([]manifest.App, 0, len(on))
	for _, a := range catalog {
		if on[a.Name] {
			out = append(out, a)
		}
	}
	return out, nil
}
