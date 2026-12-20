package compute

import (
	"context"
	"net/http"
	"testing"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

const (
	dgxID   = "dev_0123456789abcdef0123456789abcdef"
	evoID   = "dev_fedcba9876543210fedcba9876543210"
	sparkID = "dev_00112233445566778899aabbccddeeff"
)

// A machine of the test fleet by device id, the person who owns it, and whether it is
// the org's own. Two of them carry one name on purpose: the name is for display.
var (
	dgx   = client.HostDevice{ID: dgxID, Name: "dgx", Owner: "u-alice", Fleet: true}
	evo   = client.HostDevice{ID: evoID, Name: "evo", Owner: "u-alice", Fleet: true}
	spark = client.HostDevice{ID: sparkID, Name: "spark", Owner: "u-alice", Fleet: true}
	// twin is another person's machine that calls itself dgx.
	twin = client.HostDevice{ID: twinID, Name: "dgx", Owner: "u-bob"}
)

const twinID = "dev_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// machines stands in for the device registry for one test: the machines it holds, by id.
func machines(t *testing.T, held ...client.HostDevice) {
	t.Helper()
	prev := deviceOf
	deviceOf = func(_ context.Context, _, id string) (client.HostDevice, error) {
		for _, d := range held {
			if d.ID == id {
				return d, nil
			}
		}
		return client.HostDevice{}, zip.ErrBadRequest("no machine of this org has that device id")
	}
	t.Cleanup(func() { deviceOf = prev })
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
	machines(t, dgx)
	// The id is well formed and no machine of the org holds it: 400, nothing queued
	// (no workflow peer is bound here, so a job that got further would be a 503).
	code, body := do(t, app, http.MethodPost, "/v1/compute/fleet/jobs", "acme", map[string]any{"gpu": evoID})
	if code != http.StatusBadRequest {
		t.Fatalf("job for a device the org does not hold = %d (%s), want 400", code, body)
	}
}
