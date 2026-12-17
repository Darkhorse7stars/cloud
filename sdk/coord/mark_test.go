package coord

import (
	"context"
	"testing"
	"time"
)

// A mark one pod puts is read on every pod, stamped when it was put, and lapses
// with its ttl; an entry nobody holding the master signed names nothing.
func TestAMarkIsReadOnEveryPod(t *testing.T) {
	m := NewMemory()
	a, b := m.Pod("cloud-0"), m.Pod("cloud-1")
	ctx := context.Background()
	before := time.Now().Add(-time.Millisecond)
	a.Mark(ctx, "waiting", "amd64/lux", time.Minute)
	got := b.Marked(ctx, "waiting", time.Minute)
	if at, ok := got["amd64/lux"]; !ok || at.Before(before) {
		t.Fatalf("cloud-1 reads %v, want amd64/lux marked just now", got)
	}
	_, _ = m.b.Join(ctx, a.Key("mark", "waiting"), Record{ID: "amd64/planted", At: time.Now().UnixMilli(), Sig: "forged"}, time.Minute, true)
	a.Mark(ctx, "waiting", "arm64/zoo", 50*time.Millisecond)
	time.Sleep(80 * time.Millisecond)
	got = b.Marked(ctx, "waiting", time.Minute)
	if len(got) != 1 || got["amd64/lux"].IsZero() {
		t.Fatalf("after one mark lapsed and one was planted: %v, want amd64/lux alone", got)
	}
}

// A mark is signed with a key of its own over its set: a pod's live record
// copied into a mark set, or a mark copied into another set, names nothing.
func TestAMarkNamesNothingOutsideItsSet(t *testing.T) {
	m := NewMemory()
	a, b := m.Pod("cloud-0"), m.Pod("cloud-1")
	ctx := context.Background()
	a.Mark(ctx, "waiting", "amd64/lux", time.Minute)
	rs, err := m.b.Members(ctx, a.Key("mark", "waiting"), time.Minute)
	if err != nil || len(rs) != 1 {
		t.Fatalf("mark set: %v %v", rs, err)
	}
	if _, err := m.b.Join(ctx, a.Key("mark", "other"), rs[0], time.Minute, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.b.Join(ctx, a.Key("mark", "waiting"), a.record(), time.Minute, true); err != nil {
		t.Fatal(err)
	}
	if got := b.Marked(ctx, "other", time.Minute); len(got) != 0 {
		t.Fatalf("a mark copied into another set: %v, want nothing", got)
	}
	if got := b.Marked(ctx, "waiting", time.Minute); len(got) != 1 || got["amd64/lux"].IsZero() {
		t.Fatalf("a live record copied into a mark set: %v, want amd64/lux alone", got)
	}
}

// A KV that cannot be asked leaves a pod its own marks.
func TestMarksFallBackToThePodsOwn(t *testing.T) {
	c := over(down{ErrUnavailable}, newMem(), true, Config{Periods: fast, Self: Member{ID: "cloud-0"}, Secret: secret})
	ctx := context.Background()
	c.Mark(ctx, "waiting", "/acme", time.Minute)
	if got := c.Marked(ctx, "waiting", time.Minute); got["/acme"].IsZero() {
		t.Fatalf("with the KV down: %v, want this pod's /acme", got)
	}
}

// A fenced loop runs only on the holder of its lease. A deployment that declares
// no writers, whose store then fails, runs it nowhere: neither process takes the
// store's silence for proof it is the only one. A loop not fenced runs there as
// it always has, alone on each.
func TestAFencedLoopNeverRunsAlone(t *testing.T) {
	Fence("fenced")
	st := newCAS()
	a := podOf(t, newMem(), "cloud-dgx", true, st, 0)
	b := podOf(t, newMem(), "cloud-evo", true, st, 0)
	ctx := context.Background()
	held := func(name string) (bool, bool) {
		return a.Lead(name).Hold(ctx) == nil, b.Lead(name).Hold(ctx) == nil
	}
	eventually(t, 2*time.Second, "nobody held either loop", func() bool {
		x, y := held("fenced")
		u, v := held("plain")
		return (x || y) && (u || v)
	})
	st.fail(true)
	time.Sleep(term + 2*staleAfter())
	if x, y := held("fenced"); x || y {
		t.Fatalf("store down %v: the fenced loop is held on cloud-dgx=%v cloud-evo=%v, want neither", term+2*staleAfter(), x, y)
	}
	if u, v := held("plain"); !u || !v {
		t.Fatalf("store down: the loop not fenced is held on cloud-dgx=%v cloud-evo=%v, want both (the one-writer formality)", u, v)
	}
	st.fail(false)
	eventually(t, 2*staleAfter()+time.Second, "the fenced loop never came back with the store", func() bool {
		x, y := held("fenced")
		return x != y
	})
}
