package piece

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// The parallel decode yields exactly what one Unmarshal of the whole file does,
// in the same order.
func TestParseMatchesASingleUnmarshal(t *testing.T) {
	data, err := os.ReadFile("catalog/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	var want Catalog
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	got, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Count < 700 || !reflect.DeepEqual(got, want) {
		t.Fatalf("Parse differs from Unmarshal (count %d)", got.Count)
	}
}

func TestParseRefusesWhatDoesNotAgree(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"count":     {`{"count":2,"pieces":[{"id":"a"}]}`, "says 2 pieces and holds 1"},
		"duplicate": {`{"count":2,"pieces":[{"id":"a"},{"id":"a"}]}`, `duplicate id "a"`},
		"piece":     {`{"count":2,"pieces":[{"id":"a"},{"id":7}]}`, "piece: catalog:"},
		"syntax":    {`{"count":`, "piece: catalog:"},
	} {
		if _, err := Parse([]byte(tc.in)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	c, err := Parse([]byte(`{"source":"s","count":0,"pieces":[]}`))
	if err != nil || c.Source != "s" || len(c.Pieces) != 0 {
		t.Errorf("empty catalog: %+v, %v", c, err)
	}
}

func BenchmarkParse(b *testing.B) {
	data, err := os.ReadFile("catalog/catalog.json")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Parse(data); err != nil {
			b.Fatal(err)
		}
	}
}
