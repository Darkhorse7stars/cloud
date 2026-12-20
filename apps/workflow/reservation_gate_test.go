package workflow

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/plane"
	tasks "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestReservationGateBlocksWorkerClaimAndDirectEnqueue(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "wfresgate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("ZIP_RUNTIME_DIR", sockDir)
	plane.Unbind()
	t.Cleanup(plane.Unbind)

	var dgxReserved atomic.Bool
	dgxReserved.Store(true)
	const activeLeaseID = "res-dgx-1"
	const expiresAt = "2026-12-19T10:15:00Z"

	peer := zip.New(zip.Config{Logger: luxlog.New("test")})
	peer.Post("/compute/reservation-check", func(_ context.Context, in *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
		if !dgxReserved.Load() {
			return &client.FleetReservationCheckOut{Reserved: false}, nil
		}
		if in.Target == "dgx" || (in.Target == "" && in.WhenIdleOnly) {
			if in.ReservationID == activeLeaseID {
				return &client.FleetReservationCheckOut{Reserved: false}, nil
			}
			return &client.FleetReservationCheckOut{
				Reserved:            true,
				BlockingIDs:         []string{activeLeaseID},
				Targets:             []string{"dgx"},
				EarliestAvailableAt: expiresAt,
				RetryAfterSeconds:   900,
			}, nil
		}
		return &client.FleetReservationCheckOut{Reserved: false}, nil
	}, zip.WithOperationID(client.ComputeReservationCheck))
	sock := zip.SocketPath("compute")
	go func() { _ = peer.Listen(sock) }()
	t.Cleanup(func() { _ = peer.Shutdown() })
	for range 300 {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	srv := linked(t)
	// Pre-queue one background job on the shared gpu-jobs lane BEFORE reservation. It is an
	// echo: the dispatch gate seals and checks the sender of every other type, and what
	// this test pins is the reservation, not who sent the job.
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", "bg-job-1", "bg-job-1",
		tasks.TypeRef{Name: "echo"}, "gpu-jobs", json.RawMessage(`{"class":"p3"}`),
		&tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", "u-bob", "bg-job-1"); err != nil {
		t.Fatalf("pre-queue bg-job-1: %v", err)
	}

	mux := httpMux(srv)

	// 1. Direct enqueue targeting reserved dgx without reservation_id is refused 409.
	code, body := req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities", "acme", map[string]any{
		"activityId":   "direct-1",
		"runId":        "direct-1",
		"activityType": map[string]any{"name": "hanzod.run"},
		"taskQueue":    "queue:dev_64677800000000000000000000000000.p2",
		"input":        map[string]any{"target": "dgx", "class": "p2"},
	})
	if code != http.StatusConflict {
		t.Fatalf("direct enqueue to reserved dgx = %d (%s), want 409", code, body)
	}

	// 2. Worker on reserved dgx polling shared gpu-jobs lane gets 204 No Content (cannot steal pre-queued bg-job-1).
	code, body = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue":    "gpu-jobs",
		"identity":     "dgx",
		"leaseSeconds": 60,
	})
	if code != http.StatusNoContent {
		t.Fatalf("reserved worker dgx claim = %d (%s), want 204", code, body)
	}

	// 3. Unreserved worker spark CAN claim from gpu-jobs immediately.
	code, body = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue":    "gpu-jobs",
		"identity":     "spark",
		"leaseSeconds": 60,
	})
	if code != http.StatusOK {
		t.Fatalf("unreserved worker spark claim = %d (%s), want 200", code, body)
	}

	// 4. Pre-queue a job pinned to gpu:dev_64677800000000000000000000000000; worker dgx WITHOUT reservation_id gets 204, WITH reservation_id gets 200.
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", "pinned-1", "pinned-1",
		tasks.TypeRef{Name: "echo"}, "gpu:dev_64677800000000000000000000000000", json.RawMessage(`{"class":"p1"}`),
		&tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", "u-alice", "pinned-1"); err != nil {
		t.Fatalf("queue pinned-1: %v", err)
	}
	code, _ = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue": "gpu:dev_64677800000000000000000000000000",
		"identity":  "dgx",
	})
	if code != http.StatusNoContent {
		t.Fatalf("dgx claim without reservation_id = %d, want 204", code)
	}
	code, body = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue":      "gpu:dev_64677800000000000000000000000000",
		"identity":       "dgx",
		"reservation_id": activeLeaseID,
	})
	if code != http.StatusOK {
		t.Fatalf("dgx claim with matching reservation_id = %d (%s), want 200", code, body)
	}

	// 5. Once reservation releases, worker dgx claims queued work normally without reservation_id.
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", "after-1", "after-1",
		tasks.TypeRef{Name: "echo"}, "gpu:dev_64677800000000000000000000000000", json.RawMessage(`{}`),
		&tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", "u-bob", "after-1"); err != nil {
		t.Fatalf("queue after-1: %v", err)
	}
	dgxReserved.Store(false)
	code, body = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue": "gpu:dev_64677800000000000000000000000000",
		"identity":  "dgx",
	})
	if code != http.StatusOK {
		t.Fatalf("dgx claim after release = %d (%s), want 200", code, body)
	}
}
