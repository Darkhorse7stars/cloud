package platform

import (
	"testing"
	"time"
)

// RED-R3: one refusal is the whole GitHub wait. Admissions do not refresh it, so
// it lasts as many passes that offered GitHub room as fit in demandWindow; with
// one GitHub slot each served job costs about one such pass, and a burst larger
// than that outlives it.
func TestRedOneRefusalBudget(t *testing.T) {
	var d demand
	t0 := time.Unix(1_000_000, 0)
	d.wait("github", "", t0) // the burst is refused once, as it is delivered
	now := t0
	for served := 1; served <= 40; served++ {
		// The GitHub runner holds its slot: full passes, age stopped.
		for i := 0; i < 10; i++ {
			d.stall(now)
			now = now.Add(queueInterval)
		}
		// It finishes; this pass offers GitHub the room and the next job is admitted.
		now = now.Add(queueInterval)
		if !d.waiting(now)[waiter{"github", ""}] {
			t.Logf("RED-R3: the wait lapsed after %d GitHub jobs served from one refusal (%v wall); job %d meets a forge with no half", served-1, now.Sub(t0), served)
			return
		}
	}
	t.Log("the wait outlived 40 served jobs")
}
