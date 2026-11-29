package library

// provenance.go — what made an item, as a sibling states it.
//
// A product that makes a file with a model (Studio today) says so when it keeps
// it: the model, what was done, the items it was made from, the run, and whether
// the file is synthetic with the words that say so. It is kept on the item's own
// row, so every read (a get, a list, a plane get) carries it, and there is no
// second store to agree with.
//
// Only the plane states it. The public save (keepIn) has no such field, so a
// person cannot write a provenance for a file of theirs that a product made, or
// clear one a product wrote: `provenance` in a save body is ignored.

import (
	"encoding/json"
	"unicode/utf8"

	"github.com/zap-proto/zip"

	"github.com/hanzoai/cloud/client"
)

const (
	maxProvText   = 200 // model, op, run, label and each input id
	maxProvInputs = 16
)

// provenanceOf validates what a writer stated and renders it as the row holds it:
// "" for none.
func provenanceOf(p *client.LibraryProvenance) (string, error) {
	if p == nil {
		return "", nil
	}
	for name, v := range map[string]string{"model": p.Model, "op": p.Op, "run": p.Run, "label": p.Label} {
		if _, ok := line(v, 4*maxProvText); !ok || utf8.RuneCountInString(v) > maxProvText {
			return "", invalid("provenance " + name + " is one line of at most 200 characters")
		}
	}
	if len(p.Inputs) > maxProvInputs {
		return "", invalid("provenance inputs is at most 16 items")
	}
	for _, id := range p.Inputs {
		if s, ok := line(id, 4*maxProvText); !ok || s == "" || utf8.RuneCountInString(id) > maxProvText {
			return "", invalid("provenance inputs are item ids of at most 200 characters")
		}
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// provenanceFrom reads a row's provenance back; nil when it holds none.
func provenanceFrom(raw string) *client.LibraryProvenance {
	if raw == "" {
		return nil
	}
	var p client.LibraryProvenance
	if json.Unmarshal([]byte(raw), &p) != nil {
		return nil
	}
	return &p
}

// agrees refuses a keyed write that found an item already made under its key
// but stating something else of itself: the key is one write's, and answering
// the other would hand back an item that says what the caller did not.
func (sp spec) agrees(r row) error {
	if sp.provenance != r.Provenance {
		return zip.ErrConflict("library: this key is already kept with another provenance")
	}
	return nil
}
