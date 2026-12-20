package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	tasks "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func mountReservationApp(t *testing.T, clock func() time.Time) *zip.App {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("COMPUTE_URL", "http://127.0.0.1:1")
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	b := cloud.NewBase(cloud.Deps{}, "visor")
	s := &cloud.Service[state]{
		Base: b,
		State: state{
			cl:           newClient(),
			bill:         cloud.NewMeter(cloud.Deps{}, "compute"),
			reservations: cloud.NewOrgStore[*reservationStore](b, "compute", openReservationStore),
			clock:        clock,
		},
	}
	t.Cleanup(func() { _ = s.State.reservations.CloseAll() })
	o := ops{s}
	g := app.Group("/v1/compute")
	g.Get("/fleet/reservations", o.listFleetReservations, zip.WithOperationID("listFleetReservations"), zip.WithTags("fleet"))
	g.Post("/fleet/reservations", o.createFleetReservation, zip.WithStatus(http.StatusCreated), zip.WithOperationID("createFleetReservation"), zip.WithTags("fleet"))
	g.Delete("/fleet/reservations/:id", o.deleteFleetReservation, zip.WithOperationID("deleteFleetReservation"), zip.WithTags("fleet"))
	g.Post("/fleet/jobs", o.submitFleetJob, zip.WithOperationID("submitFleetJob"), zip.WithTags("fleet"))
	return app
}

func doAs(t *testing.T, app *zip.App, method, path, org, user, email string, super bool, headers map[string]string, body any) (int, http.Header, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
	}
	if user != "" {
		req.Header.Set("X-User-Id", user)
	}
	if email != "" {
		req.Header.Set("X-User-Email", email)
	}
	if super {
		req.Header.Set("X-User-IsAdmin", "true")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

func TestReservationValueTypes(t *testing.T) {
	ts, err := parseTargetSet([]string{"gpu:EVO", " dgx ", "evo", "DGX"})
	if err != nil {
		t.Fatalf("parseTargetSet valid: %v", err)
	}
	if !slices.Equal(ts.Nodes(), []string{"dgx", "evo"}) {
		t.Fatalf("nodes = %v, want [dgx evo]", ts.Nodes())
	}

	for _, bad := range [][]string{nil, {}, {""}, {"shared"}, {"gpu-jobs"}} {
		if _, err := parseTargetSet(bad); err == nil {
			t.Errorf("parseTargetSet(%v) succeeded, want error", bad)
		}
	}
	tooMany := make([]string, MaxReservationTargets+1)
	for i := range tooMany {
		tooMany[i] = "node-" + string(rune('a'+i))
	}
	if _, err := parseTargetSet(tooMany); err == nil {
		t.Fatal("parseTargetSet(>16) succeeded, want error")
	}

	if d, err := parseLeaseDuration(0); err != nil || d.d != DefaultLeaseDuration {
		t.Fatalf("default duration = (%v, %v), want (%v, nil)", d.d, err, DefaultLeaseDuration)
	}
	for _, bad := range []int{-1, 1, 59, 3601, 7200} {
		if _, err := parseLeaseDuration(bad); err == nil {
			t.Errorf("parseLeaseDuration(%d) succeeded, want error", bad)
		}
	}
	for _, good := range []int{60, 900, 3600} {
		if d, err := parseLeaseDuration(good); err != nil || int(d.d.Seconds()) != good {
			t.Errorf("parseLeaseDuration(%d) = (%v, %v)", good, d.d, err)
		}
	}
}

func TestFlatFleetReservationAlias(t *testing.T) {
	if got := manifest.Normalize("/v1/fleet/reservations"); got != "/v1/compute/fleet/reservations" {
		t.Fatalf("Normalize(/v1/fleet/reservations) = %q", got)
	}
	if got := manifest.Normalize("/v1/fleet/reservations/res-abc"); got != "/v1/compute/fleet/reservations/res-abc" {
		t.Fatalf("Normalize(/v1/fleet/reservations/res-abc) = %q", got)
	}
}

func TestFleetReservationAtomicConcurrency(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	app := mountReservationApp(t, func() time.Time { return now })

	const workers = 12
	var (
		wg        sync.WaitGroup
		created   atomic.Int32
		conflicts atomic.Int32
		errs      atomic.Int32
	)
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			targets := []string{"dgx", "evo"}
			if i%2 == 1 {
				targets = []string{"evo", "dgx"}
			}
			code, hdr, raw := doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
				"hanzo", "u-"+string(rune('a'+i)), "", false, nil,
				map[string]any{"targets": targets, "duration_seconds": 900, "exclusive": true})
			switch code {
			case http.StatusCreated:
				var res FleetReservation
				if err := json.Unmarshal(raw, &res); err != nil || res.Status != LeaseActive || !slices.Equal(res.Targets, []string{"dgx", "evo"}) {
					errs.Add(1)
					return
				}
				created.Add(1)
			case http.StatusConflict:
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil || m["code"] != "target_reserved" || m["earliest_available_at"] == "" || hdr.Get("Retry-After") == "" {
					errs.Add(1)
					return
				}
				conflicts.Add(1)
			default:
				errs.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if errs.Load() != 0 {
		t.Fatalf("unexpected errors in concurrent acquire: %d", errs.Load())
	}
	if created.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("created=%d conflicts=%d, want 1 and %d", created.Load(), conflicts.Load(), workers-1)
	}
}

func TestFleetReservationLifecycleAuthAndIdempotency(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	app := mountReservationApp(t, func() time.Time { return now })

	// Unauthenticated requests fail closed with 401.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/compute/fleet/reservations", nil},
		{http.MethodPost, "/v1/compute/fleet/reservations", map[string]any{"targets": []string{"dgx"}}},
		{http.MethodDelete, "/v1/compute/fleet/reservations/res-1", nil},
	} {
		if code, _, _ := doAs(t, app, tc.method, tc.path, "", "", "", false, nil, tc.body); code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth = %d, want 401", tc.method, tc.path, code)
		}
	}

	// Acquire with idempotency key.
	code, _, raw := doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"acme", "u-alice", "alice@acme.io", false, nil,
		map[string]any{
			"targets":          []string{"evo", "dgx"},
			"duration_seconds": 600,
			"reason":           "bench-window",
			"idempotency_key":  "idem-1",
		})
	if code != http.StatusCreated {
		t.Fatalf("create = %d (%s), want 201", code, string(raw))
	}
	var first FleetReservation
	if err := json.Unmarshal(raw, &first); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if first.Org != "acme" || first.Holder != "alice@acme.io" || !slices.Equal(first.Targets, []string{"dgx", "evo"}) || first.Status != LeaseActive {
		t.Fatalf("unexpected created lease: %+v", first)
	}

	// Same caller + same idempotency key + same targets returns the same lease.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"acme", "u-alice", "alice@acme.io", false,
		map[string]string{"Idempotency-Key": "idem-1"},
		map[string]any{"targets": []string{"dgx", "evo"}, "duration_seconds": 600})
	if code != http.StatusCreated {
		t.Fatalf("idempotent retry = %d (%s), want 201", code, string(raw))
	}
	var retry FleetReservation
	_ = json.Unmarshal(raw, &retry)
	if retry.ID != first.ID {
		t.Fatalf("idempotent retry minted %q, want %q", retry.ID, first.ID)
	}

	// Contending caller on overlapping subset gets 409 Conflict with next free slot.
	code, hdr, raw := doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"acme", "u-bob", "bob@acme.io", false, nil,
		map[string]any{"targets": []string{"evo"}, "duration_seconds": 300})
	if code != http.StatusConflict {
		t.Fatalf("contending create = %d (%s), want 409", code, string(raw))
	}
	var conflict map[string]any
	_ = json.Unmarshal(raw, &conflict)
	if conflict["code"] != "target_reserved" || conflict["earliest_available_at"] != first.ExpiresAt || hdr.Get("Retry-After") != "600" {
		t.Fatalf("unexpected conflict payload: %+v (Retry-After=%q)", conflict, hdr.Get("Retry-After"))
	}

	// List shows active reservation and availability.
	code, _, raw = doAs(t, app, http.MethodGet, "/v1/compute/fleet/reservations", "acme", "u-bob", "", false, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list = %d (%s), want 200", code, string(raw))
	}
	var listed reservationList
	_ = json.Unmarshal(raw, &listed)
	if listed.Total != 1 || len(listed.Availability) != 2 || listed.Availability[0].AvailableNow || listed.Availability[0].BlockingReservationID != first.ID {
		t.Fatalf("unexpected list: %+v", listed)
	}

	// Target filter on free machine reports available_now=true.
	code, _, raw = doAs(t, app, http.MethodGet, "/v1/compute/fleet/reservations?target=spark", "acme", "u-bob", "", false, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list?target=spark = %d", code)
	}
	var freeList reservationList
	_ = json.Unmarshal(raw, &freeList)
	if freeList.Total != 0 || len(freeList.Availability) != 1 || !freeList.Availability[0].AvailableNow {
		t.Fatalf("unexpected free target availability: %+v", freeList)
	}

	// Cross-tenant isolation: globex sees 0 and gets 404 on DELETE.
	code, _, raw = doAs(t, app, http.MethodGet, "/v1/compute/fleet/reservations", "globex", "u-ext", "", false, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("globex list = %d", code)
	}
	var otherList reservationList
	_ = json.Unmarshal(raw, &otherList)
	if otherList.Total != 0 {
		t.Fatalf("globex saw %d reservations, want 0", otherList.Total)
	}
	if code, _, _ := doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+first.ID, "globex", "u-ext", "", false, nil, nil); code != http.StatusNotFound {
		t.Fatalf("globex delete = %d, want 404", code)
	}

	// Another user in the same org cannot release Alice's reservation.
	if code, _, _ := doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+first.ID, "acme", "u-bob", "bob@acme.io", false, nil, nil); code != http.StatusForbidden {
		t.Fatalf("non-holder delete = %d, want 403", code)
	}

	// Holder releases early -> 200 OK, status=released, released_at set.
	code, _, raw = doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+first.ID, "acme", "u-alice", "alice@acme.io", false, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("holder delete = %d (%s), want 200", code, string(raw))
	}
	var released FleetReservation
	_ = json.Unmarshal(raw, &released)
	if released.Status != LeaseReleased || released.ReleasedAt == "" {
		t.Fatalf("unexpected released response: %+v", released)
	}

	// Bob can now acquire immediately, and a SuperAdmin can release Bob's reservation.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"acme", "u-bob", "bob@acme.io", false, nil,
		map[string]any{"targets": []string{"evo"}, "duration_seconds": 120})
	if code != http.StatusCreated {
		t.Fatalf("bob acquire after release = %d (%s), want 201", code, string(raw))
	}
	var bobs FleetReservation
	_ = json.Unmarshal(raw, &bobs)

	code, _, raw = doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+bobs.ID, "acme", "u-super", "admin@hanzo.ai", true, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("superadmin delete = %d (%s), want 200", code, string(raw))
	}
}

func TestFleetReservationAutoEvictionOnExpiry(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	app := mountReservationApp(t, func() time.Time { return now })

	code, _, raw := doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"acme", "u-alice", "alice@acme.io", false, nil,
		map[string]any{"targets": []string{"dgx"}, "duration_seconds": 60})
	if code != http.StatusCreated {
		t.Fatalf("create = %d (%s)", code, string(raw))
	}
	var first FleetReservation
	_ = json.Unmarshal(raw, &first)

	// Advance clock past TTL; crashed holder must never wedge dgx.
	now = now.Add(61 * time.Second)
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"acme", "u-bob", "bob@acme.io", false, nil,
		map[string]any{"targets": []string{"dgx"}, "duration_seconds": 120})
	if code != http.StatusCreated {
		t.Fatalf("acquire after expiry = %d (%s), want 201", code, string(raw))
	}

	code, _, raw = doAs(t, app, http.MethodGet, "/v1/compute/fleet/reservations?include_expired=true", "acme", "u-bob", "", false, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list include_expired = %d", code)
	}
	var list reservationList
	_ = json.Unmarshal(raw, &list)
	if list.Total != 2 {
		t.Fatalf("include_expired total = %d, want 2", list.Total)
	}
	foundExpired := false
	for _, r := range list.Reservations {
		if r.ID == first.ID && r.Status == LeaseExpired {
			foundExpired = true
		}
	}
	if !foundExpired {
		t.Fatalf("expected %s to show status=expired, got %+v", first.ID, list.Reservations)
	}
}

func TestFleetJobAdmissionGate(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "reswfpeer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("ZIP_RUNTIME_DIR", sockDir)
	plane.Unbind()
	t.Cleanup(plane.Unbind)

	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	app := mountReservationApp(t, func() time.Time { return now })
	machines(t, map[string]string{dgxID: "dgx", evoID: "evo", sparkID: "spark"})

	var enqueued atomic.Int32
	peer := zip.New(zip.Config{Logger: luxlog.New("test")})
	peer.Post("/workflow/enqueue", func(ctx context.Context, in *client.EnqueueIn) (*client.Activity, error) {
		enqueued.Add(1)
		raw, _ := json.Marshal(tasks.StandaloneActivity{
			Execution: tasks.ExecutionRef{WorkflowId: in.ID, RunId: in.ID},
			Type:      tasks.TypeRef{Name: in.Type},
			TaskQueue: in.Queue,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		})
		return &client.Activity{Row: raw}, nil
	}, zip.WithOperationID(client.WorkflowEnqueue))
	sock := zip.SocketPath("workflow")
	go func() { _ = peer.Listen(sock) }()
	t.Cleanup(func() { _ = peer.Shutdown() })
	for range 300 {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Alice acquires exclusive lease on dgx + evo.
	code, _, raw := doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"acme", "u-alice", "alice@acme.io", false, nil,
		map[string]any{"targets": []string{"dgx", "evo"}, "duration_seconds": 300})
	if code != http.StatusCreated {
		t.Fatalf("create lease = %d (%s)", code, string(raw))
	}
	var lease FleetReservation
	_ = json.Unmarshal(raw, &lease)

	// 1. Bob's unheld job targeting dgx is refused 409 and never enqueued.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/jobs",
		"acme", "u-bob", "", false, nil,
		map[string]any{"gpu": dgxID, "type": "research.bench", "input": map[string]any{"cmd": "echo 1"}})
	if code != http.StatusConflict {
		t.Fatalf("unheld job on reserved dgx = %d (%s), want 409", code, string(raw))
	}
	if enqueued.Load() != 0 {
		t.Fatalf("blocked job must not reach enqueue (got %d)", enqueued.Load())
	}

	// 2. Shared-lane when_idle_only job (via input JSON) is also deferred 409.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/jobs",
		"acme", "u-bob", "", false, nil,
		map[string]any{"type": "research.bench", "input": map[string]any{"when_idle_only": true}})
	if code != http.StatusConflict {
		t.Fatalf("when_idle_only shared job during active lease = %d (%s), want 409", code, string(raw))
	}

	// 3. Bob passing Alice's reservation_id is still refused 409 (wrong holder).
	code, _, _ = doAs(t, app, http.MethodPost, "/v1/compute/fleet/jobs",
		"acme", "u-bob", "", false, nil,
		map[string]any{"gpu": dgxID, "reservation_id": lease.ID})
	if code != http.StatusConflict {
		t.Fatalf("bob using alice's reservation_id = %d, want 409", code)
	}

	// 4. Job targeting unreserved machine spark is admitted immediately.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/jobs",
		"acme", "u-bob", "", false, nil,
		map[string]any{"gpu": sparkID})
	if code != http.StatusOK {
		t.Fatalf("job on unreserved spark = %d (%s), want 200", code, string(raw))
	}

	// 5. Alice's job passing her matching reservation_id is admitted immediately.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/jobs",
		"acme", "u-alice", "alice@acme.io", false, nil,
		map[string]any{"gpu": dgxID, "reservation_id": lease.ID})
	if code != http.StatusOK {
		t.Fatalf("alice job with matching reservation_id = %d (%s), want 200", code, string(raw))
	}
	if enqueued.Load() != 2 {
		t.Fatalf("enqueued = %d, want 2", enqueued.Load())
	}

	// 6. After Alice releases, Bob's job on dgx is admitted.
	code, _, _ = doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+lease.ID,
		"acme", "u-alice", "alice@acme.io", false, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("release = %d, want 200", code)
	}
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/jobs",
		"acme", "u-bob", "", false, nil,
		map[string]any{"gpu": dgxID})
	if code != http.StatusOK {
		t.Fatalf("bob job after release = %d (%s), want 200", code, string(raw))
	}
}
