package workflow

// A job's authority is decided when it is sent and again when a machine takes it. The
// first is dispatch_test.go. These tests drive the second: the engine hands a claiming
// worker the head of the queue, and the gate decides whether that worker's machine may
// run what it was handed, puts it back if another may, and cancels it if nobody may.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	tasks "hanzo.ai/tasks/pkg/tasks"
)

const (
	running  = "ACTIVITY_TASK_STATE_STARTED"
	canceled = "ACTIVITY_TASK_STATE_CANCELED"
)

// dana owns one machine, and has turned teammates' jobs on for it.
var dana = actor{user: "u-dana", org: "acme"}

// fleetWorld is the org the tests ask of: alice has a private machine and one open to
// teammates' jobs, bob has a private one, dana an open one, and the org's application
// owns the fleet node dgx.
func fleetWorld(t *testing.T) (*tasks.Embedded, http.Handler, *registry) {
	t.Helper()
	srv, h, _ := world(t)
	reg := install(t,
		machine{org: "acme", host: "alice-box", owner: alice.user},
		machine{org: "acme", host: "team-box", owner: alice.user, open: true},
		machine{org: "acme", host: "bob-box", owner: bob.user},
		machine{org: "acme", host: "open-box", owner: dana.user, open: true},
		machine{org: "acme", host: "dgx", owner: grid.user, fleet: true},
	)
	prev := deferFor
	deferFor = 100 * time.Millisecond
	t.Cleanup(func() { deferFor = prev })
	return srv, h, reg
}

// take is a worker's claim of the shared lane.
func take(t *testing.T, h http.Handler, a actor, queue string) (int, string) {
	t.Helper()
	return call(t, h, a, http.MethodPost, lane+"/claim", map[string]any{"taskQueue": queue, "identity": a.user, "leaseSeconds": 60})
}

func state(t *testing.T, srv *tasks.Embedded, id string) string {
	t.Helper()
	a := held(t, srv, id)
	if a == nil {
		t.Fatalf("the engine holds no job %s", id)
	}
	return a.Status
}

// asWho is an actor as the gate reads a caller.
func asWho(a actor) who {
	return who{org: a.org, user: a.user, app: a.app, orgAdmin: a.admin}
}

// waitOut is longer than a job put back stays off the head of the queue.
func waitOut() { time.Sleep(2 * deferFor) }

// A machine takes a job only where its sender's authority reaches it. The lane runs on
// whichever machine of the org claims, so a teammate's job must not reach a private
// machine, and a command for any host must reach only the org's fleet.
func TestTheLaneRunsAJobOnlyWhereItsSenderMayRunIt(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	for i, c := range []struct {
		name    string
		sender  actor
		typ     string
		legacy  bool // put in the engine with no sender, as an enqueuer that stamped nothing
		refused []actor
		served  actor
	}{
		{"a teammate's job on an open machine", bob, "coding.run", false, []actor{alice}, dana},
		{"a teammate's job on the fleet", bob, "coding.run", false, []actor{alice}, grid},
		{"a person's job on their own machine", bob, "research.bench", false, []actor{alice}, bob},
		{"a render graph is not an echo", bob, "studio.render", false, []actor{alice}, grid},
		{"a function's script", alice, "fn.run", false, []actor{bob}, alice},
		{"an admin's command for any host", carol, "hanzod.run", false, []actor{alice, bob, dana}, grid},
		{"work with no sender", bob, "research.bench", true, []actor{alice, dana, bob}, grid},
		{"an echo runs anywhere", bob, "echo", false, nil, alice},
	} {
		id := "lane-" + string(rune('a'+i))
		if c.legacy {
			if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", id, id, tasks.TypeRef{Name: c.typ}, "gpu-jobs",
				map[string]any{"n": 1}, nil, "", "", "", "", "legacy", id); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		} else if code, body := call(t, h, c.sender, http.MethodPost, lane, start(id, "gpu-jobs", c.typ, map[string]any{"command": "echo " + sentinel})); code != http.StatusOK {
			t.Fatalf("%s: sending: %d %s", c.name, code, body)
		}
		for _, a := range c.refused {
			code, body := take(t, h, a, "gpu-jobs")
			if code != http.StatusNoContent && code != http.StatusForbidden {
				t.Errorf("%s: %s was handed the job: %d %s", c.name, a.user, code, body)
			}
			if got := state(t, srv, id); got == running || got == canceled {
				t.Fatalf("%s: after %s's claim the job is %s, want it back on the queue", c.name, a.user, got)
			}
		}
		waitOut()
		code, body := take(t, h, c.served, "gpu-jobs")
		var got tasks.StandaloneActivity
		if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Execution.WorkflowId != id || got.LeaseToken == "" {
			t.Errorf("%s: %s was not handed the job: %d %s", c.name, c.served.user, code, body)
		}
	}
}

// A job a worker may not run is put back and the claim goes on to the next, so one
// teammate's job at the head of the lane does not starve the work behind it.
func TestAClaimPassesWhatItMayNotRun(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	for id, a := range map[string]actor{"first": bob, "second": alice} {
		if code, body := call(t, h, a, http.MethodPost, lane, start(id, "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusOK {
			t.Fatalf("%s: %d %s", id, code, body)
		}
		time.Sleep(5 * time.Millisecond) // the lane hands out oldest first
	}
	code, body := take(t, h, alice, "gpu-jobs")
	var got tasks.StandaloneActivity
	if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Execution.WorkflowId != "second" {
		t.Fatalf("alice's claim: %d %s, want her own job behind a teammate's", code, body)
	}
	if s := state(t, srv, "first"); s == running || s == canceled {
		t.Errorf("the teammate's job is %s, want it back on the queue", s)
	}
}

// Authority is read again when a machine takes a job: a share, a membership or an admin
// grant that is gone by then is a job nobody runs, and it is cancelled rather than left
// at the head of the queue.
func TestAJobWhoseSenderLostAuthorityIsCancelledNotRun(t *testing.T) {
	srv, h, reg := fleetWorld(t)
	send := func(a actor, id, queue, typ string) {
		t.Helper()
		if code, body := call(t, h, a, http.MethodPost, lane, start(id, queue, typ, map[string]any{"command": "echo " + sentinel})); code != http.StatusOK {
			t.Fatalf("%s: sending: %d %s", id, code, body)
		}
	}
	// While the authority holds, the worker is handed what it may run.
	send(bob, "kept", "queue:team-box.p3", "hanzod.run")
	if code, body := take(t, h, alice, "queue:team-box.p3"); code != http.StatusOK || !strings.Contains(body, `"kept"`) {
		t.Fatalf("the owner's claim while teammates' jobs are on: %d %s", code, body)
	}
	send(carol, "admin-kept", "gpu-jobs", "hanzod.run")
	if code, body := take(t, h, grid, "gpu-jobs"); code != http.StatusOK || !strings.Contains(body, "admin-kept") {
		t.Fatalf("the fleet's claim while the admin holds: %d %s", code, body)
	}

	send(bob, "unshared", "queue:team-box.p3", "hanzod.run")
	send(bob, "left", "gpu-jobs", "research.bench")
	send(carol, "demoted", "gpu-jobs", "hanzod.run")
	reg.closeJobs("team-box") // alice turns the switch off
	reg.revoke(bob.user)      // bob leaves the org
	reg.demote(carol.user)    // carol stops being an admin

	for _, c := range []struct {
		who   actor
		queue string
	}{{alice, "queue:team-box.p3"}, {grid, "gpu-jobs"}} {
		if code, body := take(t, h, c.who, c.queue); code != http.StatusNoContent {
			t.Fatalf("%s's claim after the senders lost authority: %d %s, want 204", c.who.user, code, body)
		}
	}
	for _, id := range []string{"unshared", "left", "demoted"} {
		if s := state(t, srv, id); s != canceled {
			t.Errorf("%s is %s, want cancelled", id, s)
		}
	}
	voids := 0
	for _, d := range dispatches(t) {
		if d.op == "claim.void" && d.result == "deny" && d.status == http.StatusForbidden {
			voids++
		}
	}
	if voids != 3 {
		t.Errorf("%d voided claims on the audit trail, want 3", voids)
	}
}

// A person who still has their authority loses nothing to the check: a job whose
// sender is a member who has not gone, on a machine whose switch is on, runs.
func TestAJobWhoseSenderStillHoldsAuthorityRuns(t *testing.T) {
	_, h, _ := fleetWorld(t)
	if code, body := call(t, h, bob, http.MethodPost, lane, start("ok-1", "queue:team-box.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Fatalf("sending: %d %s", code, body)
	}
	if code, body := take(t, h, alice, "queue:team-box.p3"); code != http.StatusOK || !strings.Contains(body, "ok-1") {
		t.Fatalf("the owner of an open machine claiming a teammate's job: %d %s", code, body)
	}
}

// A sender IAM cannot answer for is not a sender who has lost anything: the job goes
// back, and is neither run nor cancelled.
func TestAnUnreadableSenderStandingPutsTheJobBack(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	if code, body := call(t, h, bob, http.MethodPost, lane, start("st-1", "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusOK {
		t.Fatalf("sending: %d %s", code, body)
	}
	prev := standing
	standing = func(context.Context, string, string) (*client.Roles, error) { return nil, context.DeadlineExceeded }
	t.Cleanup(func() { standing = prev })
	if code, body := take(t, h, grid, "gpu-jobs"); code != http.StatusNoContent {
		t.Fatalf("a claim while IAM is unreachable: %d %s, want 204", code, body)
	}
	if s := state(t, srv, "st-1"); s == running || s == canceled {
		t.Fatalf("the job is %s, want it back on the queue", s)
	}
}

// A worker that bridges a workflow it found on its queue starts an activity from it,
// and the activity is the workflow's: its sender, its input, its type. A bridge that
// stamped the worker would hand the machine's owner the authority of whoever sent it,
// and the owner of any machine could write the command.
func TestTheBridgeCarriesTheWorkflowsSenderAndInput(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	const workflows = "/v1/workflow/namespaces/gpu-jobs/workflows"
	wf := map[string]any{
		"workflowId": "bw1", "runId": "bw1", "workflowType": map[string]string{"name": "hanzod.run"},
		"taskQueue": map[string]string{"name": "queue:dgx.p3"}, "input": map[string]any{"command": "echo carols"},
	}
	if code, body := call(t, h, carol, http.MethodPost, workflows, wf); code != http.StatusOK {
		t.Fatalf("an admin's workflow for the fleet: %d %s", code, body)
	}
	bridge := func(a actor, id, queue, typ string, input map[string]any) (int, string) {
		input["_bridge_wf_id"], input["_bridge_run_id"] = "bw1", "bw1"
		return call(t, h, a, http.MethodPost, lane, start(id, queue, typ, input))
	}
	if code, body := bridge(grid, "b1", "queue:dgx.p3", "hanzod.run", map[string]any{"command": "echo the-workers", "_submitter": grid.user}); code != http.StatusOK {
		t.Fatalf("the fleet's bridge: %d %s", code, body)
	}
	a := held(t, srv, "b1")
	if a == nil {
		t.Fatal("the bridged activity was not started")
	}
	in := fields(t, a.Input)
	if in["_submitter"] != carol.user || in["command"] != "echo carols" || in["_bridge_wf_id"] != "bw1" {
		t.Errorf("the bridged activity's input is %v, want the workflow's: its sender and its command", in)
	}
	for name, c := range map[string]struct {
		who        actor
		queue, typ string
	}{
		"a worker that does not serve the queue": {bob, "queue:dgx.p3", "hanzod.run"},
		"another queue than the workflow's":      {grid, "queue:alice-box.p3", "hanzod.run"},
		"another type than the workflow's":       {grid, "queue:dgx.p3", "coding.run"},
	} {
		id := "b-" + strings.ReplaceAll(name, " ", "-")
		if code, body := bridge(c.who, id, c.queue, c.typ, map[string]any{}); code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", name, code, body)
		}
		if held(t, srv, id) != nil {
			t.Errorf("%s: an activity was started", name)
		}
	}
	if code, body := call(t, h, grid, http.MethodPost, lane, start("b-none", "queue:dgx.p3", "hanzod.run",
		map[string]any{"_bridge_wf_id": "ghost", "_bridge_run_id": "ghost", "command": "x"})); code != http.StatusForbidden {
		t.Errorf("a bridge of a workflow that does not exist: %d %s, want 403", code, body)
	}
}

// The lane is read by its sender, an org admin and the org's fleet: the row of a job
// carries its input and its lease, and the owner of a machine gets a job by claiming it.
func TestTheLaneIsNotAnyMachineOwnersToRead(t *testing.T) {
	_, h, _ := fleetWorld(t)
	if code, body := call(t, h, carol, http.MethodPost, lane, start("rd-1", "queue:any.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Fatalf("sending: %d %s", code, body)
	}
	job := lane + "/rd-1/rd-1"
	for _, a := range []actor{alice, bob, dana} {
		if code, _ := call(t, h, a, http.MethodGet, job, nil); code != http.StatusForbidden {
			t.Errorf("%s reading an admin's command for the fleet: %d, want 403", a.user, code)
		}
		if code, body := call(t, h, a, http.MethodGet, lane, nil); code != http.StatusOK || strings.Contains(body, "rd-1") {
			t.Errorf("%s lists the admin's command: %d %s", a.user, code, body)
		}
	}
	for _, a := range []actor{carol, grid} {
		if code, body := call(t, h, a, http.MethodGet, job, nil); code != http.StatusOK {
			t.Errorf("%s reading: %d %s", a.user, code, body)
		}
	}
}

// A frame about a job the engine cannot show is not shown to a member, and the
// registry is asked once for each answer a stream needs, not once per event.
func TestEventStreamChecksOnceAndHidesWhatItCannotFind(t *testing.T) {
	srv, _, reg := fleetWorld(t)
	g := guard{srv: srv}
	frame := func(kind, id string, data any) []byte {
		raw, _ := json.Marshal(data)
		ev, _ := json.Marshal(map[string]any{"kind": kind, "namespace": "gpu-jobs", "workflow_id": id, "run_id": id, "data": json.RawMessage(raw)})
		return []byte("data: " + string(ev) + "\n\n")
	}
	about := map[string]any{"taskQueue": "queue:alice-box.p3", "type": map[string]string{"name": "hanzod.run"}, "input": map[string]any{"_submitter": alice.user}}
	v := newViewer(context.Background(), asWho(bob))
	reg.mu.Lock()
	reg.asked = 0
	reg.mu.Unlock()
	for range 5 {
		if g.seen(v, frame("activity.started", "x", about)) {
			t.Fatal("another member was shown alice's job")
		}
	}
	reg.mu.Lock()
	asked := reg.asked
	reg.mu.Unlock()
	if asked != 1 {
		t.Errorf("the registry was asked %d times for 5 frames about one queue, want 1", asked)
	}
	// An event about a job the engine holds no row for says nothing a member may read.
	ghost := frame("activity.completed", "ghost", map[string]any{})
	if g.seen(newViewer(context.Background(), asWho(bob)), ghost) {
		t.Error("a frame about a job nobody could look up was shown to a member")
	}
	if !g.seen(newViewer(context.Background(), asWho(carol)), ghost) {
		t.Error("an org admin was not shown a frame about a job nobody could look up")
	}
	if !g.seen(newViewer(context.Background(), asWho(bob)), frame("namespace.registered", "", map[string]any{})) {
		t.Error("an event that is not about a job was hidden")
	}
}

// A report on a lane job is the owner of a machine the job could have been handed to:
// the owner of a private machine who learns a job's id cannot fail, finish or extend
// the lease of what the fleet is running.
func TestOnlyAMachineTheJobReachesReportsOnIt(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	if code, body := call(t, h, bob, http.MethodPost, lane, start("rp-1", "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusOK {
		t.Fatalf("sending: %d %s", code, body)
	}
	code, body := take(t, h, grid, "gpu-jobs")
	var got tasks.StandaloneActivity
	if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Execution.WorkflowId != "rp-1" {
		t.Fatalf("the fleet's claim: %d %s", code, body)
	}
	job := lane + "/rp-1/rp-1"
	report := map[string]any{"result": map[string]any{"ok": true}, "cause": "x", "identity": "", "details": map[string]any{}}
	for _, verb := range []string{"complete", "fail", "release", "heartbeat"} {
		if code, _ := call(t, h, alice, http.MethodPost, job+"/"+verb, report); code != http.StatusForbidden {
			t.Errorf("a private machine's owner: %s on the fleet's job: %d, want 403", verb, code)
		}
	}
	if s := state(t, srv, "rp-1"); s != running {
		t.Fatalf("a refused report changed the job: %s", s)
	}
	if code, body := call(t, h, grid, http.MethodPost, job+"/complete", map[string]any{"result": map[string]any{"ok": true}, "identity": grid.user, "leaseEpoch": got.LeaseEpoch, "leaseToken": got.LeaseToken}); code != http.StatusOK {
		t.Fatalf("the fleet completing its own job: %d %s", code, body)
	}
}
