package platform

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A GitHub runner is named for the job whose delivery made it, but GitHub hands
// an ephemeral runner whichever queued job its labels cover, so the job a runner
// is named for says nothing of what it runs. A queue pass deletes a runner Job
// only once it has finished (reconcileGitHub, reclaimSpentRunner) or when its
// pod never started (reapStranded). A runner whose pod is running is left to
// finish its job and exit, whatever the job it is named for did, even when the
// reconcile names it.
func TestARunnerIsReapedOnlyWhenItEndedOrNeverStarted(t *testing.T) {
	s := jobService(t)
	ctx := context.Background()
	jobs := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo")
	start := func(id int64) string {
		name, err := launch(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "github", Repo: "hanzo-inc/universe", ID: id, Labels: []string{"linux-amd64"}, Token: "jit"})
		if err != nil {
			t.Fatalf("launch %d: %v", id, err)
		}
		return name
	}
	edit := func(name string, change func(*unstructured.Unstructured)) *unstructured.Unstructured {
		j, err := jobs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		change(j)
		if j, err = jobs.Update(ctx, j, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		return j
	}
	made := func(ago time.Duration) func(*unstructured.Unstructured) {
		return func(j *unstructured.Unstructured) { j.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-ago))) }
	}
	// busy: made 16 minutes ago for a job since cancelled; its pod started 31s
	// ago and is running another job.
	busy, spent, unborn := start(154095076246), start(2), start(3)
	j := edit(busy, made(16*time.Minute))
	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": busy + "-5zktv", "namespace": "hanzo", "labels": map[string]any{
			"hanzo.ai/runner": "github", "batch.kubernetes.io/controller-uid": string(j.GetUID())}},
		"spec": map[string]any{"nodeName": readRunner(j).node, "containers": []any{map[string]any{"name": "runner"}}},
		"status": map[string]any{"phase": "Running", "startTime": time.Now().Add(-31 * time.Second).UTC().Format(time.RFC3339),
			"containerStatuses": []any{map[string]any{"name": "runner", "state": map[string]any{"running": map[string]any{}}}}},
	}}
	if _, err := s.State.k8s.dyn.Resource(k8s.Pods).Namespace("hanzo").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	edit(spent, func(j *unstructured.Unstructured) {
		if err := unstructured.SetNestedField(j.Object, int64(1), "status", "succeeded"); err != nil {
			t.Fatal(err)
		}
	})
	edit(unborn, made(strandGrace+time.Minute))

	// The reconcile names the busy runner and the spent one, as a reconcile
	// judging a runner by the job it is named for would.
	serveRunners(t, func(context.Context, int, *client.GitHubRunnersIn) *client.GitHubRunnersOut {
		return &client.GitHubRunnersOut{Reclaim: []string{busy, spent}}
	})
	v, err := s.State.k8s.readCluster(ctx, "hanzo")
	if err != nil {
		t.Fatal(err)
	}
	reapStranded(s, ctx, "hanzo", v)
	reconcileGitHub(s, ctx, "hanzo", 3)

	if _, err := jobs.Get(ctx, busy, metav1.GetOptions{}); err != nil {
		t.Fatalf("the running runner was deleted: %v", err)
	}
	for _, name := range []string{spent, unborn} {
		if _, err := jobs.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("%s is still there (%v); a finished runner is reclaimed and one whose pod never started is stranded", name, err)
		}
	}
}

// Every runner Job is made by launch, under admission, whichever path asked for
// it: a GitHub delivery, a redelivery, the reconcile or the forge's queue. A
// runner whose pod does not exist yet is charged to the quota, so deliveries
// past what the quota holds are refused as capacity, make no Job, and leave no
// Job whose pod the quota would refuse.
func TestGitHubDeliveriesMakeNoJobPastTheQuota(t *testing.T) {
	s := quotaService(t, runnerQuota(map[string]any{"pods": "5", "requests.cpu": "16", "requests.memory": "66Gi", "limits.cpu": "18", "limits.memory": "66Gi"}))
	ctx := context.Background()
	admitted, byQuota := 0, 0
	for i := range 12 {
		ev := cloud.JobEvent{Provider: "github", Org: "hanzo", Repo: "hanzo-inc/universe", Token: "jit",
			Labels: [][]string{{"linux-amd64"}, {"linux-arm64"}}[i%2], ID: int64(154095076246 + i), Try: i % 3}
		_, err := launch(s, ctx, ev)
		switch {
		case err == nil:
			admitted++
		case errors.Is(err, cloud.ErrRunnerCapacity):
			if strings.Contains(err.Error(), "quota") {
				byQuota++
			}
		default:
			t.Fatalf("delivery %d: %v, want admitted or refused as capacity", i, err)
		}
	}
	list, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != admitted || admitted == 0 || byQuota == 0 {
		t.Fatalf("%d Jobs for %d admitted deliveries, %d refused by the quota; want a Job for each admitted one only, and both kinds", len(list.Items), admitted, byQuota)
	}
	// What the apiserver will charge the quota once every Job's pod exists: each
	// pod, its requests and its limits.
	var held charge
	for i := range list.Items {
		r := readRunner(&list.Items[i])
		held = held.add(charge{pods: 1, req: r.shape.req, lim: r.shape.lim})
	}
	hard := charge{pods: 5, req: amount{16000, 66 * gi, unbounded}, lim: amount{18000, 66 * gi, unbounded}}
	if held.pods > hard.pods || !held.req.within(hard.req) || !held.lim.within(hard.lim) {
		t.Fatalf("the Jobs made charge %+v; the quota holds %+v, so a pod would be refused", held, hard)
	}
	t.Logf("%d admitted, %d refused by the quota, charging %+v", admitted, byQuota, held)
}
