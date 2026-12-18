package flow

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	luxlog "lux.network/log"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

func embedFlowTasks(t *testing.T) *tasksengine.Embedded {
	t.Helper()
	dir := kit.Sockets(t)
	eng, err := tasksengine.Embed(t.Context(), tasksengine.EmbedConfig{
		Address: filepath.Join(dir, "tasks.sock"),
		DataDir: dir,
	})
	if err != nil {
		t.Fatalf("tasks.Embed: %v", err)
	}
	t.Cleanup(func() { _ = eng.Stop(context.Background()) })
	return eng
}

func mountWithTasks(t *testing.T, dataDir string, eng *tasksengine.Embedded) *zip.App {
	t.Helper()
	prevGet, prevWait := flowTasksEngine, waitFlowTasks
	flowTasksEngine = func() *tasksengine.Embedded { return eng }
	waitFlowTasks = func(_ context.Context) *tasksengine.Embedded { return eng }
	t.Cleanup(func() {
		flowTasksEngine = prevGet
		waitFlowTasks = prevWait
	})

	app := zip.New(zip.Config{Logger: luxlog.New("flowschedtest"), DisableStartupMessage: true})
	compose(app)
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	// Wait briefly for the shared worker to attach.
	deadline := time.Now().Add(5 * time.Second)
	for {
		schedulerMu.Lock()
		ready := schedulerWorker != nil
		schedulerMu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("shared flow-runs worker did not start within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return app
}

func TestDurableFlowScheduleLifecycle(t *testing.T) {
	eng := embedFlowTasks(t)
	app := mountWithTasks(t, t.TempDir(), eng)
	c := newCounter(t)

	// 0. Status reports scheduler: true and durable: true.
	st, body := do(t, app, http.MethodGet, "/v1/flows/status", "u1", "acme", "")
	if st != http.StatusOK || !strings.Contains(body, `"durable":true`) || !strings.Contains(body, `"scheduler":true`) {
		t.Fatalf("status = %d %s", st, body)
	}

	// 1. Create a flow with a top-level schedule (not yet enabled).
	createPayload, _ := json.Marshal(map[string]any{
		"name":     "daily-sync",
		"schedule": "*/5 * * * *",
		"data":     c.graph(nil),
	})
	st, body = do(t, app, http.MethodPost, "/v1/flows", "u1", "acme", string(createPayload))
	if st != http.StatusOK {
		t.Fatalf("POST /v1/flows = %d %s", st, body)
	}
	var created flowWorkflow
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.Enabled || created.Schedule != "*/5 * * * *" {
		t.Fatalf("unexpected initial state: enabled=%v schedule=%q", created.Enabled, created.Schedule)
	}
	if _, ok, _ := eng.View(tasksengine.Org("acme")).DescribeSchedule(flowScheduleNamespace, flowScheduleID(created.ID)); ok {
		t.Fatal("disabled flow should not have an armed schedule")
	}

	// 2. Enable via POST /v1/flows/:flow/enable -> arms durable schedule in acme's org shard.
	st, body = do(t, app, http.MethodPost, "/v1/flows/"+created.ID+"/enable", "u1", "acme", "")
	if st != http.StatusOK || !strings.Contains(body, `"enabled":true`) {
		t.Fatalf("POST /v1/flows/:flow/enable = %d %s", st, body)
	}
	sched, ok, err := eng.View(tasksengine.Org("acme")).DescribeSchedule(flowScheduleNamespace, flowScheduleID(created.ID))
	if err != nil || !ok || sched == nil {
		t.Fatalf("expected durable schedule for acme: ok=%v err=%v", ok, err)
	}
	if len(sched.Spec.CronString) != 1 || sched.Spec.CronString[0] != "*/5 * * * *" ||
		sched.Action.WorkflowType.Name != flowDAGWorkflowType || sched.Action.TaskQueue != flowTaskQueue {
		t.Fatalf("unexpected schedule spec: %+v", sched)
	}
	// Org isolation: globex must NOT see acme's schedule.
	if _, ok, _ := eng.View(tasksengine.Org("globex")).DescribeSchedule(flowScheduleNamespace, flowScheduleID(created.ID)); ok {
		t.Fatal("tenant isolation breach: globex sees acme's durable schedule")
	}

	// 3. Fire the durable schedule and prove the shared org-agnostic worker runs FlowDAGWorkflow.
	if _, err := eng.View(tasksengine.Org("acme")).TriggerSchedule(flowScheduleNamespace, flowScheduleID(created.ID), "test-trigger-1"); err != nil {
		t.Fatalf("TriggerSchedule: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for c.runs() < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("scheduled FlowDAGWorkflow did not execute within 10s (runs=%d)", c.runs())
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Run trace is persisted and visible via GET /v1/flows/runs?flow=<id>.
	st, body = do(t, app, http.MethodGet, "/v1/flows/runs?flow="+created.ID, "u1", "acme", "")
	if st != http.StatusOK || !strings.Contains(body, `"runs":[{`) {
		t.Fatalf("GET /v1/flows/runs after scheduled run = %d %s", st, body)
	}

	// 4. PATCH /v1/flows/:flow updates cron expression on the live schedule.
	st, body = do(t, app, http.MethodPatch, "/v1/flows/"+created.ID, "u1", "acme", `{"schedule":"0 * * * *"}`)
	if st != http.StatusOK || !strings.Contains(body, `"schedule":"0 * * * *"`) {
		t.Fatalf("PATCH schedule = %d %s", st, body)
	}
	sched, ok, _ = eng.View(tasksengine.Org("acme")).DescribeSchedule(flowScheduleNamespace, flowScheduleID(created.ID))
	if !ok || len(sched.Spec.CronString) != 1 || sched.Spec.CronString[0] != "0 * * * *" {
		t.Fatalf("schedule did not update on PATCH: %+v", sched)
	}

	// 5. Disable via POST /v1/flows/:flow/disable -> disarms durable schedule.
	st, body = do(t, app, http.MethodPost, "/v1/flows/"+created.ID+"/disable", "u1", "acme", "")
	if st != http.StatusOK || !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("POST /v1/flows/:flow/disable = %d %s", st, body)
	}
	if _, ok, _ := eng.View(tasksengine.Org("acme")).DescribeSchedule(flowScheduleNamespace, flowScheduleID(created.ID)); ok {
		t.Fatal("schedule remained armed after disable")
	}

	// 6. Trigger node with cron + enabled: true auto-arms on POST /v1/flows and disarms on DELETE.
	nodeGraph := map[string]any{
		"schema": unifiedSchema,
		"nodes": []any{
			map[string]any{
				"id":   "n_trigger",
				"type": "trigger",
				"data": map[string]any{
					"kind":    "trigger",
					"cron":    "*/10 * * * *",
					"tz":      "UTC",
					"enabled": true,
				},
			},
			map[string]any{
				"id":   "n_output",
				"type": "output",
				"data": map[string]any{"kind": "output", "template": "ok"},
			},
		},
		"edges": []any{
			map[string]any{"source": "n_trigger", "target": "n_output"},
		},
	}
	st, body = do(t, app, http.MethodPost, "/v1/flows", "u1", "acme", workflowBody(t, "node-cron", nodeGraph))
	if st != http.StatusOK {
		t.Fatalf("POST trigger-node flow = %d %s", st, body)
	}
	var nodeFlow flowWorkflow
	_ = json.Unmarshal([]byte(body), &nodeFlow)
	if !nodeFlow.Enabled {
		t.Fatalf("expected trigger-node flow with enabled:true to auto-enable: %s", body)
	}
	sched, ok, _ = eng.View(tasksengine.Org("acme")).DescribeSchedule(flowScheduleNamespace, flowScheduleID(nodeFlow.ID))
	if !ok || len(sched.Spec.CronString) != 1 || sched.Spec.CronString[0] != "CRON_TZ=UTC */10 * * * *" {
		t.Fatalf("expected trigger-node durable schedule armed: ok=%v sched=%+v", ok, sched)
	}
	if st, body = do(t, app, http.MethodDelete, "/v1/flows/"+nodeFlow.ID, "u1", "acme", ""); st != http.StatusOK {
		t.Fatalf("DELETE trigger-node flow = %d %s", st, body)
	}
	if _, ok, _ := eng.View(tasksengine.Org("acme")).DescribeSchedule(flowScheduleNamespace, flowScheduleID(nodeFlow.ID)); ok {
		t.Fatal("schedule remained armed after DELETE")
	}

	// 7. Invalid cron is rejected with 400.
	if st, _ := do(t, app, http.MethodPost, "/v1/flows", "u1", "acme", `{"name":"bad-cron","schedule":"not a cron"}`); st != http.StatusBadRequest {
		t.Fatalf("invalid cron = %d, want 400", st)
	}
}

func TestStartupRearmsEnabledScheduledFlows(t *testing.T) {
	dataDir := t.TempDir()
	c := newCounter(t)

	// Phase 1: create & enable a scheduled flow with engine #1.
	eng1 := embedFlowTasks(t)
	app1 := mountWithTasks(t, dataDir, eng1)
	payload, _ := json.Marshal(map[string]any{
		"name":     "survives-migration",
		"schedule": "*/15 * * * *",
		"enabled":  true,
		"data":     c.graph(nil),
	})
	st, body := do(t, app1, http.MethodPost, "/v1/flows", "u1", "acme", string(payload))
	if st != http.StatusOK {
		t.Fatalf("POST /v1/flows = %d %s", st, body)
	}
	var wf flowWorkflow
	_ = json.Unmarshal([]byte(body), &wf)
	if err := Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown phase 1: %v", err)
	}

	// Phase 2: boot against a BRAND-NEW empty tasks engine (simulating engine migration)
	// with the same CLOUD_DATA_DIR -> startup MUST re-arm the enabled scheduled flow.
	eng2 := embedFlowTasks(t)
	_ = mountWithTasks(t, dataDir, eng2)

	deadline := time.Now().Add(5 * time.Second)
	var sched *tasksengine.Schedule
	for {
		if s, ok, _ := eng2.View(tasksengine.Org("acme")).DescribeSchedule(flowScheduleNamespace, flowScheduleID(wf.ID)); ok && s != nil {
			sched = s
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("startup did not re-arm enabled scheduled flow %s into fresh tasks engine", wf.ID)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(sched.Spec.CronString) != 1 || sched.Spec.CronString[0] != "*/15 * * * *" {
		t.Fatalf("re-armed schedule mismatch: %+v", sched)
	}

	// Trigger the re-armed schedule on the fresh engine and verify execution.
	if _, err := eng2.View(tasksengine.Org("acme")).TriggerSchedule(flowScheduleNamespace, flowScheduleID(wf.ID), "post-restart-1"); err != nil {
		t.Fatalf("TriggerSchedule on fresh engine: %v", err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for c.runs() < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("re-armed schedule did not execute on fresh engine (runs=%d)", c.runs())
		}
		time.Sleep(25 * time.Millisecond)
	}
}
