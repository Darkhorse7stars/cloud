package studio

// inputs_test.go — every step that hands a Library picture to a model is held to the
// same rule, at create where its input can be read and at run time where it cannot.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hanzoai/cloud/sdk/infer"
)

var gifBytes = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")

// A fan-out's items are resolvable at create when they come from the input: each is
// checked on its own, and one poor item refuses the run.
func TestAFanOutEditChecksEachItemAtCreate(t *testing.T) {
	r := mount(t)
	a, bad := r.seed("a.png", "image/png", png(64, 64)), r.seed("b.gif", "image/png", gifBytes)
	code, raw := r.call(http.MethodPost, prefix+"/runs", "acme", "ann", map[string]any{
		"graph": map[string]any{"steps": []any{map[string]any{
			"id": "edit", "op": "image.edit", "each": "{{input.pics}}",
			"with": map[string]any{"prompt": "dusk", "images": "{{item}}"},
		}}},
		"input": map[string]any{"pics": []any{a, bad}},
	})
	if code != 422 || !strings.Contains(string(raw), bad) {
		t.Fatalf("a fan-out with a gif = %d %s, want 422 naming the item", code, raw)
	}
	r.nothingStarted("fan-out")
}

// One unreadable-at-create input does not excuse the others: the resolvable one is
// still checked.
func TestAMixedEditChecksWhatItCanAtCreate(t *testing.T) {
	r := mount(t)
	bad := r.seed("b.gif", "image/png", gifBytes)
	code, raw := r.call(http.MethodPost, prefix+"/runs", "acme", "ann", map[string]any{
		"graph": map[string]any{"steps": []any{
			map[string]any{"id": "plan", "op": "chat", "with": map[string]any{"prompt": "x", "json": true}},
			map[string]any{"id": "edit", "op": "image.edit", "with": map[string]any{"prompt": "dusk",
				"images": []any{"{{steps.plan.json}}", bad}}},
		}},
	})
	if code != 422 || !strings.Contains(string(raw), bad) {
		t.Fatalf("a gif beside a step reference = %d %s, want 422 naming the item", code, raw)
	}
	r.nothingStarted("mixed")
}

func TestVideoAndModelInputsAreCheckedAtCreateAndNameTheirStep(t *testing.T) {
	for _, op := range []string{"video.generate", "model.generate"} {
		t.Run(op, func(t *testing.T) {
			r := mount(t)
			bad := r.seed("b.gif", "image/png", gifBytes)
			code, raw := r.call(http.MethodPost, prefix+"/runs", "acme", "ann", map[string]any{
				"graph": map[string]any{"steps": []any{map[string]any{
					"id": "make", "op": op, "with": map[string]any{"prompt": "x", "image": "{{input.pic}}"}}}},
				"input": map[string]any{"pic": bad},
			})
			if code != 422 || !strings.Contains(string(raw), bad) {
				t.Fatalf("%s with a gif = %d %s, want 422 naming the item", op, code, raw)
			}
			if !strings.Contains(string(raw), op) || strings.Contains(string(raw), "to edit") {
				t.Fatalf("the refusal does not name its step kind: %s", raw)
			}
			r.nothingStarted(op)
		})
	}
}

// An empty or unreadable item is not an image: 422 naming it, never a 500.
func TestAnEmptyOrUnreadableInputIs422(t *testing.T) {
	r := mount(t)
	a := r.seed("a.png", "image/png", png(8, 8))
	empty := r.seed("empty.png", "image/png", nil)
	// Its row says it holds bytes; the store has none to serve (a ranged read is a 416).
	lost := r.seed("lost.png", "image/png", png(8, 8))
	r.lib.mu.Lock()
	r.lib.items[lost].data = nil
	r.lib.mu.Unlock()
	for name, id := range map[string]string{"empty": empty, "lost": lost} {
		code, raw := r.call(http.MethodPost, prefix+"/runs", "acme", "ann", editRun(a, id))
		if code != 422 || !strings.Contains(string(raw), id) {
			t.Fatalf("%s input = %d %s, want 422 naming the item", name, code, raw)
		}
	}
	r.nothingStarted("empty")
}

// A retry reserves again, so it asks again: an input that has changed since the run
// was made is refused before anything is reserved or run.
func TestARetryChecksItsInputsAgain(t *testing.T) {
	r := mount(t)
	a, b := r.seed("a.png", "image/png", png(64, 64)), r.seed("b.png", "image/png", png(32, 32))
	r.media.refuse.Store(true)
	v := r.run(201, http.MethodPost, prefix+"/runs", "acme", "ann", editRun(a, b))
	if done := r.settle("acme", "ann", v.ID); done.Status != failed {
		t.Fatalf("run = %+v", done)
	}
	asked := r.media.calls.Load()
	r.lib.mu.Lock()
	r.lib.items[b].data = gifBytes // the item now holds a GIF
	r.lib.mu.Unlock()
	r.media.refuse.Store(false)
	code, raw := r.call(http.MethodPost, prefix+"/runs/"+v.ID+"/retry", "acme", "ann", nil)
	if code != 422 || !strings.Contains(string(raw), b) {
		t.Fatalf("retry over a gif = %d %s, want 422 naming the item", code, raw)
	}
	if n := r.media.calls.Load(); n != asked {
		t.Fatalf("the model was asked %d more times", n-asked)
	}
	if got := r.run(200, http.MethodGet, prefix+"/runs/"+v.ID, "acme", "ann", nil); got.Status != failed || got.ChargedCents != 0 {
		t.Fatalf("run after a refused retry = %+v", got)
	}
}

// An input only a running step names (a step's answer) is judged when its part
// runs: before the model is asked, before any debit, and the run's reservation is
// given back with the run's failure.
func TestARuntimeOnlyInputIsRefusedBeforeAnyChargeAndReleasesItsHold(t *testing.T) {
	r := mount(t)
	bad := r.seed("b.gif", "image/png", gifBytes)
	r.ai.reply = func(*infer.ChatRequest) string { b, _ := json.Marshal([]string{bad}); return string(b) }
	v := r.run(201, http.MethodPost, prefix+"/runs", "acme", "ann", map[string]any{"graph": map[string]any{"steps": []any{
		map[string]any{"id": "plan", "op": "chat", "with": map[string]any{"prompt": "x", "json": true}},
		map[string]any{"id": "edit", "op": "image.edit", "each": "{{steps.plan.json}}",
			"with": map[string]any{"prompt": "dusk", "images": "{{item}}"}},
	}}})
	if v.EstimateCents == 0 {
		t.Fatalf("the run held nothing to release: %+v", v)
	}
	done := r.settle("acme", "ann", v.ID)
	if done.Status != failed || done.Error == nil || !strings.Contains(done.Error.Detail+done.Error.Title, bad) {
		t.Fatalf("run = %+v", done)
	}
	if n := r.media.calls.Load(); n != 0 {
		t.Fatalf("the model was asked %d times", n)
	}
	for _, st := range done.Steps {
		if st.ID == "edit" && st.CostCents != 0 {
			t.Fatalf("the refused step was charged %d", st.CostCents)
		}
	}
	got, err := held(scoped(context.Background(), "acme"), r.st.db)
	if err != nil || got != 0 {
		t.Fatalf("the org still holds %d (%v) for a failed run", got, err)
	}
}
