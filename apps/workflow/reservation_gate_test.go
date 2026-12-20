package workflow

import (
	"context"
	"encoding/json"
	"errors"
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

// computePeer stands up a compute app that answers every reservation check with check.
func computePeer(t *testing.T, check func(*client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error)) {
	t.Helper()
	sockDir, err := os.MkdirTemp("", "wfresgate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("ZIP_RUNTIME_DIR", sockDir)
	plane.Unbind()
	t.Cleanup(plane.Unbind)
	peer := zip.New(zip.Config{Logger: luxlog.New("test")})
	peer.Post("/compute/reservation-check", func(_ context.Context, in *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
		return check(in)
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
}

// holding is a reservation check that holds exactly the device ids in held, for a job and
// a claim that does not carry the lease.
func holding(lease string, held ...string) func(*client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
	return func(in *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
		for _, id := range held {
			if in.Target == id || (in.Target == "" && in.WhenIdleOnly) {
				if in.ReservationID == lease {
					return &client.FleetReservationCheckOut{}, nil
				}
				return &client.FleetReservationCheckOut{
					Reserved:            true,
					BlockingIDs:         []string{lease},
					Targets:             held,
					EarliestAvailableAt: "2026-12-19T10:15:00Z",
					RetryAfterSeconds:   900,
				}, nil
			}
		}
		return &client.FleetReservationCheckOut{}, nil
	}
}

func TestReservationGateBlocksWorkerClaimAndDirectEnqueue(t *testing.T) {
	var dgxReserved atomic.Bool
	dgxReserved.Store(true)
	const activeLeaseID = "res-dgx-1"
	dgxID := machineID("dgx")
	reserved := holding(activeLeaseID, dgxID)
	computePeer(t, func(in *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
		if !dgxReserved.Load() {
			return &client.FleetReservationCheckOut{}, nil
		}
		return reserved(in)
	})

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
	claim := "/v1/workflow/namespaces/gpu-jobs/activities/claim"
	// 1. Direct enqueue to reserved dgx without reservation_id is refused 409. The
	// machine is the one the queue names by id; nothing in the input says which.
	code, body := req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities", "acme", map[string]any{
		"activityId":   "direct-1",
		"runId":        "direct-1",
		"activityType": map[string]any{"name": "hanzod.run"},
		"taskQueue":    "queue:" + dgxID + ".p2",
		"input":        map[string]any{"class": "p2"},
	})
	if code != http.StatusConflict {
		t.Fatalf("direct enqueue to reserved dgx = %d (%s), want 409", code, body)
	}

	// 2. Worker on reserved dgx polling shared gpu-jobs lane gets 204 No Content (cannot steal pre-queued bg-job-1).
	code, body = req(t, mux, http.MethodPost, claim, "acme", map[string]any{
		"taskQueue":    "gpu-jobs",
		"identity":     dgxID,
		"leaseSeconds": 60,
	})
	if code != http.StatusNoContent {
		t.Fatalf("reserved worker dgx claim = %d (%s), want 204", code, body)
	}

	// 3. A worker with no device id is a machine nobody linked, which nothing holds: it CAN
	// claim from gpu-jobs immediately.
	code, body = req(t, mux, http.MethodPost, claim, "acme", map[string]any{
		"taskQueue":    "gpu-jobs",
		"identity":     "spark",
		"leaseSeconds": 60,
	})
	if code != http.StatusOK {
		t.Fatalf("a worker that has no device id = %d (%s), want 200", code, body)
	}

	// 4. Pre-queue a job pinned to dgx's queue; worker dgx WITHOUT reservation_id gets 204, WITH reservation_id gets 200.
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", "pinned-1", "pinned-1",
		tasks.TypeRef{Name: "echo"}, "gpu:"+dgxID, json.RawMessage(`{"class":"p1"}`),
		&tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", "u-alice", "pinned-1"); err != nil {
		t.Fatalf("queue pinned-1: %v", err)
	}
	code, _ = req(t, mux, http.MethodPost, claim, "acme", map[string]any{
		"taskQueue": "gpu:" + dgxID,
		"identity":  dgxID,
	})
	if code != http.StatusNoContent {
		t.Fatalf("dgx claim without reservation_id = %d, want 204", code)
	}
	code, body = req(t, mux, http.MethodPost, claim, "acme", map[string]any{
		"taskQueue":      "gpu:" + dgxID,
		"identity":       dgxID,
		"reservation_id": activeLeaseID,
	})
	if code != http.StatusOK {
		t.Fatalf("dgx claim with matching reservation_id = %d (%s), want 200", code, body)
	}

	// 5. Once reservation releases, worker dgx claims queued work normally without reservation_id.
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", "after-1", "after-1",
		tasks.TypeRef{Name: "echo"}, "gpu:"+dgxID, json.RawMessage(`{}`),
		&tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", "u-bob", "after-1"); err != nil {
		t.Fatalf("queue after-1: %v", err)
	}
	dgxReserved.Store(false)
	code, body = req(t, mux, http.MethodPost, claim, "acme", map[string]any{
		"taskQueue": "gpu:" + dgxID,
		"identity":  dgxID,
	})
	if code != http.StatusOK {
		t.Fatalf("dgx claim after release = %d (%s), want 200", code, body)
	}
}

// A lease is on a device, not on what its owner calls it: another device of the org that
// carries the name dgx is not held by a lease on this one, and a lane claim is held or let
// through by the id it is made under, never by a name.
func TestAReservationOnOneDeviceDoesNotHoldAnotherOfTheSameName(t *testing.T) {
	const lease = "res-1"
	held, free := machineID("dgx"), "dev_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	computePeer(t, holding(lease, held))
	install(t, machine{org: "acme", host: "dgx", owner: "u-acme"}, machine{org: "acme", host: "dgx", owner: "u-acme", id: free})
	srv := testEngine(t)
	prev := engine
	engine = func() *tasks.Embedded { return srv }
	t.Cleanup(func() { engine = prev })
	if err := srv.View(tasks.Org("acme")).RegisterNamespace(tasks.Namespace{NamespaceInfo: tasks.NamespaceInfo{Name: "gpu-jobs"}}); err != nil {
		t.Fatal(err)
	}
	mux := httpMux(srv)
	enqueue := func(id, queue string) int {
		code, _ := req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities", "acme", map[string]any{
			"activityId": id, "runId": id, "activityType": map[string]any{"name": "echo"}, "taskQueue": queue, "input": map[string]any{},
		})
		return code
	}
	if code := enqueue("a", "queue:"+held+".p2"); code != http.StatusConflict {
		t.Fatalf("an echo to the device the lease holds = %d, want 409", code)
	}
	if code := enqueue("b", "queue:"+free+".p2"); code != http.StatusOK {
		t.Fatalf("an echo to the other device named dgx = %d, want 200: the lease is on a device", code)
	}
	for _, id := range []string{"lane-1", "lane-2"} {
		if code := enqueue(id, "gpu-jobs"); code != http.StatusOK {
			t.Fatalf("an echo to the shared lane = %d, want 200", code)
		}
	}
	claim := "/v1/workflow/namespaces/gpu-jobs/activities/claim"
	if code, body := req(t, mux, http.MethodPost, claim, "acme", map[string]any{"taskQueue": "gpu-jobs", "identity": held}); code != http.StatusNoContent {
		t.Fatalf("a lane claim by the held device = %d (%s), want 204", code, body)
	}
	if code, body := req(t, mux, http.MethodPost, claim, "acme", map[string]any{"taskQueue": "gpu-jobs", "identity": free}); code != http.StatusOK {
		t.Fatalf("a lane claim by the other device named dgx = %d (%s), want the job on the lane", code, body)
	}
	// A claim on a machine's own queue names the machine, so the identity is not asked: the
	// free device takes the job sent to it, and the held one takes nothing.
	if code, body := req(t, mux, http.MethodPost, claim, "acme", map[string]any{"taskQueue": "queue:" + free + ".p2", "identity": "dgx"}); code != http.StatusOK {
		t.Fatalf("a claim on the free device's own queue = %d (%s), want the job sent to it", code, body)
	}
	if code, body := req(t, mux, http.MethodPost, claim, "acme", map[string]any{"taskQueue": "queue:" + held + ".p2", "identity": "dgx"}); code != http.StatusNoContent {
		t.Fatalf("a claim on the held device's own queue = %d (%s), want 204", code, body)
	}
}

// A worker that claims the shared lane under a device id the token's owner does not own
// is refused, whether the registry has never heard of it or it is another person's: an
// id that fits no machine of the owner's is no way past a reservation.
func TestALaneClaimUnderADeviceThatIsNotTheCallersIsRefused(t *testing.T) {
	const mine, theirs, nobody = "dev_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "dev_cccccccccccccccccccccccccccccccc", "dev_dddddddddddddddddddddddddddddddd"
	computePeer(t, holding("res-1", theirs))
	install(t,
		machine{org: "acme", host: "mine", owner: "u-acme", id: mine},
		machine{org: "acme", host: "theirs", owner: "u-bob", id: theirs},
	)
	srv := testEngine(t)
	prev := engine
	engine = func() *tasks.Embedded { return srv }
	t.Cleanup(func() { engine = prev })
	if err := srv.View(tasks.Org("acme")).RegisterNamespace(tasks.Namespace{NamespaceInfo: tasks.NamespaceInfo{Name: "gpu-jobs"}}); err != nil {
		t.Fatal(err)
	}
	mux := httpMux(srv)
	claim := "/v1/workflow/namespaces/gpu-jobs/activities/claim"
	for name, id := range map[string]string{"another person's device": theirs, "a device nobody linked": nobody} {
		if code, body := req(t, mux, http.MethodPost, claim, "acme", map[string]any{"taskQueue": "gpu-jobs", "identity": id}); code != http.StatusForbidden {
			t.Errorf("a lane claim under %s = %d (%s), want 403", name, code, body)
		}
	}
	if code, body := req(t, mux, http.MethodPost, claim, "acme", map[string]any{"taskQueue": "gpu-jobs", "identity": mine}); code != http.StatusNoContent {
		t.Fatalf("a lane claim under the caller's own device, nothing on the lane = %d (%s), want 204", code, body)
	}
}

// A reservation that cannot be read is no reservation that is not there: work aimed at a
// device, and work that waits for an idle fleet, is refused while compute cannot say, an
// echo included.
func TestAReservationCheckThatFailsRefusesTargetedWork(t *testing.T) {
	computePeer(t, func(*client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
		return nil, errors.New("reservations unreadable")
	})
	srv := linked(t)
	mux := httpMux(srv)
	dgxID := machineID("dgx")
	for name, in := range map[string]map[string]any{
		"an echo to a device": {"activityId": "x1", "runId": "x1", "activityType": map[string]any{"name": "echo"}, "taskQueue": "queue:" + dgxID + ".p2", "input": map[string]any{}},
		"a job to a device":   {"activityId": "x2", "runId": "x2", "activityType": map[string]any{"name": "hanzod.run"}, "taskQueue": "gpu:" + dgxID, "input": map[string]any{}},
		"an idle-only job":    {"activityId": "x3", "runId": "x3", "activityType": map[string]any{"name": "echo"}, "taskQueue": "gpu-jobs", "input": map[string]any{"when_idle_only": true}},
	} {
		if code, body := req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities", "acme", in); code != http.StatusServiceUnavailable {
			t.Errorf("%s with the reservations unreadable = %d (%s), want 503", name, code, body)
		}
	}
}

// With the device registry down an echo to a reserved device is still held: the
// reservation is read by the id the queue names, and the registry is not asked.
func TestAnEchoToAReservedDeviceIsHeldWhileTheRegistryIsDown(t *testing.T) {
	dgxID := machineID("dgx")
	computePeer(t, holding("res-1", dgxID))
	srv := linked(t)
	prev := hostsOf
	hostsOf = func(context.Context, string, string, string, string) ([]client.HostDevice, error) {
		return nil, errors.New("registry unreachable")
	}
	t.Cleanup(func() { hostsOf = prev })
	mux := httpMux(srv)
	code, body := req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities", "acme", map[string]any{
		"activityId": "e1", "runId": "e1", "activityType": map[string]any{"name": "echo"}, "taskQueue": "queue:" + dgxID + ".p2", "input": map[string]any{},
	})
	if code != http.StatusConflict {
		t.Fatalf("an echo to a reserved device with the registry down = %d (%s), want 409", code, body)
	}
	// A worker that claims under a device id is refused while the registry cannot say whose
	// the id is.
	if code, body := req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{"taskQueue": "gpu-jobs", "identity": dgxID}); code != http.StatusServiceUnavailable {
		t.Fatalf("a lane claim with the registry down = %d (%s), want 503", code, body)
	}
}
