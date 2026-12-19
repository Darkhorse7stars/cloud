package functions

// Fleet executor — target=fleet runs the function as an fn.run job on the org's
// GPU lane (hanzo link): enqueued through the workflow app as the person who invoked
// it, so the job is admitted, stamped with who sent it and recorded like any other,
// and claimed by a machine only where the lane allows (the org's fleet, the sender's
// own machine, or a machine whose owner turned on teammates' jobs). The result is
// awaited in the ONE embedded tasks engine, in the same result shape a direct
// tasks-API submit gets.
//
// Synchronous by design: invoke blocks until the job completes, bounded by the
// function's TimeoutSec (900s ceiling, matching the sandbox). Longer training
// jobs belong on the tasks API directly, not behind a blocking invoke.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/workflow"
	"hanzo.ai/cloud/sdk"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
)

const (
	fleetNamespace = "gpu-jobs"
	fleetJobType   = "fn.run"
)

// Terminal ACTIVITY_TASK_STATE_* values (the engine's status family).
const (
	fleetStateCompleted = "ACTIVITY_TASK_STATE_COMPLETED"
	fleetStateFailed    = "ACTIVITY_TASK_STATE_FAILED"
	fleetStateCanceled  = "ACTIVITY_TASK_STATE_CANCELED"
)

var errFleetUnconfigured = errors.New("fleet executor: tasks engine not ready")

// engineView is the client tests replace: the org-scoped embedded-engine view.
var engineView = func(org string) (fleetView, error) {
	eng := cloud.EmbeddedTasks()
	if eng == nil {
		return nil, errFleetUnconfigured
	}
	return eng.View(tasksengine.Org(org)), nil
}

// fleetView is the slice of tasksengine.View fleetRun needs to wait on a job.
type fleetView interface {
	WaitActivity(ctx context.Context, ns, activityID, runID string) (*tasksengine.StandaloneActivity, error)
}

// enqueue puts a job on the org's GPU lane through the workflow app, as the person who
// invoked the function: the app decides whether that person may put work on a machine,
// stamps who sent it and records the dispatch. A job written straight into the engine
// would carry no sender, and no machine's owner could tell whose script it was. A
// test replaces it.
var enqueue = func(ctx context.Context, org string, in *client.EnqueueIn) error {
	_, err := workflow.WorkflowEnqueue(asCaller(ctx, org), in)
	return err
}

// asCaller is the context a call to the workflow app is made in: the request's own
// caller when a request is behind ctx, so the app decides on who actually asked; the
// org alone otherwise.
func asCaller(ctx context.Context, org string) context.Context {
	if c, ok := cloud.Request(ctx); ok {
		return cloud.As(c, org)
	}
	return cloud.For(ctx, org)
}

// fleetRun executes one fleet-targeted function invocation and maps the job
// outcome onto the sandbox execResult shape, so metering/recording downstream
// cannot tell the executors apart.
func fleetRun(ctx context.Context, org string, f Function, input string) (execResult, error) {
	v, err := engineView(org)
	if err != nil {
		return execResult{}, err
	}

	timeout := f.TimeoutSec
	if timeout <= 0 {
		timeout = 30
	} else if timeout > 900 {
		timeout = 900
	}
	id := fleetJobID(f.Name)
	payload, err := json.Marshal(map[string]any{
		"name":           f.Name,
		"script":         f.Code,
		"input":          input,
		"timeoutSeconds": timeout,
	})
	if err != nil {
		return execResult{}, fmt.Errorf("fleet enqueue: %w", err)
	}
	span := (time.Duration(timeout) * time.Second).String()
	if err := enqueue(ctx, org, &client.EnqueueIn{
		Namespace: fleetNamespace, ID: id, Type: fleetJobType, Queue: fleetNamespace, Input: payload,
		Attempts: 1, Heartbeat: "120s", Start: span, Close: span,
	}); err != nil {
		return execResult{}, fmt.Errorf("fleet enqueue: %w", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	act, err := v.WaitActivity(waitCtx, fleetNamespace, id, id)
	if err != nil {
		if ctx.Err() != nil {
			return execResult{}, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return execResult{StatusCode: 504, Errout: "fleet job timed out (no worker or job overran)"}, nil
		}
		return execResult{}, fmt.Errorf("fleet wait: %w", err)
	}
	switch act.Status {
	case fleetStateCompleted:
		return fleetResult(act.Result), nil
	case fleetStateFailed, fleetStateCanceled:
		return execResult{StatusCode: 500, Errout: strings.TrimSpace(act.FailureCause)}, nil
	default:
		return execResult{StatusCode: 504, Errout: "fleet job did not finish"}, nil
	}
}

// fleetResult maps the fn.run result payload ({output, exitCode, ...}) onto the
// executor contract.
func fleetResult(result any) execResult {
	res := execResult{StatusCode: 200, Ok: true}
	b, err := json.Marshal(result)
	if err != nil {
		return res
	}
	var m struct {
		Output   string `json:"output"`
		ExitCode int    `json:"exitCode"`
	}
	if json.Unmarshal(b, &m) == nil {
		res.Output = m.Output
		if m.ExitCode != 0 {
			res.Ok = false
			res.StatusCode = 500
		}
	}
	return res
}

// fleetJobID is unique per invocation ("fn-<name>-<nonce>") — activity ids are
// engine keys, and an invoke must never collide with a prior run.
func fleetJobID(name string) string {
	var nonce [6]byte
	_, _ = rand.Read(nonce[:])
	return "fn-" + strings.ToLower(name) + "-" + hex.EncodeToString(nonce[:])
}
