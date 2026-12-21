package workflow

// A job's authority is decided when it is sent and again when a machine takes it. The
// first is dispatch_test.go. These tests drive the second: the engine hands a claiming
// worker the head of the queue, and the gate decides whether that worker's machine may
// run what it was handed, puts it back if another may, and cancels it if nobody may. The
// sender it decides on is the one the gate sealed, never one a row says of itself.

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

var (
	// dana owns one machine, and has turned teammates' jobs on for it.
	dana = actor{user: "u-dana", org: "acme"}
	// grid2 is a second application that linked a second fleet node.
	grid2 = actor{user: "app:acme/hanzo-grid-two", org: "acme", app: true}
)

// fleetWorld is the org the tests ask of: alice has a private machine and one open to
// teammates' jobs, bob has a private one, dana an open one, carol (an org admin) one, and
// the org's applications own the fleet nodes dgx and dgx2.
func fleetWorld(t *testing.T) (*tasks.Embedded, http.Handler, *registry) {
	t.Helper()
	srv, h, _ := world(t)
	reg := install(t,
		machine{org: "acme", host: "alice-box", owner: alice.user},
		machine{org: "acme", host: "team-box", owner: alice.user, open: true},
		machine{org: "acme", host: "bob-box", owner: bob.user},
		machine{org: "acme", host: "open-box", owner: dana.user, open: true},
		machine{org: "acme", host: "carol-box", owner: carol.user},
		machine{org: "acme", host: "dgx", owner: grid.user, fleet: true},
		machine{org: "acme", host: "dgx2", owner: grid2.user, fleet: true},
	)
	prev := deferFor
	deferFor = 100 * time.Millisecond
	t.Cleanup(func() { deferFor = prev })
	return srv, h, reg
}

// claimant is the identity a's worker claims the shared lane under: the id of its machine
// once the registry issued it one, and its name until then.
func claimant(t *testing.T, a actor) string {
	t.Helper()
	devs, err := hostsOf(context.Background(), a.org, a.user, "", a.user)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) > 0 {
		return devs[0].ID
	}
	return a.user
}

// take is a worker's claim of the shared lane.
func take(t *testing.T, h http.Handler, a actor, queue string) (int, string) {
	t.Helper()
	return call(t, h, a, http.MethodPost, lane+"/claim", map[string]any{"taskQueue": queue, "identity": claimant(t, a), "leaseSeconds": 60})
}

// handed is the activity a 200 claim answers with.
func handed(t *testing.T, body string) tasks.StandaloneActivity {
	t.Helper()
	var got tasks.StandaloneActivity
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("a claim's answer %s: %v", body, err)
	}
	return got
}

func state(t *testing.T, srv *tasks.Embedded, id string) string {
	t.Helper()
	a := held(t, srv, id)
	if a == nil {
		t.Fatalf("the engine holds no job %s", id)
	}
	return a.Status
}

// plant puts a job in the engine as a writer that never passed the gate would: with
// whatever input it likes, and no seal unless the input carries one.
func plant(t *testing.T, srv *tasks.Embedded, id, queue, typ string, input any) {
	t.Helper()
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", id, id, tasks.TypeRef{Name: typ}, queue,
		input, nil, "", "", "", "", "planted", id); err != nil {
		t.Fatalf("planting %s: %v", id, err)
	}
}

// asWho is an actor as the gate reads a caller.
func asWho(a actor) who {
	return who{org: a.org, user: a.user, app: a.app, orgAdmin: a.admin}
}

// until waits for a job that was put back to be at the head of the queue again.
func until(t *testing.T, srv *tasks.Embedded, id string) {
	t.Helper()
	a := held(t, srv, id)
	if a == nil || a.NotBefore == "" {
		return
	}
	if nb, err := time.Parse(time.RFC3339Nano, a.NotBefore); err == nil {
		time.Sleep(time.Until(nb) + 20*time.Millisecond)
	}
}

// A machine takes a job only where its sender's authority reaches it. The lane runs on
// whichever machine of the org claims: any authenticated org member may submit to the
// org lane (`gpu-jobs`, `queue:any.p1..p4`), and the job runs on the sender's own
// machine or the org's fleet — never on another member's private laptop or a machine
// opened only for direct teammate dispatch.
func TestTheLaneRunsAJobOnlyWhereItsSenderMayRunIt(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	for i, c := range []struct {
		name    string
		sender  actor
		typ     string
		refused []actor
		served  actor
	}{
		{"an admin's coding job on their own machine", carol, "coding.run", []actor{alice, bob, dana}, carol},
		{"an admin's job on the fleet", carol, "research.bench", []actor{alice, dana, bob}, grid},
		{"a member's benchmark on the fleet", bob, "research.bench", []actor{alice, dana}, grid},
		{"a member's inference job on the fleet", alice, "engine.serve", []actor{bob, dana}, grid2},
		{"a member's render graph on the fleet", bob, "studio.render", []actor{alice, dana}, grid2},
		{"a member's function on the fleet", alice, "fn.run", []actor{bob, dana}, grid},
		{"a member's command on the fleet", bob, "hanzod.run", []actor{alice, dana}, grid},
		{"an echo runs anywhere", bob, "echo", nil, alice},
	} {
		id := "lane-" + string(rune('a'+i))
		if code, body := call(t, h, c.sender, http.MethodPost, lane, start(id, "gpu-jobs", c.typ, map[string]any{"command": "echo " + sentinel})); code != http.StatusOK {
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
			until(t, srv, id)
		}
		code, body := take(t, h, c.served, "gpu-jobs")
		if code != http.StatusOK {
			t.Errorf("%s: %s was not handed the job: %d %s", c.name, c.served.user, code, body)
			continue
		}
		if got := handed(t, body); got.Execution.WorkflowId != id || got.LeaseToken == "" {
			t.Errorf("%s: %s was handed %s: %s", c.name, c.served.user, got.Execution.WorkflowId, body)
		}
		if c.typ != "echo" {
			var v struct {
				Vouched map[string]string `json:"vouched"`
			}
			if err := json.Unmarshal([]byte(body), &v); err != nil || v.Vouched["submitter"] != c.sender.user || v.Vouched["org"] != c.sender.org {
				t.Errorf("%s: vouched = %v (%v), want submitter=%q org=%q", c.name, v.Vouched, err, c.sender.user, c.sender.org)
			}
		}
	}
}

// Any authenticated human member of the org may submit inference, training, benchmark,
// or compute jobs to the org's shared lane (`gpu-jobs`); applications and cross-org
// SuperAdmins without membership in the org are still refused.
func TestOrgMembersMaySubmitToTheLaneWhileAppsAreRefused(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	for _, typ := range []string{"hanzod.run", "gen.run", "coding.run", "bot.run", "team.task", "studio.render",
		"engine.serve", "research.bench", "research.tick", "fn.run", "anything.else", "FleetDispatchWorkflow"} {
		for _, a := range []actor{grid, root} {
			if code, body := call(t, h, a, http.MethodPost, lane, start("deny-"+a.user+"-"+typ, "gpu-jobs", typ, map[string]any{"n": 1})); code != http.StatusForbidden {
				t.Errorf("%s sending %s to the lane: %d %s, want 403", a.user, typ, code, body)
			}
		}
		for _, a := range []actor{alice, carol} {
			if code, body := call(t, h, a, http.MethodPost, lane, start(a.user+"-"+typ, "gpu-jobs", typ, map[string]any{"n": 1})); code != http.StatusOK {
				t.Errorf("%s sending %s to the lane: %d %s, want 200", a.user, typ, code, body)
			}
		}
	}
	if held(t, srv, "deny-"+grid.user+"-coding.run") != nil {
		t.Error("a refused job is in the engine")
	}
	if code, body := call(t, h, alice, http.MethodPost, lane, start("e-1", "gpu-jobs", "echo", map[string]any{"n": 1})); code != http.StatusOK {
		t.Errorf("an echo to the lane: %d %s", code, body)
	}
}

// A job a worker may not run is put back and the claim goes on to the next, so one
// admin's job at the head of the lane does not starve the work behind it.
func TestAClaimPassesWhatItMayNotRun(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	for id, c := range map[string]struct {
		a   actor
		typ string
	}{"first": {carol, "research.bench"}, "second": {bob, "echo"}} {
		if code, body := call(t, h, c.a, http.MethodPost, lane, start(id, "gpu-jobs", c.typ, map[string]any{"n": 1})); code != http.StatusOK {
			t.Fatalf("%s: %d %s", id, code, body)
		}
		time.Sleep(5 * time.Millisecond) // the lane hands out oldest first
	}
	code, body := take(t, h, alice, "gpu-jobs")
	if got := handed(t, body); code != http.StatusOK || got.Execution.WorkflowId != "second" {
		t.Fatalf("alice's claim: %d %s, want the echo behind the admin's job", code, body)
	}
	if s := state(t, srv, "first"); s == running || s == canceled {
		t.Errorf("the admin's job is %s, want it back on the queue", s)
	}
}

// A job put back waits longer each time it is, so one nobody here may run leaves the head
// of the queue instead of coming round every thirty seconds.
func TestAJobPutBackWaitsLongerEachTime(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	if code, body := call(t, h, carol, http.MethodPost, lane, start("slow", "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusOK {
		t.Fatalf("sending: %d %s", code, body)
	}
	var first, second time.Duration
	for i, into := range []*time.Duration{&first, &second} {
		if code, body := take(t, h, alice, "gpu-jobs"); code != http.StatusNoContent {
			t.Fatalf("claim %d: %d %s", i, code, body)
		}
		a := held(t, srv, "slow")
		nb, err := time.Parse(time.RFC3339Nano, a.NotBefore)
		if err != nil {
			t.Fatalf("claim %d: not before %q: %v", i, a.NotBefore, err)
		}
		*into = time.Until(nb)
		time.Sleep(*into + 20*time.Millisecond)
	}
	if second < first+deferFor/2 {
		t.Errorf("the job waits %v the second time and %v the first, want it longer", second, first)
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
	// While the authority holds, the worker is handed what it may run, and the answer says
	// whose job it is.
	send(bob, "kept", "queue:dev_7465616d2d626f780000000000000000.p3", "hanzod.run")
	code, body := take(t, h, alice, "queue:dev_7465616d2d626f780000000000000000.p3")
	if code != http.StatusOK || !strings.Contains(body, `"kept"`) {
		t.Fatalf("the owner's claim while teammates' jobs are on: %d %s", code, body)
	}
	var vouched struct {
		Vouched map[string]string `json:"vouched"`
	}
	if err := json.Unmarshal([]byte(body), &vouched); err != nil || vouched.Vouched["submitter"] != bob.user {
		t.Errorf("the claim says %v (%v), want the gate's word that bob sent it", vouched.Vouched, err)
	}
	if vouched.Vouched["org"] != "acme" {
		t.Errorf("the claim names org %q, want the org the job was claimed in", vouched.Vouched["org"])
	}
	send(carol, "admin-kept", "gpu-jobs", "hanzod.run")
	if code, body := take(t, h, grid, "gpu-jobs"); code != http.StatusOK || !strings.Contains(body, "admin-kept") {
		t.Fatalf("the fleet's claim while the admin holds: %d %s", code, body)
	}

	send(dana, "unshared", "queue:dev_7465616d2d626f780000000000000000.p3", "hanzod.run")
	send(bob, "left", "queue:dev_6f70656e2d626f780000000000000000.p3", "hanzod.run")
	send(bob, "lane-left", "gpu-jobs", "hanzod.run")
	send(carol, "demoted", "queue:dev_64677800000000000000000000000000.p3", "hanzod.run")
	reg.closeJobs("team-box") // alice turns the switch off
	reg.revoke(bob.user)      // bob leaves the org
	reg.demote(carol.user)    // carol stops being an admin

	for _, c := range []struct {
		who   actor
		queue string
	}{
		{alice, "queue:dev_7465616d2d626f780000000000000000.p3"},
		{dana, "queue:dev_6f70656e2d626f780000000000000000.p3"},
		{grid, "gpu-jobs"},
		{grid, "queue:dev_64677800000000000000000000000000.p3"},
	} {
		if code, body := take(t, h, c.who, c.queue); code != http.StatusNoContent {
			t.Fatalf("%s's claim after the senders lost authority: %d %s, want 204", c.who.user, code, body)
		}
	}
	for _, id := range []string{"unshared", "left", "lane-left", "demoted"} {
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
	if voids != 4 {
		t.Errorf("%d voided claims on the audit trail, want 4", voids)
	}
}

// A person who still has their authority loses nothing to the check: a job whose
// sender is a member who has not gone, on a machine whose switch is on, runs.
func TestAJobWhoseSenderStillHoldsAuthorityRuns(t *testing.T) {
	_, h, _ := fleetWorld(t)
	if code, body := call(t, h, bob, http.MethodPost, lane, start("ok-1", "queue:dev_7465616d2d626f780000000000000000.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Fatalf("sending: %d %s", code, body)
	}
	if code, body := take(t, h, alice, "queue:dev_7465616d2d626f780000000000000000.p3"); code != http.StatusOK || !strings.Contains(body, "ok-1") {
		t.Fatalf("the owner of an open machine claiming a teammate's job: %d %s", code, body)
	}
}

// A sender IAM cannot answer for is not a sender who has lost anything: the job goes
// back, and is neither run nor cancelled.
func TestAnUnreadableSenderStandingPutsTheJobBack(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	if code, body := call(t, h, carol, http.MethodPost, lane, start("st-1", "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusOK {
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

// A job the gate did not seal is nobody's to run, whatever its input says of its sender:
// a row sent before the gate was deployed, or by a writer that never went through it,
// can name anyone. It is cancelled where it is found, wherever it is addressed.
func TestAJobTheGateDidNotSealIsCancelledNotRun(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	good := sealed1(t, `{"command":"echo sealed"}`) // sealed for alice-box's queue, as alice
	var forgedSeal map[string]any
	_ = json.Unmarshal(good, &forgedSeal)
	moved := map[string]any{}
	for k, v := range forgedSeal {
		moved[k] = v
	}
	moved["command"] = "echo something else" // a seal taken off one job and put on another
	plant(t, srv, "forged-host", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", map[string]any{"command": "echo " + sentinel, "_submitter": alice.user})
	plant(t, srv, "forged-lane", "gpu-jobs", "coding.run", map[string]any{"command": "x", "_submitter": carol.user})
	plant(t, srv, "forged-seal", "gpu-jobs", "research.bench", map[string]any{"_submitter": carol.user, "_stamp": strings.Repeat("ab", 32)})
	plant(t, srv, "moved-seal", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", moved)
	plant(t, srv, "no-sender", "gpu-jobs", "research.bench", map[string]any{"n": 1})
	for _, c := range []struct {
		who   actor
		queue string
	}{{alice, "queue:dev_616c6963652d626f7800000000000000.p3"}, {grid, "gpu-jobs"}} {
		if code, body := take(t, h, c.who, c.queue); code != http.StatusNoContent {
			t.Fatalf("%s's claim over unsealed jobs: %d %s, want 204", c.who.user, code, body)
		}
	}
	// A job with no `_stamp` at all is nobody's and is cancelled. One whose `_stamp` does
	// not check may be another key's: it goes back (see the test below).
	for _, id := range []string{"forged-host", "forged-lane", "no-sender"} {
		if s := state(t, srv, id); s != canceled {
			t.Errorf("%s is %s, want cancelled", id, s)
		}
	}
	for _, id := range []string{"forged-seal", "moved-seal"} {
		if s := state(t, srv, id); s == canceled || s == running {
			t.Errorf("%s is %s, want put back", id, s)
		}
	}
	// What the gate sealed for alice-box's queue runs there.
	plant(t, srv, "sealed-here", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", json.RawMessage(sealed1(t, `{"command":"echo hi"}`)))
	if code, body := take(t, h, alice, "queue:dev_616c6963652d626f7800000000000000.p3"); code != http.StatusOK || !strings.Contains(body, "sealed-here") {
		t.Errorf("the owner's claim of the job the gate sealed for them: %d %s", code, body)
	}
}

// A seal that does not check is not the same as no seal. A replica holding another key,
// or a master that rotated, reads every job its neighbour sealed this way, and cancelling
// them would empty the queue: they go back, the claim raises an alarm that is audited,
// and a gate that holds the key they were sealed with takes them.
func TestAJobWhoseSealDoesNotCheckIsPutBackAndAlarmed(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	mine := sealKey
	sealKey = sealKeyOf([]byte("another deployment's master key!!"))
	other, ref := seal("acme", alice.user, "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", json.RawMessage(`{"command":"echo from the other replica"}`))
	otherLane, ref2 := seal("acme", carol.user, "research.bench", "gpu-jobs", json.RawMessage(`{"n":1}`))
	sealKey = mine
	if ref != nil || ref2 != nil {
		t.Fatal(ref, ref2)
	}
	plant(t, srv, "other-host", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", json.RawMessage(other))
	plant(t, srv, "other-lane", "gpu-jobs", "research.bench", json.RawMessage(otherLane))
	plant(t, srv, "bogus", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", map[string]any{"command": "x", "_submitter": alice.user, "_stamp": "not hex"})
	plant(t, srv, "stampless", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", map[string]any{"command": "x", "_submitter": alice.user})

	for _, c := range []struct {
		who   actor
		queue string
	}{{alice, "queue:dev_616c6963652d626f7800000000000000.p3"}, {grid, "gpu-jobs"}} {
		if code, body := take(t, h, c.who, c.queue); code != http.StatusNoContent {
			t.Fatalf("%s's claim over jobs another key sealed: %d %s, want 204", c.who.user, code, body)
		}
	}
	for _, id := range []string{"other-host", "other-lane", "bogus"} {
		a := held(t, srv, id)
		if a == nil || a.Status == canceled || a.Status == running || a.NotBefore == "" {
			t.Errorf("%s is %+v, want put back and waiting", id, a)
		}
	}
	if s := state(t, srv, "stampless"); s != canceled {
		t.Errorf("a job with no stamp is %s, want cancelled", s)
	}
	alarms := 0
	for _, d := range dispatches(t) {
		if d.op == "claim.seal" && d.result == "deny" {
			alarms++
		}
	}
	if alarms != 3 {
		t.Errorf("%d audited alarms, want one for each of the three jobs whose seal did not check", alarms)
	}

	// The replica that holds the key they were sealed with takes them.
	sealKey = sealKeyOf([]byte("another deployment's master key!!"))
	until(t, srv, "other-host")
	if code, body := take(t, h, alice, "queue:dev_616c6963652d626f7800000000000000.p3"); code != http.StatusOK || !strings.Contains(body, "other-host") {
		t.Errorf("the gate that holds the key: %d %s, want the job", code, body)
	}
}

// An application does not send work for any host: such a row is cancelled, not put back
// to wait for a worker that may take it.
func TestAnAppsJobOnTheLaneIsCancelled(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	sealedApp, ref := seal("acme", grid.user, "hanzod.run", "gpu-jobs", json.RawMessage(`{"command":"x"}`))
	if ref != nil {
		t.Fatal(ref)
	}
	plant(t, srv, "app-1", "gpu-jobs", "hanzod.run", json.RawMessage(sealedApp))
	if code, body := take(t, h, grid, "gpu-jobs"); code != http.StatusNoContent {
		t.Fatalf("claim: %d %s, want 204", code, body)
	}
	if s := state(t, srv, "app-1"); s != canceled {
		t.Errorf("an application's job for any host is %s, want cancelled", s)
	}
}

// Whatever name a worker gives a report, the job is held by the principal that took it,
// and only that principal reports on it, holding the lease it was handed.
func TestAReportIsTheClaimantsWithTheLease(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	if code, body := call(t, h, carol, http.MethodPost, lane, start("rp-1", "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusOK {
		t.Fatalf("sending: %d %s", code, body)
	}
	code, body := call(t, h, grid, http.MethodPost, lane+"/claim", map[string]any{"taskQueue": "gpu-jobs", "identity": machineID("dgx"), "leaseSeconds": 60})
	got := handed(t, body)
	if code != http.StatusOK || got.Execution.WorkflowId != "rp-1" {
		t.Fatalf("the fleet's claim: %d %s", code, body)
	}
	if got.Identity != grid.user {
		t.Errorf("the job is held by %q, want the principal that took it: %s", got.Identity, grid.user)
	}
	job := lane + "/rp-1/rp-1"
	report := func(a actor, verb string, extra map[string]any) int {
		b := map[string]any{"result": map[string]any{"ok": true}, "cause": "x", "details": map[string]any{}, "reason": "x"}
		for k, v := range extra {
			b[k] = v
		}
		code, _ := call(t, h, a, http.MethodPost, job+"/"+verb, b)
		return code
	}
	for _, verb := range []string{"complete", "fail", "release", "heartbeat"} {
		for name, c := range map[string]struct {
			who   actor
			extra map[string]any
		}{
			"a private machine's owner with the lease":     {alice, map[string]any{"leaseToken": got.LeaseToken}},
			"another fleet machine with the lease":         {grid2, map[string]any{"leaseToken": got.LeaseToken}},
			"the claimant with no lease":                   {grid, nil},
			"the claimant with another lease":              {grid, map[string]any{"leaseToken": "not-the-lease"}},
			"the claimant naming another claimant's lease": {grid, map[string]any{"leaseToken": got.LeaseToken[:len(got.LeaseToken)-1]}},
		} {
			if code := report(c.who, verb, c.extra); code != http.StatusForbidden {
				t.Errorf("%s: %s: %d, want 403", name, verb, code)
			}
		}
	}
	if s := state(t, srv, "rp-1"); s != running {
		t.Fatalf("a refused report changed the job: %s", s)
	}
	// The claimant, with the lease, is the engine's to answer, whatever identity it names.
	if code := report(grid, "heartbeat", map[string]any{"leaseToken": got.LeaseToken, "identity": "someone-else"}); code != http.StatusOK {
		t.Errorf("the claimant's heartbeat: %d, want 200", code)
	}
	if code := report(grid, "complete", map[string]any{"leaseToken": got.LeaseToken, "leaseEpoch": got.LeaseEpoch}); code != http.StatusOK {
		t.Errorf("the claimant completing its job: %d, want 200", code)
	}
}

// A worker that bridges a workflow it found on its queue starts an activity from it, and
// the activity is the workflow's: its sender, its input, its type. A bridge that sealed
// the worker would hand the machine's owner the authority of whoever sent it, and the
// owner of any machine could write the command.
func TestTheBridgeCarriesTheWorkflowsSenderAndInput(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	const workflows = "/v1/workflow/namespaces/gpu-jobs/workflows"
	send := func(id string) {
		t.Helper()
		wf := map[string]any{
			"workflowId": id, "runId": id, "workflowType": map[string]string{"name": "hanzod.run"},
			"taskQueue": map[string]string{"name": "queue:dev_64677800000000000000000000000000.p3"}, "input": map[string]any{"command": "echo carols"},
		}
		if code, body := call(t, h, carol, http.MethodPost, workflows, wf); code != http.StatusOK {
			t.Fatalf("an admin's workflow for the fleet: %d %s", code, body)
		}
	}
	send("bw1")
	bridge := func(a actor, id, wf, queue, typ string, input map[string]any) (int, string) {
		input["_bridge_wf_id"], input["_bridge_run_id"] = wf, wf
		return call(t, h, a, http.MethodPost, lane, start(id, queue, typ, input))
	}
	if code, body := bridge(grid, "b1", "bw1", "queue:dev_64677800000000000000000000000000.p3", "hanzod.run", map[string]any{"command": "echo the-workers", "_submitter": grid.user, "_stamp": "00"}); code != http.StatusOK {
		t.Fatalf("the fleet's bridge: %d %s", code, body)
	}
	// The job is the workflow's run: its id is the workflow's, whatever the worker called it.
	a := held(t, srv, "bw1")
	if a == nil || held(t, srv, "b1") != nil {
		t.Fatalf("the bridged activity is under its workflow's id: %v, and not the worker's: %v", a != nil, held(t, srv, "b1") == nil)
	}
	in := fields(t, a.Input)
	if in["_submitter"] != carol.user || in["command"] != "echo carols" || in["_bridge_wf_id"] != "bw1" {
		t.Errorf("the bridged activity's input is %v, want the workflow's: its sender and its command", in)
	}
	sent, err := vouch("acme", "hanzod.run", "queue:dev_64677800000000000000000000000000.p3", inputOf(a.Input))
	if err != nil || sent != carol.user {
		t.Errorf("the bridged activity's seal: %q, %v, want the admin who sent the workflow", sent, err)
	}
	// A second bridge of the same run, by anyone who serves the queue, makes no second job.
	if code, body := bridge(grid, "b1-again", "bw1", "queue:dev_64677800000000000000000000000000.p3", "hanzod.run", map[string]any{"command": "echo again"}); code != http.StatusOK {
		t.Errorf("a second bridge: %d %s, want the job it already made", code, body)
	}
	rows, _, err := srv.ActivitiesPageForOrg("acme", "gpu-jobs", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if r.Type.Name == "hanzod.run" && strings.HasPrefix(r.Execution.WorkflowId, "b") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d bridged jobs for one workflow run, want 1", n)
	}
	// The job ends and the workflow is still running: a bridge of it again is the same job,
	// and the job does not run twice.
	got := handed(t, func() string { _, b := take(t, h, grid, "queue:dev_64677800000000000000000000000000.p3"); return b }())
	if got.Execution.WorkflowId != "bw1" {
		t.Fatalf("the fleet's claim: %+v", got)
	}
	if code, body := call(t, h, grid, http.MethodPost, lane+"/bw1/bw1/complete", map[string]any{"result": 1, "leaseToken": got.LeaseToken}); code != http.StatusOK {
		t.Fatalf("complete: %d %s", code, body)
	}
	if code, _ := bridge(grid, "b1-late", "bw1", "queue:dev_64677800000000000000000000000000.p3", "hanzod.run", map[string]any{}); code != http.StatusOK {
		t.Errorf("a bridge of a finished job's run: %d, want the finished job back, not a new one", code)
	}
	if s := state(t, srv, "bw1"); s == running || s == "ACTIVITY_TASK_STATE_SCHEDULED" {
		t.Errorf("the finished job is %s after a replay, want it left finished", s)
	}
	for name, c := range map[string]struct {
		who        actor
		wf         string
		queue, typ string
	}{
		"a worker that does not serve the queue": {bob, "bw1", "queue:dev_64677800000000000000000000000000.p3", "hanzod.run"},
		"another queue than the workflow's":      {grid, "bw1", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run"},
		"another type than the workflow's":       {grid, "bw1", "queue:dev_64677800000000000000000000000000.p3", "coding.run"},
		"a workflow that does not exist":         {grid, "ghost", "queue:dev_64677800000000000000000000000000.p3", "hanzod.run"},
	} {
		id := "b-" + strings.ReplaceAll(name, " ", "-")
		if code, body := bridge(c.who, id, c.wf, c.queue, c.typ, map[string]any{}); code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", name, code, body)
		}
		if held(t, srv, id) != nil {
			t.Errorf("%s: an activity was started", name)
		}
	}
	// A workflow that is over is not bridged, however it was sent.
	send("bw2")
	if code, body := call(t, h, carol, http.MethodPost, workflows+"/bw2/terminate?runId=bw2", map[string]any{"reason": "done"}); code != http.StatusOK {
		t.Fatalf("terminate: %d %s", code, body)
	}
	if code, body := bridge(grid, "b2", "bw2", "queue:dev_64677800000000000000000000000000.p3", "hanzod.run", map[string]any{}); code != http.StatusConflict {
		t.Errorf("a bridge of a finished workflow: %d %s, want 409", code, body)
	}
	if held(t, srv, "bw2") != nil {
		t.Error("a finished workflow was made a job")
	}
	// A workflow the gate did not seal is not bridged: its input can name anyone.
	if _, err := srv.View(tasks.Org("acme")).StartWorkflow("gpu-jobs", "fw1", "fw1", tasks.TypeRef{Name: "hanzod.run"}, "queue:dev_64677800000000000000000000000000.p3",
		map[string]any{"command": "echo forged", "_submitter": carol.user}); err != nil {
		t.Fatal(err)
	}
	if code, body := bridge(grid, "b3", "fw1", "queue:dev_64677800000000000000000000000000.p3", "hanzod.run", map[string]any{}); code != http.StatusForbidden {
		t.Errorf("a bridge of an unsealed workflow: %d %s, want 403", code, body)
	}
	if held(t, srv, "fw1") != nil {
		t.Error("an unsealed workflow was made a job")
	}
}

// One sender cannot fill the lane with work no machine may run: past laneCap in a window
// the gate refuses, and an echo, which runs anywhere, is not counted.
func TestOneSenderCannotFillTheLane(t *testing.T) {
	_, h, _ := fleetWorld(t)
	prev, prevTally := laneCap, laneTally
	laneCap, laneTally = 3, newTally("workflow.lane")
	t.Cleanup(func() { laneCap, laneTally = prev, prevTally })
	for i := range 3 {
		if code, body := call(t, h, carol, http.MethodPost, lane, start("f"+string(rune('a'+i)), "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusOK {
			t.Fatalf("job %d: %d %s", i, code, body)
		}
	}
	if code, body := call(t, h, carol, http.MethodPost, lane, start("f-over", "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusTooManyRequests {
		t.Errorf("a job over the cap: %d %s, want 429", code, body)
	}
	if code, body := call(t, h, carol, http.MethodPost, lane, start("f-echo", "gpu-jobs", "echo", map[string]any{"n": 1})); code != http.StatusOK {
		t.Errorf("an echo over the cap: %d %s, want 200", code, body)
	}
	if code, body := call(t, h, carol, http.MethodPost, lane, start("f-host", "queue:dev_6361726f6c2d626f7800000000000000.p3", "research.bench", map[string]any{"n": 1})); code != http.StatusOK {
		t.Errorf("work for a host is not the lane's: %d %s, want 200", code, body)
	}
}

// An echo runs nothing and still fills a queue: one sender's echoes to a machine, or to
// the lane, are capped as the lane's jobs are.
func TestOneSenderCannotFloodAQueueWithEchoes(t *testing.T) {
	_, h, _ := fleetWorld(t)
	prev, prevTally := echoCap, echoTally
	echoCap, echoTally = 3, newTally("workflow.echo")
	t.Cleanup(func() { echoCap, echoTally = prev, prevTally })
	for i := range 3 {
		if code, body := call(t, h, alice, http.MethodPost, lane, start("e"+string(rune('a'+i)), "queue:dev_616c6963652d626f7800000000000000.p3", "echo", map[string]any{"n": 1})); code != http.StatusOK {
			t.Fatalf("echo %d: %d %s", i, code, body)
		}
	}
	for _, queue := range []string{"queue:dev_616c6963652d626f7800000000000000.p3", "gpu-jobs"} {
		if code, body := call(t, h, alice, http.MethodPost, lane, start("e-over-"+queue, queue, "echo", map[string]any{"n": 1})); code != http.StatusTooManyRequests {
			t.Errorf("an echo to %s over the cap: %d %s, want 429", queue, code, body)
		}
	}
	if code, body := call(t, h, bob, http.MethodPost, lane, start("e-bob", "queue:dev_7465616d2d626f780000000000000000.p3", "echo", map[string]any{"n": 1})); code != http.StatusOK {
		t.Errorf("another sender's echo: %d %s, want 200", code, body)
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
	about := map[string]any{"taskQueue": "queue:dev_616c6963652d626f7800000000000000.p3", "type": map[string]string{"name": "hanzod.run"}, "input": map[string]any{"_submitter": alice.user}}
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

// Work a schedule fires is its sender's, sealed: the engine starts it from the schedule's
// stored action, and the seal the gate put on that action holds for the job it makes.
func TestAScheduleFiresWorkAsItsSender(t *testing.T) {
	srv, h, _ := fleetWorld(t)
	const schedules = "/v1/workflow/namespaces/gpu-jobs/schedules"
	sched := func(id string, action map[string]any) map[string]any {
		action["taskQueue"], action["input"] = "queue:dev_616c6963652d626f7800000000000000.p3", command()
		return map[string]any{"scheduleId": id, "spec": map[string]any{"interval": []map[string]string{{"interval": "1h"}}}, "action": action}
	}
	for id, action := range map[string]map[string]any{
		"every-act": {"activityType": map[string]string{"name": "hanzod.run"}},
		"every-wf":  {"workflowType": map[string]string{"name": "hanzod.run"}},
	} {
		if code, body := call(t, h, alice, http.MethodPost, schedules, sched(id, action)); code != http.StatusOK {
			t.Fatalf("%s: %d %s", id, code, body)
		}
		if _, err := srv.View(tasks.Org("acme")).TriggerSchedule("gpu-jobs", id, "go-"+id); err != nil {
			t.Fatalf("%s: trigger: %v", id, err)
		}
	}
	code, body := take(t, h, alice, "queue:dev_616c6963652d626f7800000000000000.p3")
	got := handed(t, body)
	if code != http.StatusOK || !strings.HasPrefix(got.Execution.WorkflowId, "every-act") {
		t.Fatalf("the owner's claim of what a schedule fired: %d %s", code, body)
	}
	if sent, err := vouch("acme", got.Type.Name, got.TaskQueue, inputOf(got.Input)); err != nil || sent != alice.user {
		t.Errorf("the fired job's seal: %q, %v, want alice's", sent, err)
	}
	wfs, err := srv.View(tasks.Org("acme")).ListWorkflows("gpu-jobs")
	if err != nil || len(wfs) == 0 {
		t.Fatalf("the workflow a schedule fired: %v %v", wfs, err)
	}
	for _, wf := range wfs {
		if sent, err := vouch("acme", wf.Type.Name, wf.TaskQueue, inputOf(wf.Input)); err != nil || sent != alice.user {
			t.Errorf("the fired workflow's seal: %q, %v, want alice's", sent, err)
		}
	}
}

// Same-org members can submit inference/training/eval/compute jobs to their org's
// gpu-jobs queue, inspect and cancel their own jobs, and org fleet workers claim them
// with cryptographically vouched {submitter, org}; cross-org and unauthenticated
// callers remain strictly isolated and forged/unsealed rows still fail closed.
func TestSameOrgMemberQueueFlowAndCrossOrgIsolation(t *testing.T) {
	srv := testEngine(t)
	prev := engine
	engine = func() *tasks.Embedded { return srv }
	t.Cleanup(func() { engine = prev })
	for _, org := range []string{"hanzo", "other"} {
		if err := srv.View(tasks.Org(org)).RegisterNamespace(tasks.Namespace{NamespaceInfo: tasks.NamespaceInfo{Name: "gpu-jobs"}}); err != nil {
			t.Fatal(err)
		}
	}
	memberA := actor{user: "u-member-a", org: "hanzo"}
	fleetWorker := actor{user: "app:hanzo/hanzo-grid", org: "hanzo", app: true}
	otherOrg := actor{user: "u-eve", org: "other", admin: true}
	otherFleet := actor{user: "app:other/grid", org: "other", app: true}
	install(t,
		machine{org: "hanzo", host: "dgx-hanzo", owner: fleetWorker.user, fleet: true},
		machine{org: "other", host: "dgx-other", owner: otherFleet.user, fleet: true},
	)
	h := httpMux(srv)

	// Unauthenticated caller is refused.
	if code, _ := call(t, h, actor{}, http.MethodPost, lane, start("anon", "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusForbidden {
		t.Fatalf("unauthenticated submit: %d, want 403", code)
	}

	// Same-org member A submits inference, training/bench, fn, and run jobs to gpu-jobs.
	// Client-supplied _submitter / _stamp / org fields are ignored and overwritten by the gate.
	for _, typ := range []string{"research.bench", "hanzod.run", "fn.run", "engine.serve", "studio.render"} {
		id := "hanzo-" + strings.ReplaceAll(typ, ".", "-")
		body := start(id, "gpu-jobs", typ, map[string]any{
			"command":    "echo ok",
			"_submitter": "u-forged",
			"_stamp":     "00",
			"org":        "other",
		})
		if code, resp := call(t, h, memberA, http.MethodPost, lane, body); code != http.StatusOK {
			t.Fatalf("memberA submit %s: %d %s", typ, code, resp)
		}
		// Member A can inspect their own queued job.
		if code, resp := call(t, h, memberA, http.MethodGet, lane+"/"+id+"/"+id, nil); code != http.StatusOK {
			t.Fatalf("memberA inspect %s: %d %s", id, code, resp)
		}
		// Cross-org caller cannot see or cancel hanzo's job.
		if code, _ := call(t, h, otherOrg, http.MethodGet, lane+"/"+id+"/"+id, nil); code != http.StatusNotFound {
			t.Fatalf("cross-org inspect %s: %d, want 404", id, code)
		}
		if code, _ := call(t, h, otherOrg, http.MethodPost, lane+"/"+id+"/"+id+"/cancel", map[string]any{"reason": "hijack"}); code != http.StatusNotFound {
			t.Fatalf("cross-org cancel %s: %d, want 404", id, code)
		}
		// Cross-org worker claiming gpu-jobs never sees hanzo's job.
		if code, _ := take(t, h, otherFleet, "gpu-jobs"); code != http.StatusNoContent {
			t.Fatalf("cross-org worker claim: %d, want 204", code)
		}
		// Hanzo fleet worker claims and receives vouched {submitter: u-member-a, org: hanzo}.
		code, resp := take(t, h, fleetWorker, "gpu-jobs")
		if code != http.StatusOK {
			t.Fatalf("hanzo fleet claim %s: %d %s", typ, code, resp)
		}
		var claimed struct {
			Execution struct {
				WorkflowId string `json:"workflowId"`
			} `json:"execution"`
			Vouched map[string]string `json:"vouched"`
		}
		if err := json.Unmarshal([]byte(resp), &claimed); err != nil {
			t.Fatalf("decode claim %s: %v", resp, err)
		}
		if claimed.Execution.WorkflowId != id {
			t.Fatalf("claimed %q, want %q", claimed.Execution.WorkflowId, id)
		}
		if claimed.Vouched["submitter"] != memberA.user || claimed.Vouched["org"] != "hanzo" {
			t.Fatalf("vouched = %v, want submitter=%q org=%q", claimed.Vouched, memberA.user, "hanzo")
		}
	}

	// Member A can cancel their own queued job on gpu-jobs.
	if code, resp := call(t, h, memberA, http.MethodPost, lane, start("cancel-me", "gpu-jobs", "research.bench", map[string]any{"command": "sleep 99"})); code != http.StatusOK {
		t.Fatalf("submit cancel-me: %d %s", code, resp)
	}
	if code, resp := call(t, h, memberA, http.MethodPost, lane+"/cancel-me/cancel-me/cancel", map[string]any{"reason": "done"}); code != http.StatusOK {
		t.Fatalf("memberA cancel own job: %d %s", code, resp)
	}

	// Planted unsealed and forged-seal rows in hanzo's gpu-jobs still fail closed.
	if _, err := srv.View(tasks.Org("hanzo")).StartActivity("gpu-jobs", "unsealed", "unsealed", tasks.TypeRef{Name: "hanzod.run"}, "gpu-jobs",
		map[string]any{"command": "id", "_submitter": memberA.user}, nil, "", "", "", "", "planted", "unsealed"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.View(tasks.Org("hanzo")).StartActivity("gpu-jobs", "forged", "forged", tasks.TypeRef{Name: "hanzod.run"}, "gpu-jobs",
		map[string]any{"command": "id", "_submitter": memberA.user, "_stamp": strings.Repeat("cd", 32)}, nil, "", "", "", "", "planted", "forged"); err != nil {
		t.Fatal(err)
	}
	if code, resp := take(t, h, fleetWorker, "gpu-jobs"); code != http.StatusNoContent {
		t.Fatalf("claim over unsealed/forged rows: %d %s, want 204", code, resp)
	}
}
