package studio

// provenance.go — what a run's file says about itself.
//
// Every file a run makes is a Library item, and each one is kept with a
// provenance (apps/library, the item's own row, read back with the item): the model
// that made it, the op that did it, the Library items it was made from, the run, and
// that it is synthetic, with the words that say so. A run's files are model work by
// construction, so each is labelled; nothing here decides which are "really" AI.

import (
	"slices"
	"sort"

	"github.com/hanzoai/cloud/client"
)

// Provenance is what made a Library item, as the Library keeps and reads it.
type Provenance = client.LibraryProvenance

// syntheticLabel is the words a reader shows beside a run's file.
const syntheticLabel = "AI-generated with Hanzo Studio"

// maxInputs is how many source items a provenance names, the Library's bound.
const maxInputs = 16

// provenanceOf is the provenance of what part p makes. The model is the one the
// step named, else the op's default; a render op has none, its model work is the
// step before it.
func provenanceOf(p Part) *Provenance {
	pr := &Provenance{Op: p.Op, Run: p.Run, Synthetic: true, Label: syntheticLabel}
	if def, ok := models[p.Op]; ok {
		pr.Model = str(p.With, "model", def)
	}
	pr.Inputs = inputsOf(p.With)
	return pr
}

// inputsOf is the Library items a step's parameters name, in the order the step
// states them (keys sorted, so a retried part names them identically).
func inputsOf(with map[string]any) []string {
	var ids []string
	var visit func(any)
	visit = func(v any) {
		switch t := v.(type) {
		case string:
			if assetID.MatchString(t) {
				ids = append(ids, t)
			}
			for _, m := range assetURL.FindAllStringSubmatch(t, -1) {
				ids = append(ids, m[1])
			}
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				visit(t[k])
			}
		case []any:
			for _, x := range t {
				visit(x)
			}
		}
	}
	visit(with)
	out := ids[:0:0]
	for _, id := range ids {
		if !slices.Contains(out, id) && len(out) < maxInputs {
			out = append(out, id)
		}
	}
	return out
}
