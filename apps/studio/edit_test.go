package studio

// edit_test.go — image.edit takes only what a model can read as a picture, and a
// render the model refuses costs nothing.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// seed puts a ready Library item of ann's in acme with the bytes it holds and the
// kind and media type its uploader CLAIMED.
func (r *rig) seed(name, claim string, data []byte) string {
	r.lib.mu.Lock()
	defer r.lib.mu.Unlock()
	return r.lib.add("acme", "ann", libraryIn{Kind: "image", Name: name, Mime: claim}, data, true).ID
}

// editRun is a run of one image.edit step over the two items.
func editRun(a, b string) map[string]any {
	return map[string]any{
		"graph": map[string]any{"steps": []any{map[string]any{
			"id": "edit", "op": "image.edit",
			"with": map[string]any{"prompt": "make it dusk", "images": []any{"{{input.a}}", "{{input.b}}"}},
		}}},
		"input": map[string]any{"a": a, "b": b},
	}
}

// nothingStarted is the proof a refused edit cost nothing: no run holds an
// estimate, nothing was bought, and the model was never asked.
func (r *rig) nothingStarted(why string) {
	r.t.Helper()
	if n := r.media.calls.Load(); n != 0 {
		r.t.Fatalf("%s: the model was asked %d times", why, n)
	}
	code, raw := r.call(http.MethodGet, prefix+"/runs", "acme", "ann", nil)
	if code != 200 {
		r.t.Fatalf("%s: list runs = %d %s", why, code, raw)
	}
	var page struct {
		Data []Run `json:"data"`
	}
	_ = json.Unmarshal(raw, &page)
	if len(page.Data) != 0 {
		r.t.Fatalf("%s: a run was made and its estimate reserved: %+v", why, page.Data)
	}
}

func TestAnEditRefusesWhatAModelCannotReadAsAPicture(t *testing.T) {
	good := png(64, 64)
	for name, c := range map[string]struct {
		claim string
		data  []byte
	}{
		"svg":  {"image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"/>`)},
		"gif":  {"image/gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")},
		"pdf":  {"image/png", []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n")},
		"text": {"image/png", []byte("this is not a picture, whatever its uploader said")},
	} {
		t.Run(name, func(t *testing.T) {
			r := mount(t)
			a, bad := r.seed("a.png", "image/png", good), r.seed("b."+name, c.claim, c.data)
			code, raw := r.call(http.MethodPost, prefix+"/runs", "acme", "ann", editRun(a, bad))
			if code != 422 || !strings.Contains(string(raw), bad) {
				t.Fatalf("an edit of a %s = %d %s, want 422 naming the item", name, code, raw)
			}
			r.nothingStarted(name)
		})
	}
}

func TestAnEditRefusesAnOversizeInput(t *testing.T) {
	r := mount(t)
	big := append(png(64, 64), bytes.Repeat([]byte{0}, editMaxBytes)...)
	a, b := r.seed("a.png", "image/png", png(64, 64)), r.seed("big.png", "image/png", big)
	code, raw := r.call(http.MethodPost, prefix+"/runs", "acme", "ann", editRun(a, b))
	if code != 422 || !strings.Contains(string(raw), b) {
		t.Fatalf("an oversize edit = %d %s, want 422 naming the item", code, raw)
	}
	r.nothingStarted("oversize")
}

// A step reference is only known when its run reaches it, so the same refusal is
// made there: before the model is asked and before anything is charged.
func TestAnEditThatReachesAPoorInputAtRunTimeIsRefusedBeforeTheModel(t *testing.T) {
	r := mount(t)
	gif := r.seed("c.gif", "image/png", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"))
	_, err := r.st.dataURLs(scoped(context.Background(), "acme"), runRow{Creator: "ann"}, "image.edit", []any{gif})
	if err == nil || !strings.Contains(err.Error(), gif) {
		t.Fatalf("dataURLs of a gif = %v, want a refusal naming the item", err)
	}
	if n := r.media.calls.Load(); n != 0 {
		t.Fatalf("the model was asked %d times", n)
	}
}

// A render the model refuses fails the run, charges nothing and files nothing.
func TestARefusedRenderFailsTheRunChargesNothingAndFilesNothing(t *testing.T) {
	r := mount(t)
	a, b := r.seed("a.png", "image/png", png(64, 64)), r.seed("b.png", "image/png", png(32, 32))
	before := len(r.lib.items)
	r.media.refuse.Store(true)
	v := r.run(201, http.MethodPost, prefix+"/runs", "acme", "ann", editRun(a, b))
	done := r.settle("acme", "ann", v.ID)
	if done.Status != failed || done.ChargedCents != 0 || len(done.Outputs) != 0 || done.Error == nil {
		t.Fatalf("refused run = %+v", done)
	}
	if after := len(r.lib.items); after != before {
		t.Fatalf("the Library holds %d items, want the %d it held", after, before)
	}
}
