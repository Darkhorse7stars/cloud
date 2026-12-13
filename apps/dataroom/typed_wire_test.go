package dataroom

// typed_wire_test.go is the ledger the prose used to be.
//
// This plane's refusals were written at their registrations and nowhere else, so
// they could not fail — and they had already drifted: the record said SEVEN raw
// addresses while the binary served EIGHT. The one that arrived unclassified is
// GET /v1/dataroom/trust/center/{slug}/file/{item}, which came with the trust
// plane after that count was taken. A comment cannot notice a ninth.

import (
	"sort"
	"strings"
	"testing"

	"hanzo.ai/cloud/sdk/spec"
)

// untypedByDesign is a WIRE this stack cannot describe. Nothing here is work
// owed; each entry names the fact, and none of them expires when zip gains a
// capability — a byte stream stays a byte stream.
//
// Re-read against the pinned zip: a typed op's only response path is c.JSON(out),
// and its handler hands the raw body to jsonenc.Unmarshal before the op is entered
// (both in zip's typed.go). Both still hold. What the releases since DID add —
// variadic WithStatus + StatusCoder, WithResponseHeader, and HTTPError.Detail —
// touches statuses, response headers and error bodies, not raw bytes.
var untypedByDesign = map[string]string{
	"POST /v1/dataroom/documents": "the request body IS the file: raw bytes under the caller's own " +
		"Content-Type, named by ?name=. A typed In would have zip JSON-decode a PDF and answer 400.",
	"GET /v1/dataroom/documents/{id}/file": "answers a byte STREAM off object storage under the " +
		"document's own content type; no In/Out pair describes one.",
	"GET /v1/dataroom/trust/center/{slug}/file/{item}": "a public trust-centre artifact's bytes — the " +
		"same byte-stream fact as the admin download beside it. This is the entry the prose count missed.",
	"GET /v1/dataroom/view/{linkId}/document/{documentId}/file": "the viewer's byte stream, as above.",
	"POST /v1/dataroom/view/{linkId}/authenticate": "decodeBody enforces a PACKAGE-LOCAL maxBody and " +
		"answers 413 on the raw length before anything is parsed; zip's global BodyLimit is far larger, " +
		"so a typed op cannot see that cap and an over-sized body would be decoded instead of refused.",
	"POST /v1/dataroom/view/{linkId}/pageview": "the same 413-before-parse cap as authenticate.",
}

// typingOwed is work that is OWED, not refused: the mechanism exists, and what
// stops each entry is named. An entry is DELETED when its op is written — it is
// not a reason, it is a debt.
//
// Keeping the two lists apart is what stops a reader concluding this package is
// at its floor. It is not: two of the eight raw addresses are simply unwritten.
var typingOwed = map[string]string{
	"GET /v1/dataroom/view/{linkId}": "the two things that LOOK like blockers are not: it reads no body, " +
		"so the 413 cap that stops its POST siblings does not apply, and its tenancy is fine — the org " +
		"comes from the link index and ops.run already takes an explicit org. Left raw for now while " +
		"the DATAROOM_LINK (with optional open-link documents/folders) and DOCUMENT_LINK discriminated " +
		"variants are unified into a typed Out struct.",
}

// TestEveryRouteIsTypedOrNamed sums THREE terms against the served surface, so
// "typed + cannot + owed" has to account for every operation. A route added raw
// goes red, a reason naming an address this plane no longer serves goes red, and
// an entry that has become a typed op goes red — including one in typingOwed,
// which is how a debt gets closed rather than forgotten.
func TestEveryRouteIsTypedOrNamed(t *testing.T) {
	app, _ := mountMCPApp(t)
	doc, err := spec.Of(app, spec.Info{Title: "dataroom", Version: "v1"})
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	reg, err := spec.Typed(app)
	if err != nil {
		t.Fatalf("typed: %v", err)
	}

	served, typed := map[string]bool{}, map[string]bool{}
	for path, item := range doc.Paths {
		if !strings.Contains(path, "dataroom") {
			continue
		}
		for method := range item {
			served[strings.ToUpper(method)+" "+path] = true
		}
	}
	for key := range reg.Ops {
		if _, path, ok := strings.Cut(key, " "); ok && strings.Contains(path, "dataroom") {
			typed[key] = true
		}
	}

	named := func(key string) bool {
		_, a := untypedByDesign[key]
		_, b := typingOwed[key]
		return a || b
	}

	var unaccounted []string
	for key := range served {
		if !typed[key] && !named(key) {
			unaccounted = append(unaccounted, key)
		}
	}
	if len(unaccounted) > 0 {
		sort.Strings(unaccounted)
		t.Errorf("served but neither typed nor accounted for: %s\n"+
			"A raw route publishes no schema, no MCP tool, no CLI command and no typed SDK method. "+
			"Convert it; or, if a wire fact forbids it, name it in untypedByDesign with that fact; "+
			"or, if it is merely unwritten, name it in typingOwed with what it needs.",
			strings.Join(unaccounted, ", "))
	}
	for _, ledger := range []struct {
		name string
		m    map[string]string
	}{{"untypedByDesign", untypedByDesign}, {"typingOwed", typingOwed}} {
		for key := range ledger.m {
			if !served[key] {
				t.Errorf("%s names %q, which this plane no longer serves", ledger.name, key)
			}
			if typed[key] {
				t.Errorf("%s names %q, which IS a typed op — delete the entry", ledger.name, key)
			}
		}
	}
	if got, want := len(typed)+len(untypedByDesign)+len(typingOwed), len(served); got != want {
		t.Errorf("the three ledgers must sum to the served surface: typed %d + cannot %d + owed %d = %d, served %d",
			len(typed), len(untypedByDesign), len(typingOwed), got, want)
	}
}
