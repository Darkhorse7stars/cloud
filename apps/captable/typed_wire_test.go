package captable

import (
	"sort"
	"strings"
	"testing"

	"hanzo.ai/cloud/sdk/spec"
)

// This file holds the cap table's projection ledgers, and it keeps TWO because
// the surface has two different reasons for a route to be raw — and collapsing
// them would be the more damaging simplification. A reader of one list called
// "by design" would conclude this package is at its floor, which it is not.
//
//	untypedByDesign  a WIRE this stack cannot describe. Nothing to do until an
//	                 upstream capability lands, and the entry says which.
//	typingOwed       work that is OWED. The mechanism exists, the blocker is
//	                 named, and the entry is deleted when the op is written.
//
// A route in neither is a failure: the next route added here is typed by
// default, and a route that stops being served fails whichever list names it.

// untypedByDesign is EMPTY today, and that is a statement rather than an
// oversight: every raw route on this surface is raw because nobody has written
// the typed op yet, not because its wire resists one. The bundle relay itself is
// describable — apps/goja re-marshals the answer through encoding/json, so a
// typed op re-marshalling the same value is byte-identical, and a non-2xx comes
// back as goja.BundleErr under the bundle's own status and bytes (run, typed.go).
// That is exactly how the reads and the three existing writes work.
var untypedByDesign = map[string]string{
	"POST /v1/captable/stakeholders": "takes a single object OR an ARRAY — it asks " +
		"Array.isArray(raw) and wraps a lone object in a list (stakeholders.ts), because the tRPC addStakeholders it " +
		"mirrors takes an array. A typed op declares ONE In shape, and zip binds a body by " +
		"unmarshalling into it, so neither half can be expressed alone: a struct In refuses the " +
		"array a real client sends, and a slice In refuses the object. Same class as apps/index's " +
		"three document writes.\n\n" +
		"It was in typingOwed until the bundle's source was read, which is the whole argument for " +
		"reading it: eight of the eleven were merely unwritten and this one never was."}

// typingOwed is EMPTY: every cap-table route except the polymorphic-body
// POST /v1/captable/stakeholders is typed in typed.go and writes.go.
var typingOwed = map[string]string{}

// TestEveryRouteIsTypedOrAccountedFor requires the three ledgers to SUM to the
// served surface, so a route added raw goes red without anyone remembering this
// file, and a name in either list that stops being served goes red too.
func TestEveryRouteIsTypedOrAccountedFor(t *testing.T) {
	app := mountApp(t)
	doc, err := spec.Of(app, spec.Info{Title: "captable", Version: "v1"})
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	reg, err := spec.Typed(app)
	if err != nil {
		t.Fatalf("typed: %v", err)
	}

	served, typed := map[string]bool{}, map[string]bool{}
	for path, item := range doc.Paths {
		if !strings.HasPrefix(path, "/v1/captable") {
			continue
		}
		for method := range item {
			served[strings.ToUpper(method)+" "+path] = true
		}
	}
	for key := range reg.Ops {
		if _, path, ok := strings.Cut(key, " "); ok && strings.HasPrefix(path, "/v1/captable") {
			typed[key] = true
		}
	}

	var unaccounted []string
	for key := range served {
		if typed[key] {
			continue
		}
		_, byDesign := untypedByDesign[key]
		_, owed := typingOwed[key]
		if !byDesign && !owed {
			unaccounted = append(unaccounted, key)
		}
	}
	if len(unaccounted) > 0 {
		sort.Strings(unaccounted)
		t.Errorf("served but neither typed nor accounted for: %s\n"+
			"A raw route publishes no schema, no MCP tool, no CLI command and no typed SDK "+
			"method. Convert it (writes.go has the mechanism), or account for it: "+
			"untypedByDesign if a WIRE resists typing, typingOwed if it is simply not written "+
			"yet — and say which.", strings.Join(unaccounted, ", "))
	}
	for _, ledger := range []map[string]string{untypedByDesign, typingOwed} {
		for key := range ledger {
			if !served[key] {
				t.Errorf("a ledger names %q, which this surface no longer serves", key)
			}
			if typed[key] {
				t.Errorf("a ledger names %q, which IS a typed op — delete the entry", key)
			}
		}
	}
	if got, want := len(typed)+len(untypedByDesign)+len(typingOwed), len(served); got != want {
		t.Errorf("the ledgers must sum to the served surface: typed %d + byDesign %d + owed %d = %d, served %d",
			len(typed), len(untypedByDesign), len(typingOwed), got, want)
	}
}

// TestEveryTypedOpIsDescribed: prose is the product surface. A typed op with no
// description reaches the document, every generated SDK and the MCP tool list as
// a name and a shape with nothing saying what it does.
func TestEveryTypedOpIsDescribed(t *testing.T) {
	doc, err := spec.Of(mountApp(t), spec.Info{Title: "captable", Version: "v1"})
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	for path, item := range doc.Paths {
		if !strings.HasPrefix(path, "/v1/captable") {
			continue
		}
		for method, op := range item {
			key := strings.ToUpper(method) + " " + path
			if _, ok := untypedByDesign[key]; ok {
				continue
			}
			if _, ok := typingOwed[key]; ok {
				continue
			}
			if strings.TrimSpace(op.Description) == "" && strings.TrimSpace(op.Summary) == "" {
				t.Errorf("%s has no description — run: go generate -run zipdoc ./apps/captable/...", key)
			}
		}
	}
}
