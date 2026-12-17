package host

import (
	"testing"
	"time"
)

// A host told to stop by a signal keeps its listener open for drainGrace after /readyz
// flips, so an edge that polls for readiness stops sending before connections are refused.
// Every other reason is a host with nobody to wait for: one that never served, one whose
// listener is gone, and one that lost its deployment to another coordinator, which would
// otherwise answer requests for six seconds beside the host that replaced it.
func TestLingersWhenServing(t *testing.T) {
	for _, c := range []struct {
		reason string
		want   time.Duration
	}{
		{"signal:terminated", drainGrace},
		{"signal:interrupt", drainGrace},
		{"deployment_coordinator", 0},
		{"listener_error", 0},
		{"listener_return", 0},
		{"boot_failure", 0},
		{"run_return", 0},
		{"unspecified", 0},
	} {
		if got := lingers(c.reason); got != c.want {
			t.Errorf("lingers(%q) = %v, want %v", c.reason, got, c.want)
		}
	}
}

// The wait must cover the slowest edge: hanzo-ingress asks /readyz every 2s and gives it 1s,
// so a host leaving between two polls is seen gone by the second, 3s later at worst.
func TestDrainGraceCoversEdgePolling(t *testing.T) {
	const interval, timeout = 2 * time.Second, 1 * time.Second
	if drainGrace < 2*(interval+timeout) {
		t.Fatalf("drainGrace %v is under two edge polls (%v)", drainGrace, 2*(interval+timeout))
	}
}
