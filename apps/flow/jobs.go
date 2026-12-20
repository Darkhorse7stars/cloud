package flow

// jobs.go — flat, typed, algebraic work queue on /v1/flow/jobs (aliased from
// /v1/flows/jobs via manifest/number.go).
//
// Design (de-complected, illegal states unrepresentable):
//   - Devices are linked and owned at /v1/devices (immutable dev_... identity).
//   - Work is queued, listed, inspected, and canceled at /v1/flow/jobs.
//   - Compute resources and exclusive leases live at /v1/compute.
//
// Every operation here delegates over the internal ZAP plane to the ONE shared
// durable engine (workflow), the ONE device registry (devices), and the ONE
// reservation gate (compute) — zero duplicate queues, zero new stores, zero
// Temporal namespace/activity plumbing leaked to callers.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	computepeer "hanzo.ai/cloud/client/compute"
	devicespeer "hanzo.ai/cloud/client/devices"
	workflowpeer "hanzo.ai/cloud/client/workflow"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	tasks "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

const (
	flowJobsNamespace      = "gpu-jobs"
	flowJobGPUQueuePrefix  = "gpu:"
	flowJobQueuePrefix     = "queue:"
	flowJobDefaultType     = "research.bench"
	flowJobEvalPrefix      = "eval."
	flowJobDefaultTimeout  = 3600
	flowJobMaxTimeout      = 14400
	flowJobDefaultAttempts = 1
	flowJobMaxAttempts     = 10
	flowJobDefaultLimit    = 100
	flowJobMaxLimit        = 500
	flowJobMaxScanPages    = 10
	flowJobHeartbeat       = 2 * time.Minute
	flowJobWaitWindow      = 7 * 24 * time.Hour
)

var (
	flowJobIDRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	flowDeviceRE = regexp.MustCompile(`^(?:dev|src)_[0-9a-f]{32}$`)
)

// FlowJobStatus is the closed lifecycle state of a queued flow job.
type FlowJobStatus string

const (
	// FlowJobQueued means the job is waiting in the durable queue for a worker.
	FlowJobQueued FlowJobStatus = "queued"
	// FlowJobRunning means a worker holds an active lease and is executing the job.
	FlowJobRunning FlowJobStatus = "running"
	// FlowJobStalled means the claiming worker's lease expired before heartbeat or completion.
	FlowJobStalled FlowJobStatus = "stalled"
	// FlowJobCompleted means the job finished cleanly with an optional JSON result.
	FlowJobCompleted FlowJobStatus = "completed"
	// FlowJobFailed means the job exhausted its attempts or terminated with an error.
	FlowJobFailed FlowJobStatus = "failed"
	// FlowJobCanceled means the job was canceled before completion.
	FlowJobCanceled FlowJobStatus = "canceled"
)

// parseFlowJobStatus validates a caller-supplied status filter against the closed set.
func parseFlowJobStatus(raw string) (FlowJobStatus, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	switch FlowJobStatus(s) {
	case FlowJobQueued, FlowJobRunning, FlowJobStalled, FlowJobCompleted, FlowJobFailed, FlowJobCanceled:
		return FlowJobStatus(s), nil
	default:
		return "", zip.ErrBadRequest(fmt.Sprintf("invalid status %q: must be queued, running, stalled, completed, failed, or canceled", raw))
	}
}

// normalizeFlowJobStatus maps the durable engine's activity state into the closed
// FlowJobStatus vocabulary.
func normalizeFlowJobStatus(raw string, leaseExpiry string, now time.Time) FlowJobStatus {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "ACTIVITY_TASK_STATE_"))
	switch s {
	case "scheduled", "pending", "queued", "":
		return FlowJobQueued
	case "started", "running":
		if leaseExpiry != "" {
			if exp, err := time.Parse(time.RFC3339Nano, leaseExpiry); err == nil && now.After(exp) {
				return FlowJobStalled
			}
		}
		return FlowJobRunning
	case "completed":
		return FlowJobCompleted
	case "failed", "timed_out", "terminated":
		return FlowJobFailed
	case "canceled", "cancelled":
		return FlowJobCanceled
	default:
		return FlowJobFailed
	}
}

func isFlowJobTerminal(st FlowJobStatus) bool {
	return st == FlowJobCompleted || st == FlowJobFailed || st == FlowJobCanceled
}

// parseFlowJobTarget validates the target device: empty / "any" / "shared" selects
// the org's shared lane, and any specific target MUST be a registry-minted device id
// (dev_... or src_...), never a mutable hostname.
func parseFlowJobTarget(raw string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(raw))
	switch id {
	case "", "any", "shared", flowJobsNamespace:
		return "", nil
	}
	id = strings.TrimPrefix(id, flowJobGPUQueuePrefix)
	id = strings.TrimPrefix(id, "device:")
	if !flowDeviceRE.MatchString(id) {
		return "", zip.ErrBadRequest("invalid target: pass a linked device id (dev_…) from GET /v1/devices, or omit for any device")
	}
	return id, nil
}

// parseFlowJobPriority validates an optional priority tier (0 = default, 1 = highest .. 4 = lowest).
func parseFlowJobPriority(p int) (int, error) {
	if p < 0 || p > 4 {
		return 0, zip.ErrBadRequest("priority must be between 1 and 4 (or 0 for default)")
	}
	return p, nil
}

// flowJobTaskQueue derives the deterministic durable engine queue name from a
// validated (target, priority) pair.
func flowJobTaskQueue(target string, priority int) string {
	if priority >= 1 && priority <= 4 {
		if target == "" {
			return fmt.Sprintf("%sany.p%d", flowJobQueuePrefix, priority)
		}
		return fmt.Sprintf("%s%s.p%d", flowJobQueuePrefix, target, priority)
	}
	if target != "" {
		return flowJobGPUQueuePrefix + target
	}
	return flowJobsNamespace
}

// extractTargetAndPriority parses a durable engine task queue back into (target, priority).
func extractTargetAndPriority(taskQueue string) (target string, priority int) {
	q := strings.ToLower(strings.TrimSpace(taskQueue))
	if q == "" || q == flowJobsNamespace {
		return "", 0
	}
	if strings.HasPrefix(q, flowJobGPUQueuePrefix) {
		rest := strings.TrimPrefix(q, flowJobGPUQueuePrefix)
		rest, _, _ = strings.Cut(rest, ".")
		return rest, 0
	}
	if strings.HasPrefix(q, "hanzod:") {
		rest := strings.TrimPrefix(q, "hanzod:")
		rest, _, _ = strings.Cut(rest, ".")
		return rest, 0
	}
	if strings.HasPrefix(q, flowJobQueuePrefix) {
		rest := strings.TrimPrefix(q, flowJobQueuePrefix)
		head, tail, hasDot := strings.Cut(rest, ".")
		if hasDot && len(tail) == 2 && tail[0] == 'p' && tail[1] >= '1' && tail[1] <= '4' {
			priority = int(tail[1] - '0')
		}
		if head == "any" {
			return "", priority
		}
		return head, priority
	}
	return "", 0
}

func isFlowEvalJob(jobType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(jobType)), flowJobEvalPrefix)
}

// ── Seam hooks (swapped in unit tests; production uses ZAP peers) ───────────

var (
	flowJobVerifyDevice = func(ctx context.Context, org, deviceID string) error {
		out, err := devicespeer.DevicesHosts(flowAsCaller(ctx, org), &client.HostIn{ID: deviceID})
		if err != nil {
			if errors.Is(err, cloud.ErrNoPeer) {
				return zip.Errorf(http.StatusServiceUnavailable, "device registry unavailable")
			}
			return zip.Errorf(http.StatusServiceUnavailable, "device registry: %v", err)
		}
		if out == nil || len(out.Devices) != 1 {
			return zip.ErrBadRequest("no active device of this org matches target " + deviceID)
		}
		return nil
	}

	flowJobCheckReservation = func(ctx context.Context, org string, in *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
		return computepeer.ComputeReservationCheck(flowAsCaller(ctx, org), in)
	}

	flowJobEnqueue = func(ctx context.Context, org string, in *client.EnqueueIn) (*client.Activity, error) {
		return workflowpeer.WorkflowEnqueue(flowAsCaller(ctx, org), in)
	}

	flowJobListActivities = func(ctx context.Context, org string, in *client.ActivitiesIn) (*client.Activities, error) {
		return workflowpeer.WorkflowActivities(flowAsCaller(ctx, org), in)
	}

	flowJobGetActivity = func(ctx context.Context, org string, in *client.ActivityIn) (*client.Activity, error) {
		return workflowpeer.WorkflowActivity(flowAsCaller(ctx, org), in)
	}

	flowJobCancelActivity = func(ctx context.Context, org string, in *client.CancelIn) error {
		_, err := workflowpeer.WorkflowCancel(flowAsCaller(ctx, org), in)
		return err
	}

	flowJobNow = func() time.Time { return time.Now().UTC() }
)

func flowAsCaller(ctx context.Context, org string) context.Context {
	if c, ok := cloud.Request(ctx); ok {
		return cloud.As(c, org)
	}
	return cloud.For(ctx, org)
}

// ── Wire shapes (every field carries its own doc comment for zipdoc/OpenAPI) ─

// flowJobEnqueueIn submits one durable async job onto the caller org's work queue.
type flowJobEnqueueIn struct {
	// ID is an optional caller-chosen job id for idempotent submission; re-submitting an existing id returns that job unchanged. Auto-minted as job_<hex> when omitted.
	ID string `json:"id,omitempty"`
	// Type is the worker handler to execute (e.g. "hanzod.run", "research.bench", "research.tick", "studio.render", "fn.run", "echo"). Defaults to "research.bench". Sealed "eval.*" types are refused.
	Type string `json:"type,omitempty"`
	// Target optionally pins the job to one linked device by its registry-issued device id (dev_... from GET /v1/devices). Omit or pass "any" to run on any eligible org device.
	Target string `json:"target,omitempty"`
	// Input is the handler-specific JSON payload passed verbatim to the claiming worker (at most 1 MiB; defaults to {}).
	Input json.RawMessage `json:"input,omitempty"`
	// Priority optionally selects a priority lane from 1 (highest) to 4 (lowest); omit or pass 0 for the default lane.
	Priority int `json:"priority,omitempty"`
	// TimeoutSeconds bounds one execution attempt in seconds (default 3600, max 14400).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// MaxAttempts is the maximum number of claim attempts before permanent failure (default 1, max 10).
	MaxAttempts int `json:"max_attempts,omitempty"`
	// ReservationID authorizes this job to execute on a device held under an active exclusive compute reservation owned by the caller.
	ReservationID string `json:"reservation_id,omitempty"`
	// WhenIdleOnly refuses submission with 409 Conflict when the target device (or any device on the shared lane) holds an active exclusive reservation.
	WhenIdleOnly bool `json:"when_idle_only,omitempty"`
}

// flowJobListIn narrows the caller org's work queue on GET /v1/flow/jobs.
type flowJobListIn struct {
	// Status narrows results to one lifecycle state: queued, running, stalled, completed, failed, or canceled.
	Status string `json:"status,omitempty"`
	// Target narrows results to jobs targeted at or claimed by one device id (dev_...), or "any" for untargeted shared-lane jobs.
	Target string `json:"target,omitempty"`
	// Type narrows results to one handler type (e.g. "hanzod.run", "research.bench").
	Type string `json:"type,omitempty"`
	// Limit caps how many jobs to return (default 100, max 500).
	Limit int `json:"limit,omitempty"`
}

// flowJobRef addresses one job by its URL path id.
type flowJobRef struct {
	// ID is the job identifier, bound from the URL path.
	ID string `json:"id"`
}

// flowJobCancelIn requests cancellation of a queued or running job.
type flowJobCancelIn struct {
	// ID is the job identifier, bound from the URL path.
	ID string `json:"id"`
	// Run optionally names a specific run id; defaults to ID when omitted.
	Run string `json:"run,omitempty"`
	// Reason optionally records why the job was canceled.
	Reason string `json:"reason,omitempty"`
}

// flowJob is the canonical, flat view of one queued, running, or completed work item.
type flowJob struct {
	// ID is the unique job identifier within the caller's org.
	ID string `json:"id"`
	// RunID identifies this durable execution of the job.
	RunID string `json:"run_id"`
	// Type is the worker handler executed for this job.
	Type string `json:"type"`
	// Status is the closed lifecycle state: queued, running, stalled, completed, failed, or canceled.
	Status FlowJobStatus `json:"status"`
	// Target is the pinned linked device id (dev_...) when targeted, or omitted when eligible for any org device.
	Target string `json:"target,omitempty"`
	// Priority is the explicit priority tier (1..4) when scheduled on a priority lane, or omitted for the default lane.
	Priority int `json:"priority,omitempty"`
	// Worker is the identity of the worker that claimed or executed the job, once claimed.
	Worker string `json:"worker,omitempty"`
	// Attempt is the 1-based execution attempt count.
	Attempt int `json:"attempt"`
	// CreatedAt is the RFC3339 UTC timestamp when the job was enqueued.
	CreatedAt string `json:"created_at,omitempty"`
	// CompletedAt is the RFC3339 UTC timestamp when the job reached a terminal state.
	CompletedAt string `json:"completed_at,omitempty"`
	// FailureCause holds the error message when Status is failed.
	FailureCause string `json:"failure_cause,omitempty"`
	// Result holds the handler's JSON output once completed (omitted for sealed eval.* jobs).
	Result json.RawMessage `json:"result,omitempty"`
}

// flowJobList is the response returned by GET /v1/flow/jobs.
type flowJobList struct {
	// Jobs lists matching jobs in the caller's org, most recent first.
	Jobs []flowJob `json:"jobs"`
	// Total is the number of jobs returned in Jobs.
	Total int `json:"total"`
}

// flowJobCanceled confirms cancellation of a job.
type flowJobCanceled struct {
	// ID is the canceled job identifier.
	ID string `json:"id"`
	// RunID is the execution run identifier that was canceled.
	RunID string `json:"run_id"`
	// Status is always "canceled".
	Status FlowJobStatus `json:"status"`
}

// ── Conversion & error helpers ──────────────────────────────────────────────

func activityToFlowJob(row tasks.StandaloneActivity, now time.Time, includeResult bool) flowJob {
	target, priority := extractTargetAndPriority(row.TaskQueue)
	j := flowJob{
		ID:           row.Execution.WorkflowId,
		RunID:        cmp.Or(row.Execution.RunId, row.Execution.WorkflowId),
		Type:         row.Type.Name,
		Status:       normalizeFlowJobStatus(row.Status, row.LeaseExpiry, now),
		Target:       target,
		Priority:     priority,
		Worker:       row.Identity,
		Attempt:      row.Attempt,
		CreatedAt:    row.StartTime,
		CompletedAt:  row.CloseTime,
		FailureCause: row.FailureCause,
	}
	if includeResult && row.Result != nil && !isFlowEvalJob(row.Type.Name) {
		if b, err := json.Marshal(row.Result); err == nil && string(b) != "null" {
			j.Result = b
		}
	}
	return j
}

func flowJobRecency(j flowJob) int64 {
	for _, ts := range []string{j.CompletedAt, j.CreatedAt} {
		if ts == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return t.UnixNano()
		}
	}
	return 0
}

func mapFlowPeerErr(verb string, err error) error {
	if errors.Is(err, cloud.ErrNoPeer) {
		return zip.Errorf(http.StatusServiceUnavailable, "durable work engine not ready")
	}
	if he, ok := errors.AsType[*zip.HTTPError](err); ok {
		return he
	}
	return zip.Errorf(http.StatusBadGateway, "%s: %v", verb, err)
}

func flowJobReservationHints(in *flowJobEnqueueIn, rawInput []byte) (resID string, whenIdle bool) {
	resID = strings.TrimSpace(in.ReservationID)
	whenIdle = in.WhenIdleOnly
	if resID == "" || !whenIdle {
		var embedded struct {
			ReservationID string `json:"reservation_id"`
			WhenIdleOnly  bool   `json:"when_idle_only"`
		}
		if json.Unmarshal(rawInput, &embedded) == nil {
			if resID == "" {
				resID = strings.TrimSpace(embedded.ReservationID)
			}
			whenIdle = whenIdle || embedded.WhenIdleOnly
		}
	}
	return resID, whenIdle
}

// ── Typed Ops ───────────────────────────────────────────────────────────────

// EnqueueFlowJob submits a durable async job onto the caller org's work queue —
// targeting a specific linked device (`target: "dev_..."` from `GET /v1/devices`)
// or any eligible device in the org when `target` is omitted. Idempotent on `id`:
// re-submitting an existing id returns that job unchanged without duplicating work.
//
// Example: {"type":"research.bench","target":"dev_0123456789abcdef0123456789abcdef","input":{"name":"probe"}}
func (o ops) enqueueFlowJob(ctx context.Context, in *flowJobEnqueueIn) (*flowJob, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = mint.ID("job")
	} else if !flowJobIDRE.MatchString(id) {
		return nil, zip.ErrBadRequest("invalid job id: use 1-128 characters [A-Za-z0-9._:-] starting with alphanumeric")
	}
	jobType := cmp.Or(strings.TrimSpace(in.Type), flowJobDefaultType)
	if isFlowEvalJob(jobType) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%s jobs are created by POST /v1/eval/runs and cannot be submitted directly", jobType)
	}
	target, err := parseFlowJobTarget(in.Target)
	if err != nil {
		return nil, err
	}
	priority, err := parseFlowJobPriority(in.Priority)
	if err != nil {
		return nil, err
	}
	if target != "" {
		if err := flowJobVerifyDevice(ctx, org, target); err != nil {
			return nil, err
		}
	}
	rawInput := bytes.TrimSpace(in.Input)
	if len(rawInput) == 0 {
		rawInput = []byte("{}")
	}
	if !json.Valid(rawInput) {
		return nil, zip.ErrBadRequest("input must be valid JSON")
	}
	timeoutSecs := in.TimeoutSeconds
	if timeoutSecs <= 0 {
		timeoutSecs = flowJobDefaultTimeout
	}
	if timeoutSecs > flowJobMaxTimeout {
		timeoutSecs = flowJobMaxTimeout
	}
	attempts := in.MaxAttempts
	if attempts <= 0 {
		attempts = flowJobDefaultAttempts
	}
	if attempts > flowJobMaxAttempts {
		attempts = flowJobMaxAttempts
	}

	resID, whenIdle := flowJobReservationHints(in, rawInput)
	if target != "" || whenIdle {
		callerUser := ""
		isSuper := false
		var reqCtx *zip.Ctx
		if c, ok := cloud.Request(ctx); ok {
			reqCtx = c
			callerUser = strings.TrimSpace(c.Header("X-User-Id"))
			isSuper = principal.Super(c)
			if resID == "" {
				resID = strings.TrimSpace(c.Header("X-Fleet-Reservation-Id"))
			}
		}
		check, err := flowJobCheckReservation(ctx, org, &client.FleetReservationCheckIn{
			Target:        target,
			ReservationID: resID,
			CallerUser:    callerUser,
			IsSuper:       isSuper,
			WhenIdleOnly:  whenIdle,
		})
		if err != nil {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "compute reservation check unavailable: %v", err)
		}
		if check != nil && check.Reserved {
			if reqCtx != nil && check.RetryAfterSeconds > 0 {
				reqCtx.SetHeader("Retry-After", strconv.Itoa(check.RetryAfterSeconds))
			}
			return nil, (&zip.HTTPError{
				Status: http.StatusConflict,
				Code:   "target_reserved",
				Msg:    fmt.Sprintf("target %s is held by an active exclusive reservation until %s", strings.Join(check.Targets, ", "), check.EarliestAvailableAt),
			}).With(map[string]any{
				"blocking_reservation_ids": check.BlockingIDs,
				"conflicting_targets":      check.Targets,
				"earliest_available_at":    check.EarliestAvailableAt,
				"retry_after_seconds":      check.RetryAfterSeconds,
			})
		}
	}

	queue := flowJobTaskQueue(target, priority)
	act, err := flowJobEnqueue(ctx, org, &client.EnqueueIn{
		Namespace: flowJobsNamespace,
		ID:        id,
		Type:      jobType,
		Queue:     queue,
		Input:     rawInput,
		Attempts:  attempts,
		Heartbeat: flowJobHeartbeat.String(),
		Start:     flowJobWaitWindow.String(),
		Close:     (time.Duration(timeoutSecs) * time.Second).String(),
	})
	if err != nil {
		return nil, mapFlowPeerErr("enqueue job", err)
	}

	now := flowJobNow()
	if act != nil && len(act.Row) > 0 {
		var row tasks.StandaloneActivity
		if json.Unmarshal(act.Row, &row) == nil && row.Execution.WorkflowId != "" {
			j := activityToFlowJob(row, now, false)
			return &j, nil
		}
	}
	return &flowJob{
		ID:       id,
		RunID:    id,
		Type:     jobType,
		Status:   FlowJobQueued,
		Target:   target,
		Priority: priority,
		Attempt:  0,
	}, nil
}

// ListFlowJobs lists queued, running, stalled, and recent terminal jobs in the
// caller's org, ordered most recent first. Supports optional filtering by closed
// `status`, `target` device id (or "any"), `type`, and `limit`.
func (o ops) listFlowJobs(ctx context.Context, in *flowJobListIn) (*flowJobList, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	wantStatus, err := parseFlowJobStatus(in.Status)
	if err != nil {
		return nil, err
	}
	rawTarget := strings.ToLower(strings.TrimSpace(in.Target))
	wantAnyOnly := rawTarget == "any" || rawTarget == "shared"
	wantTarget := ""
	if rawTarget != "" && !wantAnyOnly {
		wantTarget, err = parseFlowJobTarget(rawTarget)
		if err != nil {
			return nil, err
		}
	}
	wantType := strings.ToLower(strings.TrimSpace(in.Type))
	limit := in.Limit
	if limit <= 0 {
		limit = flowJobDefaultLimit
	}
	if limit > flowJobMaxLimit {
		limit = flowJobMaxLimit
	}

	now := flowJobNow()
	var jobs []flowJob
	cursor := ""
	for range flowJobMaxScanPages {
		page, err := flowJobListActivities(ctx, org, &client.ActivitiesIn{
			Namespace: flowJobsNamespace,
			Cursor:    cursor,
			Size:      100,
		})
		if err != nil {
			if errors.Is(err, cloud.ErrNoPeer) {
				return &flowJobList{Jobs: []flowJob{}, Total: 0}, nil
			}
			return nil, mapFlowPeerErr("list jobs", err)
		}
		if page == nil || len(page.Rows) == 0 {
			break
		}
		var rows []tasks.StandaloneActivity
		if err := json.Unmarshal(page.Rows, &rows); err != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "decode jobs: %v", err)
		}
		for _, row := range rows {
			j := activityToFlowJob(row, now, false)
			if wantStatus != "" && j.Status != wantStatus {
				continue
			}
			if wantAnyOnly && (j.Target != "" || j.Worker != "") {
				continue
			}
			if wantTarget != "" && !strings.EqualFold(j.Target, wantTarget) && !strings.EqualFold(j.Worker, wantTarget) {
				continue
			}
			if wantType != "" && strings.ToLower(j.Type) != wantType {
				continue
			}
			jobs = append(jobs, j)
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}

	sort.SliceStable(jobs, func(i, k int) bool {
		// Live jobs ahead of terminal jobs when timestamps tie; newest first overall.
		ri, rk := flowJobRecency(jobs[i]), flowJobRecency(jobs[k])
		if ri != rk {
			return ri > rk
		}
		return !isFlowJobTerminal(jobs[i].Status) && isFlowJobTerminal(jobs[k].Status)
	})
	if len(jobs) > limit {
		jobs = jobs[:limit]
	}
	if jobs == nil {
		jobs = []flowJob{}
	}
	return &flowJobList{Jobs: jobs, Total: len(jobs)}, nil
}

// GetFlowJob inspects one job in the caller's org by id, including its closed
// lifecycle status, target device, claiming worker, failure cause, and completed
// JSON result (redacted for sealed eval.* jobs).
func (o ops) getFlowJob(ctx context.Context, in *flowJobRef) (*flowJob, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("job id is required")
	}
	act, err := flowJobGetActivity(ctx, org, &client.ActivityIn{
		Namespace: flowJobsNamespace,
		ID:        id,
	})
	if err != nil {
		return nil, mapFlowPeerErr("get job", err)
	}
	if act == nil || len(act.Row) == 0 {
		return nil, zip.ErrNotFound("job not found")
	}
	var row tasks.StandaloneActivity
	if err := json.Unmarshal(act.Row, &row); err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "decode job: %v", err)
	}
	j := activityToFlowJob(row, flowJobNow(), true)
	return &j, nil
}

// CancelFlowJob cancels a queued or running job in the caller's org by id.
// Already-completed jobs return 409 Conflict; another tenant's job returns 404.
func (o ops) cancelFlowJob(ctx context.Context, in *flowJobCancelIn) (*flowJobCanceled, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("job id is required")
	}
	runID := cmp.Or(strings.TrimSpace(in.Run), id)
	reason := cmp.Or(strings.TrimSpace(in.Reason), "canceled via /v1/flow/jobs")
	if err := flowJobCancelActivity(ctx, org, &client.CancelIn{
		Namespace: flowJobsNamespace,
		ID:        id,
		Run:       runID,
		Reason:    reason,
	}); err != nil {
		return nil, mapFlowPeerErr("cancel job", err)
	}
	return &flowJobCanceled{
		ID:     id,
		RunID:  runID,
		Status: FlowJobCanceled,
	}, nil
}
