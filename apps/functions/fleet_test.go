package functions

import (
	"context"
	"errors"
	"testing"

	"hanzo.ai/cloud/client"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
)

type fakeView struct {
	states []tasksengine.StandaloneActivity
	i      int
}

// sent holds the jobs the plane was asked to put on the lane.
func sent(t *testing.T) *[]client.EnqueueIn {
	t.Helper()
	var got []client.EnqueueIn
	orig := enqueue
	enqueue = func(_ context.Context, _ string, in *client.EnqueueIn) error {
		got = append(got, *in)
		return nil
	}
	t.Cleanup(func() { enqueue = orig })
	return &got
}

func (f *fakeView) WaitActivity(_ context.Context, _, _, _ string) (*tasksengine.StandaloneActivity, error) {
	a := f.states[len(f.states)-1]
	return &a, nil
}

// TestFleetRunCompletes — a completed job maps output + exit code onto the
// sandbox execResult contract (Ok, 200) so downstream recording is identical.
func TestFleetRunCompletes(t *testing.T) {
	jobs := sent(t)
	fv := &fakeView{states: []tasksengine.StandaloneActivity{
		{Status: "ACTIVITY_TASK_STATE_STARTED"},
		{Status: "ACTIVITY_TASK_STATE_COMPLETED", Result: map[string]any{"output": "hi\n", "exitCode": 0}},
	}}
	orig := engineView
	engineView = func(string) (fleetView, error) { return fv, nil }
	defer func() { engineView = orig }()
	res, err := fleetRun(context.Background(), "acme", Function{Name: "train", Code: "print(1)", TimeoutSec: 30}, "")
	if err != nil || !res.Ok || res.Output != "hi\n" || res.StatusCode != 200 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	// The job went through the workflow app, which stamps who sent it: not written into the engine.
	if len(*jobs) != 1 || (*jobs)[0].Type != "fn.run" || (*jobs)[0].Namespace != "gpu-jobs" || (*jobs)[0].Queue != "gpu-jobs" {
		t.Fatalf("enqueued %+v, want one fn.run on the gpu-jobs lane", *jobs)
	}
}

// TestFleetRunIsRefusedWhereTheWorkflowAppRefuses — the lane's refusal (no machine, no
// right to one) is the invoke's: nothing is waited for, nothing is run.
func TestFleetRunIsRefusedWhereTheWorkflowAppRefuses(t *testing.T) {
	fv := &fakeView{states: []tasksengine.StandaloneActivity{{Status: "ACTIVITY_TASK_STATE_COMPLETED"}}}
	origView, origEnqueue := engineView, enqueue
	engineView = func(string) (fleetView, error) { return fv, nil }
	enqueue = func(context.Context, string, *client.EnqueueIn) error { return errors.New("refused") }
	defer func() { engineView, enqueue = origView, origEnqueue }()
	if res, err := fleetRun(context.Background(), "acme", Function{Name: "x", Code: "boom", TimeoutSec: 5}, ""); err == nil {
		t.Fatalf("a refused enqueue ran: %+v", res)
	}
}

// TestFleetRunFailure — a failed job surfaces the traceback as Errout with a
// 500, never a fabricated success.
func TestFleetRunFailure(t *testing.T) {
	sent(t)
	fv := &fakeView{states: []tasksengine.StandaloneActivity{
		{Status: "ACTIVITY_TASK_STATE_FAILED", FailureCause: "fn.run: exit status 1\nTraceback ..."},
	}}
	orig := engineView
	engineView = func(string) (fleetView, error) { return fv, nil }
	defer func() { engineView = orig }()
	res, err := fleetRun(context.Background(), "acme", Function{Name: "train", Code: "boom", TimeoutSec: 30}, "")
	if err != nil || res.Ok || res.StatusCode != 500 || res.Errout == "" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

// TestFleetUnconfigured — no engine, no execution, honest error (fail-closed).
func TestFleetUnconfigured(t *testing.T) {
	orig := engineView
	engineView = func(string) (fleetView, error) { return nil, errFleetUnconfigured }
	defer func() { engineView = orig }()
	if _, err := fleetRun(context.Background(), "acme", Function{Name: "x", TimeoutSec: 5}, ""); err == nil {
		t.Fatal("want fail-closed error")
	}
}
