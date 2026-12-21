// Copyright © 2026 Hanzo AI. MIT License.

package cron

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// The pods a schedule leaves behind are bounded by the manifest's own
// ttlSecondsAfterFinished, raised only to the floor a run needs to read its Job's
// end; a manifest that names none gets the default.
func TestAJobKeepsTheTTLItsManifestNames(t *testing.T) {
	for _, c := range []struct {
		name string
		ttl  string
		want int32
	}{
		{"named", "  ttlSecondsAfterFinished: 1800\n", 1800},
		{"longer than the default", "  ttlSecondsAfterFinished: 86400\n", 86400},
		{"under the floor", "  ttlSecondsAfterFinished: 0\n", jobTTLFloor},
		{"none", "", jobTTL},
	} {
		t.Run(c.name, func(t *testing.T) {
			cs := fake.NewClientset()
			k := &clusterKube{cs: cs, ns: "hanzo"}
			manifest := "apiVersion: batch/v1\nkind: Job\nspec:\n" + c.ttl +
				"  template:\n    spec:\n      containers:\n      - name: run\n        image: x\n"
			if err := k.createJob(context.Background(), "probe", "probe-1", []byte(manifest)); err != nil {
				t.Fatalf("createJob: %v", err)
			}
			job, err := cs.BatchV1().Jobs("hanzo").Get(context.Background(), "probe-1", metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if got := job.Spec.TTLSecondsAfterFinished; got == nil || *got != c.want {
				t.Fatalf("ttlSecondsAfterFinished = %v, want %d", got, c.want)
			}
		})
	}
}

// A container that fails leaves its last lines in its status unless the manifest
// chose another policy.
func TestAJobsContainersLeaveTheirLastLinesOnFailure(t *testing.T) {
	cs := fake.NewClientset()
	k := &clusterKube{cs: cs, ns: "hanzo"}
	manifest := `apiVersion: batch/v1
kind: Job
spec:
  template:
    spec:
      initContainers:
      - {name: plan, image: x}
      containers:
      - {name: run, image: x, terminationMessagePolicy: File}
`
	if err := k.createJob(context.Background(), "probe", "probe-1", []byte(manifest)); err != nil {
		t.Fatalf("createJob: %v", err)
	}
	job, err := cs.BatchV1().Jobs("hanzo").Get(context.Background(), "probe-1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	spec := job.Spec.Template.Spec
	if got := spec.InitContainers[0].TerminationMessagePolicy; got != corev1.TerminationMessageFallbackToLogsOnError {
		t.Errorf("init container policy = %q, want FallbackToLogsOnError", got)
	}
	if got := spec.Containers[0].TerminationMessagePolicy; got != corev1.TerminationMessageReadFile {
		t.Errorf("a policy the manifest names was changed to %q", got)
	}
}
