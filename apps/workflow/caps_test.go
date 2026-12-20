package workflow

// The lane's and the echo's caps are the deployment's, not a replica's: a sender spread
// across replicas is held to one cap, and when the shared count cannot be asked each
// replica admits its share rounded up, so a cap the count cannot read never refuses
// everyone and never grows past the cap plus one a window for each replica beyond the first.

import (
	"net/http"
	"strconv"
	"testing"

	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
)

// laneJobs sends carol's lane jobs, one through each of pods in turn, and answers the
// status of each.
func laneJobs(t *testing.T, h http.Handler, pods []*coord.Coord, n int, prefix string) []int {
	t.Helper()
	was := coord.Default()
	t.Cleanup(func() { coord.SetDefault(was) })
	var codes []int
	for i := range n {
		coord.SetDefault(pods[i%len(pods)])
		code, _ := call(t, h, carol, http.MethodPost, lane, start(prefix+strconv.Itoa(i), "gpu-jobs", "research.bench", map[string]any{"n": i}))
		codes = append(codes, code)
	}
	return codes
}

func echoes(t *testing.T, h http.Handler, pods []*coord.Coord, n int) []int {
	t.Helper()
	was := coord.Default()
	t.Cleanup(func() { coord.SetDefault(was) })
	var codes []int
	for i := range n {
		coord.SetDefault(pods[i%len(pods)])
		code, _ := call(t, h, alice, http.MethodPost, lane, start("e"+strconv.Itoa(i), hostQ("alice-box", 3), "echo", map[string]any{"n": i}))
		codes = append(codes, code)
	}
	return codes
}

func count(codes []int, want int) int {
	n := 0
	for _, c := range codes {
		if c == want {
			n++
		}
	}
	return n
}

// MUTATION: count in a map in the process, as the caps did, and each replica admits its
// own cap.
func TestTheLaneCapIsOneCountForEveryReplica(t *testing.T) {
	_, h, _ := fleetWorld(t)
	prev := laneCap
	laneCap = 3
	t.Cleanup(func() { laneCap = prev })
	pod := coordtest.Memory(t)
	codes := laneJobs(t, h, []*coord.Coord{pod("cloud-0"), pod("cloud-1"), pod("cloud-2")}, 9, "l")
	if ok, over := count(codes, http.StatusOK), count(codes, http.StatusTooManyRequests); ok != 3 || over != 6 {
		t.Fatalf("nine jobs through three replicas on a cap of 3: %v, want three admitted in all and six refused", codes)
	}
}

func TestTheEchoCapIsOneCountForEveryReplica(t *testing.T) {
	_, h, _ := fleetWorld(t)
	prev := echoCap
	echoCap = 3
	t.Cleanup(func() { echoCap = prev })
	pod := coordtest.Memory(t)
	codes := echoes(t, h, []*coord.Coord{pod("cloud-0"), pod("cloud-1")}, 8)
	if ok, over := count(codes, http.StatusOK), count(codes, http.StatusTooManyRequests); ok != 3 || over != 5 {
		t.Fatalf("eight echoes through two replicas on a cap of 3: %v, want three admitted in all and five refused", codes)
	}
}

// With the shared count unreachable each replica admits its share of the cap rounded up:
// of a cap of 3 on two replicas, two each, so the most a sender gets is the cap plus one for
// the second replica, and no replica refuses everything.
func TestTheCapsFallBackToAReplicasShareWhenTheCountCannotBeAsked(t *testing.T) {
	_, h, _ := fleetWorld(t)
	prev := laneCap
	laneCap = 3
	t.Cleanup(func() { laneCap = prev })
	a := coordtest.Down(coord.Config{Declared: 2, Self: coord.Member{ID: "cloud-0"}})
	b := coordtest.Down(coord.Config{Declared: 2, Self: coord.Member{ID: "cloud-1"}})
	codes := laneJobs(t, h, []*coord.Coord{a, b}, 8, "d")
	if ok := count(codes, http.StatusOK); ok != 4 {
		t.Fatalf("eight jobs through two replicas whose count is down, on a cap of 3: %v, want 4 admitted (2 each)", codes)
	}
	// One replica alone with the count down is the cap exactly.
	solo := coordtest.Down(coord.Config{Self: coord.Member{ID: "cloud-0"}})
	if codes := laneJobs(t, h, []*coord.Coord{solo}, 5, "s"); count(codes, http.StatusOK) != 3 {
		t.Fatalf("a replica alone with its count down, on a cap of 3: %v, want 3 admitted", codes)
	}
}
