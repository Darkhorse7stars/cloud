package git

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"hanzo.ai/cloud/sdk"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
)

const (
	gitRunnerNamespace   = "git-runner"
	defaultRunnerLease   = 5 * time.Minute
	defaultRunnerClaimWt = 25 * time.Second
)

func gitPoolTaskQueue(pool string) string {
	if pool == "" {
		return "git-pool:default"
	}
	return "git-pool:" + pool
}

func gitTaskActivityID(taskID int64) string {
	return fmt.Sprintf("git-task-%d", taskID)
}

type gitTaskActivityInput struct {
	TaskID int64  `json:"task_id"`
	RunID  string `json:"run_id"`
	Org    string `json:"org"`
	Pool   string `json:"pool"`
	Job    string `json:"job"`
}

// enqueueTasksActivities publishes newly opened runner tasks onto the ONE
// embedded hanzoai/tasks engine so waiting runners wake immediately via
// event-driven broker / PG LISTEN/NOTIFY delivery with zero polling.
func enqueueTasksActivities(org string, tasks []Task) {
	eng := tasksEngineForGit()
	if eng == nil || len(tasks) == 0 {
		return
	}
	v := eng.View(tasksengine.Principal{Org: org})
	_ = v.RegisterNamespace(tasksengine.Namespace{
		NamespaceInfo: tasksengine.NamespaceInfo{Name: gitRunnerNamespace},
	})
	for _, t := range tasks {
		id := gitTaskActivityID(t.ID)
		_, _ = v.StartActivity(
			gitRunnerNamespace,
			id,
			"",
			tasksengine.TypeRef{Name: "git.runner.job"},
			gitPoolTaskQueue(t.Pool),
			gitTaskActivityInput{
				TaskID: t.ID,
				RunID:  t.Run,
				Org:    t.Org,
				Pool:   t.Pool,
				Job:    t.Job,
			},
			nil,
			"",
			"",
			"",
			"5m",
			"git-dispatcher",
			id,
		)
	}
}

// ClaimWait blocks until a waiting runner job is ready for r or wait/ctx expires,
// backed by hanzoai/tasks ClaimNextActivityWait (PG LISTEN/NOTIFY, zero polling).
// Falls back cleanly to a single non-blocking Store.Lease when EmbeddedTasks is nil.
func (h RunnerHost) ClaimWait(ctx context.Context, st *Store, r Runner, wait time.Duration) (Task, Run, bool, error) {
	if t, run, ok, err := st.Lease(ctx, r); err != nil || ok {
		return t, run, ok, err
	}
	eng := tasksEngineForGit()
	if eng == nil || wait <= 0 {
		return Task{}, Run{}, false, nil
	}
	v := eng.View(tasksengine.Principal{Org: r.Org})
	_ = v.RegisterNamespace(tasksengine.Namespace{
		NamespaceInfo: tasksengine.NamespaceInfo{Name: gitRunnerNamespace},
	})
	act, ok, err := v.ClaimNextActivityWait(ctx, gitRunnerNamespace, gitPoolTaskQueue(r.Pool), r.UUID, defaultRunnerLease, wait)
	if err != nil || !ok || act == nil {
		return Task{}, Run{}, false, err
	}

	// Claim the exact task row named by the activity payload if present, otherwise oldest waiting in pool.
	if taskID := extractTaskID(act.Input); taskID > 0 {
		if t, run, leased, lerr := st.LeaseByID(ctx, r, taskID); lerr == nil && leased {
			return t, run, true, nil
		}
	}
	return st.Lease(ctx, r)
}

// ReportTaskLifecycle mirrors runner task heartbeats and terminal outcomes into
// hanzoai/tasks so dead-runner lease timeouts trigger automatic reassignment.
func (h RunnerHost) ReportTaskLifecycle(org string, taskID int64, status, runnerUUID string) {
	eng := tasksEngineForGit()
	if eng == nil || taskID <= 0 {
		return
	}
	v := eng.View(tasksengine.Principal{Org: org})
	id := gitTaskActivityID(taskID)
	act, ok, err := v.DescribeActivity(gitRunnerNamespace, id, "")
	if err != nil || !ok || act == nil {
		return
	}
	wfID := act.Execution.WorkflowId
	runID := act.Execution.RunId
	switch status {
	case Success, Skipped:
		_ = v.CompleteActivity(gitRunnerNamespace, wfID, runID, map[string]any{"status": status}, runnerUUID)
	case Failure, Cancelled:
		_ = v.FailActivity(gitRunnerNamespace, wfID, runID, status, runnerUUID)
	default:
		_ = v.HeartbeatActivity(gitRunnerNamespace, wfID, runID, map[string]any{"status": status, "runner": runnerUUID})
	}
}

var tasksEngineOverride func() *tasksengine.Embedded

func tasksEngineForGit() *tasksengine.Embedded {
	if tasksEngineOverride != nil {
		return tasksEngineOverride()
	}
	return cloud.EmbeddedTasks()
}

func extractTaskID(raw any) int64 {
	switch v := raw.(type) {
	case gitTaskActivityInput:
		return v.TaskID
	case *gitTaskActivityInput:
		if v != nil {
			return v.TaskID
		}
	case map[string]any:
		if n, ok := v["task_id"].(float64); ok {
			return int64(n)
		}
		if n, ok := v["task_id"].(int64); ok {
			return n
		}
	case []byte:
		var payload gitTaskActivityInput
		if json.Unmarshal(v, &payload) == nil {
			return payload.TaskID
		}
	}
	return 0
}
