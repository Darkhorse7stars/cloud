package sandbox

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/account"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/internal/twopod"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/locus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func httpAppFor(t *testing.T, s *Service) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.NewNoOpLogger(), DisableStartupMessage: true})
	app.Use(cloud.Bridge())
	Routes(app, s)
	return app
}

func seedRunningPod(t *testing.T, rt *runtime, m Sandbox) {
	t.Helper()
	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      m.Pod,
			"namespace": rt.ns,
			"uid":       "uid-" + m.Pod,
			"labels": map[string]any{
				labSandbox: m.ID,
				labOrg:     orgKey(m.Org),
			},
		},
		"status": map[string]any{"phase": "Running"},
	}}
	if _, err := rt.pods().Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create fake pod %s: %v", m.Pod, err)
	}
}

// DELETE /v1/sandbox/{id} hitting a non-owner replica on a file-backed durable
// fleet must refuse with 409 Conflict — NEVER silently answer 204 No Content —
// leaving the pod, DB row, and billing watermark untouched so the real owner
// can retire it cleanly.
func TestEndRefusesNonOwnerReplicaNeverReturns204(t *testing.T) {
	ctx := context.Background()
	f := twopod.New(t, "pod-a", "pod-b")
	const org = "acme"

	sharedRT := fakeRuntime()
	owner := replica(t, f.Owner(org))
	other := replica(t, f.Other(org))
	owner.State.rt = sharedRT
	other.State.rt = sharedRT
	books := &ledger{}
	owner.State.debit = books.emit
	other.State.debit = books.emit

	ownerApp := httpAppFor(t, owner)
	otherApp := httpAppFor(t, other)

	stOwner, err := storeFor(owner, org)
	if err != nil {
		t.Fatalf("owner storeFor: %v", err)
	}

	now := time.Now().Unix()
	cases := []struct {
		name      string
		id        string
		meteredAt int64
	}{
		// Span owed: RuntimeSweep claims the tail before calling settle.
		{name: "with_owed_span", id: "m_nonowner_span", meteredAt: now - 3600},
		// Fresh lease: RuntimeSweep claims nothing, hitting the !shipped path.
		{name: "fresh_no_span", id: "m_nonowner_fresh", meteredAt: now + 60},
	}

	for _, tc := range cases {
		m := Sandbox{
			ID: tc.id, Org: org, Kind: KindSandbox, Actor: "alice", Class: "exec",
			Status: statusRunning, Pod: podName(tc.id), Payer: org,
			MeteredAt: tc.meteredAt, CreatedAt: tc.meteredAt, LastUsedAt: now,
			ExpiresAt: now + 3600,
		}
		if err := stOwner.Put(ctx, m); err != nil {
			t.Fatalf("put %s: %v", tc.id, err)
		}
		seedRunningPod(t, sharedRT, m)
	}
	ship(t, owner, org)

	// Hydrate the non-owner replica so it holds a local read-only copy of the rows.
	stOther, err := storeFor(other, org)
	if err != nil {
		t.Fatalf("other storeFor: %v", err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Non-owner POST /v1/sandbox/{id}/pause must also refuse with 409
			// without mutating the watermark or stopping the pod.
			pcode, pbody := asIn(t, otherApp, org, alice, http.MethodPost, "/v1/sandbox/"+tc.id+"/pause", "")
			if pcode != http.StatusConflict {
				t.Fatalf("non-owner POST /v1/sandbox/%s/pause = %d %s, want 409 Conflict", tc.id, pcode, pbody)
			}
			gotAfterPark, err := stOther.Get(ctx, org, tc.id)
			if err != nil {
				t.Fatalf("non-owner row %s after refused park: %v", tc.id, err)
			}
			if gotAfterPark.MeteredAt != tc.meteredAt {
				t.Fatalf("non-owner pause mutated watermark from %d to %d", tc.meteredAt, gotAfterPark.MeteredAt)
			}

			code, body := asIn(t, otherApp, org, alice, http.MethodDelete, "/v1/sandbox/"+tc.id, "")
			if code != http.StatusConflict {
				t.Fatalf("non-owner DELETE /v1/sandbox/%s = %d %s, want 409 Conflict (must never lie with 204)", tc.id, code, body)
			}
			if !strings.Contains(string(body), "no longer this replica's to end") {
				t.Fatalf("non-owner DELETE body = %q, want ownership refusal", body)
			}
			// Pod, owner row, and non-owner watermark must all be untouched.
			if _, err := sharedRT.pods().Get(ctx, podName(tc.id), metav1.GetOptions{}); err != nil {
				t.Fatalf("non-owner DELETE removed pod %s: %v", podName(tc.id), err)
			}
			if _, err := stOwner.Get(ctx, org, tc.id); err != nil {
				t.Fatalf("owner row %s vanished: %v", tc.id, err)
			}
			gotOther, err := stOther.Get(ctx, org, tc.id)
			if err != nil {
				t.Fatalf("non-owner row %s vanished: %v", tc.id, err)
			}
			if gotOther.MeteredAt != tc.meteredAt {
				t.Fatalf("non-owner DELETE mutated watermark from %d to %d", tc.meteredAt, gotOther.MeteredAt)
			}
			if n := books.len(); n != 0 {
				t.Fatalf("non-owner DELETE emitted %d debits", n)
			}

			// Now the real owner ends it: must succeed with 204, delete the pod,
			// and return 404 on subsequent GET.
			code, body = asIn(t, ownerApp, org, alice, http.MethodDelete, "/v1/sandbox/"+tc.id, "")
			if code != http.StatusNoContent {
				t.Fatalf("owner DELETE /v1/sandbox/%s = %d %s, want 204", tc.id, code, body)
			}
			if _, err := sharedRT.pods().Get(ctx, podName(tc.id), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatalf("owner DELETE left pod %s behind (err=%v)", podName(tc.id), err)
			}
			code, body = asIn(t, ownerApp, org, alice, http.MethodGet, "/v1/sandbox/"+tc.id, "")
			if code != http.StatusNotFound {
				t.Fatalf("GET after owner DELETE = %d %s, want 404", code, body)
			}
			books.reset()
		})
	}
}

// When durable sync fails during a caller-initiated DELETE, End must return an
// error instead of silently acknowledging 204 No Content.
func TestEndFailsWhenDurabilityUnacked(t *testing.T) {
	ctx := context.Background()
	f := twopod.New(t, "pod-a", "pod-b")
	const org = "acme"

	owner := replica(t, f.Owner(org))
	owner.State.rt = fakeRuntime()
	books := &ledger{}
	owner.State.debit = books.emit
	app := httpAppFor(t, owner)

	now := time.Now().Unix()
	m := Sandbox{
		ID: "m_unacked", Org: org, Kind: KindSandbox, Actor: "alice", Class: "exec",
		Status: statusRunning, Pod: podName("m_unacked"), Payer: org,
		MeteredAt: now - 3600, CreatedAt: now - 3600, LastUsedAt: now, ExpiresAt: now + 3600,
	}
	st, err := storeFor(owner, org)
	if err != nil {
		t.Fatalf("storeFor: %v", err)
	}
	if err := st.Put(ctx, m); err != nil {
		t.Fatalf("put: %v", err)
	}
	seedRunningPod(t, owner.State.rt, m)
	ship(t, owner, org)

	f.Store.Down()
	defer f.Store.Up()

	code, body := asIn(t, app, org, alice, http.MethodDelete, "/v1/sandbox/"+m.ID, "")
	if code == http.StatusNoContent || code == http.StatusOK {
		t.Fatalf("DELETE with unacked durability answered %d %s, want non-2xx error", code, body)
	}
	if books.len() != 0 {
		t.Fatalf("unacked DELETE emitted %d debits", books.len())
	}
}

// When a running sandbox's pod is evicted (status.phase=Failed, reason=Evicted),
// the reaper reconciles the stale "status":"running" row instead of leaving it
// billed and reported as running until idle/TTL expiry.
func TestSweepReconcilesEvictedPod(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s, _ := lostService(t)
		ctx := context.Background()

		// 1. Scratch sandbox evicted -> ended with pod-lost tombstone naming Evicted.
		scratch, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "exec"})
		if err != nil {
			t.Fatalf("lease scratch: %v", err)
		}
		evict(t, s, scratch)

		// 2. Disk-backed sandbox evicted -> parked with disk intact so caller can resume.
		withDisk, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Disk: true})
		if err != nil {
			t.Fatalf("lease disk: %v", err)
		}
		evict(t, s, withDisk)

		// 3. Healthy running sandbox + unrelated Failed pod -> untouched.
		healthy, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "exec"})
		if err != nil {
			t.Fatalf("lease healthy: %v", err)
		}
		oldPod := Sandbox{ID: healthy.ID, Org: "acme", Pod: podName("m_old_evicted")}
		seedRunningPod(t, s.State.rt, oldPod)
		evict(t, s, oldPod)

		sweep(ctx, s)

		// Scratch sandbox is no longer stale "running": pod deleted, GET returns 404 with reason.
		if _, err := s.State.rt.pods().Get(ctx, scratch.Pod, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("evicted scratch pod %s was not deleted (err=%v)", scratch.Pod, err)
		}
		_, err = Get(s, ctx, "acme", scratch.ID)
		if httpStatus(err) != http.StatusNotFound {
			t.Fatalf("GET evicted scratch sandbox after sweep = %d %v, want 404", httpStatus(err), err)
		}
		for _, want := range []string{"pod-lost", "Evicted"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("GET tombstone %q does not mention %q", err, want)
			}
		}

		// Disk-backed sandbox is parked (compute billing stopped), pod deleted, disk kept, resumable.
		if _, err := s.State.rt.pods().Get(ctx, withDisk.Pod, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("evicted disk pod %s was not deleted (err=%v)", withDisk.Pod, err)
		}
		gotDisk, err := Get(s, ctx, "acme", withDisk.ID)
		if err != nil || gotDisk.Status != statusParked {
			t.Fatalf("evicted disk sandbox after sweep = %+v (%v), want status=parked", gotDisk, err)
		}
		if _, err := s.State.rt.dyn.Resource(k8s.Volumes).Namespace(s.State.rt.ns).Get(ctx, withDisk.Volume, metav1.GetOptions{}); err != nil {
			t.Fatalf("evicted disk sandbox lost its volume: %v", err)
		}
		resumed, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{ID: withDisk.ID})
		if err != nil || resumed.ID != withDisk.ID || resumed.Status != statusRunning {
			t.Fatalf("resuming parked evicted sandbox = %+v (%v)", resumed, err)
		}

		// Healthy sandbox whose current pod is Running was not affected by the old Failed pod.
		gotHealthy, err := Get(s, ctx, "acme", healthy.ID)
		if err != nil || gotHealthy.Status != statusRunning {
			t.Fatalf("healthy sandbox after sweep = %+v (%v), want running", gotHealthy, err)
		}
	})
}

// On shared hanzo-sql (PostgreSQL), two stateless replicas share the same org
// database while only one holds the per-org background sweep lease (Owned).
// Direct caller-initiated POST /pause and DELETE /{id} hitting the non-owner
// replica MUST succeed durably against PostgreSQL and delete the pod.
func TestEndAndParkSucceedOnNonOwnerReplicaInSharedSQLMode(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		if locus.DSN() == "" {
			t.Skip("hanzo-sql only")
		}
		ctx := context.Background()
		const org = "acme"

		owner, _, booksA := parking(t)
		other, _, booksB := parking(t)
		// Share the same fake K8s cluster across both replicas, as in production.
		other.State.rt = owner.State.rt

		ns := mustNS(t, org)
		if _, err := storeFor(owner, org); err != nil {
			t.Fatalf("owner storeFor: %v", err)
		}
		if _, err := storeFor(other, org); err != nil {
			t.Fatalf("other storeFor: %v", err)
		}
		if !owner.State.stores.Owned(ns) {
			t.Fatal("first replica did not acquire the hanzo-sql sweep lease")
		}
		if other.State.stores.Owned(ns) {
			t.Fatal("second replica unexpectedly owns the hanzo-sql sweep lease")
		}

		ownerApp := httpAppFor(t, owner)
		otherApp := httpAppFor(t, other)

		// Lease on owner, then pause via non-owner replica.
		m := leaseAs(t, ownerApp, alice)
		// Backdate watermark so the tail span is claimed and billed exactly once.
		stOwner, err := storeFor(owner, org)
		if err != nil {
			t.Fatalf("owner storeFor: %v", err)
		}
		hour := time.Now().Unix() - 3600
		if _, err := stOwner.db.ExecContext(ctx, `UPDATE sandbox SET metered_at=$1 WHERE org=$2 AND id=$3`, hour, org, m.ID); err != nil {
			t.Fatalf("backdate metered_at: %v", err)
		}

		code, body := asIn(t, otherApp, org, alice, http.MethodPost, "/v1/sandbox/"+m.ID+"/pause", "")
		if code != http.StatusOK {
			t.Fatalf("non-owner POST /v1/sandbox/%s/pause on hanzo-sql = %d %s, want 200", m.ID, code, body)
		}
		if _, err := owner.State.rt.pods().Get(ctx, m.Pod, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("pod %s still exists after non-owner pause (err=%v)", m.Pod, err)
		}
		if booksA.len()+booksB.len() != 1 {
			t.Fatalf("pause tail emitted %d debits, want 1", booksA.len()+booksB.len())
		}

		// Resume on owner, then DELETE via non-owner replica.
		code, body = asIn(t, ownerApp, org, alice, http.MethodPost, "/v1/sandbox/"+m.ID+"/resume", "")
		if code != http.StatusOK {
			t.Fatalf("owner POST /v1/sandbox/%s/resume = %d %s, want 200", m.ID, code, body)
		}
		resumed := row(t, owner, org, m.ID)

		code, body = asIn(t, otherApp, org, alice, http.MethodDelete, "/v1/sandbox/"+m.ID, "")
		if code != http.StatusNoContent {
			t.Fatalf("non-owner DELETE /v1/sandbox/%s on hanzo-sql = %d %s, want 204", m.ID, code, body)
		}
		if _, err := owner.State.rt.pods().Get(ctx, resumed.Pod, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("pod %s still exists after non-owner DELETE (err=%v)", resumed.Pod, err)
		}
		for name, app := range map[string]*zip.App{"owner": ownerApp, "other": otherApp} {
			code, body = asIn(t, app, org, alice, http.MethodGet, "/v1/sandbox/"+m.ID, "")
			if code != http.StatusNotFound {
				t.Fatalf("%s GET after non-owner DELETE = %d %s, want 404", name, code, body)
			}
		}
	})
}
