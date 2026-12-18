package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/internal/sqltest"
)

// journal_test.go proves the ORDER, which is the whole point of the journal: a
// push is durable before it is answered, and nothing downstream of it can fail
// the push.

// TestPushRecordsCIWorkBeforeItAnswers is P2.
//
// The delivery half is never run here. What is asserted is what the push itself
// left behind at the moment it returned success: a row on disk saying a run is
// owed. That is the ordering — if delivery had to happen inside the push, this
// test could not both see the success and see nothing delivered.
func TestPushRecordsCIWorkBeforeItAnswers(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		// Capacity is declared, so the push has somewhere to go once it is delivered.
		declarePoolFor(t, app, "acme", "evo", []string{"linux/amd64"})

		commit := pushWorkflow(t, app, "acme", "widgets", workflowFor("linux/amd64"))

		s := mounted.Load()
		store, err := storeFor(s, "acme")
		if err != nil {
			t.Fatal(err)
		}

		// The push has answered. On disk: exactly one note, owed, naming the commit.
		owed, err := store.Owed(t.Context(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(owed) != 1 {
			t.Fatalf("after a successful push the journal holds %d notes, want 1", len(owed))
		}
		n := owed[0]
		if n.Commit != commit || n.Repo != "widgets" || n.Ref != "refs/heads/main" || n.Org != "acme" {
			t.Fatalf("note = %+v", n)
		}
		if n.ID != fact("acme", "", "widgets", "refs/heads/main", commit) {
			t.Fatalf("note id %q is not the identity of the fact", n.ID)
		}

		// Nothing has run yet. Delivery is off the push, which is why the push could
		// answer without it.
		runs, err := store.Runs(t.Context(), "acme", "", "widgets", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 0 {
			t.Fatalf("the push opened %d runs inside the request; delivery must happen after it answers", len(runs))
		}

		// Now deliver. The run appears and the note is taken.
		drain(s, t.Context(), "acme")
		runs, err = store.Runs(t.Context(), "acme", "", "widgets", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 1 || runs[0].Commit != commit {
			t.Fatalf("after delivery runs = %+v", runs)
		}
		owed, err = store.Owed(t.Context(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(owed) != 0 {
			t.Fatalf("a delivered note is still owed: %+v", owed)
		}

		// Draining again changes nothing: the note is taken and the run is unique on
		// (repo, commit, workflow), so redelivery cannot make a second run.
		drain(s, t.Context(), "acme")
		again, _ := store.Runs(t.Context(), "acme", "", "widgets", 10)
		if len(again) != 1 || again[0].ID != runs[0].ID {
			t.Fatalf("redelivery made a second run: %+v", again)
		}
	})
}

// TestPushSucceedsWhenNoCapacityIsDeclared is the other half of P2: CI being
// unable to accept the work does not touch the push. Nothing here declares a
// pool, so the delivery cannot resolve one — and the push still lands, the note
// is still durable, and it is still owed with the reason recorded on it.
func TestPushSucceedsWhenNoCapacityIsDeclared(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)

		commit := pushWorkflow(t, app, "acme", "widgets", workflowFor("linux/amd64"))
		if commit == "" {
			t.Fatal("push did not land")
		}

		s := mounted.Load()
		store, err := storeFor(s, "acme")
		if err != nil {
			t.Fatal(err)
		}

		drain(s, t.Context(), "acme")

		// The failed attempt pushed the note's next offer out (retryAfter); it is read
		// as of that time, still owed.
		owed, err := store.owedAt(t.Context(), 10, time.Now().Add(retryCeiling).Unix())
		if err != nil {
			t.Fatal(err)
		}
		if len(owed) != 1 {
			t.Fatalf("owed = %d, want the note to survive an undeliverable pass", len(owed))
		}
		// At least one attempt was recorded — the push's own detached delivery may
		// have raced this one, which is exactly the retry the design asks for.
		if owed[0].Attempts < 1 {
			t.Fatalf("attempts = %d, want the failed delivery recorded", owed[0].Attempts)
		}
		if !strings.Contains(owed[0].Fault, "no pool declares it") {
			t.Fatalf("fault = %q, want it to name the undeclared capacity", owed[0].Fault)
		}
		runs, _ := store.Runs(t.Context(), "acme", "", "widgets", 10)
		if len(runs) != 0 {
			t.Fatalf("a run was opened with no pool to execute it: %+v", runs)
		}

		// Declare the capacity and the SAME note delivers. Work waits for a
		// declaration; it never falls back to whatever happens to be running.
		declarePoolFor(t, app, "acme", "evo", []string{"linux/amd64"})
		drain(s, t.Context(), "acme")
		runs, _ = store.Runs(t.Context(), "acme", "", "widgets", 10)
		if len(runs) != 1 || runs[0].Commit != commit {
			t.Fatalf("after declaring capacity runs = %+v", runs)
		}
		owed, _ = store.Owed(t.Context(), 10)
		if len(owed) != 0 {
			t.Fatalf("note still owed after a successful delivery: %+v", owed)
		}
	})
}

// TestRepeatedPushOfOneCommitOwesOneRun holds the idempotency the delivery id
// carries: the note is the fact, not the moment.
func TestRepeatedPushOfOneCommitOwesOneRun(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		declarePoolFor(t, app, "acme", "evo", []string{"linux/amd64"})
		commit := pushWorkflow(t, app, "acme", "widgets", workflowFor("linux/amd64"))

		s := mounted.Load()
		store, _ := storeFor(s, "acme")
		// Re-report the same push, as a redelivery or a retried transport would.
		if err := store.Owe(t.Context(), Note{
			ID: fact("acme", "", "widgets", "refs/heads/main", commit), Org: "acme",
			Repo: "widgets", Ref: "refs/heads/main", Commit: commit,
		}); err != nil {
			t.Fatal(err)
		}
		owed, _ := store.Owed(t.Context(), 10)
		if len(owed) != 1 {
			t.Fatalf("a repeated report of one push owes %d runs, want 1", len(owed))
		}
	})
}

// TestWorkflowsReportWhichPoolWouldRunThem covers the control-surface question
// "which pool can execute this workflow" — the one an operator asks when a run
// is not happening.
func TestWorkflowsReportWhichPoolWouldRunThem(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		pushWorkflow(t, app, "acme", "widgets", workflowFor("linux/arm64"))

		read := func() []workflowView {
			t.Helper()
			code, body := do(t, app, http.MethodGet, "/v1/git/workflows?repo=widgets", "acme", nil)
			if code != http.StatusOK {
				t.Fatalf("list workflows = %d %s", code, body)
			}
			var out struct {
				Data []workflowView `json:"data"`
			}
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatal(err)
			}
			return out.Data
		}

		got := read()
		if len(got) != 1 || len(got[0].Jobs) != 1 {
			t.Fatalf("workflows = %+v", got)
		}
		if got[0].Jobs[0].Name != "build" || got[0].Jobs[0].Pool != "" {
			t.Fatalf("job = %+v, want an empty pool while nobody declares linux/arm64", got[0].Jobs[0])
		}

		declarePoolFor(t, app, "acme", "spark", []string{"linux/arm64"})
		got = read()
		if got[0].Jobs[0].Pool != "spark" {
			t.Fatalf("job = %+v, want spark once it is declared", got[0].Jobs[0])
		}
	})
}

// TestStartRunTakesTheSamePathAPushDoes holds the one-way rule: an explicit run
// and a pushed one are one mechanism, so asking twice yields one run.
func TestStartRunTakesTheSamePathAPushDoes(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		declarePoolFor(t, app, "acme", "evo", []string{"linux/amd64"})
		pushWorkflow(t, app, "acme", "widgets", workflowFor("linux/amd64"))

		first := start(t, app)
		if len(first) != 1 {
			t.Fatalf("start run = %+v", first)
		}
		second := start(t, app)
		if len(second) != 1 || second[0].ID != first[0].ID {
			t.Fatalf("starting the same commit twice made two runs: %v then %v", first, second)
		}
	})
}

func start(t *testing.T, app *zip.App) []workflowRun {
	t.Helper()
	code, body := do(t, app, http.MethodPost, "/v1/git/runs", "acme", map[string]string{"repo": "widgets"})
	if code != http.StatusCreated {
		t.Fatalf("start run = %d %s", code, body)
	}
	var out struct {
		Data []workflowRun `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out.Data
}

func declarePoolFor(t *testing.T, app *zip.App, org, name string, labels []string) string {
	t.Helper()
	code, body := do(t, app, http.MethodPost, "/v1/git/pools", org,
		map[string]any{"name": name, "labels": labels})
	if code != http.StatusCreated {
		t.Fatalf("declare pool %s: %d %s", name, code, body)
	}
	var out struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("declare pool: %v", err)
	}
	if out.Secret == "" {
		t.Fatal("declare pool answered no join secret")
	}
	return out.Secret
}

func workflowFor(labels ...string) string {
	return fmt.Sprintf("name: ci\non: push\njobs:\n  build:\n    runs-on: [%s]\n    steps:\n      - run: echo hi\n",
		strings.Join(labels, ", "))
}

func pushWorkflow(t *testing.T, app *zip.App, org, repo, body string) string {
	t.Helper()
	return gitPush(t, app, org, repo, map[string]string{".hanzo/workflows/ci.yml": body})
}

// TestFaultedNoteWaitsBeforeItIsOfferedAgain: a delivery that failed is not offered to
// the next sweep; it is due retryAfter its attempt count later, and a note that was
// never faulted is due at once.
func TestFaultedNoteWaitsBeforeItIsOfferedAgain(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		commit := pushWorkflow(t, app, "acme", "widgets", workflowFor("linux/amd64"))
		s := mounted.Load()
		store, err := storeFor(s, "acme")
		if err != nil {
			t.Fatal(err)
		}
		owed, err := store.Owed(t.Context(), 10)
		if err != nil || len(owed) != 1 {
			t.Fatalf("owed = %d, %v; want the push's note, due now", len(owed), err)
		}
		e := owed[0]
		if e.RetryAt != 0 {
			t.Fatalf("a fresh note is due at %d, want 0 (now)", e.RetryAt)
		}
		before := time.Now().Unix()
		if err := store.Faulted(t.Context(), e, "no pool declares it"); err != nil {
			t.Fatal(err)
		}
		now, err := store.Owed(t.Context(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(now) != 0 {
			t.Fatalf("a note faulted this second is offered again at once: %+v", now)
		}
		later, err := store.owedAt(t.Context(), 10, before+int64(retryAfter(1)/time.Second)+1)
		if err != nil {
			t.Fatal(err)
		}
		if len(later) != 1 || later[0].Commit != commit || later[0].Attempts != 1 {
			t.Fatalf("after its wait the note is not offered: %+v", later)
		}
		if later[0].RetryAt < before+int64(retryAfter(1)/time.Second) {
			t.Fatalf("retry_at = %d, want at least %d", later[0].RetryAt, before+int64(retryAfter(1)/time.Second))
		}
	})
}

// TestRetryAfterDoublesToTheCeiling pins the wait: one sweep after the first failure,
// doubling, and an hour at most however many attempts were made.
func TestRetryAfterDoublesToTheCeiling(t *testing.T) {
	for _, c := range []struct {
		n    int64
		want time.Duration
	}{
		{1, sweepEvery}, {2, 2 * sweepEvery}, {3, 4 * sweepEvery},
		{8, retryCeiling}, {110020, retryCeiling},
	} {
		if got := retryAfter(c.n); got != c.want {
			t.Errorf("retryAfter(%d) = %s, want %s", c.n, got, c.want)
		}
	}
}

// TestADeliveryEndsWhenTheOrgIsLost: a delivery in flight ends when this replica
// stops owning the org, and what it answers is errNotOwner, which drainStore
// records on no row: the note is the new owner's to deliver.
func TestADeliveryEndsWhenTheOrgIsLost(t *testing.T) {
	was := ownedEvery
	ownedEvery = 5 * time.Millisecond
	t.Cleanup(func() { ownedEvery = was })
	var asked int
	owned := func() bool { asked++; return asked < 3 }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	err := deliverOwned(ctx, cancel, owned, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, errNotOwner) {
		t.Fatalf("a delivery whose org was lost answered %v, want errNotOwner", err)
	}
	if ctx.Err() == nil {
		t.Fatal("the delivery's context was left open after it returned")
	}
}
