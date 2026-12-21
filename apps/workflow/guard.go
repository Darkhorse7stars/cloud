// Copyright © 2026 Hanzo AI. MIT License.

package workflow

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	tasks "hanzo.ai/tasks/pkg/tasks"
)

// guarded puts dispatch.go in front of the engine's HTTP surface. It sits behind
// gate, so the caller is validated and the org is theirs, and in front of the
// rebase, so it reads the address a client wrote.
//
// What it reads is what the engine reads, and it reads it the way the engine does.
// encoding/json matches a key to a field without regard to case and takes the last
// of a repeated key, so `{"TASKQUEUE":"queue:dev_….p3"}` starts work on that machine and a
// gate that looked for `taskQueue` would see none. Every body it decides on is
// therefore decoded into the engine's own field names, and every body it lets
// through after addressing work is REBUILT with each such key written once, from the
// values it decided on. A claim with no queue takes the next job of ANY queue, so a
// claim without one is refused here.
//
// Three families are decided object by object, because each can start, read or
// stop work for a machine: activities, workflows and schedules. In the namespaces a
// worker polls, everything else that changes state is an org admin's. The MCP door
// starts workflows and schedules too, and is read the same way, and the event stream
// carries every job's input and lease, so it is cut to the events its caller may see.
func guarded(srv *tasks.Embedded, door http.Handler) http.Handler {
	g := guard{srv: srv}
	next := vetted(door)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, ref := callerHTTP(r)
		if ref != nil {
			refuse(w, ref)
			return
		}
		switch r.URL.Path {
		case tasksMCP:
			g.mcp(w, r, next, c)
			return
		case "/v1/workflow/events":
			g.events(w, r, next, c)
			return
		}
		p, ok := route(r.URL.Path)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		switch p.kind {
		case "activities":
			g.activities(w, r, next, c, p)
		case "workflows":
			g.workflows(w, r, next, c, p)
		case "schedules":
			g.schedules(w, r, next, c, p)
		default:
			g.rest(w, r, next, c, p)
		}
	})
}

type guard struct{ srv *tasks.Embedded }

// passed marks, in a request's context, that guarded forwarded it. Whatever reaches the
// engine through guarded carries it, so a door mounted without guarded is the one
// whose requests do not.
type passed struct{}

// vetted is next, entered only by a request guarded forwarded.
func vetted(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), passed{}, true)))
	})
}

// wasVetted says whether guarded forwarded the request ctx belongs to.
func wasVetted(ctx context.Context) bool {
	v, _ := ctx.Value(passed{}).(bool)
	return v
}

// path is an engine address as the engine splits it: a namespace, a kind of thing
// in it, and the segments below.
type path struct {
	ns, kind string
	rest     []string
}

// route reads a /v1/workflow address the way rebasedForOrg and the engine do. A flat
// resource is the org's `default` namespace. It answers false for an address that is
// not inside a namespace, which the engine answers itself.
func route(p string) (path, bool) {
	tail, ok := strings.CutPrefix(p, "/v1/workflow/")
	if !ok {
		return path{}, false
	}
	if below, ok := strings.CutPrefix(tail, "namespaces/"); ok {
		parts := strings.Split(below, "/")
		if len(parts) == 1 {
			return path{ns: parts[0]}, true
		}
		return path{ns: parts[0], kind: parts[1], rest: parts[2:]}, true
	}
	first, more, found := strings.Cut(tail, "/")
	if !flatOrgResources[first] {
		return path{}, false
	}
	if !found {
		return path{ns: "default", kind: first}, true
	}
	return path{ns: "default", kind: first, rest: strings.Split(more, "/")}, true
}

// polled is a namespace a hanzod worker reads: it claims from gpu (and legacy
// gpu-jobs during rolling upgrades), bridges the workflows left there, and
// registers in fleet.
func polled(ns string) bool {
	return isLaneNS(ns) || strings.EqualFold(ns, "fleet")
}

func readOnly(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// refuse answers in the engine's envelope, `code` a number, as gate does.
func refuse(w http.ResponseWriter, ref *refusal) {
	b, _ := json.Marshal(map[string]any{"error": ref.msg, "code": ref.status})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(ref.status)
	_, _ = w.Write(b)
}

// maxBody bounds a body the gate reads: a job's input and the envelope around it.
const maxBody = maxInput + 64<<10

func body(w http.ResponseWriter, r *http.Request) ([]byte, *refusal) {
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, big := errors.AsType[*http.MaxBytesError](err); big {
			return nil, refused(http.StatusRequestEntityTooLarge, "the body is too large")
		}
		return nil, refused(http.StatusBadRequest, "the body could not be read")
	}
	return b, nil
}

// forward hands the engine b as the request's body.
func forward(w http.ResponseWriter, r *http.Request, next http.Handler, b []byte) {
	r.Body = io.NopCloser(bytes.NewReader(b))
	r.ContentLength = int64(len(b))
	r.TransferEncoding = nil
	r.Header.Set("Content-Length", strconv.Itoa(len(b)))
	next.ServeHTTP(w, r)
}

// rebuild is body with every key that names one of set, in whatever case, replaced
// by exactly one, so that what the engine reads is what was decided on.
func rebuild(b []byte, set map[string]any) ([]byte, error) {
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	for k := range m {
		for name := range set {
			if strings.EqualFold(k, name) {
				delete(m, k)
			}
		}
	}
	for name, v := range set {
		raw, err := marshal(v)
		if err != nil {
			return nil, err
		}
		m[name] = raw
	}
	return marshal(m)
}

// errAmbiguous is the answer to a body the gate rebuilt and then read differently:
// nothing is forwarded.
var errAmbiguous = refused(http.StatusBadRequest, "the body names one thing two ways")

// activityStart is what the engine reads of an activity start, under its names.
type activityStart struct {
	ActivityType tasks.TypeRef   `json:"activityType"`
	TaskQueue    string          `json:"taskQueue"`
	Input        json.RawMessage `json:"input"`
	Identity     string          `json:"identity"`
}

// workflowStart is what the engine reads of a workflow start and a signal-with-start.
type workflowStart struct {
	WorkflowType tasks.TypeRef `json:"workflowType"`
	TaskQueue    struct {
		Name string `json:"name"`
	} `json:"taskQueue"`
	Input json.RawMessage `json:"input"`
}

// scheduleBody and scheduleAction are what the engine reads of a schedule's action.
type scheduleBody struct {
	Action json.RawMessage `json:"action"`
}

type scheduleAction struct {
	WorkflowType tasks.TypeRef   `json:"workflowType"`
	ActivityType tasks.TypeRef   `json:"activityType"`
	TaskQueue    string          `json:"taskQueue"`
	Input        json.RawMessage `json:"input"`
}

// named drops the types a body did not name.
func named(types ...string) []string {
	var out []string
	for _, t := range types {
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

// startActivity admits an activity start.
func (g guard) startActivity(w http.ResponseWriter, r *http.Request, next http.Handler, c who, p path) {
	b, ref := body(w, r)
	if ref != nil {
		refuse(w, ref)
		return
	}
	var in activityStart
	if json.Unmarshal(b, &in) != nil {
		forward(w, r, next, b) // the engine refuses it and starts nothing
		return
	}
	input, from, changed, ref := g.bridge(r.Context(), c, p.ns, in)
	if ref == nil && !changed {
		input, changed, ref = admit(r.Context(), c, "activity.start", in.TaskQueue, in.Input, in.ActivityType.Name)
	}
	if ref != nil {
		refuse(w, ref)
		return
	}
	if changed {
		set := map[string]any{
			"activityType": tasks.TypeRef{Name: in.ActivityType.Name},
			"taskQueue":    in.TaskQueue, "input": input, "identity": c.user,
		}
		if from != nil {
			// A bridged job is the workflow's run, once: its id is the workflow's id and its run
			// the workflow's run, and the run is its request id, so the engine hands back the
			// job it already made for that run and a second bridge, by anyone, makes none.
			set["activityId"], set["runId"], set["requestId"] = from.Workflow, from.Run, from.Run
		}
		out, err := rebuild(b, set)
		var back activityStart
		if err != nil || json.Unmarshal(out, &back) != nil || back.TaskQueue != in.TaskQueue ||
			back.ActivityType.Name != in.ActivityType.Name || sender(back.Input) != sender(input) {
			refuse(w, errAmbiguous)
			return
		}
		b = out
	}
	forward(w, r, next, b)
}

// bridged is the activity a worker makes of each kind of running workflow it finds on
// its queues (hanzod tasks_worker bridge_running_schedule_workflows).
var bridged = map[string]string{
	"research.bench": "research.bench", "research.tick": "research.tick", "hanzod.run": "hanzod.run",
	"gen.run": "gen.run", "coding.run": "coding.run", "bot.run": "bot.run", "team.task": "team.task",
	"fn.run": "fn.run", "ResearchCampaignTickWorkflow": "research.tick", "FleetDispatchWorkflow": "hanzod.run",
}

// bridge reads an activity start that a worker makes of a workflow already on a queue
// it serves, and answers an input carrying the workflow's sender, sealed anew, and not
// the worker's. The sender decided what the work may do, and a worker that bridged it
// under its own name would hand every machine's owner the authority of whoever sent it.
// The workflow must be running and must have been sealed by the gate, and it answers the
// ids that make the job the run's once. Anything that is not a bridge is left to admit.
func (g guard) bridge(ctx context.Context, c who, ns string, in activityStart) (json.RawMessage, *bridgeOf, bool, *refusal) {
	var from struct {
		Workflow string `json:"_bridge_wf_id"`
		Run      string `json:"_bridge_run_id"`
	}
	q, ok := classify(in.TaskQueue)
	if json.Unmarshal(in.Input, &from) != nil || (from.Workflow == "" && from.Run == "") || !ok || q.shape == shapeOpen {
		return nil, nil, false, nil
	}
	deny := func(status int, msg string) (json.RawMessage, *bridgeOf, bool, *refusal) {
		ref := refused(status, msg)
		record(ctx, c, "activity.bridge", in.TaskQueue, named(in.ActivityType.Name), grant{}, nil, ref)
		return nil, nil, false, ref
	}
	if ref := mayServe(ctx, c, q); ref != nil {
		return deny(ref.status, ref.msg)
	}
	if from.Workflow == "" || from.Run == "" {
		return deny(http.StatusBadRequest, "a bridge names the workflow and its run")
	}
	wf, found, err := g.srv.View(tasks.Org(c.org)).DescribeWorkflow(ns, from.Workflow, from.Run)
	switch {
	case err != nil:
		return deny(http.StatusServiceUnavailable, "the engine cannot be read")
	case !found, wf.TaskQueue != in.TaskQueue, bridged[wf.Type.Name] != in.ActivityType.Name,
		wf.Execution.WorkflowId != from.Workflow, wf.Execution.RunId != from.Run:
		return deny(http.StatusForbidden, "that is not a workflow to bridge onto this queue")
	case wf.Status != "WORKFLOW_EXECUTION_STATUS_RUNNING":
		return deny(http.StatusConflict, "that workflow is not running")
	}
	sent, err := vouch(c.org, wf.Type.Name, wf.TaskQueue, inputOf(wf.Input))
	switch {
	case errors.Is(err, errNoSeal):
		return deny(http.StatusServiceUnavailable, "the gate has no key to check the workflow's sender with")
	case errors.Is(err, errBadSeal):
		alarm(ctx, c, wf.TaskQueue, wf.Type.Name, "that workflow's seal does not check: another key, or a forgery")
		return deny(http.StatusForbidden, "that workflow carries a seal that does not check")
	case err != nil:
		return deny(http.StatusForbidden, "that workflow carries no seal the gate made")
	}
	// What the worker sent is not what runs: the activity is the workflow's own input, as
	// the gate sealed it when the workflow was sent, and the two ids that say where it came
	// from. Otherwise the owner of any machine could write the command and borrow the name
	// of whoever sent the workflow.
	m := map[string]json.RawMessage{}
	if json.Unmarshal(inputOf(wf.Input), &m) != nil || m == nil {
		m = map[string]json.RawMessage{}
	}
	m["_bridge_wf_id"], _ = marshal(wf.Execution.WorkflowId)
	m["_bridge_run_id"], _ = marshal(wf.Execution.RunId)
	raw, err := marshal(m)
	if err != nil {
		return deny(http.StatusBadRequest, "the workflow's input is not JSON")
	}
	out, ref := seal(c.org, sent, in.ActivityType.Name, in.TaskQueue, raw)
	if ref != nil {
		return deny(ref.status, ref.msg)
	}
	if ref := record(ctx, c, "activity.bridge", in.TaskQueue, named(in.ActivityType.Name), grant{device: q.device}, out, nil); ref != nil {
		return nil, nil, false, ref
	}
	return out, &bridgeOf{Workflow: wf.Execution.WorkflowId, Run: wf.Execution.RunId}, true, nil
}

// bridgeOf is the run of a workflow that a bridged job stands for.
type bridgeOf struct{ Workflow, Run string }

// startWorkflow admits a workflow start or a signal-with-start.
func (g guard) startWorkflow(w http.ResponseWriter, r *http.Request, next http.Handler, c who) {
	b, ref := body(w, r)
	if ref != nil {
		refuse(w, ref)
		return
	}
	var in workflowStart
	if json.Unmarshal(b, &in) != nil {
		forward(w, r, next, b)
		return
	}
	input, changed, ref := admit(r.Context(), c, "workflow.start", in.TaskQueue.Name, in.Input, in.WorkflowType.Name)
	if ref != nil {
		refuse(w, ref)
		return
	}
	if changed {
		out, err := rebuild(b, map[string]any{
			"workflowType": tasks.TypeRef{Name: in.WorkflowType.Name},
			"taskQueue":    map[string]string{"name": in.TaskQueue.Name}, "input": input,
		})
		var back workflowStart
		if err != nil || json.Unmarshal(out, &back) != nil || back.TaskQueue.Name != in.TaskQueue.Name ||
			back.WorkflowType.Name != in.WorkflowType.Name || sender(back.Input) != sender(input) {
			refuse(w, errAmbiguous)
			return
		}
		b = out
	}
	forward(w, r, next, b)
}

// startSchedule admits a schedule's action, on create and on update.
func (g guard) startSchedule(w http.ResponseWriter, r *http.Request, next http.Handler, c who) {
	b, ref := body(w, r)
	if ref != nil {
		refuse(w, ref)
		return
	}
	var sb scheduleBody
	var act scheduleAction
	if json.Unmarshal(b, &sb) != nil || len(sb.Action) == 0 || json.Unmarshal(sb.Action, &act) != nil {
		forward(w, r, next, b)
		return
	}
	input, changed, ref := admit(r.Context(), c, "schedule.save", act.TaskQueue, act.Input,
		named(act.WorkflowType.Name, act.ActivityType.Name)...)
	if ref != nil {
		refuse(w, ref)
		return
	}
	if changed {
		action, err := rebuild(sb.Action, map[string]any{
			"workflowType": tasks.TypeRef{Name: act.WorkflowType.Name},
			"activityType": tasks.TypeRef{Name: act.ActivityType.Name},
			"taskQueue":    act.TaskQueue, "input": input,
		})
		var out []byte
		if err == nil {
			out, err = rebuild(b, map[string]any{"action": json.RawMessage(action)})
		}
		var backBody scheduleBody
		var back scheduleAction
		if err != nil || json.Unmarshal(out, &backBody) != nil || json.Unmarshal(backBody.Action, &back) != nil ||
			back.TaskQueue != act.TaskQueue || back.WorkflowType.Name != act.WorkflowType.Name ||
			back.ActivityType.Name != act.ActivityType.Name || sender(back.Input) != sender(input) {
			refuse(w, errAmbiguous)
			return
		}
		b = out
	}
	forward(w, r, next, b)
}

// claim admits a worker's claim: the queue it names is one it serves. The engine hands
// out the head of the queue and has no way to be asked for one kind of job, so what it
// handed out is decided on here, and a job this worker may not run goes back (or is
// cancelled) and the next is claimed: a worker is never given work its machine's owner
// did not allow, and a job nobody may run does not wait at the head of the queue.
func (g guard) claim(w http.ResponseWriter, r *http.Request, next http.Handler, c who, p path) {
	b, ref := body(w, r)
	if ref != nil {
		refuse(w, ref)
		return
	}
	var in struct {
		TaskQueue string `json:"taskQueue"`
	}
	if json.Unmarshal(b, &in) != nil || strings.TrimSpace(in.TaskQueue) == "" {
		refuse(w, refused(http.StatusBadRequest, "taskQueue is required: a claim without one takes the next job of any queue"))
		return
	}
	if ref := serveQueue(r.Context(), c, "claim", in.TaskQueue); ref != nil {
		refuse(w, ref)
		return
	}
	for try := 0; try < claimTries; try++ {
		// The claimant is the caller, whatever name its worker gave: a job is held by the
		// principal that took it, and a report on it is checked against that.
		set := map[string]any{"taskQueue": in.TaskQueue, "identity": c.user}
		if try > 0 {
			set["waitSeconds"] = 0
		}
		out, err := rebuild(b, set)
		var back struct {
			TaskQueue string `json:"taskQueue"`
		}
		if err != nil || json.Unmarshal(out, &back) != nil || back.TaskQueue != in.TaskQueue {
			refuse(w, errAmbiguous)
			return
		}
		cp := &capture{h: http.Header{}}
		forward(cp, r, next, out)
		var got tasks.StandaloneActivity
		if cp.status != http.StatusOK || json.Unmarshal(cp.buf.Bytes(), &got) != nil || got.Execution.WorkflowId == "" {
			g.relay(w, cp, "", "")
			return
		}
		verdict, why, sent := mayRun(r.Context(), c, cmp.Or(got.TaskQueue, in.TaskQueue), got.Type.Name, inputOf(got.Input))
		if verdict == allowed {
			g.relay(w, cp, sent, c.org)
			return
		}
		switch verdict {
		case void:
			record(r.Context(), c, "claim.void", got.TaskQueue, named(got.Type.Name), grant{}, nil, refused(http.StatusForbidden, why))
		case suspect:
			alarm(r.Context(), c, got.TaskQueue, got.Type.Name, why)
		}
		if !g.putBack(c, p.ns, got, verdict, why) {
			refuse(w, refused(http.StatusServiceUnavailable, "a job this worker may not run could not be put back"))
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// claimTries bounds the jobs one claim looks at before it says there is none.
const claimTries = 8

// deferFor is how long a job a worker may not run stays off the queue's head, so that
// the workers who may run it reach it and this one does not meet it again at once.
var deferFor = 30 * time.Second

// relay sends the engine's captured answer on. When the gate checked a sender's seal
// the answer carries that sender, and the org the job was claimed in, as a field of its
// own, `vouched`, beside the engine's: a worker that takes either from anywhere else is
// taking a field any client could have written.
func (g guard) relay(w http.ResponseWriter, cp *capture, sent, org string) {
	out := cp.buf.Bytes()
	if sent != "" {
		m := map[string]json.RawMessage{}
		if json.Unmarshal(out, &m) == nil && m != nil {
			m[vouched], _ = marshal(map[string]string{submitterKey: sent, orgKey: org})
			if b, err := marshal(m); err == nil {
				out = b
			}
		}
	}
	for k, v := range cp.h {
		w.Header()[k] = v
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(cmp.Or(cp.status, http.StatusOK))
	_, _ = w.Write(out)
}

// submitterKey and orgKey name the sender and the org the job was claimed in, inside
// `vouched`.
const (
	submitterKey = "submitter"
	orgKey       = "org"
)

// putBack returns a claimed job the claimer may not run to the queue, or cancels it
// when nobody may run it. It answers whether that was done. A job that has been put
// back before waits longer each time, so a job no worker here may run leaves the head
// of the queue for good measure rather than for thirty seconds.
func (g guard) putBack(c who, ns string, a tasks.StandaloneActivity, v ruling, why string) bool {
	id, run := a.Execution.WorkflowId, a.Execution.RunId
	if v == void {
		return g.srv.CancelActivityForOrg(c.org, ns, id, run, why, "gate") == nil
	}
	delay := deferFor << min(max(a.DeferCount, 0), 6)
	return g.srv.View(tasks.Org(c.org)).ReleaseActivity(ns, id, run, why, a.Identity, delay) == nil
}

// serveQueue decides that c may serve rawQueue, and records a refusal.
func serveQueue(ctx context.Context, c who, op, rawQueue string) *refusal {
	q, ok := classify(rawQueue)
	var ref *refusal
	if !ok {
		ref = refused(http.StatusForbidden, notAQueue)
	} else {
		ref = mayServe(ctx, c, q)
	}
	if ref != nil {
		record(ctx, c, op, rawQueue, nil, grant{}, nil, ref)
	}
	return ref
}

// viewer decides, for one caller, which work on a machine's queue the caller may read,
// cancel or signal. It asks the device registry once per queue and keeps the answer
// viewerFor, so that a stream which asks for every event it carries asks as often as
// a person's rights can change and no oftener.
type viewer struct {
	ctx    context.Context
	w      who
	served map[string]answered
}

type answered struct {
	ref *refusal
	at  time.Time
}

// viewerFor is how long an answer of the registry is kept.
const viewerFor = 10 * time.Second

func newViewer(ctx context.Context, w who) *viewer {
	return &viewer{ctx: ctx, w: w, served: map[string]answered{}}
}

// may is nil when the caller may touch work on rawQueue of type typ that input says
// who sent. Work for no machine in particular is the org's, as it always was, and so
// is work that runs nothing its sender wrote. Work for a host is its machine's owner's
// to read. Work for the lane is not any machine owner's: a worker is handed a job by
// claiming it, and a job's row carries its input and its lease, so the lane is read
// only by its sender, an org admin and the owner of the org's fleet.
func (v *viewer) may(rawQueue, typ string, input json.RawMessage) *refusal {
	if reservedEval(typ) {
		return refused(http.StatusForbidden, "read sealed results through Eval")
	}
	q, ok := classify(rawQueue)
	if !ok {
		if v.w.admin() {
			return nil
		}
		return refused(http.StatusForbidden, notAQueue)
	}
	if q.shape == shapeOpen || harmless(typ) {
		return nil
	}
	if sent := sender(input); (sent != "" && sent == v.w.user) || v.w.admin() {
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(rawQueue))
	if got, kept := v.served[key]; kept && time.Since(got.at) < viewerFor {
		return got.ref
	}
	var ref *refusal
	if q.shape == shapeLane {
		ref = v.fleetOwner()
	} else {
		ref = mayServe(v.ctx, v.w, q)
	}
	v.served[key] = answered{ref: ref, at: time.Now()}
	return ref
}

// fleetOwner is nil when every device the caller owns is the org's fleet, and there is
// one.
func (v *viewer) fleetOwner() *refusal {
	if v.w.user == "" {
		return refused(http.StatusForbidden, noHost)
	}
	devs, ref := hostDevices(v.ctx, v.w, "", v.w.user)
	if ref != nil {
		return ref
	}
	if slices.ContainsFunc(devs, func(d client.HostDevice) bool { return !d.Fleet }) {
		return refused(http.StatusForbidden, noHost)
	}
	return nil
}

// object is work already in the engine: the queue it is on, what it runs, and what
// it was sent with.
type object struct {
	queue, typ string
	input      any
	// held is the lease a worker holds on an activity and the identity it took it under;
	// empty for work no worker holds.
	lease, claimant string
}

func (o object) raw() json.RawMessage {
	b, err := json.Marshal(o.input)
	if err != nil {
		return nil
	}
	return b
}

// look fetches the object a path names, from the org's own shard. A thing the engine
// does not hold is not the gate's to answer: the engine says 404.
func (g guard) look(c who, p path, run string) (object, bool, *refusal) {
	v := g.srv.View(tasks.Org(c.org))
	id := ""
	if len(p.rest) > 0 {
		id = p.rest[0]
	}
	switch p.kind {
	case "activities":
		if len(p.rest) < 2 {
			return object{}, false, nil
		}
		a, ok, err := v.DescribeActivity(p.ns, id, p.rest[1])
		if err != nil {
			return object{}, false, refused(http.StatusServiceUnavailable, "the engine cannot be read")
		}
		if !ok {
			return object{}, false, nil
		}
		o := object{queue: a.TaskQueue, typ: a.Type.Name, input: a.Input}
		if a.Status == "ACTIVITY_TASK_STATE_STARTED" {
			o.lease, o.claimant = a.LeaseToken, a.Identity
		}
		return o, true, nil
	case "workflows":
		wf, ok, err := v.DescribeWorkflow(p.ns, id, run)
		if err != nil {
			return object{}, false, refused(http.StatusServiceUnavailable, "the engine cannot be read")
		}
		if !ok {
			return object{}, false, nil
		}
		return object{queue: wf.TaskQueue, typ: wf.Type.Name, input: wf.Input}, true, nil
	}
	s, ok, err := v.DescribeSchedule(p.ns, id)
	if err != nil {
		return object{}, false, refused(http.StatusServiceUnavailable, "the engine cannot be read")
	}
	if !ok {
		return object{}, false, nil
	}
	typ := s.Action.WorkflowType.Name
	if s.Action.ActivityType.Name != "" {
		typ = s.Action.ActivityType.Name
	}
	return object{queue: s.Action.TaskQueue, typ: typ, input: s.Action.Input}, true, nil
}

// runs are the runs of a workflow a request may mean: the latest, the one its query
// names under either spelling, and for a reset the one its body names. Each is
// checked, because a workflow id can be reused and its runs sit on queues of their
// own.
func runs(w http.ResponseWriter, r *http.Request, p path) ([]string, []byte, *refusal) {
	out := []string{"", r.URL.Query().Get("runId"), r.URL.Query().Get("execution.runId")}
	var b []byte
	if p.kind == "workflows" && len(p.rest) == 2 && p.rest[1] == "reset" && r.Method == http.MethodPost {
		var ref *refusal
		if b, ref = body(w, r); ref != nil {
			return nil, nil, ref
		}
		var in struct {
			RunId string `json:"runId"`
		}
		_ = json.Unmarshal(b, &in)
		out = append(out, in.RunId)
	}
	return out, b, nil
}

// touch lets a request for work already in the engine through when its caller may
// touch that work, and answers 403 when not. A thing the engine does not hold is not
// the gate's to answer: the engine says 404. It answers whether to go on.
func (g guard) touch(w http.ResponseWriter, r *http.Request, c who, p path) bool {
	op := p.kind + "." + strings.ToLower(r.Method)
	ids, held, ref := runs(w, r, p)
	if ref != nil {
		refuse(w, ref)
		return false
	}
	v := newViewer(r.Context(), c)
	seen := map[string]bool{}
	for _, run := range ids {
		if seen[run] {
			continue
		}
		seen[run] = true
		o, found, ref := g.look(c, p, run)
		if ref == nil && found {
			if ref = v.may(o.queue, o.typ, o.raw()); ref != nil {
				record(r.Context(), c, op, o.queue, named(o.typ), grant{}, nil, ref)
			}
		}
		if ref != nil {
			refuse(w, ref)
			return false
		}
	}
	if held != nil {
		r.Body = io.NopCloser(bytes.NewReader(held))
	}
	return true
}

// serve lets a worker's report on work it claimed through, and nobody else's. It
// answers whether to go on. A report on a job for a machine is the claimant's: the
// principal that took the job, holding its lease. The engine checks a lease token only
// when one is sent, so a report that sends none would pass it, and a report that names a
// different identity than the claimant's is the engine's to refuse only on a job it is
// told is leased; the gate asks for both, here, and writes the claimant's identity into
// the report it forwards.
func (g guard) serve(w http.ResponseWriter, r *http.Request, c who, p path) bool {
	o, found, ref := g.look(c, p, "")
	if ref == nil && found {
		ref = serveQueue(r.Context(), c, p.kind+"."+p.rest[2], o.queue)
		if ref == nil {
			ref = entitled(r.Context(), c, o.queue, o.typ, o.raw())
		}
		if ref == nil {
			ref = g.claimant(w, r, c, o)
		}
	}
	if ref != nil {
		refuse(w, ref)
		return false
	}
	return true
}

// claimant checks that the report in r is the claimant's, on a job a machine's queue
// holds: the job is held, by the caller, and the report carries its lease. Work on an
// app's own queue, and a presence record, are the engine's own.
func (g guard) claimant(w http.ResponseWriter, r *http.Request, c who, o object) *refusal {
	if q, ok := classify(o.queue); !ok || q.shape == shapeOpen {
		return nil
	}
	b, ref := body(w, r)
	if ref != nil {
		return ref
	}
	var in struct {
		LeaseToken string `json:"leaseToken"`
	}
	if json.Unmarshal(b, &in) != nil {
		return refused(http.StatusBadRequest, "the report is not JSON")
	}
	switch {
	case o.lease == "":
		return refused(http.StatusConflict, "no worker holds that job")
	case o.claimant != c.user:
		return refused(http.StatusForbidden, "that job is held by another worker")
	case subtle.ConstantTimeCompare([]byte(in.LeaseToken), []byte(o.lease)) != 1:
		return refused(http.StatusForbidden, "a report on a job carries the lease it was taken under")
	}
	out, err := rebuild(b, map[string]any{"identity": c.user, "leaseToken": o.lease})
	if err != nil {
		return refused(http.StatusBadRequest, "the report is not JSON")
	}
	r.Body = io.NopCloser(bytes.NewReader(out))
	r.ContentLength = int64(len(out))
	r.TransferEncoding = nil
	r.Header.Set("Content-Length", strconv.Itoa(len(out)))
	return nil
}

// activities decides every verb on /activities.
func (g guard) activities(w http.ResponseWriter, r *http.Request, next http.Handler, c who, p path) {
	sub := p.rest
	switch {
	case len(sub) == 0 && r.Method == http.MethodPost:
		g.startActivity(w, r, next, c, p)
	case len(sub) == 0 && r.Method == http.MethodGet:
		g.list(w, r, next, c, "activities", func(row json.RawMessage) (string, string, json.RawMessage) {
			var a struct {
				Type      tasks.TypeRef   `json:"type"`
				TaskQueue string          `json:"taskQueue"`
				Input     json.RawMessage `json:"input"`
			}
			_ = json.Unmarshal(row, &a)
			return a.TaskQueue, a.Type.Name, a.Input
		})
	case len(sub) == 1 && sub[0] == "claim" && r.Method == http.MethodPost:
		g.claim(w, r, next, c, p)
	case len(sub) == 2 && r.Method == http.MethodGet,
		len(sub) == 3 && r.Method == http.MethodGet && sub[2] == "history",
		len(sub) == 3 && r.Method == http.MethodPost && sub[2] == "cancel":
		if g.touch(w, r, c, p) {
			next.ServeHTTP(w, r)
		}
	case len(sub) == 3 && r.Method == http.MethodPost && workerVerbs[sub[2]]:
		if g.serve(w, r, c, p) {
			next.ServeHTTP(w, r)
		}
	default:
		g.rest(w, r, next, c, p)
	}
}

// workerVerbs are what a worker reports a claimed activity with.
var workerVerbs = map[string]bool{"complete": true, "fail": true, "release": true, "heartbeat": true}

// workflows decides every verb on /workflows.
func (g guard) workflows(w http.ResponseWriter, r *http.Request, next http.Handler, c who, p path) {
	sub := p.rest
	switch {
	case len(sub) == 0 && r.Method == http.MethodPost,
		len(sub) == 1 && sub[0] == "signal-with-start" && r.Method == http.MethodPost:
		g.startWorkflow(w, r, next, c)
	case len(sub) == 0 && r.Method == http.MethodGet:
		g.list(w, r, next, c, "executions", func(row json.RawMessage) (string, string, json.RawMessage) {
			var wf struct {
				Type      tasks.TypeRef   `json:"type"`
				TaskQueue string          `json:"taskQueue"`
				Input     json.RawMessage `json:"input"`
			}
			_ = json.Unmarshal(row, &wf)
			return wf.TaskQueue, wf.Type.Name, wf.Input
		})
	case len(sub) >= 1 && sub[0] != "" && sub[0] != "signal-with-start":
		if g.touch(w, r, c, p) {
			next.ServeHTTP(w, r)
		}
	default:
		g.rest(w, r, next, c, p)
	}
}

// schedules decides every verb on /schedules.
func (g guard) schedules(w http.ResponseWriter, r *http.Request, next http.Handler, c who, p path) {
	sub := p.rest
	switch {
	case len(sub) == 0 && r.Method == http.MethodPost:
		g.startSchedule(w, r, next, c)
	case len(sub) == 0 && r.Method == http.MethodGet:
		g.list(w, r, next, c, "schedules", func(row json.RawMessage) (string, string, json.RawMessage) {
			var s struct {
				Action scheduleAction `json:"action"`
			}
			_ = json.Unmarshal(row, &s)
			typ := s.Action.WorkflowType.Name
			if s.Action.ActivityType.Name != "" {
				typ = s.Action.ActivityType.Name
			}
			return s.Action.TaskQueue, typ, s.Action.Input
		})
	case len(sub) == 1 && sub[0] != "" && r.Method == http.MethodPost:
		// An update states a new action, and that action is admitted as a create is.
		if g.touch(w, r, c, p) {
			g.startSchedule(w, r, next, c)
		}
	case len(sub) >= 1 && sub[0] != "":
		if g.touch(w, r, c, p) {
			next.ServeHTTP(w, r)
		}
	default:
		g.rest(w, r, next, c, p)
	}
}

// rest is everything else under a namespace. In a namespace a worker polls, state is
// changed by an org admin or by the verbs above, never by a verb this gate has not
// read: a batch that terminates other people's jobs, a namespace deleted from under
// the fleet. Reads, and every other namespace, are the engine's.
func (g guard) rest(w http.ResponseWriter, r *http.Request, next http.Handler, c who, p path) {
	if polled(p.ns) && !readOnly(r.Method) && !c.admin() {
		refuse(w, refused(http.StatusForbidden, "this namespace is the fleet's: changing it is an org admin's"))
		return
	}
	next.ServeHTTP(w, r)
}

// capture holds the engine's answer so a list can be cut down before it is sent.
type capture struct {
	h      http.Header
	status int
	buf    bytes.Buffer
}

func (c *capture) Header() http.Header { return c.h }

func (c *capture) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *capture) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.buf.Write(p)
}

// list answers a listing with the rows the caller may see. An answer nothing was cut
// from is the engine's bytes, untouched.
func (g guard) list(w http.ResponseWriter, r *http.Request, next http.Handler, c who, key string,
	read func(json.RawMessage) (rawQueue, typ string, input json.RawMessage)) {
	cp := &capture{h: http.Header{}}
	next.ServeHTTP(cp, r)
	out := cp.buf.Bytes()
	if cp.status == http.StatusOK {
		cut, changed, err := cutRows(out, key, newViewer(r.Context(), c), read)
		if err != nil {
			refuse(w, refused(http.StatusBadGateway, "the listing could not be read"))
			return
		}
		if changed {
			out = cut
		}
	}
	for k, v := range cp.h {
		w.Header()[k] = v
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(cp.status)
	_, _ = w.Write(out)
}

// cutRows is out without the rows under key that v does not let its caller touch.
func cutRows(out []byte, key string, v *viewer, read func(json.RawMessage) (string, string, json.RawMessage)) ([]byte, bool, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(out, &top); err != nil {
		return nil, false, err
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(top[key], &rows); err != nil {
		return nil, false, err
	}
	kept := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		q, typ, input := read(row)
		if v.may(q, typ, input) == nil {
			kept = append(kept, row)
		}
	}
	if len(kept) == len(rows) {
		return out, false, nil
	}
	top[key], _ = marshal(kept)
	cut, err := marshal(top)
	return cut, true, err
}

// frames is an event stream passed through frame by frame: a frame is written only
// when keep says so.
type frames struct {
	w    http.ResponseWriter
	buf  []byte
	keep func(frame []byte) bool
}

// maxFrame bounds a frame held while it is read.
const maxFrame = 4 << 20

func (f *frames) Header() http.Header { return f.w.Header() }

func (f *frames) WriteHeader(status int) { f.w.WriteHeader(status) }

func (f *frames) Flush() {
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
}

func (f *frames) Write(p []byte) (int, error) {
	f.buf = append(f.buf, p...)
	for {
		i := bytes.Index(f.buf, []byte("\n\n"))
		if i < 0 {
			break
		}
		frame := f.buf[:i+2]
		if f.keep(frame) {
			if _, err := f.w.Write(frame); err != nil {
				return 0, err
			}
		}
		f.buf = f.buf[i+2:]
	}
	if len(f.buf) > maxFrame {
		return 0, errors.New("an event frame is too large")
	}
	return len(p), nil
}

// events is the engine's event stream with the events the caller may not see taken out.
// An activity's event carries its whole row, input and lease included, so a member who
// watched the stream would read every other member's commands.
func (g guard) events(w http.ResponseWriter, r *http.Request, next http.Handler, c who) {
	v := newViewer(r.Context(), c)
	next.ServeHTTP(&frames{w: w, keep: func(frame []byte) bool { return g.seen(v, frame) }}, r)
}

// seen is whether v's caller may be shown one frame of the stream. A frame that is not
// an event (the hello line), and an event that is not about a job, is shown; an event
// that cannot be read, or whose job cannot be found, is not: a frame about work the
// engine no longer holds, or holds under a name the stream did not give, says what it
// carried to nobody it could not be checked for. An org admin sees all.
func (g guard) seen(v *viewer, frame []byte) bool {
	c := v.w
	var data []byte
	for _, line := range bytes.Split(frame, []byte("\n")) {
		if d, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
			data = d
		}
	}
	if data == nil {
		return true
	}
	var ev struct {
		Kind       string          `json:"kind"`
		Namespace  string          `json:"namespace"`
		WorkflowID string          `json:"workflow_id"`
		RunID      string          `json:"run_id"`
		ScheduleID string          `json:"schedule_id"`
		Data       json.RawMessage `json:"data"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return false
	}
	var d struct {
		TaskQueue string          `json:"taskQueue"`
		Type      tasks.TypeRef   `json:"type"`
		Input     json.RawMessage `json:"input"`
		Action    *scheduleAction `json:"action"`
	}
	_ = json.Unmarshal(ev.Data, &d)
	o := object{queue: d.TaskQueue, typ: d.Type.Name, input: d.Input}
	if d.Action != nil && d.Action.TaskQueue != "" {
		o = object{queue: d.Action.TaskQueue, typ: cmp.Or(d.Action.ActivityType.Name, d.Action.WorkflowType.Name), input: d.Action.Input}
	}
	if o.queue == "" {
		// The event does not say what it is about; the engine does.
		var looks []path
		switch kind, _, _ := strings.Cut(ev.Kind, "."); kind {
		case "activity":
			looks = []path{{ns: ev.Namespace, kind: "activities", rest: []string{ev.WorkflowID, ev.RunID}}, {ns: ev.Namespace, kind: "workflows", rest: []string{ev.WorkflowID}}}
		case "workflow":
			looks = []path{{ns: ev.Namespace, kind: "workflows", rest: []string{ev.WorkflowID}}}
		case "schedule":
			looks = []path{{ns: ev.Namespace, kind: "schedules", rest: []string{ev.ScheduleID}}}
		}
		for _, p := range looks {
			found, ok, ref := g.look(c, p, ev.RunID)
			if ref != nil {
				return false
			}
			if ok {
				o = found
				break
			}
		}
		if o.queue == "" {
			// An event that is not about a job is shown; one about a job the engine cannot
			// show is not.
			return len(looks) == 0 || c.admin()
		}
	}
	return v.may(o.queue, o.typ, o.raw()) == nil
}

// mcp decides every tool the engine offers. The two that start work are admitted as
// their HTTP routes are; the ones that read, signal, cancel or terminate a workflow, or
// pause a schedule, are decided on the object they name as touch decides it, and the
// two listings are cut as the HTTP listings are; the two that read namespaces carry no
// work. A tool this file does not name is refused, so a tool the engine adds is nobody's
// until it is decided here (TestEveryEngineRouteIsDecidedBeforeTheEngine reads the
// engine's own catalogue). The envelope is read as the engine reads it — params through
// a generic value and back, so that a repeated or re-cased key resolves the way it does
// there — and a call that starts work is rebuilt from what was decided on.
func (g guard) mcp(w http.ResponseWriter, r *http.Request, next http.Handler, c who) {
	if r.Method != http.MethodPost {
		next.ServeHTTP(w, r)
		return
	}
	b, ref := body(w, r)
	if ref != nil {
		refuse(w, ref)
		return
	}
	var env struct {
		JSONRPC string `json:"jsonrpc"`
		ID      any    `json:"id,omitempty"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}
	if json.NewDecoder(bytes.NewReader(b)).Decode(&env) != nil || env.Method != "tools/call" {
		forward(w, r, next, b)
		return
	}
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	params, _ := json.Marshal(env.Params)
	_ = json.Unmarshal(params, &p)
	str := func(k string) string { s, _ := p.Arguments[k].(string); return s }
	ns := str("namespace")
	if ns == "" {
		ns = "default"
	}
	var types []string
	switch p.Name {
	case "start_workflow":
		types = named(str("workflow_type"))
	case "create_schedule":
		types = named(str("workflow_type"), str("activity_type"))
	case "list_namespaces", "describe_namespace":
		forward(w, r, next, b)
		return
	case "describe_workflow", "signal_workflow", "cancel_workflow", "terminate_workflow", "pause_schedule",
		"list_workflows", "list_schedules":
		g.mcpOn(w, r, next, c, b, p.Name, ns, str("workflow_id"), str("schedule_id"), str("run_id"))
		return
	default:
		refuse(w, refused(http.StatusForbidden, "that tool is not one this gate has decided"))
		return
	}
	queueName := str("task_queue")
	raw, _ := json.Marshal(p.Arguments["input"])
	if p.Arguments["input"] == nil {
		raw = nil
	}
	input, changed, ref := admit(r.Context(), c, "mcp."+p.Name, queueName, raw, types...)
	if ref != nil {
		refuse(w, ref)
		return
	}
	if changed {
		var in any
		if err := json.Unmarshal(input, &in); err != nil {
			refuse(w, errAmbiguous)
			return
		}
		args := map[string]any{}
		for k, v := range p.Arguments {
			args[k] = v
		}
		args["input"] = in
		out, err := marshal(map[string]any{
			"jsonrpc": env.JSONRPC, "id": env.ID, "method": "tools/call",
			"params": map[string]any{"name": p.Name, "arguments": args},
		})
		if err != nil {
			refuse(w, errAmbiguous)
			return
		}
		b = out
	}
	forward(w, r, next, b)
}

// mcpOn decides a tool that reads or changes work already in the engine, or lists it.
// In a namespace a worker polls it is an org admin's, as every verb that is not decided
// on its object is; anywhere, a tool naming a workflow or a schedule is decided on that
// object as the HTTP route for it is, in every run it may mean, and a listing is cut to
// what its caller may see.
func (g guard) mcpOn(w http.ResponseWriter, r *http.Request, next http.Handler, c who, b []byte, tool, ns, workflow, schedule, run string) {
	if polled(ns) && !c.admin() {
		refuse(w, refused(http.StatusForbidden, "this namespace is the fleet's: an org admin works in it"))
		return
	}
	switch tool {
	case "list_workflows":
		g.cutList(w, r, next, c, b, "executions", func(row json.RawMessage) (string, string, json.RawMessage) {
			var wf struct {
				Type      tasks.TypeRef   `json:"type"`
				TaskQueue string          `json:"taskQueue"`
				Input     json.RawMessage `json:"input"`
			}
			_ = json.Unmarshal(row, &wf)
			return wf.TaskQueue, wf.Type.Name, wf.Input
		})
		return
	case "list_schedules":
		g.cutList(w, r, next, c, b, "schedules", func(row json.RawMessage) (string, string, json.RawMessage) {
			var s struct {
				Action scheduleAction `json:"action"`
			}
			_ = json.Unmarshal(row, &s)
			typ := s.Action.WorkflowType.Name
			if s.Action.ActivityType.Name != "" {
				typ = s.Action.ActivityType.Name
			}
			return s.Action.TaskQueue, typ, s.Action.Input
		})
		return
	}
	kind, id, runs := "workflows", workflow, []string{"", run}
	if tool == "pause_schedule" {
		kind, id, runs = "schedules", schedule, []string{""}
	}
	v := newViewer(r.Context(), c)
	for _, run := range runs {
		o, found, ref := g.look(c, path{ns: ns, kind: kind, rest: []string{id}}, run)
		if ref == nil && found {
			if ref = v.may(o.queue, o.typ, o.raw()); ref != nil {
				record(r.Context(), c, "mcp."+tool, o.queue, named(o.typ), grant{}, nil, ref)
			}
		}
		if ref != nil {
			refuse(w, ref)
			return
		}
	}
	forward(w, r, next, b)
}

// cutList is a listing tool's answer with the rows under key that its caller may not
// see taken out. The engine answers a tool call with its JSON in the text of the
// result's content, so the rows are cut there; an answer that cannot be read is
// refused, never passed on whole.
func (g guard) cutList(w http.ResponseWriter, r *http.Request, next http.Handler, c who, b []byte, key string,
	read func(json.RawMessage) (rawQueue, typ string, input json.RawMessage)) {
	cp := &capture{h: http.Header{}}
	forward(cp, r, next, b)
	out := cp.buf.Bytes()
	if cp.status == http.StatusOK {
		cut, err := cutResult(out, key, newViewer(r.Context(), c), read)
		if err != nil {
			refuse(w, refused(http.StatusBadGateway, "the listing could not be read"))
			return
		}
		out = cut
	}
	for k, v := range cp.h {
		w.Header()[k] = v
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(cmp.Or(cp.status, http.StatusOK))
	_, _ = w.Write(out)
}

// cutResult is a tool call's answer with every row under key, in the JSON its content
// carries as text, that v does not let its caller touch taken out.
func cutResult(out []byte, key string, v *viewer, read func(json.RawMessage) (string, string, json.RawMessage)) ([]byte, error) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(out, &env); err != nil {
		return nil, err
	}
	if _, failed := env["error"]; failed {
		return out, nil
	}
	var res map[string]json.RawMessage
	if err := json.Unmarshal(env["result"], &res); err != nil {
		return nil, err
	}
	var content []map[string]any
	if err := json.Unmarshal(res["content"], &content); err != nil {
		return nil, err
	}
	for _, item := range content {
		text, ok := item["text"].(string)
		if !ok {
			continue
		}
		cut, _, err := cutRows([]byte(text), key, v, read)
		if err != nil {
			return nil, err
		}
		item["text"] = string(cut)
	}
	var err error
	if res["content"], err = marshal(content); err != nil {
		return nil, err
	}
	if env["result"], err = marshal(res); err != nil {
		return nil, err
	}
	return marshal(env)
}
