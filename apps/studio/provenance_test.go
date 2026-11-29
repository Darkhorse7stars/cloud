package studio

// provenance_test.go — a file a run makes says what made it, and that it is
// synthetic.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hanzoai/cloud/sdk/infer"
)

func TestAnEditedPictureSaysWhatMadeIt(t *testing.T) {
	r := mount(t)
	a, b := r.seed("a.png", "image/png", png(64, 64)), r.seed("b.png", "image/png", png(32, 32))
	v := r.run(201, http.MethodPost, prefix+"/runs", "acme", "ann", editRun(a, b))
	done := r.settle("acme", "ann", v.ID)
	if done.Status != succeeded || len(done.Outputs) != 1 || done.ChargedCents != 8 {
		t.Fatalf("edit run = %+v", done)
	}
	raw, _ := json.Marshal(done.Outputs[0])
	var out struct {
		Provenance struct {
			Model     string   `json:"model"`
			Op        string   `json:"op"`
			Inputs    []string `json:"inputs"`
			Run       string   `json:"run"`
			Synthetic bool     `json:"synthetic"`
			Label     string   `json:"label"`
		} `json:"provenance"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	p := out.Provenance
	if p.Model != "iro" || p.Op != "image.edit" || p.Run != v.ID || !p.Synthetic || p.Label == "" ||
		len(p.Inputs) != 2 || p.Inputs[0] != a || p.Inputs[1] != b {
		t.Fatalf("the edited picture's provenance = %s", raw)
	}
	// What the model was shown is what the Library SNIFFED, not what was claimed.
	r.media.mu.Lock()
	body := string(r.media.lastBody)
	r.media.mu.Unlock()
	if !strings.Contains(body, "data:image/png;base64,") {
		t.Fatalf("the edit request carried %.200s", body)
	}
}

// An output of a generation says it too, not only an edit.
func TestAGeneratedPictureIsLabelledSynthetic(t *testing.T) {
	r := mount(t)
	v := r.run(201, http.MethodPost, prefix+"/runs", "acme", "ann", map[string]any{"template": "image", "input": map[string]any{"prompt": "a lighthouse"}})
	done := r.settle("acme", "ann", v.ID)
	raw, _ := json.Marshal(done.Outputs[0])
	if !strings.Contains(string(raw), `"synthetic":true`) || !strings.Contains(string(raw), `"run":"`+v.ID+`"`) {
		t.Fatalf("a generated item reads %s", raw)
	}
}

// A file a render worker uploads is labelled the same way, by the door that
// reserves it.
func TestARenderedFileIsLabelledSynthetic(t *testing.T) {
	r := mount(t)
	r.ai.reply = func(*infer.ChatRequest) string { return "<html><body>JAZZ</body></html>" }
	v := r.run(201, http.MethodPost, prefix+"/runs", "acme", "ann", map[string]any{"template": "poster",
		"input": map[string]any{"brief": "Jazz night", "width": 300, "height": 300}})
	r.renderOne()
	done := r.settle("acme", "ann", v.ID)
	if done.Status != succeeded || len(done.Outputs) == 0 {
		t.Fatalf("poster = %+v", done)
	}
	raw, _ := json.Marshal(done.Outputs[0])
	if !strings.Contains(string(raw), `"synthetic":true`) || !strings.Contains(string(raw), `"op":"render.html"`) {
		t.Fatalf("a rendered item reads %s", raw)
	}
}
