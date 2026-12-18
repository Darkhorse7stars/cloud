package sandbox

// What makes a project disk reclaimable.
//
// volume_test.go pins the two halves of the disk's LIFETIME — a lease never costs
// a tenant their disk, and every lease records the facts a reclaim would need.
// This pins what reads those facts. The asymmetry is the whole design and it runs
// one way: a disk wrongly kept costs 20Gi a month, a disk wrongly deleted costs a
// tenant their checkout. So every case below that ends in KEEP is the interesting
// one, and the single DROP case is the only shape allowed through.

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"

	"hanzo.ai/cloud/internal/sqltest"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// svc is a Service holding nothing but the runtime and a silent log — the only
// two things a reclaim touches.
func svc(r *runtime) *cloud.Service[state] {
	return &cloud.Service[state]{
		Log:   luxlog.NewNoOpLogger(),
		State: state{rt: r},
	}
}

// disk is a PVC as ensureVolume writes one: the project label, and the day it was
// last leased.
func disk(name, leased string) *unstructured.Unstructured {
	m := map[string]any{
		"name":            name,
		"namespace":       "hanzo-sandboxes",
		"uid":             "uid-" + name,
		"resourceVersion": "1",
		"labels":          map[string]any{labOrg: "acme", labProject: "site"},
	}
	if leased != "" {
		m["annotations"] = map[string]any{annLeased: leased}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": m,
	}}
}

// pod mounts a claim, which is the fact that outranks every stamp.
func pod(name, claim string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": name, "namespace": "hanzo-sandboxes",
			"labels": map[string]any{labSandbox: "sbx-1"},
		},
		"spec": map[string]any{"volumes": []any{
			map[string]any{"name": "work", "persistentVolumeClaim": map[string]any{"claimName": claim}},
		}},
	}}
}

func day(d time.Duration) string {
	return time.Now().UTC().Add(-d).Format(time.DateOnly)
}

// A COLD, UNMOUNTED, DATED DISK IS THE ONLY THING RECLAIMED — and everything that
// differs from it in exactly one way is kept.
func TestReclaim(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		cold := diskCold + 48*time.Hour

		for _, c := range []struct {
			name string
			disk *unstructured.Unstructured
			pods []k8sruntime.Object
			gone bool
			why  string
		}{
			{
				name: "cold and unmounted", disk: disk("m-acme-site-a1", day(cold)), gone: true,
				why: "unleased for longer than diskCold with nothing holding it — the case this exists for",
			},
			{
				name: "leased today", disk: disk("m-acme-site-a1", day(0)),
				why: "in use; a disk leased today is not a day closer to reclaim",
			},
			{
				name: "just inside the bound", disk: disk("m-acme-site-a1", day(diskCold-48*time.Hour)),
				why: "cold is a boundary, and a disk short of it is kept — no rounding toward deletion",
			},
			{
				name: "cold but MOUNTED", disk: disk("m-acme-site-a1", day(cold)),
				pods: []k8sruntime.Object{pod("m-live", "m-acme-site-a1")},
				why:  "a mounted disk is in use whatever its stamp says; the stamp is a hint, the mount is a fact",
			},
			{
				name: "undated", disk: disk("m-acme-site-a1", ""),
				why: "predates the stamp, so its last use is unrecorded — a disk that cannot be SHOWN dead is kept",
			},
			{
				name: "unparseable date", disk: disk("m-acme-site-a1", "last tuesday"),
				why: "a date we cannot read is not a date in the past",
			},
		} {
			t.Run(c.name, func(t *testing.T) {
				r := fakeRuntime(append([]k8sruntime.Object{c.disk}, c.pods...)...)
				reclaim(context.Background(), svc(r))

				_, alive := disks(t, r)["m-acme-site-a1"]
				if c.gone && alive {
					t.Fatalf("disk survived but should have been reclaimed: %s", c.why)
				}
				if !c.gone && !alive {
					t.Fatalf("DISK DELETED and must not have been: %s", c.why)
				}
			})
		}
	})
}

// AN UNREADABLE POD LIST RECLAIMS NOTHING.
//
// "no pod mounts this disk" and "we could not find out" are the same sentence to a
// caller and opposite facts to a tenant. Treating the second as the first deletes
// every mounted disk in the namespace at once, which is the one mistake here with
// no upper bound on its cost — so it is pinned rather than left to the reading of
// a nil check.
func TestReclaimKeepsEverythingWhenPodsUnreadable(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := fakeRuntime(disk("m-acme-site-a1", day(diskCold+48*time.Hour)))
		r.dyn.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "pods",
			func(k8stesting.Action) (bool, k8sruntime.Object, error) {
				return true, nil, errors.New("apiserver unavailable")
			})

		reclaim(context.Background(), svc(r))

		if _, alive := disks(t, r)["m-acme-site-a1"]; !alive {
			t.Fatal("a cold disk was reclaimed while the pod list was unreadable — " +
				"an unanswerable question was treated as the answer 'nothing mounts it'")
		}
	})
}

// A DISK OUTSIDE THE BOUND IS NOT TOUCHED, even when it is cold and unmounted.
// The namespace half and the label half are each load-bearing (bound.go); this
// pins the label half, which is the one a disk wears.
func TestReclaimIgnoresUnlabelledClaims(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		d := disk("m-acme-site-a1", day(diskCold+48*time.Hour))
		unstructured.RemoveNestedField(d.Object, "metadata", "labels")
		r := fakeRuntime(d)

		reclaim(context.Background(), svc(r))

		if _, alive := disks(t, r)["m-acme-site-a1"]; !alive {
			t.Fatal("reclaimed a claim carrying no sandbox-project label — the sweep " +
				"reached outside its own objects")
		}
	})
}

// beforeDeleteDyn wraps a dynamic.Interface to run beforeDelete right before a
// PVC Delete reaches the underlying client (outside Fake.Invokes' mutex), letting
// tests drive real concurrent ensureVolume calls between reclaim's List and Delete.
type beforeDeleteDyn struct {
	dynamic.Interface
	beforeDelete func(ctx context.Context, name string)
}

func (b *beforeDeleteDyn) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	ri := b.Interface.Resource(gvr)
	if gvr != k8s.Volumes {
		return ri
	}
	return &beforeDeleteNSRes{NamespaceableResourceInterface: ri, beforeDelete: b.beforeDelete}
}

type beforeDeleteNSRes struct {
	dynamic.NamespaceableResourceInterface
	beforeDelete func(ctx context.Context, name string)
}

func (b *beforeDeleteNSRes) Namespace(ns string) dynamic.ResourceInterface {
	return &beforeDeleteRes{ResourceInterface: b.NamespaceableResourceInterface.Namespace(ns), beforeDelete: b.beforeDelete}
}

type beforeDeleteRes struct {
	dynamic.ResourceInterface
	beforeDelete func(ctx context.Context, name string)
}

func (b *beforeDeleteRes) Delete(ctx context.Context, name string, opts metav1.DeleteOptions, subresources ...string) error {
	if b.beforeDelete != nil {
		b.beforeDelete(ctx, name)
	}
	return b.ResourceInterface.Delete(ctx, name, opts, subresources...)
}

// A CLAIM REFRESHED IN PLACE BETWEEN SNAPSHOT AND DELETE MUST SURVIVE.
//
// ensureVolume updates annLeased via a merge patch, which keeps the same UID while
// advancing resourceVersion. A UID-only delete precondition lets a stale reclaim
// snapshot delete the freshly leased claim right out from under the new sandbox.
// Pinning both UID and ResourceVersion forces the apiserver to reject the stale
// delete with 409 Conflict.
func TestReclaimRefreshedBetweenSnapshotAndDeleteIsRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		const claimName = "m-acme-site-a1"
		d := disk(claimName, day(diskCold+48*time.Hour))
		d.SetResourceVersion("10")
		r := fakeRuntime(d)
		fake := r.dyn.(*dynamicfake.FakeDynamicClient)

		// Mirror real k8s apiserver behavior: a patch advances resourceVersion in place
		// while preserving the object's UID.
		fake.PrependReactor("patch", "persistentvolumeclaims",
			func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
				pa := action.(k8stesting.PatchAction)
				obj, err := fake.Tracker().Get(pa.GetResource(), pa.GetNamespace(), pa.GetName())
				if err != nil {
					return true, nil, err
				}
				u := obj.(*unstructured.Unstructured).DeepCopy()
				rv, _ := strconv.Atoi(u.GetResourceVersion())
				u.SetResourceVersion(strconv.Itoa(rv + 1))
				anns := u.GetAnnotations()
				if anns == nil {
					anns = map[string]string{}
				}
				anns[annLeased] = day(0)
				u.SetAnnotations(anns)
				if err := fake.Tracker().Update(pa.GetResource(), u, pa.GetNamespace()); err != nil {
					return true, nil, err
				}
				return true, u, nil
			})

		var (
			refreshed        bool
			deleteOpts       metav1.DeleteOptions
			rejectedConflict bool
		)
		// Enforce Kubernetes DeleteOptions.Preconditions on the apiserver side.
		fake.PrependReactor("delete", "persistentvolumeclaims",
			func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
				da := action.(k8stesting.DeleteAction)
				deleteOpts = da.GetDeleteOptions()
				obj, err := fake.Tracker().Get(da.GetResource(), da.GetNamespace(), da.GetName())
				if err != nil {
					return true, nil, err
				}
				live := obj.(*unstructured.Unstructured)
				p := deleteOpts.Preconditions
				if p != nil && p.UID != nil && *p.UID != live.GetUID() {
					rejectedConflict = true
					return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "persistentvolumeclaims"}, claimName, errors.New("uid mismatch"))
				}
				if p != nil && p.ResourceVersion != nil && *p.ResourceVersion != live.GetResourceVersion() {
					rejectedConflict = true
					return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "persistentvolumeclaims"}, claimName, errors.New("resourceVersion mismatch"))
				}
				// No matching precondition rejected it — fall through and delete (the bug).
				return false, nil, nil
			})

		// Simulate a new lease calling ensureVolume in the exact window between
		// reclaim's List snapshot and its Delete call.
		r.dyn = &beforeDeleteDyn{
			Interface: fake,
			beforeDelete: func(ctx context.Context, name string) {
				if name != claimName || refreshed {
					return
				}
				refreshed = true
				if err := r.ensureVolume(ctx, Sandbox{Org: "acme", Project: "site", Volume: claimName}); err != nil {
					t.Fatalf("concurrent ensureVolume: %v", err)
				}
			},
		}

		reclaim(ctx, svc(r))

		if deleteOpts.Preconditions == nil || deleteOpts.Preconditions.UID == nil || deleteOpts.Preconditions.ResourceVersion == nil {
			t.Fatalf("reclaim delete must carry both UID and ResourceVersion preconditions, got %+v", deleteOpts.Preconditions)
		}
		if got := *deleteOpts.Preconditions.UID; got != types.UID("uid-"+claimName) {
			t.Errorf("delete precondition UID = %q, want uid-%s", got, claimName)
		}
		if got := *deleteOpts.Preconditions.ResourceVersion; got != "10" {
			t.Errorf("delete precondition ResourceVersion = %q, want 10", got)
		}
		if !rejectedConflict {
			t.Fatal("stale delete was not rejected by UID+ResourceVersion precondition")
		}
		got := disks(t, r)[claimName]
		if got == nil {
			t.Fatal("DISK DELETED after an in-place lease refresh between snapshot and delete")
		}
		if got.GetResourceVersion() != "11" {
			t.Errorf("surviving claim resourceVersion = %q, want 11", got.GetResourceVersion())
		}
		if got.GetAnnotations()[annLeased] != day(0) {
			t.Errorf("surviving claim annLeased = %q, want %q", got.GetAnnotations()[annLeased], day(0))
		}
	})
}

// A CLAIM MISSING UID OR RESOURCEVERSION IS SKIPPED RATHER THAN DELETED WITHOUT
// A PRECONDITION.
func TestReclaimSkipsDiskWithoutPreconditionIdentity(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		for _, tc := range []struct {
			name   string
			mutate func(*unstructured.Unstructured)
		}{
			{"missing resourceVersion", func(u *unstructured.Unstructured) { u.SetResourceVersion("") }},
			{"missing uid", func(u *unstructured.Unstructured) { u.SetUID("") }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				d := disk("m-acme-site-a1", day(diskCold+48*time.Hour))
				tc.mutate(d)
				r := fakeRuntime(d)
				reclaim(context.Background(), svc(r))
				if _, alive := disks(t, r)["m-acme-site-a1"]; !alive {
					t.Fatalf("reclaimed disk despite %s", tc.name)
				}
			})
		}
	})
}
