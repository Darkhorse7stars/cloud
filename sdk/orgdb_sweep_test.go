package cloud

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/namespace"
)

// A round that runs out of time opens nothing more, and the next one starts
// where it stopped, so every pending org is reached.
func TestSweepStopsAtItsDeadlineAndResumes(t *testing.T) {
	opens := 0
	s := NewOrgStore(Base{DataDir: t.TempDir()}, "widget", func(db *sql.DB) (*sql.DB, error) { opens++; return db, nil })
	t.Cleanup(func() { _ = s.CloseAll() })
	var all []namespace.Namespace
	for _, o := range []string{"orga", "orgb", "orgc", "orgd", "orge"} {
		ns := principal.MustOrgNamespace(o, "")
		if _, err := s.For(ns); err != nil {
			t.Fatal(err)
		}
		all = append(all, ns)
	}
	// round visits orgs until the budget is spent, during the last visit.
	round := func(budget int) (seen []namespace.Namespace, err error) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		err = s.Sweep(ctx, func(ns namespace.Namespace, _ *sql.DB, err error) {
			if err != nil {
				t.Fatal(err)
			}
			if seen = append(seen, ns); len(seen) == budget {
				cancel()
			}
		})
		return seen, err
	}

	// The third visit was cut short, so the next round repeats it.
	seen, err := round(3)
	if !errors.Is(err, context.Canceled) || !slices.Equal(seen, all[:3]) {
		t.Fatalf("first round saw %v, %v; want a, b, c and the deadline", seen, err)
	}
	if seen, _ = round(2); !slices.Equal(seen, all[2:4]) {
		t.Fatalf("second round saw %v; want c, d", seen)
	}
	// An org that spends a whole round alone does not hold the ones behind it.
	for _, want := range []namespace.Namespace{all[3], all[4], all[0]} {
		if seen, _ = round(1); !slices.Equal(seen, []namespace.Namespace{want}) {
			t.Fatalf("a one-org round saw %v; want %v", seen, want)
		}
	}
	// With time to spare, a round reaches every org once.
	if seen, err = round(0); err != nil || len(seen) != len(all) {
		t.Fatalf("a full round saw %v, %v; want all %d", seen, err, len(all))
	}
}
