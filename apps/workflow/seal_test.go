package workflow

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// A seal makes a job's sender a fact the gate vouches for: it names who sent it and what
// the job is, and it is worth nothing on any other job. These tests read the seal the way
// a claim does and try every field of the job against it.

func sealed1(t *testing.T, input string) json.RawMessage {
	t.Helper()
	out, ref := seal("acme", "u-alice", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", json.RawMessage(input))
	if ref != nil {
		t.Fatalf("seal(%s): %v", input, ref)
	}
	return out
}

func TestASealNamesOneSenderAndDropsEverySpellingOfItsFields(t *testing.T) {
	install(t)
	for name, in := range map[string]string{
		"object":   `{"a":1}`,
		"forged":   `{"_submitter":"u-eve","_stamp":"00","a":1}`,
		"re-cased": `{"_SUBMITTER":"u-eve","_Submitter":"u-eve","_STAMP":"00","a":1}`,
		"none":     ``,
		"null":     `null`,
	} {
		out := sealed1(t, in)
		var m map[string]any
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if m["_submitter"] != "u-alice" || m["_stamp"] == nil || m["_stamp"] == "00" {
			t.Errorf("%s: %s: want the gate's own sender and seal", name, out)
		}
		for k := range m {
			if k != "_submitter" && k != "_stamp" && k != "a" {
				t.Errorf("%s: %s: a spelling of a gate field survived: %q", name, out, k)
			}
		}
		if got, err := vouch("acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", out); err != nil || got != "u-alice" {
			t.Errorf("%s: vouch = %q, %v, want u-alice", name, got, err)
		}
	}
	for _, in := range []string{`"x"`, `[1]`, `3`, `true`, `{`} {
		if _, ref := seal("acme", "u", "t", "q", json.RawMessage(in)); ref == nil || ref.status != http.StatusBadRequest {
			t.Errorf("seal(%s) = %v, want a 400", in, ref)
		}
	}
	if out, ref := seal("acme", "", "t", "q", json.RawMessage(`{"_submitter":"x","a":1}`)); ref != nil || string(out) != `{"a":1}` {
		t.Errorf("no user: %s %v, want no sender and no seal", out, ref)
	}
	if out, ref := seal("acme", "u", "t", "q", json.RawMessage(`{"command":"a<b>&c"}`)); ref != nil || !strings.Contains(string(out), `"a<b>&c"`) {
		t.Errorf("html: %s %v, want the command as written", out, ref)
	}
}

// What the seal covers: the sender, the org, the type, the queue and the input. Each of
// them moved makes a job the gate did not admit.
func TestASealIsWorthNothingOnAnotherJob(t *testing.T) {
	install(t)
	good := sealed1(t, `{"command":"echo hi","n":3}`)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(good, &m)
	with := func(k, v string) json.RawMessage {
		c := map[string]json.RawMessage{}
		for a, b := range m {
			c[a] = b
		}
		if v == "" {
			delete(c, k)
		} else {
			c[k] = json.RawMessage(v)
		}
		b, _ := json.Marshal(c)
		return b
	}
	for name, c := range map[string]struct {
		org, typ, queue string
		input           json.RawMessage
		want            error
	}{
		"another sender":         {"acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", with("_submitter", `"u-eve"`), errBadSeal},
		"another org":            {"other", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", good, errBadSeal},
		"another type":           {"acme", "coding.run", "queue:dev_616c6963652d626f7800000000000000.p3", good, errBadSeal},
		"another queue":          {"acme", "hanzod.run", "queue:dev_626f622d626f78000000000000000000.p3", good, errBadSeal},
		"another input":          {"acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", with("command", `"rm -rf /"`), errBadSeal},
		"an added field":         {"acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", with("sandbox", `"workspace"`), errBadSeal},
		"a case variant":         {"acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", with("_Stamp", `"00"`), errBadSeal},
		"no seal":                {"acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", with("_stamp", ``), errUnsealed},
		"no sender":              {"acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", with("_submitter", ``), errBadSeal},
		"a forged seal":          {"acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", with("_stamp", `"`+strings.Repeat("ab", 32)+`"`), errBadSeal},
		"a seal that is not hex": {"acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", with("_stamp", `"zz"`), errBadSeal},
		"not an object":          {"acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", json.RawMessage(`[1]`), errUnsealed},
	} {
		if got, err := vouch(c.org, c.typ, c.queue, c.input); !errors.Is(err, c.want) || got != "" {
			t.Errorf("%s: vouch = %q, %v, want %v", name, got, err, c.want)
		}
	}
	if got, err := vouch("acme", "hanzod.run", " QUEUE:dev_616c6963652d626f7800000000000000.p3 ", good); err != nil || got != "u-alice" {
		t.Errorf("a queue read the way a worker reads it: %q, %v", got, err)
	}
	// Another key is another gate: a seal made under it is not this one's.
	sealKey = sealKeyOf([]byte("another deployment's master key!!"))
	if _, err := vouch("acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", good); !errors.Is(err, errBadSeal) {
		t.Errorf("a seal under another key: %v, want errBadSeal: a stamp that does not check, not no stamp", err)
	}
	sealKey = nil
	if _, err := vouch("acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", good); !errors.Is(err, errNoSeal) {
		t.Errorf("no key: %v, want errNoSeal", err)
	}
	if _, ref := seal("acme", "u-alice", "hanzod.run", "q", json.RawMessage(`{}`)); ref == nil || ref.status != http.StatusServiceUnavailable {
		t.Errorf("sealing with no key: %v, want a 503", ref)
	}
}

// The engine stores an input and writes it back in its own order and its own number
// format; a seal that did not survive that would cancel every job it had admitted.
func TestASealSurvivesTheEnginesRoundTrip(t *testing.T) {
	install(t)
	out := sealed1(t, `{ "z": 1.50, "big": 100000000000000000001, "html": "a<b>&c", "nest": {"b":[3,2,1],"a":null}, "a": "\u00e9" }`)
	var any1 any
	if err := json.Unmarshal(out, &any1); err != nil {
		t.Fatal(err)
	}
	back, err := json.Marshal(any1) // what the engine returns: a generic value, sorted, floats
	if err != nil {
		t.Fatal(err)
	}
	if got, err := vouch("acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", back); err != nil || got != "u-alice" {
		t.Errorf("after a round trip through a generic value: %q, %v, want u-alice (%s)", got, err, back)
	}
}

// A client's own fields never survive on work the gate does not address to a machine
// either: nothing a client sent may look like the gate's word on a row.
func TestScrubDropsTheGatesFieldsAndNothingElse(t *testing.T) {
	for name, c := range map[string]struct {
		in      string
		want    string
		changed bool
	}{
		"clean":      {`{"a":1}`, `{"a":1}`, false},
		"forged":     {`{"_submitter":"x","_stamp":"y","a":1}`, `{"a":1}`, true},
		"re-cased":   {`{"_SUBMITTER":"x","a":1}`, `{"a":1}`, true},
		"not object": {`[1]`, `[1]`, false},
		"nested":     {`{"a":{"_submitter":"x"}}`, `{"a":{"_submitter":"x"}}`, false},
		"empty":      {``, ``, false},
	} {
		got, changed := scrub(json.RawMessage(c.in))
		if string(got) != c.want || changed != c.changed {
			t.Errorf("%s: %s %v, want %s %v", name, got, changed, c.want, c.changed)
		}
	}
}
