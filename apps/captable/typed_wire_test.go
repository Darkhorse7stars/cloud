package captable

import (
	"sort"
	"strings"
	"testing"

	"hanzo.ai/cloud/sdk/spec"
)

// This file holds the cap table's projection ledger: every served route is either
// a typed op or named in untypedByDesign with the reason its wire resists typing.
// A route in neither is a failure: the next route added here is typed by default,
// and a route that stops being served fails the list that names it.

// untypedByDesign names the one route whose wire a typed op cannot express.
var untypedByDesign = map[string]string{
	"POST /v1/captable/stakeholders": "takes a single object OR an ARRAY and wraps a " +
		"lone object in a list, so a whole roster loads in one call. A typed op declares " +
		"ONE In shape, and zip binds a body by unmarshalling into it, so neither half can " +
		"be expressed alone: a struct In refuses the array a roster client sends, and a " +
		"slice In refuses the object."}

// TestEveryRouteIsTypedOrAccountedFor requires the ledgers to SUM to the served
// surface, so a route added raw goes red without anyone remembering this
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
		if _, byDesign := untypedByDesign[key]; !byDesign {
			unaccounted = append(unaccounted, key)
		}
	}
	if len(unaccounted) > 0 {
		sort.Strings(unaccounted)
		t.Errorf("served but neither typed nor accounted for: %s\n"+
			"A raw route publishes no schema, no MCP tool, no CLI command and no typed SDK "+
			"method. Convert it (writes.go has the mechanism), or name it in "+
			"untypedByDesign with the reason its wire resists typing.", strings.Join(unaccounted, ", "))
	}
	for key := range untypedByDesign {
		if !served[key] {
			t.Errorf("untypedByDesign names %q, which this surface no longer serves", key)
		}
		if typed[key] {
			t.Errorf("untypedByDesign names %q, which IS a typed op — delete the entry", key)
		}
	}
	if got, want := len(typed)+len(untypedByDesign), len(served); got != want {
		t.Errorf("typed and untyped must sum to the served surface: typed %d + untypedByDesign %d = %d, served %d",
			len(typed), len(untypedByDesign), got, want)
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
			if strings.TrimSpace(op.Description) == "" && strings.TrimSpace(op.Summary) == "" {
				t.Errorf("%s has no description — run: go generate -run zipdoc ./apps/captable/...", key)
			}
		}
	}
}
