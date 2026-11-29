package auto

// approval_flow.go — the waitpoint inside the durable workflow.
//
// The workflow writes the request (RequestApprovalActivity), then awaits its
// decision in the STORE (AwaitApprovalActivity), never on a signal: the decision is
// the row the resume route wrote, and the activity reads that row, recomputes the
// digest from the very step the workflow is parked on, and answers only for an
// approved row whose digest, expiry and policy version still hold. A row altered
// since it was requested fails the run closed; a request nobody decided before its
// expiry is closed by the same activity and ends the run. The await is a bounded
// poll of the store (approvalWindow, then asked again), backing off from
// approvalPoll to approvalPollMax and heartbeating each read.
//
// WHAT A PARKED RUN HOLDS: one activity goroutine on the worker and one store read per
// poll, per run, for as long as the request is open — a run parked a day is about 100
// await activities of 15 minutes (a few hundred history events) and a read every few
// seconds. It holds no workflow task. It survives a restart because the request, its
// expiry and its decision are rows, not memory; the engine runs the await again once
// the heartbeat stops (approvalBeat), so a restart resumes within about that long. (The engine this ships on replays a workflow per
// task and does not deliver signals into the replay, so a signal could not carry
// the decision here whatever the rule said.)

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hanzoai/tasks/pkg/sdk/activity"
	"github.com/hanzoai/tasks/pkg/sdk/temporal"
	"github.com/hanzoai/tasks/pkg/sdk/workflow"
)

// errApprovalRefused is the code of a verification that must not be retried.
const errApprovalRefused = "approval_refused"

type (
	// ApprovalRequest is what the workflow knows when it reaches the step.
	ApprovalRequest struct {
		Owner  string     `json:"owner"`
		RunID  string     `json:"runId"`
		FlowID string     `json:"flowId"`
		Step   FlowStep   `json:"step"`
		Then   []FlowStep `json:"then"`
		At     int64      `json:"at"`
		// Exclusive is a run of an automation: its request is held inside staleRun.
		Exclusive bool `json:"exclusive,omitempty"`
	}
	// ApprovalVerify asks whether the request the workflow made may release its step.
	ApprovalVerify struct {
		Owner      string     `json:"owner"`
		RunID      string     `json:"runId"`
		FlowID     string     `json:"flowId"`
		ApprovalID string     `json:"approvalId"`
		Step       FlowStep   `json:"step"`
		Then       []FlowStep `json:"then"`
		// WaitMillis bounds how long this call watches the row before answering
		// pending: the workflow asks again.
		WaitMillis int64 `json:"waitMillis"`
		// ExpiresAt is when the request lapses (unix ms), as the workflow was told.
		ExpiresAt int64 `json:"expiresAt,omitempty"`
	}
	// ApprovalVerdict is the store's answer: approved, denied, expired, or pending
	// (nobody has decided yet — ask again). Note is the approver's note.
	ApprovalVerdict struct {
		Decision  string `json:"decision"`
		DecidedBy string `json:"decidedBy,omitempty"`
		Note      any    `json:"note,omitempty"`
	}
)

var (
	// approvalWindow is how long one await watches the store before the workflow asks
	// again, and approvalPoll how often it reads. Package vars ONLY so a test can state
	// shorter ones; production never reassigns them.
	approvalWindow = 15 * time.Minute
	approvalPoll   = 250 * time.Millisecond
	// approvalPollMax is where the poll's backoff stops: it doubles from approvalPoll.
	approvalPollMax = 4 * time.Second
	// approvalBeat is how long the engine waits for a sign of life from an await
	// before it takes the worker for dead and runs the activity again.
	approvalBeat = 30 * time.Second
)

// RequestApprovalActivity writes the request for the step the workflow reached, once:
// a retry gets the request it wrote. The actor is the run's own identity.
func RequestApprovalActivity(ctx context.Context, in ApprovalRequest) (Approval, error) {
	if mounted == nil {
		return Approval{}, temporal.NewError("approvals need the automations store", errApprovalRefused, true)
	}
	st := mounted.State.store
	actor, presser := "", ""
	if run, err := st.GetRun(ctx, in.Owner, in.RunID); err == nil {
		actor, presser = run.Person, run.Actor
	}
	if who, err := st.FlowOwner(ctx, in.Owner, in.FlowID); err == nil && actor == "" {
		actor = who.Sub
	}
	// An application's run has no person accountable for it that this code can name:
	// the IAM record of an application does not say who made it, so an admin who made
	// one and ran the gated flow as it would be, to the rule, a stranger approving it.
	// The request is not opened, and the run ends with that reason.
	if isMachine(actor) || isMachine(presser) {
		return Approval{}, temporal.NewError("no approval can be opened for a run an application requested: no person is accountable for it", errApprovalRefused, true)
	}
	target := approvalTarget(in.FlowID, in.RunID, in.Step.Name)
	params := approvalParams(in.Step, in.Then)
	return st.RequestApproval(ctx, Approval{
		Org: in.Owner, RunID: in.RunID, Step: in.Step.Name, Operation: approvalOperation,
		Actor: actor, Target: target,
		Params:        params,
		ParamsDigest:  approvalDigest(in.Owner, approvalOperation, actor, target, params),
		PolicyVersion: approvalPolicyVersion,
		Approver:      strInput(in.Step.Input, "approver"),
		Reason:        clip(strInput(in.Step.Input, "reason")),
		Created:       in.At,
		ExpiresAt:     in.At + approvalTTL(in.Step.Input, in.Exclusive).Milliseconds(),
	})
}

// AwaitApprovalActivity answers whether the request may release its step, watching
// the store up to in.WaitMillis for a decision. Anything that is not exactly what was
// requested is a refusal that is not retried.
func AwaitApprovalActivity(ctx context.Context, in ApprovalVerify) (ApprovalVerdict, error) {
	if mounted == nil {
		return ApprovalVerdict{}, temporal.NewError("approvals need the automations store", errApprovalRefused, true)
	}
	end, wait := time.Now().Add(time.Duration(in.WaitMillis)*time.Millisecond), approvalPoll
	for {
		v, err := verifyApproval(ctx, in)
		var refused *temporal.Error
		if errors.As(err, &refused) || ctx.Err() != nil {
			return v, err
		}
		// A store that cannot answer is an outage, not a refusal: keep asking. The engine's
		// retries (a few attempts over seconds) are not the budget; the approval's own
		// expiry is, and it is read again the moment the store answers. Only an outage
		// that outlasts the expiry (when the workflow says what it is) ends the run.
		if err != nil {
			if in.ExpiresAt > 0 && time.Now().UnixMilli() > in.ExpiresAt {
				return ApprovalVerdict{}, err
			}
			v = ApprovalVerdict{Decision: approvalPending}
		}
		if v.Decision != approvalPending || !time.Now().Before(end) {
			return v, nil
		}
		// A sign of life, so the engine can tell a worker that died with the process
		// from one that is waiting, and runs the await again within approvalBeat.
		activity.RecordHeartbeat(ctx)
		select {
		case <-ctx.Done():
			return ApprovalVerdict{}, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, approvalPollMax)
	}
}

// verifyApproval reads the request once and judges it against the step.
func verifyApproval(ctx context.Context, in ApprovalVerify) (ApprovalVerdict, error) {
	st := mounted.State.store
	a, err := st.Approval(ctx, in.Owner, in.ApprovalID)
	if err != nil {
		return ApprovalVerdict{}, err
	}
	refuse := func(why string) (ApprovalVerdict, error) {
		return ApprovalVerdict{}, temporal.NewError("approval refused: "+why, errApprovalRefused, true)
	}
	target := approvalTarget(in.FlowID, in.RunID, in.Step.Name)
	switch {
	case a.RunID != in.RunID || a.Step != in.Step.Name || a.Target != target || a.Operation != approvalOperation:
		return refuse("the request is not for this step")
	case a.Params != approvalParams(in.Step, in.Then) ||
		a.ParamsDigest != approvalDigest(in.Owner, a.Operation, a.Actor, a.Target, a.Params):
		return refuse("the step changed since it was requested")
	case a.PolicyVersion != approvalPolicyVersion:
		return refuse("the approval policy changed since it was requested")
	}
	switch a.Status {
	case approvalPending:
		if time.Now().UnixMilli() >= a.ExpiresAt {
			// Nobody decided in time. A decision is refused past the expiry by the same
			// guard, so closing it here cannot race one into acceptance.
			if err := st.ExpireApproval(ctx, in.Owner, a.ID); err != nil {
				return ApprovalVerdict{}, err
			}
			return ApprovalVerdict{Decision: approvalExpired}, nil
		}
		return ApprovalVerdict{Decision: approvalPending}, nil
	case approvalDenied, approvalExpired:
		return ApprovalVerdict{Decision: a.Status, DecidedBy: a.DecidedBy}, nil
	case approvalApproved:
		if a.DecidedAt > a.ExpiresAt || a.DecidedBy == "" {
			return refuse("the decision was not made in time, or by anyone")
		}
		var note any
		if a.Note != "" {
			_ = json.Unmarshal([]byte(a.Note), &note)
		}
		return ApprovalVerdict{Decision: approvalApproved, DecidedBy: a.DecidedBy, Note: note}, nil
	}
	return refuse("the approval is " + a.Status)
}

// isMachine reports a subject that names an application, as the boundary mints one
// (`app:<owner>/<name>`).
func isMachine(sub string) bool { return strings.HasPrefix(sub, "app:") }

// awaitApproval is the waitpoint. It answers the step's output and, when the run
// must end here, the status it ends with and why (the error is the run's reason).
func awaitApproval(ctx, bk workflow.Context, in FlowRunInput, runID string, step FlowStep, then []FlowStep, outputs map[string]any) (any, FlowRunStatus, error) {
	// What is approved is the run's own snapshot of its steps (in.Steps), rendered with
	// the trigger payload and the outputs so far: what will run, not what the flow says
	// today.
	step, then = renderApproval(step, then, outputs)
	var ap Approval
	if err := workflow.ExecuteActivity(bk, RequestApprovalActivity, ApprovalRequest{
		Owner: in.Owner, RunID: runID, FlowID: in.FlowID, Step: step, Then: then, At: workflow.Now(ctx).UnixMilli(), Exclusive: in.Exclusive,
	}).Get(bk, &ap); err != nil {
		return nil, RunFailed, err
	}
	wait := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: approvalWindow + time.Minute,
		HeartbeatTimeout:    approvalBeat,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: time.Second, BackoffCoefficient: 2.0, MaximumInterval: 10 * time.Second, MaximumAttempts: 5,
		},
	})
	for {
		var verdict ApprovalVerdict
		if err := workflow.ExecuteActivity(wait, AwaitApprovalActivity, ApprovalVerify{
			Owner: in.Owner, RunID: runID, FlowID: in.FlowID, ApprovalID: ap.ID, Step: step, Then: then,
			WaitMillis: approvalWindow.Milliseconds(), ExpiresAt: ap.ExpiresAt,
		}).Get(wait, &verdict); err != nil {
			return nil, RunFailed, err
		}
		switch verdict.Decision {
		case approvalApproved:
			return map[string]any{"approved": true, "approval": ap.ID, "by": verdict.DecidedBy, "payload": verdict.Note}, "", nil
		case approvalDenied:
			return map[string]any{"approved": false, "approval": ap.ID, "by": verdict.DecidedBy}, RunFailed,
				fmt.Errorf("the approval was denied by %s", verdict.DecidedBy)
		case approvalExpired:
			return map[string]any{"approved": false, "approval": ap.ID}, RunFailed, fmt.Errorf("the approval expired before anyone decided it")
		}
		// pending: the window ended with nobody having decided. Ask again.
	}
}
