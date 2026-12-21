package workflow

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	tasks "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

func actorCtx(a actor) context.Context {
	return zip.WithCaller(context.Background(), zip.Caller{
		Org: a.org, User: a.user, Owner: a.org, OrgAdmin: a.admin,
	})
}

// TestCanonicalGPUNamespaceAndLegacyCompat verifies that:
//   - "gpu" is the canonical namespace & shared queue for org workloads
//   - authenticated org members can submit, claim (on fleet), and cancel on "gpu"
//   - unauthenticated/app/foreign/cross-org callers fail closed (403)
//   - deprecated "gpu-jobs" remains accepted during rolling upgrades with identical guards
//   - reservationGate covers both /v1/workflow/namespaces/gpu/activities* and legacy gpu-jobs
func TestCanonicalGPUNamespaceAndLegacyCompat(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	if err := srv.View(tasks.Org("acme")).RegisterNamespace(tasks.Namespace{NamespaceInfo: tasks.NamespaceInfo{Name: laneNS}}); err != nil {
		t.Fatal(err)
	}

	const canonicalLane = "/v1/workflow/namespaces/gpu/activities"

	// 1. classify accepts both canonical "gpu" (+ .high/.low) and legacy "gpu-jobs" (+ .high/.low),
	//    and refuses malformed/padded spellings.
	for q, want := range map[string]struct {
		q  queue
		ok bool
	}{
		"gpu":          {queue{shape: shapeLane}, true},
		"gpu.high":     {queue{shape: shapeLane}, true},
		"gpu.low":      {queue{shape: shapeLane}, true},
		"gpu-jobs":     {queue{shape: shapeLane}, true},
		"gpu-jobs.low": {queue{shape: shapeLane}, true},
		" gpu":         {queue{}, false},
		"gpu ":         {queue{}, false},
		"GPU":          {queue{}, false},
	} {
		got, ok := classify(q)
		if ok != want.ok || got != want.q {
			t.Errorf("classify(%q) = (%+v, %v), want (%+v, %v)", q, got, ok, want.q, want.ok)
		}
	}

	// 2. polled protects both "gpu" and legacy "gpu-jobs" (plus "fleet").
	for _, ns := range []string{"gpu", "GPU", "gpu-jobs", "fleet"} {
		if !polled(ns) {
			t.Errorf("polled(%q) = false, want true", ns)
		}
	}
	if polled("default") {
		t.Error("polled(default) = true, want false")
	}

	// 3. reservable covers both /v1/workflow/namespaces/gpu/activities* and legacy gpu-jobs.
	for _, tc := range []struct {
		path               string
		wantClaim, wantEnq bool
	}{
		{gpuActivitiesPath, false, true},
		{gpuClaimPath, true, false},
		{gpuJobsActivitiesPath, false, true},
		{gpuJobsClaimPath, true, false},
	} {
		req, _ := http.NewRequest(http.MethodPost, tc.path, nil)
		c, e := reservable(req)
		if c != tc.wantClaim || e != tc.wantEnq {
			t.Errorf("reservable(%q) = (%v, %v), want (%v, %v)", tc.path, c, e, tc.wantClaim, tc.wantEnq)
		}
	}

	// 4. Org member (bob) submits onto canonical "gpu" namespace + "gpu" queue,
	//    gets IAM-vouched HMAC seal, cannot be claimed by alice's private box,
	//    and IS claimed + vouched by org fleet worker (grid).
	if code, body := call(t, h, bob, http.MethodPost, canonicalLane, start("canon-1", "gpu", "research.bench", map[string]any{"command": "nvidia-smi"})); code != http.StatusOK {
		t.Fatalf("bob submit on canonical gpu namespace: %d %s", code, body)
	}
	// Unauthenticated / app / foreign SuperAdmin refused 403 on canonical "gpu" queue.
	if code, _ := call(t, h, grid, http.MethodPost, canonicalLane, start("app-1", "gpu", "hanzod.run", map[string]any{})); code != http.StatusForbidden {
		t.Fatalf("app submit on canonical gpu queue = %d, want 403", code)
	}
	if code, _ := call(t, h, root, http.MethodPost, canonicalLane, start("root-1", "gpu", "hanzod.run", map[string]any{})); code != http.StatusForbidden {
		t.Fatalf("foreign super submit on canonical gpu queue = %d, want 403", code)
	}
	// Private box (alice) does not claim bob's job; org fleet worker (grid) does.
	if code, _ := call(t, h, alice, http.MethodPost, canonicalLane+"/claim", map[string]any{"taskQueue": "gpu", "identity": claimant(t, alice), "leaseSeconds": 60}); code != http.StatusNoContent {
		t.Fatalf("alice private claim of bob's canonical gpu job = %d, want 204", code)
	}
	if a, ok, _ := srv.View(tasks.Org("acme")).DescribeActivity(laneNS, "canon-1", "canon-1"); ok && a != nil && a.NotBefore != "" {
		if nb, err := time.Parse(time.RFC3339Nano, a.NotBefore); err == nil {
			time.Sleep(time.Until(nb) + 20*time.Millisecond)
		}
	}
	code, body := call(t, h, grid, http.MethodPost, canonicalLane+"/claim", map[string]any{"taskQueue": "gpu", "identity": claimant(t, grid), "leaseSeconds": 60})
	if code != http.StatusOK {
		t.Fatalf("grid fleet claim on canonical gpu = %d %s", code, body)
	}
	var claimed map[string]any
	_ = json.Unmarshal([]byte(body), &claimed)
	vouchedMap, _ := claimed[vouched].(map[string]any)
	if vouchedMap[submitterKey] != bob.user || vouchedMap[orgKey] != "acme" {
		t.Fatalf("canonical gpu claim missing IAM-vouched seal: %v", claimed[vouched])
	}

	// 5. Plane ops accept BOTH canonical "gpu" and legacy "gpu-jobs", and enforce org isolation.
	prevEngine := engine
	engine = func() *tasks.Embedded { return srv }
	t.Cleanup(func() { engine = prevEngine })

	bobCtx := actorCtx(bob)
	for _, ns := range []string{laneNS, legacyLaneNS} {
		id := "plane-" + ns
		if _, err := planeEnqueue(bobCtx, &client.EnqueueIn{
			Namespace: ns, ID: id, Type: "engine.serve", Queue: ns,
			Input: []byte(`{"model":"zen-4"}`), Attempts: 1,
			Heartbeat: "2m", Start: "1h", Close: "1h",
		}); err != nil {
			t.Fatalf("planeEnqueue(%s): %v", ns, err)
		}
		if _, err := planeActivity(bobCtx, &client.ActivityIn{Namespace: ns, ID: id}); err != nil {
			t.Fatalf("planeActivity(%s): %v", ns, err)
		}
		// Cross-org admin (eve) gets 404.
		if _, err := planeActivity(actorCtx(eve), &client.ActivityIn{Namespace: ns, ID: id}); httpStatus(err) != http.StatusNotFound {
			t.Fatalf("cross-org planeActivity(%s) = %v, want 404", ns, err)
		}
		if _, err := planeCancel(bobCtx, &client.CancelIn{Namespace: ns, ID: id, Reason: "test"}); err != nil {
			t.Fatalf("planeCancel(%s): %v", ns, err)
		}
	}
	// Context with no org still fails closed.
	if _, err := planeEnqueue(context.Background(), &client.EnqueueIn{Namespace: laneNS, ID: "x", Type: "echo", Queue: laneNS}); err == nil {
		t.Fatal("planeEnqueue with no org must fail closed")
	}
}
