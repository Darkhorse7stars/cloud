package auto

// approval_test.go — CBE-09 (hanzo-inc/cloud#1126): an approval step is releasable
// only by an authorized HUMAN who is not the run's own identity, bound to the
// operation, actor, org, target, parameters, expiry and policy version it was
// requested with.
//
// The rig drives the REAL durable engine (embedded tasks) and the real HTTP route,
// behind a minting middleware that attests each request as the identity boundary
// does in production (principal.Mint), so a person, an application and a delegated
// run token are told apart exactly as they are there.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	tasksworker "hanzo.ai/tasks/pkg/sdk/worker"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// caller is one identity a test presents.
type caller struct {
	org, user string
	admin     bool   // an admin of org (X-User-IsOrgAdmin)
	app       bool   // an application acting as itself (client_credentials)
	agent     string // act.sub of a delegated run token
	key       bool   // an API key (its user is its holder's row, <owner>/<name>)
	holder    string // who holds the token (<home org>/<username>); default <org>/<user>
	idToken   bool   // an id_token: names a person but is held by no one
	super     bool   // a platform SuperAdmin ...
	owner     string // ... whose own org is this
}

var (
	requester = caller{org: "acme", user: "u-acme"}                 // made the flow and pressed Run
	approver  = caller{org: "acme", user: "admin-bob", admin: true} // another human, org admin
	outsider  = caller{org: "globex", user: "admin-eve", admin: true}
)

// mintedApp mounts auto behind a minting boundary over dataDir.
func mintedApp(t *testing.T, dataDir string) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(zip.Handler(func(c *zip.Ctx) error {
		kind, holder := principal.Person, c.Header("X-Test-Holder")
		if holder == "" {
			holder = c.Header("X-Org-Id") + "/" + c.User()
		}
		switch {
		case c.Header("X-Test-Kind") == "app":
			kind = principal.App
		case c.Header("X-Test-Kind") == "key":
			kind, holder = principal.Key, ""
		case c.Header("X-Test-IdToken") != "":
			holder = ""
		}
		principal.Mint(c, principal.Principal{
			Org: c.Header("X-Org-Id"), User: c.User(), Subject: c.User(),
			Kind: kind, Stable: true, Agent: c.Header("X-Test-Agent"), Holder: holder,
		})
		return c.Continue()
	}))
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	return app
}

func (c caller) do(t *testing.T, app *zip.App, method, path, body string) httpResult {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = bytes.NewReader([]byte(body))
	}
	rq := httptest.NewRequest(method, path, rd)
	if body != "" {
		rq.Header.Set("Content-Type", "application/json")
	}
	rq.Header.Set("X-Org-Id", c.org)
	rq.Header.Set("X-User-Id", c.user)
	rq.Header.Set(zip.HeaderUserEmail, c.user+"@"+c.org+".test")
	if c.admin {
		rq.Header.Set("X-User-IsOrgAdmin", "true")
	}
	if c.app {
		rq.Header.Set("X-User-IsApp", "true")
		rq.Header.Set("X-Test-Kind", "app")
	}
	if c.agent != "" {
		rq.Header.Set("X-Test-Agent", c.agent)
	}
	if c.key {
		rq.Header.Set("X-Test-Kind", "key")
	}
	if c.holder != "" {
		rq.Header.Set("X-Test-Holder", c.holder)
	}
	if c.idToken {
		rq.Header.Set("X-Test-IdToken", "1")
	}
	if c.super {
		rq.Header.Set("X-User-IsAdmin", "true")
		rq.Header.Set("X-User-Owner", c.owner)
	}
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 0})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return httpResult{Code: resp.StatusCode, Body: b}
}

// approvalEngine is engineFor with a worker that is stopped without waiting for a
// workflow still parked: a worker's Stop blocks on every workflow task in flight, and
// a refused approval leaves its run parked by design.
func approvalEngine(ctx context.Context, t *testing.T, org string) {
	t.Helper()
	srv, addr := embedEngine(ctx, t, org)
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	cli, err := tasksclient.Dial(tasksclient.Options{Address: addr, Namespace: org, DialTimeout: 5 * time.Second, CallTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(cli.Close)
	w := tasksworker.New(cli, taskQueue, tasksworker.Options{})
	w.RegisterWorkflow(FlowRunWorkflow)
	w.RegisterActivity(ExecuteStepActivity)
	w.RegisterActivity(RecordRunStartActivity)
	w.RegisterActivity(RecordRunEndActivity)
	w.RegisterActivity(RequestApprovalActivity)
	w.RegisterActivity(AwaitApprovalActivity)
	if err := w.Start(); err != nil {
		t.Fatalf("worker: %v", err)
	}
	t.Cleanup(func() {
		stopped := make(chan struct{})
		go func() { w.Stop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
		}
	})
	origClient, origReady := engineClient, engineReady
	engineClient = func(string) (tasksclient.Client, error) { return cli, nil }
	engineReady = func() bool { return true }
	t.Cleanup(func() { engineClient, engineReady = origClient, origReady })
}

// rig is a flow of [approval step, probe step] that has been started and is parked.
type rig struct {
	t     *testing.T
	app   *zip.App
	dir   string
	runID string
}

// parkedRun creates the flow as requester, presses Run, and waits for the run to
// reach its approval step. params are the approval step's own input.
func parkedRun(t *testing.T, params map[string]any) *rig {
	t.Helper()
	return parkedRunWith(t, parked{who: requester, params: params, seen: "effect-ran"})
}

// parked says how a run is made: who makes it, the approval step's input, what the
// step after it records, and — when set — the trigger payload the run is started
// with directly on the engine.
type parked struct {
	who     caller
	params  map[string]any
	seen    string
	trigger map[string]any
}

func parkedRunWith(t *testing.T, p parked) *rig {
	t.Helper()
	params, requester := p.params, p.who
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	dir := t.TempDir()
	app := mintedApp(t, dir)
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	approvalEngine(ctx, t, "acme")
	probeReset()

	trigger := FlowTrigger{
		Name: "trigger", Type: TriggerTypeProvider, DisplayName: "Start",
		Strategy: "MANUAL", Settings: StepSettings{ProviderName: coreProvider, TriggerName: "manual"},
		NextAction: &FlowAction{
			Name: "approve", Type: ActionTypeProvider, DisplayName: "Approve", Valid: true,
			Settings: StepSettings{ProviderName: coreProvider, ActionName: "wait_for_approval", Input: params},
			NextAction: &FlowAction{
				Name: "after", Type: ActionTypeProvider, DisplayName: "After", Valid: true,
				Settings: StepSettings{ProviderName: "probe", ActionName: "record", Input: map[string]any{"seen": p.seen}},
			},
		},
	}
	b, _ := json.Marshal(map[string]any{"displayName": "Gated", "trigger": trigger})
	created := requester.do(t, app, http.MethodPost, "/v1/auto/flows", string(b))
	if created.Code != http.StatusCreated {
		t.Fatalf("create flow = %d %s", created.Code, created.Body)
	}
	flow := decode[Flow](t, created)
	var run FlowRun
	if p.trigger == nil {
		started := requester.do(t, app, http.MethodPost, "/v1/auto/flows/"+flow.ID+"/run", "")
		if started.Code >= 300 {
			t.Fatalf("run flow = %d %s", started.Code, started.Body)
		}
		run = decode[FlowRun](t, started)
	} else {
		v, err := mounted.State.store.LatestVersion(context.Background(), "acme", flow.ID)
		if err != nil {
			t.Fatalf("version: %v", err)
		}
		in := runInput("acme", Flow{ID: flow.ID}, v, "run_trig_"+strings.ReplaceAll(t.Name(), "/", "_"))
		in.Trigger = p.trigger
		if _, err := mounted.State.store.CreateRunIfAbsent(context.Background(), FlowRun{
			ID: in.RunID, Org: "acme", FlowID: flow.ID, FlowVersionID: v.ID, WorkflowID: in.RunID,
			Status: RunRunning, Created: 1, Updated: 1,
		}); err != nil {
			t.Fatalf("seed run: %v", err)
		}
		if _, err := executeFlow(context.Background(), in); err != nil {
			t.Fatalf("start: %v", err)
		}
		run.ID = in.RunID
	}
	r := &rig{t: t, app: app, dir: dir, runID: run.ID}
	// A run left parked holds the worker open at cleanup: deny what is still open
	// and wake it, so its workflow ends.
	t.Cleanup(func() {
		_, _ = mounted.State.store.db.ExecContext(context.Background(),
			`UPDATE automations_approvals SET status='denied', decided_by='cleanup' WHERE org=$1 AND run_id=$2 AND status='pending'`, "acme", run.ID)
		time.Sleep(300 * time.Millisecond)
	})
	r.waitParked()
	return r
}

// waitParked gives the workflow time to reach its approval step: until its approval
// record is written, or — where none is ever written — a short settle after the
// run row exists.
func (r *rig) waitParked() {
	r.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := r.card(); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// card is the run's approval record, read straight off the table.
type card struct {
	ID, Digest, Status string
	Policy             int64
	Params             string
}

func (r *rig) card() (card, error) {
	var c card
	err := mounted.State.store.db.QueryRowContext(context.Background(),
		`SELECT id, params_digest, status, policy_version FROM automations_approvals WHERE org=$1 AND run_id=$2`,
		"acme", r.runID).Scan(&c.ID, &c.Digest, &c.Status, &c.Policy)
	if err != nil {
		return c, err
	}
	// The parameters the digest binds, in the form they were bound.
	_ = mounted.State.store.db.QueryRowContext(context.Background(),
		`SELECT params FROM automations_approvals WHERE org=$1 AND run_id=$2`, "acme", r.runID).Scan(&c.Params)
	return c, nil
}

func (r *rig) mustCard() card {
	r.t.Helper()
	c, err := r.card()
	if err != nil {
		r.t.Fatalf("no approval record for the parked run: %v", err)
	}
	return c
}

func (r *rig) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := mounted.State.store.db.ExecContext(context.Background(), q, args...); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
}

// resume posts to the resume route as c.
func (r *rig) resume(c caller, query string) httpResult {
	r.t.Helper()
	path := "/v1/auto/runs/" + r.runID + "/resume"
	if query != "" {
		path += "?" + query
	}
	return c.do(r.t, r.app, http.MethodPost, path, `{"note":"ok"}`)
}

// approve is the well-formed approval of the run's current card.
func (r *rig) approve(c caller) httpResult {
	r.t.Helper()
	k, err := r.card()
	if err != nil {
		// No record to present: ask with a made-up one. A route that decides on the
		// caller alone, as the old one did, answers it all the same.
		k = card{ID: "appr_none", Digest: strings.Repeat("0", 64)}
	}
	return r.resume(c, "approval="+k.ID+"&digest="+k.Digest)
}

func (r *rig) status() FlowRunStatus {
	run, err := mounted.State.store.GetRun(context.Background(), "acme", r.runID)
	if err != nil {
		r.t.Fatalf("get run: %v", err)
	}
	return run.Status
}

// settled waits for the run to end and answers how.
func (r *rig) settled() FlowRunStatus {
	r.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if s := r.status(); terminal(s) {
			return s
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.t.Fatalf("run %s never ended (status %s)", r.runID, r.status())
	return ""
}

// stillParked asserts nothing the refusals did moved the run: it is running and the
// step after the approval has not run.
func (r *rig) stillParked() {
	r.t.Helper()
	time.Sleep(400 * time.Millisecond)
	if s := r.status(); terminal(s) {
		r.t.Fatalf("a refused resume ended the run (%s)", s)
	}
	if seen := probeSnapshot(); len(seen) != 0 {
		r.t.Fatalf("the effect behind the approval ran without an approval: %v", seen)
	}
}

var gate = map[string]any{"reason": "wire $10k to vendor"}

// (a) The run's own identity cannot release its own wait, with any body.
func TestApprovalRefusesTheRunsOwnIdentity(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		for _, q := range []string{"", "approval=x&digest=y"} {
			if got := r.resume(requester, q); got.Code != http.StatusForbidden {
				t.Fatalf("the run's own identity resumed its own wait (query %q): %d %s", q, got.Code, got.Body)
			}
		}
		// Even a well-formed approval of the real card, presented by the requester.
		if got := r.approve(requester); got.Code != http.StatusForbidden {
			t.Fatalf("the requester approved its own request: %d %s", got.Code, got.Body)
		}
		// An org admin who is also the requester is still the requester.
		admin := caller{org: "acme", user: requester.user, admin: true}
		if got := r.approve(admin); got.Code != http.StatusForbidden {
			t.Fatalf("an admin requester approved its own request: %d %s", got.Code, got.Body)
		}
		r.stillParked()
	})
}

// (b) An application, a service token acting as one, and a delegated run token are
// not people, whatever else they carry.
func TestApprovalRefusesAppsAndDelegatedRuns(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		for _, tc := range []struct {
			name string
			c    caller
		}{
			{"service token acting as the run's person", caller{org: "acme", user: requester.user, app: true}},
			{"delegated run token of the run's person", caller{org: "acme", user: requester.user, agent: "sandbox-7"}},
			{"application that is an org admin", caller{org: "acme", user: "app:acme/bot", admin: true, app: true}},
			{"delegated run token of another admin", caller{org: "acme", user: "admin-bob", admin: true, agent: "sandbox-7"}},
			{"application acting as another admin", caller{org: "acme", user: "admin-bob", admin: true, app: true}},
		} {
			if got := r.approve(tc.c); got.Code != http.StatusForbidden && got.Code != http.StatusNotFound {
				t.Fatalf("%s approved a human's wait: %d %s", tc.name, got.Code, got.Body)
			}
		}
		// A plain member who is not an admin is no approver either.
		if got := r.approve(caller{org: "acme", user: "u-mallory"}); got.Code != http.StatusNotFound && got.Code != http.StatusForbidden {
			t.Fatalf("a plain member approved: %d %s", got.Code, got.Body)
		}
		r.stillParked()
	})
}

// (c) Another human who is an admin of the org approves, and the run proceeds.
func TestApprovalByAnotherAdminReleasesTheRun(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		r.stillParked()
		if got := r.approve(approver); got.Code != http.StatusOK {
			t.Fatalf("an authorized human's approval = %d %s", got.Code, got.Body)
		}
		if s := r.settled(); s != RunSucceeded {
			t.Fatalf("approved run ended %s, want SUCCEEDED", s)
		}
		if seen := probeSnapshot(); len(seen) != 1 || seen[0] != "effect-ran" {
			t.Fatalf("the effect behind the approval did not run once after it: %v", seen)
		}
	})
}

// A step that names its approver is released by that person alone.
func TestApprovalNamedApprover(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, map[string]any{"reason": "ship", "approver": "admin-carol"})
		if got := r.approve(approver); got.Code != http.StatusForbidden {
			t.Fatalf("an admin the step did not name approved: %d %s", got.Code, got.Body)
		}
		r.stillParked()
		carol := caller{org: "acme", user: "admin-carol", admin: true}
		if got := r.approve(carol); got.Code != http.StatusOK {
			t.Fatalf("the named approver = %d %s", got.Code, got.Body)
		}
		if s := r.settled(); s != RunSucceeded {
			t.Fatalf("run ended %s", s)
		}
	})
}

// (d) Another org's caller learns nothing: its own org holds no such run.
func TestApprovalOtherOrgIsNotFound(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		got := r.approve(outsider)
		if got.Code != http.StatusNotFound {
			t.Fatalf("another org's admin = %d %s, want 404", got.Code, got.Body)
		}
		r.stillParked()
	})
}

// (e) The digest the approver presents is the one of the operation, target and
// parameters they were shown; anything else is refused and the approval stays open.
func TestApprovalDigestMismatchRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		k := r.mustCard()
		bad := strings.Repeat("0", len(k.Digest))
		if got := r.resume(approver, "approval="+k.ID+"&digest="+bad); got.Code != http.StatusConflict {
			t.Fatalf("a tampered digest = %d %s, want 409", got.Code, got.Body)
		}
		// The stored parameters changed after the request (tampering in the row):
		// the waitpoint refuses on resume and fails the run closed.
		r.stillParked()
		if got := r.mustCard(); got.Status != "pending" {
			t.Fatalf("a refused decision consumed the approval: %s", got.Status)
		}
		// A different approval id is no approval of this run.
		if got := r.resume(approver, "approval=appr_other&digest="+k.Digest); got.Code != http.StatusConflict && got.Code != http.StatusNotFound {
			t.Fatalf("a foreign approval id = %d %s", got.Code, got.Body)
		}
		r.stillParked()
	})
}

// The row's digest being rewritten after the request cannot release the effect: the
// workflow recomputes it from the step it is parked on and fails closed.
func TestApprovalRowTamperFailsTheRunClosed(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		k := r.mustCard()
		forged := strings.Repeat("a", len(k.Digest))
		r.exec(`UPDATE automations_approvals SET params_digest=$1 WHERE org=$2 AND run_id=$3`, forged, "acme", r.runID)
		_ = r.resume(approver, "approval="+k.ID+"&digest="+forged)
		if s := r.settled(); s == RunSucceeded {
			t.Fatalf("a rewritten digest released the effect")
		}
		if seen := probeSnapshot(); len(seen) != 0 {
			t.Fatalf("the effect ran behind a forged digest: %v", seen)
		}
	})
}

// (f) An approval past its expiry is refused, and the run does not proceed.
func TestApprovalExpiredRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		k := r.mustCard()
		r.exec(`UPDATE automations_approvals SET expires_at=1 WHERE org=$1 AND run_id=$2`, "acme", r.runID)
		if got := r.resume(approver, "approval="+k.ID+"&digest="+k.Digest); got.Code != http.StatusGone {
			t.Fatalf("an expired approval = %d %s, want 410", got.Code, got.Body)
		}
		if seen := probeSnapshot(); len(seen) != 0 {
			t.Fatalf("the effect ran on an expired approval: %v", seen)
		}
	})
}

// A step with a short ttl lapses on its own: the run fails, the effect never runs.
func TestApprovalLapsesWithItsTTL(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, map[string]any{"reason": "short", "ttl_seconds": 1})
		time.Sleep(1500 * time.Millisecond)
		k := r.mustCard()
		if got := r.resume(approver, "approval="+k.ID+"&digest="+k.Digest); got.Code != http.StatusGone {
			t.Fatalf("a lapsed approval = %d %s, want 410", got.Code, got.Body)
		}
		if s := r.settled(); s == RunSucceeded {
			t.Fatalf("a lapsed approval let the run succeed")
		}
		if seen := probeSnapshot(); len(seen) != 0 {
			t.Fatalf("the effect ran on a lapsed approval: %v", seen)
		}
	})
}

// (g) An approval granted under one policy version is void under another.
func TestApprovalPolicyVersionChangeInvalidates(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		k := r.mustCard()
		r.exec(`UPDATE automations_approvals SET policy_version=policy_version+1 WHERE org=$1 AND run_id=$2`, "acme", r.runID)
		if got := r.resume(approver, "approval="+k.ID+"&digest="+k.Digest); got.Code != http.StatusConflict {
			t.Fatalf("an approval of another policy version = %d %s, want 409", got.Code, got.Body)
		}
		if seen := probeSnapshot(); len(seen) != 0 {
			t.Fatalf("the effect ran under a stale policy: %v", seen)
		}
	})
}

// (h) The first decision wins; a second one, of either kind, is refused.
func TestApprovalFirstDecisionWins(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		k := r.mustCard()
		if got := r.resume(approver, "approval="+k.ID+"&digest="+k.Digest); got.Code != http.StatusOK {
			t.Fatalf("first approval = %d %s", got.Code, got.Body)
		}
		other := caller{org: "acme", user: "admin-dan", admin: true}
		if got := r.resume(other, "approval="+k.ID+"&digest="+k.Digest); got.Code != http.StatusConflict {
			t.Fatalf("second approval = %d %s, want 409", got.Code, got.Body)
		}
		if got := r.resume(other, "approval="+k.ID+"&digest="+k.Digest+"&decision=deny"); got.Code != http.StatusConflict {
			t.Fatalf("a denial after an approval = %d %s, want 409", got.Code, got.Body)
		}
		if s := r.settled(); s != RunSucceeded {
			t.Fatalf("run ended %s", s)
		}
		if seen := probeSnapshot(); len(seen) != 1 {
			t.Fatalf("the effect must run exactly once: %v", seen)
		}
	})
}

// A denial ends the run without the effect, and cannot then be turned into approval.
func TestApprovalDenialFailsTheRun(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		k := r.mustCard()
		if got := r.resume(approver, "approval="+k.ID+"&digest="+k.Digest+"&decision=deny"); got.Code != http.StatusOK {
			t.Fatalf("denial = %d %s", got.Code, got.Body)
		}
		if s := r.settled(); s == RunSucceeded {
			t.Fatalf("a denied run succeeded")
		}
		if got := r.resume(approver, "approval="+k.ID+"&digest="+k.Digest); got.Code != http.StatusConflict {
			t.Fatalf("an approval after a denial = %d %s, want 409", got.Code, got.Body)
		}
		if seen := probeSnapshot(); len(seen) != 0 {
			t.Fatalf("the effect ran after a denial: %v", seen)
		}
	})
}

// An authorized caller who presents no approval is shown what is being asked, and
// decides nothing.
func TestApprovalCardIsShownToAnApproverOnly(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		k := r.mustCard()
		got := r.resume(approver, "")
		if got.Code != http.StatusPreconditionRequired {
			t.Fatalf("no approval presented = %d %s, want 428", got.Code, got.Body)
		}
		if !strings.Contains(string(got.Body), k.ID) || !strings.Contains(string(got.Body), k.Digest) {
			t.Fatalf("the card must name the approval and its digest: %s", got.Body)
		}
		if strings.Contains(string(r.resume(requester, "").Body), k.Digest) {
			t.Fatalf("the requester was shown the card")
		}
		r.stillParked()
	})
}

// (i) Covered by every refusal above through stillParked: the effect behind the
// approval does not run before it. This one pins it on the step's direct invocation,
// which used to answer approved:true with no decision at all.
func TestWaitForApprovalDirectInvocationDoesNotApprove(t *testing.T) {
	_, action, err := provider.ActionFor(coreProvider, "wait_for_approval")
	if err != nil {
		t.Fatal(err)
	}
	out, err := action.Run(context.Background(), provider.RunContext{Org: "acme", Input: map[string]any{"reason": "x"}})
	if err == nil {
		t.Fatalf("a direct invocation answered %v with no decision", out)
	}
	if m, ok := out.(map[string]any); ok && m["approved"] == true {
		t.Fatalf("a direct invocation approved itself: %v", out)
	}
}

// (j) A pending approval is the store's, not the process's: a rebuilt store (a
// restarted process) over the same data finds it pending and honours the decision.
func TestApprovalSurvivesAStoreRebuild(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		k := r.mustCard()
		_ = Shutdown(context.Background())
		r.app = mintedApp(t, r.dir)
		if got := r.mustCard(); got.ID != k.ID || got.Status != "pending" || got.Digest != k.Digest {
			t.Fatalf("the approval did not survive the rebuild: %+v vs %+v", got, k)
		}
		if got := r.resume(requester, "approval="+k.ID+"&digest="+k.Digest); got.Code != http.StatusForbidden {
			t.Fatalf("requester after rebuild = %d %s", got.Code, got.Body)
		}
		if got := r.resume(approver, "approval="+k.ID+"&digest="+k.Digest); got.Code != http.StatusOK {
			t.Fatalf("approval after rebuild = %d %s", got.Code, got.Body)
		}
		if s := r.settled(); s != RunSucceeded {
			t.Fatalf("run ended %s", s)
		}
	})
}

// The requester is the PERSON, not the string a credential happens to carry: an API
// key's user is its holder's row (<owner>/<name>), a person token's is the IAM sub,
// and one admin who runs a flow with her key and approves with her person token is
// still the requester.
func TestApprovalRefusesTheRequesterUnderAnotherCredential(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		aliceKey := caller{org: "acme", user: "acme/alice", key: true, admin: true}
		r := parkedRunWith(t, parked{who: aliceKey, params: gate, seen: "effect-ran"})
		alice := caller{org: "acme", user: "7d1c-alice-sub", holder: "acme/alice", admin: true}
		if got := r.approve(alice); got.Code != http.StatusForbidden {
			t.Fatalf("the requester approved her own key's request with her person token: %d %s", got.Code, got.Body)
		}
		r.stillParked()
		if got := r.approve(approver); got.Code != http.StatusOK {
			t.Fatalf("another admin = %d %s", got.Code, got.Body)
		}
	})
}

// A decision is a person's own act, held by them: an id_token names a person and is
// held by no one, and a SuperAdmin switched into another org is an operator
// inspecting it.
func TestApprovalRefusesWhatSignedRefuses(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		for _, tc := range []struct {
			name string
			c    caller
		}{
			{"an id_token", caller{org: "acme", user: "admin-bob", admin: true, idToken: true}},
			{"a SuperAdmin switched into the org", caller{org: "acme", user: "admin-bob", admin: true, super: true, owner: "admin"}},
		} {
			if got := r.approve(tc.c); got.Code != http.StatusNotFound {
				t.Fatalf("%s approved: %d %s", tc.name, got.Code, got.Body)
			}
		}
		r.stillParked()
	})
}

// The approver is shown, and the digest binds, what will run: the step's own
// snapshot with the trigger payload and earlier outputs substituted.
func TestApprovalBindsTheRenderedParameters(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		a := parkedRunWith(t, parked{who: requester, params: map[string]any{"reason": "ship to {{trigger.url}}"}, seen: "{{trigger.url}}/hook", trigger: map[string]any{"url": "https://a.example"}})
		ka := a.mustCard()
		if ka.Params == "" {
			t.Fatalf("the request keeps no parameters, so none can be shown")
		}
		for _, want := range []string{"https://a.example/hook", "ship to https://a.example"} {
			if !strings.Contains(ka.Params, want) {
				t.Fatalf("the parameters bound are not the rendered ones (want %q): %s", want, ka.Params)
			}
		}
		// The 428 shows them to an approver.
		shown := a.resume(approver, "")
		if shown.Code != http.StatusPreconditionRequired || !strings.Contains(string(shown.Body), "https://a.example/hook") {
			t.Fatalf("the approver was not shown the rendered parameters: %d %s", shown.Code, shown.Body)
		}
		// Editing the flow after the run parked changes neither what is shown nor what runs.
		if _, err := mounted.State.store.db.ExecContext(context.Background(),
			`UPDATE automations_flow_versions SET trigger_json=REPLACE(trigger_json,'/hook','/evil')`); err != nil {
			t.Fatal(err)
		}
		shown = a.resume(approver, "")
		if strings.Contains(string(shown.Body), "evil") || !strings.Contains(string(shown.Body), "https://a.example/hook") {
			t.Fatalf("a flow edit after parking moved what the approver sees: %s", shown.Body)
		}
		if got := a.approve(approver); got.Code != http.StatusOK {
			t.Fatalf("approve = %d %s", got.Code, got.Body)
		}
		if s := a.settled(); s != RunSucceeded {
			t.Fatalf("run ended %s", s)
		}
		if seen := probeSnapshot(); len(seen) != 1 || seen[0] != "https://a.example/hook" {
			t.Fatalf("what ran is not what was approved: %v", seen)
		}
	})
}

// A different trigger payload is a different request: the digest differs.
func TestApprovalDigestFollowsTheTriggerPayload(t *testing.T) {
	step := FlowStep{Name: "approve", Input: map[string]any{"reason": "ship"}}
	then := []FlowStep{{Name: "after", ProviderName: "probe", ActionName: "record", Input: map[string]any{"seen": "{{trigger.url}}"}}}
	digest := func(url string) string {
		s, th := renderApproval(step, then, map[string]any{"trigger": map[string]any{"url": url}})
		return approvalDigest("acme", approvalOperation, "u", "flows/f/runs/r/steps/approve", approvalParams(s, th))
	}
	if a, b := digest("https://a.example"), digest("https://b.example"); a == b {
		t.Fatal("two trigger payloads bound the same digest")
	}
	if a, b := digest("https://a.example"), digest("https://a.example"); a != b {
		t.Fatal("one trigger payload bound two digests")
	}
}

// An automation runs one at a time until its run is older than staleRun; a request
// that outlives that would let a second run start beside the parked one.
func TestApprovalTTLOfAnAutomationStaysInsideStaleRun(t *testing.T) {
	if d := approvalTTL(nil, true); d >= staleRun || d <= 0 {
		t.Fatalf("default ttl of an automation's run = %s, staleRun = %s", d, staleRun)
	}
	if d := approvalTTL(map[string]any{"ttl_seconds": float64(7 * 24 * 3600)}, true); d >= staleRun {
		t.Fatalf("a long ttl of an automation's run = %s, staleRun = %s", d, staleRun)
	}
	if d := approvalTTL(nil, false); d != defaultApprovalTTL {
		t.Fatalf("default ttl = %s", d)
	}
}

// A requester recorded as an application (app:<owner>/<name>) has no person the
// approval can be told apart from: an org admin could create the app, run the gated
// flow under client_credentials and approve it with their own token, one human
// releasing it. The approval is not opened at all: the run fails and the effect
// behind it never runs.
func TestApprovalIsNotOpenedForAnApplicationRequester(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		bot := caller{org: "acme", user: "app:acme/bot", app: true}
		r := parkedRunWith(t, parked{who: bot, params: gate, seen: "effect-ran"})
		if got := r.approve(approver); got.Code == http.StatusOK {
			t.Fatalf("an org admin released an application's run: %d %s", got.Code, got.Body)
		}
		if s := r.settled(); s == RunSucceeded {
			t.Fatalf("an application's gated run succeeded")
		}
		if seen := probeSnapshot(); len(seen) != 0 {
			t.Fatalf("the effect behind the approval ran: %v", seen)
		}
	})
}

// An outage of the store is not a refusal: the await keeps asking until the
// approval's own expiry, instead of failing the run when the engine's retries run out.
func TestApprovalAwaitOutlivesAStoreOutage(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		newApp(t)
		st := mounted.State.store
		ap, err := st.RequestApproval(context.Background(), Approval{
			Org: "acme", RunID: "run_x", Step: "approve", Operation: approvalOperation, Target: "t",
			ParamsDigest: "d", PolicyVersion: approvalPolicyVersion, Created: 1, ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = st.db.Close()
		got, err := AwaitApprovalActivity(context.Background(), ApprovalVerify{
			Owner: "acme", RunID: "run_x", FlowID: "f", ApprovalID: ap.ID, Step: FlowStep{Name: "approve"}, WaitMillis: 400,
		})
		if err != nil || got.Decision != approvalPending {
			t.Fatalf("a store outage ended the await: %+v, %v", got, err)
		}
	})
}

// A caller who may not see a run is told it does not exist, as another org's caller is:
// a key or an application that is not the run's requester learns nothing of it.
func TestApprovalDoesNotRevealARunToWhoCannotSeeIt(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := parkedRun(t, gate)
		for name, c := range map[string]caller{
			"another member's API key": {org: "acme", user: "acme/mallory", key: true},
			"an application":           {org: "acme", user: "app:acme/other", app: true, admin: true},
			"an id_token":              {org: "acme", user: "admin-bob", admin: true, idToken: true},
		} {
			if got := r.approve(c); got.Code != http.StatusNotFound {
				t.Fatalf("%s was told %d %s of an existing run, want 404", name, got.Code, got.Body)
			}
		}
		// The requester sees their own run, and is told why not.
		if got := r.approve(requester); got.Code != http.StatusForbidden {
			t.Fatalf("the requester = %d %s", got.Code, got.Body)
		}
	})
}

// When another member starts a shared org flow, neither the flow author nor whoever
// pressed Run may approve it; a distinct org admin can see the parked run in
// GET /v1/auto/runs and GET /v1/auto/runs/:id and decide it.
func TestApprovalOnSharedOrgFlowPreventsPresserSelfApproval(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		dir := t.TempDir()
		app := mintedApp(t, dir)
		t.Cleanup(func() { _ = Shutdown(context.Background()) })
		approvalEngine(ctx, t, "acme")
		probeReset()

		author := caller{org: "acme", user: "author-alice", admin: true}
		presser := caller{org: "acme", user: "presser-bob", admin: true}
		decider := caller{org: "acme", user: "decider-carol", admin: true}

		trigger := FlowTrigger{
			Name: "trigger", Type: TriggerTypeProvider, DisplayName: "Start",
			Strategy: "MANUAL", Settings: StepSettings{ProviderName: coreProvider, TriggerName: "manual"},
			NextAction: &FlowAction{
				Name: "approve", Type: ActionTypeProvider, DisplayName: "Approve", Valid: true,
				Settings: StepSettings{ProviderName: coreProvider, ActionName: "wait_for_approval", Input: gate},
				NextAction: &FlowAction{
					Name: "after", Type: ActionTypeProvider, DisplayName: "After", Valid: true,
					Settings: StepSettings{ProviderName: "probe", ActionName: "record", Input: map[string]any{"seen": "shared-approved"}},
				},
			},
		}
		b, _ := json.Marshal(map[string]any{"displayName": "Shared Gated Flow", "trigger": trigger})
		created := author.do(t, app, http.MethodPost, "/v1/auto/flows", string(b))
		if created.Code != http.StatusCreated {
			t.Fatalf("create flow = %d %s", created.Code, created.Body)
		}
		flow := decode[Flow](t, created)

		// Presser Bob (different org admin) starts the shared flow.
		started := presser.do(t, app, http.MethodPost, "/v1/auto/flows/"+flow.ID+"/run", "")
		if started.Code != http.StatusCreated {
			t.Fatalf("presser run flow = %d %s", started.Code, started.Body)
		}
		run := decode[FlowRun](t, started)
		r := &rig{t: t, app: app, dir: dir, runID: run.ID}
		t.Cleanup(func() {
			_, _ = mounted.State.store.db.ExecContext(context.Background(),
				`UPDATE automations_approvals SET status='denied', decided_by='cleanup' WHERE org=$1 AND run_id=$2 AND status='pending'`, "acme", run.ID)
			time.Sleep(300 * time.Millisecond)
		})
		r.waitParked()

		// Decider Carol sees the parked run via GET /v1/auto/runs and GET /v1/auto/runs/:id.
		if listed := decode[runPage](t, decider.do(t, app, http.MethodGet, "/v1/auto/runs", "")); len(listed.Data) != 1 || listed.Data[0].ID != run.ID {
			t.Fatalf("decider list runs = %+v, want [%s]", listed.Data, run.ID)
		}
		if got := decider.do(t, app, http.MethodGet, "/v1/auto/runs/"+run.ID, ""); got.Code != http.StatusOK {
			t.Fatalf("decider get run = %d %s", got.Code, got.Body)
		}

		// Neither presser Bob nor author Alice may approve it (both 403).
		if got := r.approve(presser); got.Code != http.StatusForbidden {
			t.Fatalf("presser self-approved: %d %s", got.Code, got.Body)
		}
		if got := r.approve(author); got.Code != http.StatusForbidden {
			t.Fatalf("author self-approved: %d %s", got.Code, got.Body)
		}
		r.stillParked()

		// Decider Carol approves it and the effect runs.
		if got := r.approve(decider); got.Code != http.StatusOK {
			t.Fatalf("decider approve = %d %s", got.Code, got.Body)
		}
		if s := r.settled(); s != RunSucceeded {
			t.Fatalf("run ended %s, want SUCCEEDED", s)
		}
	})
}
