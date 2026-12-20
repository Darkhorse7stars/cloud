package workflow

// The lane's and the echo's caps are the deployment's, not a replica's: a sender spread
// across replicas is held to one cap, and when the shared count cannot be asked nothing
// that is counted is admitted.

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

// With the shared count unreachable the caps refuse: there is no replica's own count to
// fall back to, so work that is counted is not admitted while it cannot be counted, however
// many replicas the deployment declares. Work that is not counted (an app's own queue) goes
// on.
func TestTheCapsRefuseWhenTheCountCannotBeAsked(t *testing.T) {
	_, h, _ := fleetWorld(t)
	for _, declared := range []int{0, 1, 2} {
		down := coordtest.Down(coord.Config{Declared: declared, Self: coord.Member{ID: "cloud-0"}})
		if codes := laneJobs(t, h, []*coord.Coord{down}, 3, "d"+strconv.Itoa(declared)); count(codes, http.StatusOK) != 0 {
			t.Errorf("%d replicas declared, count down: lane jobs %v, want none admitted", declared, codes)
		}
		if codes := echoes(t, h, []*coord.Coord{down}, 3); count(codes, http.StatusOK) != 0 {
			t.Errorf("%d replicas declared, count down: echoes %v, want none admitted", declared, codes)
		}
	}
	// A deployment with no shared count counts in its own process, exactly.
	alone := coord.Alone()
	prev := laneCap
	laneCap = 3
	t.Cleanup(func() { laneCap = prev })
	if codes := laneJobs(t, h, []*coord.Coord{alone}, 5, "a"); count(codes, http.StatusOK) != 3 {
		t.Errorf("a process counting alone, on a cap of 3: %v, want 3 admitted", codes)
	}
}
