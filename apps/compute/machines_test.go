package compute

import (
	"context"
	"net/http"
	"testing"

	"zap-proto.io/zip"
)

const (
	dgxID   = "dev_0123456789abcdef0123456789abcdef"
	evoID   = "dev_fedcba9876543210fedcba9876543210"
	sparkID = "dev_00112233445566778899aabbccddeeff"
)

// machines stands in for the device registry for one test: the names the fleet shows
// for the ids it issued.
func machines(t *testing.T, named map[string]string) {
	t.Helper()
	prev := deviceNode
	deviceNode = func(_ context.Context, _, id string) (string, error) {
		name, ok := named[id]
		if !ok {
			return "", zip.ErrBadRequest("invalid gpu: no machine of this org has that device id")
		}
		return fleetTarget(name)
	}
	t.Cleanup(func() { deviceNode = prev })
}

func TestAJobIsAimedAtADeviceIDNeverAName(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                     "",
		"shared":                               "",
		"GPU-JOBS":                             "",
		dgxID:                                  dgxID,
		" " + dgxID + " ":                      dgxID,
		"GPU:" + dgxID:                         dgxID,
		"DEV_0123456789ABCDEF0123456789ABCDEF": dgxID,
		"src_0123456789abcdef0123456789abcdef": "src_0123456789abcdef0123456789abcdef",
	} {
		if got, err := jobTarget(raw); err != nil || got != want {
			t.Errorf("jobTarget(%q) = %q, %v, want %q", raw, got, err, want)
		}
	}
	for _, name := range []string{
		"dgx", "DGX", "evo-2", "gpu:dgx", "spark",
		"dev_short", "dev_0123456789abcdef0123456789abcde", "dev_0123456789abcdef0123456789abcdef0",
		"dev_0123456789abcdef0123456789abcdeg", "gpu:gpu:" + dgxID, dgxID + ",", dgxID + "/2",
	} {
		if got, err := jobTarget(name); err == nil {
			t.Errorf("jobTarget(%q) = %q: a name or a malformed id became a queue", name, got)
		}
	}
}

func TestAJobForAnUnknownDeviceIsRefusedBeforeItIsQueued(t *testing.T) {
	app := mountApp(t, &fakeVisor{})
	machines(t, map[string]string{dgxID: "dgx"})
	// The id is well formed and no machine of the org holds it: 400, nothing queued
	// (no workflow peer is bound here, so a job that got further would be a 503).
	code, body := do(t, app, http.MethodPost, "/v1/compute/fleet/jobs", "acme", map[string]any{"gpu": evoID})
	if code != http.StatusBadRequest {
		t.Fatalf("job for a device the org does not hold = %d (%s), want 400", code, body)
	}
}
