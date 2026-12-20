package studio

// images.go — what image.edit may be handed.
//
// An edit sends the person's own Library pictures to a model, so what a model can
// read as a picture is checked here, once, and refused with a problem that names the
// item BEFORE the run is made: a refused edit holds no estimate, is debited nothing
// and asks no model. A step that names its inputs by another step's output cannot be
// read at create, so the same check is made when its run reaches it (dataURLs),
// still ahead of the model call, and a part is only debited after one.
//
// The type is the one the BYTES say (detect), never the item's `mime`, which is
// what its uploader claimed and the Library does not verify.

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"hanzo.ai/cloud/sdk/egress"
	"slices"
	"time"
)

// editMaxBytes is the most one input of an edit may hold: the Library's own
// whole-file bound (putMax, library_put), so an input is never larger than a
// file the Library takes in one piece. Eight inputs of it, base64, are what one
// edit request can carry.
const editMaxBytes = putMax

// editTypes are the picture types a model reads as an edit input. SVG is script
// and markup, GIF is animation, and neither is a raster a model edits.
var editTypes = []string{"image/png", "image/jpeg", "image/webp"}

// sniffLen is how much of a file names its type: detect reads at most the first
// twelve bytes.
const sniffLen = 512

// mediaInput is the parameter of each op that hands Library pictures to a model.
var mediaInput = map[string]string{"image.edit": "images", "video.generate": "image", "model.generate": "image"}

// editIDs is the Library items a step's `images` names: one id or a list of 1 to 8.
func editIDs(v any) ([]string, bool) {
	var ids []string
	switch t := v.(type) {
	case string:
		ids = []string{t}
	case []any:
		for _, x := range t {
			if id, ok := x.(string); ok {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 || len(ids) > 8 {
		return nil, false
	}
	return ids, true
}

// editInput judges one item as an input of step op: what is wrong with it, or "".
// size is its bytes and sniffed the type those bytes name ("" when unknown).
func editInput(op string, it Item, size int64, sniffed string) string {
	switch {
	case it.Kind != "image":
		return fmt.Sprintf("item %s is not an image: %s takes an image item", it.ID, op)
	case size <= 0:
		return fmt.Sprintf("item %s is empty: not an image", it.ID)
	case size > editMaxBytes:
		return fmt.Sprintf("item %s is %d bytes: %s takes an image of at most %d MiB", it.ID, size, op, editMaxBytes>>20)
	case !slices.Contains(editTypes, sniffed):
		return fmt.Sprintf("item %s is %s: %s takes a PNG, JPEG or WebP", it.ID, or(sniffed, "not a picture"), op)
	}
	return ""
}

// head reads the first bytes of an item, enough to name its type.
func (s *state) head(ctx context.Context, it Item) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, it.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", sniffLen-1))
	resp, err := egress.Client(time.Minute).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("read %s: the store answered %d", it.ID, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, sniffLen))
}

// checkInputs refuses a graph one of whose steps hands a model a picture it cannot
// read. It checks every input that can be resolved from the graph and its input
// alone, each on its own: an id in a list, an item of a fan-out whose array the
// input names. What only a running step knows (another step's answer, a fan-out over
// one) is left to dataURLs, which makes the same check before the model is asked and
// before any debit.
func (s *state) checkInputs(ctx context.Context, g Graph, input map[string]any) error {
	seen := map[string]bool{}
	for _, st := range g.Steps {
		key, ok := mediaInput[st.Op]
		if !ok {
			continue
		}
		raw, ok := st.With[key]
		if !ok {
			continue
		}
		scopes := []scope{{input: input}}
		if st.Each != "" {
			items, err := (scope{input: input}).items(st.Each)
			if err != nil {
				items = nil
			}
			scopes = scopes[:0]
			for i, it := range items {
				scopes = append(scopes, scope{input: input, item: it, index: i, fan: true})
			}
		}
		for _, sc := range scopes {
			for _, id := range resolvable(raw, sc) {
				if seen[st.Op+id] {
					continue
				}
				seen[st.Op+id] = true
				if err := s.checkItem(ctx, st.Op, id); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// resolvable is the Library ids v names that sc can resolve; a reference it cannot
// resolve names none.
func resolvable(v any, sc scope) []string {
	switch t := v.(type) {
	case string:
		x, err := sc.resolve(t)
		if err != nil {
			return nil
		}
		if s, ok := x.(string); ok {
			if assetID.MatchString(s) {
				return []string{s}
			}
			return nil
		}
		return resolvable(x, sc)
	case []any:
		var out []string
		for _, e := range t {
			out = append(out, resolvable(e, sc)...)
		}
		return out
	}
	return nil
}

// checkItem judges one id for step op at create: readable, a sized image, and a
// PNG, JPEG or WebP by its first bytes. An item the store cannot serve is not one.
func (s *state) checkItem(ctx context.Context, op, id string) error {
	it, err := s.readable(ctx, id)
	if err != nil {
		return unprocessable("item %s is not one you may use", id)
	}
	var sniffed string
	if it.Kind == "image" && it.Bytes > 0 && it.Bytes <= editMaxBytes {
		b, err := s.head(ctx, it)
		if err != nil {
			return unprocessable("item %s cannot be read: not an image", id)
		}
		sniffed = detect(b)
	}
	if bad := editInput(op, it, it.Bytes, sniffed); bad != "" {
		return unprocessable("%s", bad)
	}
	return nil
}
