// Copyright © 2026 Hanzo AI. MIT License.

package cron

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/object"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	luxlog "lux.network/log"
)

func TestParseEntryTaskJSON(t *testing.T) {
	e, err := parseEntry("oci-pull-refresh", map[string]string{
		"schedule":  "*/20 * * * *",
		"task.json": `{"task":"oci-pull-refresh","timeout":"5m"}`,
	})
	if err != nil {
		t.Fatalf("parseEntry valid task.json: %v", err)
	}
	if e.Kind != kindTask || e.Task.Task != "oci-pull-refresh" || e.Task.Timeout != "5m" {
		t.Fatalf("parsed = %+v", e)
	}

	// Rejects missing task name.
	if _, err := parseEntry("bad", map[string]string{
		"schedule":  "* * * * *",
		"task.json": `{}`,
	}); err == nil {
		t.Fatal("expected error for missing task name")
	}

	// Rejects mixing task.json and job.yaml.
	if _, err := parseEntry("both", map[string]string{
		"schedule":  "* * * * *",
		"task.json": `{"task":"kv-backup"}`,
		"job.yaml":  "kind: Job\n",
	}); err == nil {
		t.Fatal("expected error when both task.json and job.yaml are set")
	}
}

// TestTaskWorkflowEndToEnd proves a kindTask entry runs 100% in-process on the
// durable hanzoai/tasks engine, records cron-status, updates admin.hanzo.ai
// Backups() + Stored report from S3, publishes schedule metrics, and creates
// ZERO Kubernetes Jobs.
func TestTaskWorkflowEndToEnd(t *testing.T) {
	store := &object.Local{Dir: t.TempDir()}
	oldStore := openBackupStore
	openBackupStore = func() (object.Store, error) { return store, nil }
	t.Cleanup(func() { openBackupStore = oldStore })

	var calls atomic.Int32
	taskRegMu.Lock()
	nativeTasks["test-inproc-backup"] = func(ctx context.Context, raw json.RawMessage) (string, error) {
		calls.Add(1)
		sha, sz, err := putBytesVerified(ctx, store, "hanzo-kv-backups", "snapshots/test.gz", []byte("backup-payload"), "application/gzip")
		if err != nil {
			return "", err
		}
		if err := writeBackupStatus(ctx, store, defaultBackupStatusBucket, "test-inproc-backup", sz, sha, "verified"); err != nil {
			return "", err
		}
		return "test-inproc-backup ok", nil
	}
	taskRegMu.Unlock()
	t.Cleanup(func() {
		taskRegMu.Lock()
		delete(nativeTasks, "test-inproc-backup")
		taskRegMu.Unlock()
	})

	fk := &fakeKube{entries: map[string]entry{
		"test-inproc-backup": {
			Name:     "test-inproc-backup",
			Schedule: "3 3 1 1 *",
			Kind:     kindTask,
			Task:     taskSpec{Task: "test-inproc-backup"},
			Backup:   "In-process test backup",
		},
	}}
	_, view := newTestEngine(t, fk)

	if err := reconcile(context.Background(), view, fk, luxlog.NewNoOpLogger()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if err := RunBackup(context.Background(), "test-inproc-backup", "admin/test"); err != nil {
		t.Fatalf("RunBackup: %v", err)
	}
	waitStatus(t, view, "TaskWorkflow", "WORKFLOW_EXECUTION_STATUS_COMPLETED")

	if got := calls.Load(); got != 1 {
		t.Fatalf("in-process handler calls = %d, want 1", got)
	}
	fk.mu.Lock()
	jobsCreated := len(fk.created)
	statusRaw := fk.status[idPrefix+"test-inproc-backup"]
	fk.mu.Unlock()
	if jobsCreated != 0 {
		t.Fatalf("expected ZERO K8s Jobs created, got %d", jobsCreated)
	}

	var st runStatus
	if err := json.Unmarshal([]byte(statusRaw), &st); err != nil {
		t.Fatalf("unmarshal cron-status %q: %v", statusRaw, err)
	}
	if st.Kind != "task" || st.Result != "ok" || st.Made != "test-inproc-backup ok" {
		t.Fatalf("cron-status = %+v", st)
	}

	rows, err := Backups(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("Backups() = %+v, %v", rows, err)
	}
	b := rows[0]
	if b.Result != "ok" || b.Running || b.Stored == nil || b.Stored.Bytes != int64(len("backup-payload")) || b.Stored.SHA256 == "" {
		t.Fatalf("backup row = %+v; want ok, not running, Stored with bytes+sha256", b)
	}
}

func TestTaskForbidConcurrency(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32

	taskRegMu.Lock()
	nativeTasks["test-slow"] = func(ctx context.Context, _ json.RawMessage) (string, error) {
		if runs.Add(1) == 1 {
			close(started)
			<-release
		}
		return "slow-done", nil
	}
	taskRegMu.Unlock()
	t.Cleanup(func() {
		taskRegMu.Lock()
		delete(nativeTasks, "test-slow")
		taskRegMu.Unlock()
	})

	fk := &fakeKube{entries: map[string]entry{
		"slow": {Name: "slow", Schedule: "0 1 * * *", Kind: kindTask, Task: taskSpec{Task: "test-slow"}},
	}}
	setWiring(fk, luxlog.NewNoOpLogger(), quick)
	oldLead := lead
	lead = nil
	t.Cleanup(func() { lead = oldLead })

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = RunTaskActivity(context.Background(), EntryInput{Name: "slow"})
	}()
	<-started

	if !isTaskActive("slow") {
		t.Fatal("expected slow task to report active while running")
	}
	out, err := RunTaskActivity(context.Background(), EntryInput{Name: "slow"})
	if err != nil {
		t.Fatalf("second concurrent run errored: %v", err)
	}
	if !strings.Contains(out.Summary, "skipped") {
		t.Fatalf("expected Forbid skip summary, got %q", out.Summary)
	}
	close(release)
	wg.Wait()
	if runs.Load() != 1 {
		t.Fatalf("expected handler to execute once, ran %d times", runs.Load())
	}
}

func TestUnknownTaskFailsNonRetryable(t *testing.T) {
	fk := &fakeKube{entries: map[string]entry{
		"bogus": {Name: "bogus", Schedule: "0 1 * * *", Kind: kindTask, Task: taskSpec{Task: "does-not-exist"}},
	}}
	_, view := newTestEngine(t, fk)
	if err := reconcile(context.Background(), view, fk, luxlog.NewNoOpLogger()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if _, err := view.TriggerSchedule(namespace, idPrefix+"bogus", "req-1"); err != nil {
		t.Fatalf("TriggerSchedule: %v", err)
	}
	waitStatus(t, view, "TaskWorkflow", "WORKFLOW_EXECUTION_STATUS_FAILED")
}

func TestReapFinishedCronJobs(t *testing.T) {
	oldTime := metav1.NewTime(time.Now().Add(-3 * time.Hour))
	recentTime := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	cs := fake.NewClientset(
		&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "old-complete", Namespace: "hanzo", Labels: map[string]string{nameLabel: "sql-backup"}},
			Status:     batchv1.JobStatus{CompletionTime: &oldTime},
		},
		&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "old-failed", Namespace: "hanzo", Labels: map[string]string{nameLabel: "git-standby-sync"}},
			Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
				Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: oldTime,
			}}},
		},
		&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "recent-complete", Namespace: "hanzo", Labels: map[string]string{nameLabel: "kv-backup"}},
			Status:     batchv1.JobStatus{CompletionTime: &recentTime},
		},
		&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "still-running", Namespace: "hanzo", Labels: map[string]string{nameLabel: "base-backup"}},
		},
	)
	fk := &fakeKube{cs: cs}
	setWiring(fk, luxlog.NewNoOpLogger(), quick)

	reaped, err := reapFinishedCronJobs(context.Background(), time.Hour)
	if err != nil {
		t.Fatalf("reapFinishedCronJobs: %v", err)
	}
	if reaped != 2 {
		t.Fatalf("reaped = %d, want 2", reaped)
	}
	left, err := cs.BatchV1().Jobs("hanzo").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(left.Items) != 2 {
		t.Fatalf("remaining jobs = %d, want 2 (recent-complete + still-running)", len(left.Items))
	}
}
