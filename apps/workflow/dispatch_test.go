package workflow

// Work addressed to a machine is the machine owner's to allow. These tests drive the
// real engine through the same handler production mounts, as five different callers
// against a device registry the test controls, and read the engine back to see what
// was and was not started, and the audit trail to see what was recorded.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	tasks "hanzo.ai/tasks/pkg/tasks"
)

// actor is a caller as the identity boundary presents one.
type actor struct {
	user, org string
	admin     bool   // an admin of org, acting in it
	home      string // the org the admin bit was minted in, when it is not org
	app       bool
}

var (
	// alice owns two machines: alice-box, private, and team-box, offered to the team.
	alice = actor{user: "u-alice", org: "acme"}
	bob   = actor{user: "u-bob", org: "acme"}
	carol = actor{user: "u-carol", org: "acme", admin: true}
	// grid is the application that linked the org's fleet node, dgx.
	grid = actor{user: "app:acme/hanzo-grid", org: "acme", app: true}
	// root is a SuperAdmin of the platform acting in acme: not an admin of acme.
	root = actor{user: "u-root", org: "acme", admin: true, home: "admin"}
	// eve is an admin of another org altogether.
	eve = actor{user: "u-eve", org: "other", admin: true}
)

func (a actor) sign(rq *http.Request) {
	rq.Header.Set("X-User-Id", a.user)
	rq.Header.Set("X-Org-Id", a.org)
	if a.admin {
		rq.Header.Set("X-User-IsOrgAdmin", "true")
		rq.Header.Set("X-User-Owner", cmp.Or(a.home, a.org))
	}
	if a.app {
		rq.Header.Set("X-User-IsApp", "true")
	}
}

// call drives one request through h as a. A string or []byte body is sent as written.
func call(t *testing.T, h http.Handler, a actor, method, path string, body any) (int, string) {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	rq := httptest.NewRequest(method, path, rd)
	if body != nil {
		rq.Header.Set("Content-Type", "application/json")
	}
	a.sign(rq)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rq)
	return rec.Code, rec.Body.String()
}

// machine is one device in the registry. host is what its owner calls it; the id a
// queue names it by is machineID(host), unless id says another, which is how two
// machines come to carry one name.
type machine struct {
	org, host, owner string
	id               string
	fleet, open      bool
}

// idOf is the id the registry issued m.
func (m machine) idOf() string {
	if m.id != "" {
		return m.id
	}
	return machineID(m.host)
}

// registry is the device registry and IAM as the gate asks them: which machines the
// org holds, who may still act in it and who still administers it.
type registry struct {
	mu       sync.Mutex
	machines []machine
	down     bool
	asked    int             // questions put to the device registry
	gone     map[string]bool // people IAM no longer lets act in acme
	demoted  map[string]bool // org admins IAM no longer holds as admins
}

// roles is IAM's answer for a stored sender: carol administers acme, everyone else who
// has not gone is a member.
func (r *registry) roles(_ context.Context, _, subject string) (*client.Roles, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return &client.Roles{Member: !r.gone[subject], Admin: subject == carol.user && !r.gone[subject] && !r.demoted[subject]}, nil
}

// revoke takes the person out of the org; demote takes their admin grant; close turns
// the machine's switch for teammates' jobs off; drop unlinks the machine.
func (r *registry) revoke(user string) { r.mu.Lock(); r.gone[user] = true; r.mu.Unlock() }
func (r *registry) demote(user string) { r.mu.Lock(); r.demoted[user] = true; r.mu.Unlock() }
func (r *registry) closeJobs(host string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.machines {
		if r.machines[i].host == host {
			r.machines[i].open = false
		}
	}
}

func (r *registry) answer(_ context.Context, org, _, id, subject string) ([]client.HostDevice, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked++
	if r.down {
		return nil, errors.New("registry unreachable")
	}
	var out []client.HostDevice
	for _, m := range r.machines {
		if m.org != org || (id != "" && m.idOf() != id) || (subject != "" && m.owner != subject) {
			continue
		}
		out = append(out, client.HostDevice{ID: m.idOf(), Name: m.host, Owner: m.owner, Fleet: m.fleet, Open: m.open})
	}
	return out, nil
}

func (r *registry) fail(down bool) {
	r.mu.Lock()
	r.down = down
	r.mu.Unlock()
}

// install makes ms the device registry for the test.
func install(t *testing.T, ms ...machine) *registry {
	t.Helper()
	quiet(t)
	r := &registry{machines: ms, gone: map[string]bool{}, demoted: map[string]bool{}}
	prev, prevStanding, prevKey, prevTally, prevEchoes := hostsOf, standing, sealKey, laneTally, echoTally
	hostsOf, standing, sealKey = r.answer, r.roles, sealKeyOf([]byte("test master key, thirty-two bytes!"))
	laneTally, echoTally = newTally("workflow.lane"), newTally("workflow.echo")
	// Each test counts its senders afresh: the caps' count is the process's Coord.
	coordtest.Default(t, coord.Alone())
	t.Cleanup(func() {
		hostsOf, standing, sealKey, laneTally, echoTally = prev, prevStanding, prevKey, prevTally, prevEchoes
	})
	return r
}

// world is an engine with a GPU lane in acme and in other, the registry above, and a
// real audit trail.
func world(t *testing.T) (*tasks.Embedded, http.Handler, *registry) {
	t.Helper()
	srv := linked(t)
	if err := srv.View(tasks.Org("other")).RegisterNamespace(tasks.Namespace{NamespaceInfo: tasks.NamespaceInfo{Name: "gpu-jobs"}}); err != nil {
		t.Fatal(err)
	}
	reg := install(t,
		machine{org: "acme", host: "alice-box", owner: alice.user},
		machine{org: "acme", host: "team-box", owner: alice.user, open: true},
		machine{org: "acme", host: "dgx", owner: grid.user, fleet: true},
		machine{org: "other", host: "eve-box", owner: eve.user},
	)
	rec, err := audit.Open(t.TempDir(), "workflow-test", nil)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	prev := trail
	trail = rec
	t.Cleanup(func() { trail = prev })
	return srv, httpMux(srv), reg
}

const lane = "/v1/workflow/namespaces/gpu-jobs/activities"

// start is an activity start body, as a client writes one.
func start(id, queue, typ string, input any) map[string]any {
	return map[string]any{
		"activityId": id, "runId": id, "activityType": map[string]string{"name": typ},
		"taskQueue": queue, "input": input,
	}
}

// sentinel is a command's secret-looking content: it must reach the worker and never
// the audit trail.
const sentinel = "hunter2-sentinel-9f3"

func command() map[string]any { return map[string]any{"command": "echo " + sentinel} }

func held(t *testing.T, srv *tasks.Embedded, id string) *tasks.StandaloneActivity {
	t.Helper()
	a, ok, err := srv.View(tasks.Org("acme")).DescribeActivity("gpu-jobs", id, id)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil
	}
	return a
}

// nothingStarted fails when the engine holds any activity of acme's lane.
func nothingStarted(t *testing.T, srv *tasks.Embedded) {
	t.Helper()
	rows, _, err := srv.ActivitiesPageForOrg("acme", "gpu-jobs", "", 0)
	if err != nil || len(rows) != 0 {
		t.Fatalf("the engine holds %d activities (%v), want none", len(rows), err)
	}
}

func fields(t *testing.T, input any) map[string]any {
	t.Helper()
	m, ok := input.(map[string]any)
	if !ok {
		t.Fatalf("input is %T, want an object", input)
	}
	return m
}

// dispatched is one `workflow.dispatch` row.
type dispatched struct {
	sub, result, reason, op, host, authority, raw string
	status, size                                  int
	owners, types                                 []string
	sum                                           string
}

func dispatches(t *testing.T) []dispatched {
	t.Helper()
	recs, _, err := trail.Query(context.Background(), audit.Filter{Limit: 500})
	if err != nil {
		t.Fatalf("audit query: %v", err)
	}
	var out []dispatched
	for _, r := range recs {
		if r.Action != "workflow.dispatch" {
			continue
		}
		var a struct {
			Op        string   `json:"op"`
			Device    string   `json:"device"`
			Owners    []string `json:"owners"`
			Types     []string `json:"types"`
			Authority string   `json:"authority"`
			Size      int      `json:"input_bytes"`
			Sum       string   `json:"input_sha256"`
		}
		_ = json.Unmarshal(r.After, &a)
		raw, _ := json.Marshal(r)
		out = append(out, dispatched{
			sub: r.Actor.Sub, result: r.Outcome.Result, reason: r.Outcome.Reason, status: r.Outcome.Status,
			op: a.Op, host: a.Device, authority: a.Authority, owners: a.Owners, types: a.Types, size: a.Size, sum: a.Sum,
			raw: string(raw),
		})
	}
	return out
}

func find(rows []dispatched, keep func(dispatched) bool) (dispatched, bool) {
	for _, d := range rows {
		if keep(d) {
			return d, true
		}
	}
	return dispatched{}, false
}

func ids(t *testing.T, body, key string) []string {
	t.Helper()
	var page map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		t.Fatalf("list %s: %v", body, err)
	}
	var rows []struct {
		Execution struct {
			WorkflowId string `json:"workflowId"`
		} `json:"execution"`
	}
	if err := json.Unmarshal(page[key], &rows); err != nil {
		t.Fatalf("list %s: %v", body, err)
	}
	var out []string
	for _, row := range rows {
		out = append(out, row.Execution.WorkflowId)
	}
	slices.Sort(out)
	return out
}

// A member cannot run anything on another member's machine, however the queue is
// spelled and however the body is dressed; nothing reaches the engine.
func TestMemberCannotDispatchToAnotherMembersHost(t *testing.T) {
	srv, h, _ := world(t)
	for name, queue := range map[string]string{
		"host queue":    "queue:dev_616c6963652d626f7800000000000000.p3",
		"org-qualified": "queue:acme.dev_616c6963652d626f7800000000000000.p1",
		"gpu queue":     "gpu:dev_616c6963652d626f7800000000000000",
		"hanzod queue":  "hanzod:dev_616c6963652d626f7800000000000000.high",
		"upper case":    "QUEUE:dev_616c6963652d626f7800000000000000.P3",
		"padded":        " queue:dev_616c6963652d626f7800000000000000.p3 ",
	} {
		for _, typ := range []string{"hanzod.run", "FleetDispatchWorkflow", "research.bench", "anything.else"} {
			code, body := call(t, h, bob, http.MethodPost, lane, start("x", queue, typ, command()))
			if code != http.StatusForbidden {
				t.Errorf("%s / %s: bob got %d %s, want 403", name, typ, code, body)
			}
		}
	}
	nothingStarted(t, srv)

	// The same request with the keys written the way the engine reads them, not the way
	// a gate that looked for `taskQueue` would: every spelling decodes to alice's host.
	for name, raw := range map[string]string{
		"upper case keys":    `{"ACTIVITYID":"v1","RUNID":"v1","ACTIVITYTYPE":{"name":"hanzod.run"},"TASKQUEUE":"queue:dev_616c6963652d626f7800000000000000.p3","INPUT":{"command":"id"}}`,
		"mixed case keys":    `{"activityId":"v2","runId":"v2","ActivityType":{"Name":"hanzod.run"},"taskqueue":"queue:dev_616c6963652d626f7800000000000000.p3","input":{"command":"id"}}`,
		"repeated queue":     `{"activityId":"v3","runId":"v3","activityType":{"name":"hanzod.run"},"taskQueue":"my-app","taskQueue":"queue:dev_616c6963652d626f7800000000000000.p3","input":{}}`,
		"repeated, re-cased": `{"activityId":"v4","runId":"v4","activityType":{"name":"hanzod.run"},"taskQueue":"my-app","TaskQueue":"queue:dev_616c6963652d626f7800000000000000.p3","input":{}}`,
		"repeated type":      `{"activityId":"v5","runId":"v5","activityType":{"name":"echo"},"activityType":{"name":"hanzod.run"},"taskQueue":"queue:dev_616c6963652d626f7800000000000000.p3","input":{}}`,
		"a queue left open":  `{"activityId":"v6","runId":"v6","activityType":{"name":"hanzod.run"},"input":{}}`,
	} {
		if code, body := call(t, h, bob, http.MethodPost, lane, raw); code != http.StatusForbidden {
			t.Errorf("%s: bob got %d %s, want 403", name, code, body)
		}
	}
	nothingStarted(t, srv)

	rows := dispatches(t)
	d, ok := find(rows, func(d dispatched) bool { return d.sub == bob.user && d.result == "deny" })
	if !ok || d.status != http.StatusForbidden || d.reason == "" {
		t.Fatalf("a refused dispatch left no deny row: %+v", rows)
	}
	for _, d := range rows {
		if strings.Contains(d.raw, sentinel) {
			t.Fatalf("a command reached the audit trail: %s", d.raw)
		}
	}
}

// The owner dispatches to their own machine, and what reaches the worker names them
// whatever the body said, in every spelling of the field.
func TestOwnerDispatchesAndTheSubmitterIsTheirs(t *testing.T) {
	srv, h, _ := world(t)
	body := `{"ACTIVITYID":"o1","runId":"o1","ACTIVITYTYPE":{"name":"hanzod.run"},"TASKQUEUE":"queue:dev_616c6963652d626f7800000000000000.p3",` +
		`"IDENTITY":"u-bob","INPUT":{"command":"echo ` + sentinel + `","_SUBMITTER":"u-bob","_submitter":"u-carol"}}`
	if code, out := call(t, h, alice, http.MethodPost, lane, body); code != http.StatusOK {
		t.Fatalf("owner: %d %s", code, out)
	}
	a := held(t, srv, "o1")
	if a == nil || a.TaskQueue != "queue:dev_616c6963652d626f7800000000000000.p3" || a.Type.Name != "hanzod.run" {
		t.Fatalf("started %+v", a)
	}
	if a.Identity != alice.user {
		t.Errorf("identity %q, want the validated caller %q", a.Identity, alice.user)
	}
	in := fields(t, a.Input)
	if in["_submitter"] != alice.user || in["command"] != "echo "+sentinel || len(in) != 3 {
		t.Errorf("input %v: want the command, one _submitter naming alice and the gate's seal", in)
	}
	if sent, err := vouch("acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", inputOf(a.Input)); err != nil || sent != alice.user {
		t.Errorf("the seal on what reached the engine: %q, %v, want alice's", sent, err)
	}

	rows := dispatches(t)
	d, ok := find(rows, func(d dispatched) bool { return d.sub == alice.user && d.result == "success" })
	if !ok || d.op != "activity.start" || d.host != machineID("alice-box") || d.authority != "owner" ||
		!slices.Equal(d.owners, []string{alice.user}) || !slices.Equal(d.types, []string{"hanzod.run"}) ||
		d.size == 0 || len(d.sum) != 64 {
		t.Fatalf("the dispatch row: %+v", rows)
	}
	for _, d := range rows {
		if strings.Contains(d.raw, sentinel) {
			t.Fatalf("a command reached the audit trail: %s", d.raw)
		}
	}
}

// The org's fleet is the org admin's and the application's that linked it; a member's
// private machine is nobody else's, an org admin's included, and a SuperAdmin acting in
// the org is not its admin.
func TestFleetBelongsToOrgAdminsAndMachinesToMembers(t *testing.T) {
	srv, h, _ := world(t)
	for i, c := range []struct {
		who  actor
		host string
		want int
	}{
		{carol, "dgx", http.StatusOK},
		{grid, "dgx", http.StatusOK},
		{bob, "dgx", http.StatusForbidden},
		{alice, "dgx", http.StatusForbidden},
		{root, "dgx", http.StatusForbidden},
		{eve, "dgx", http.StatusForbidden},
		{carol, "alice-box", http.StatusForbidden},
		{grid, "alice-box", http.StatusForbidden},
		{root, "alice-box", http.StatusForbidden},
		{alice, "alice-box", http.StatusOK},
	} {
		id := "f" + strconv.Itoa(i)
		code, body := call(t, h, c.who, http.MethodPost, lane, start(id, hostQ(c.host, 3), "hanzod.run", command()))
		if code != c.want {
			t.Errorf("%s -> %s: %d %s, want %d", c.who.user, c.host, code, body, c.want)
		}
		if started := held(t, srv, id) != nil; started != (c.want == http.StatusOK) {
			t.Errorf("%s -> %s: engine holds the job = %v", c.who.user, c.host, started)
		}
	}
	rows := dispatches(t)
	if d, ok := find(rows, func(d dispatched) bool { return d.sub == carol.user && d.result == "success" }); !ok || d.authority != "org-admin" || d.host != machineID("dgx") {
		t.Errorf("the admin's dispatch row: %+v", d)
	}
	if d, ok := find(rows, func(d dispatched) bool { return d.sub == grid.user && d.result == "success" }); !ok || d.authority != "owner" {
		t.Errorf("the application's dispatch row: %+v", d)
	}
}

// A teammate may use a machine only when its owner shared it with the team and offered
// it; an application is never a teammate.
func TestTeamSharedMachineIsOpenToTeammatesOnly(t *testing.T) {
	srv, h, _ := world(t)
	if code, body := call(t, h, bob, http.MethodPost, lane, start("t1", "queue:dev_7465616d2d626f780000000000000000.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Fatalf("a teammate on a shared machine: %d %s", code, body)
	}
	if a := held(t, srv, "t1"); a == nil || fields(t, a.Input)["_submitter"] != bob.user {
		t.Fatalf("the teammate's job: %+v", a)
	}
	if code, _ := call(t, h, grid, http.MethodPost, lane, start("t2", "queue:dev_7465616d2d626f780000000000000000.p3", "hanzod.run", command())); code != http.StatusForbidden {
		t.Errorf("an application on a person's shared machine: %d, want 403", code)
	}
	d, ok := find(dispatches(t), func(d dispatched) bool { return d.sub == bob.user && d.result == "success" })
	if !ok || d.authority != "team" || !slices.Equal(d.owners, []string{alice.user}) {
		t.Errorf("the teammate's row: %+v", d)
	}
	// Sharing a machine is not sharing its queue: only its owner serves it.
	if code, _ := call(t, h, bob, http.MethodPost, lane+"/claim", map[string]any{"taskQueue": "queue:dev_7465616d2d626f780000000000000000.p3", "identity": "bob"}); code != http.StatusForbidden {
		t.Errorf("a teammate claiming a shared machine's queue: %d, want 403", code)
	}
}

// A name is display only: two machines that carry one are two machines, each reached by its
// own id and by nobody else's authority. A queue that went by the shared name reaches
// neither, so a person who took a name another holds neither blocks that holder nor
// answers for them.
func TestTwoMachinesOfOneNameAreTwoMachines(t *testing.T) {
	_, h, _ := world(t)
	aliceTwin, bobTwin := machineID("twin-a"), machineID("twin-b")
	install(t,
		machine{org: "acme", host: "twin", id: aliceTwin, owner: alice.user},
		machine{org: "acme", host: "twin", id: bobTwin, owner: bob.user},
	)
	for _, c := range []struct {
		who   actor
		queue string
		want  int
	}{
		{alice, "queue:" + aliceTwin + ".p3", http.StatusOK},
		{alice, "queue:" + bobTwin + ".p3", http.StatusForbidden},
		{bob, "queue:" + bobTwin + ".p3", http.StatusOK},
		{bob, "queue:" + aliceTwin + ".p3", http.StatusForbidden},
		{carol, "queue:" + aliceTwin + ".p3", http.StatusForbidden},
		{alice, "queue:twin.p3", http.StatusForbidden},
		{bob, "queue:twin.p3", http.StatusForbidden},
		{alice, "gpu:twin", http.StatusForbidden},
	} {
		if code, body := call(t, h, c.who, http.MethodPost, lane, start("tw-"+c.who.user+c.queue, c.queue, "hanzod.run", command())); code != c.want {
			t.Errorf("%s -> %s: %d %s, want %d", c.who.user, c.queue, code, body, c.want)
		}
	}
}

// A machine's name is never an address: every spelling a worker used to poll by is refused
// whoever sends it and whoever owns the machine, and nothing reaches the engine.
func TestAMachinesNameIsNoQueue(t *testing.T) {
	srv, h, _ := world(t)
	for _, queue := range []string{
		"queue:alice-box.p3", "queue:acme.alice-box.p1", "gpu:alice-box", "hanzod:alice-box.high",
		"QUEUE:Alice-Box.P3", " queue:alice-box.p3 ", "queue:team-box.p3", "gpu:dgx",
	} {
		for _, a := range []actor{alice, bob, carol, grid} {
			if code, body := call(t, h, a, http.MethodPost, lane, start("n", queue, "hanzod.run", command())); code != http.StatusForbidden {
				t.Errorf("%s sent work to the name %q: %d %s, want 403", a.user, queue, code, body)
			}
			if code, body := call(t, h, a, http.MethodPost, lane+"/claim", map[string]any{"taskQueue": queue}); code != http.StatusForbidden {
				t.Errorf("%s claimed from the name %q: %d %s, want 403", a.user, queue, code, body)
			}
		}
	}
	nothingStarted(t, srv)
}

// `queue:any` and the shared lane run on the org's fleet or the sender's own host:
// any authenticated org member may submit work to them, while applications, cross-org
// SuperAdmins without org membership, and malformed queue spellings are refused.
func TestOrgQueueAdmitsOrgMembersAndRefusesAppsAndForeignSuper(t *testing.T) {
	srv, h, _ := world(t)
	for _, queue := range []string{"queue:acme.any.p2", "queue:ANY.P1"} {
		for _, a := range []actor{bob, alice, carol, grid, root} {
			if code, body := call(t, h, a, http.MethodPost, lane, start("bad-q", queue, "hanzod.run", command())); code != http.StatusForbidden {
				t.Errorf("%s sent to invalid queue %s: %d %s, want 403", a.user, queue, code, body)
			}
		}
	}
	for _, queue := range []string{"queue:any.p3", "gpu-jobs", "gpu-jobs.high"} {
		for _, typ := range []string{"hanzod.run", "FleetDispatchWorkflow"} {
			for _, a := range []actor{grid, root} {
				if code, body := call(t, h, a, http.MethodPost, lane, start("a", queue, typ, command())); code != http.StatusForbidden {
					t.Errorf("%s sent %s to %s: %d %s, want 403", a.user, typ, queue, code, body)
				}
			}
		}
	}
	nothingStarted(t, srv)
	if code, body := call(t, h, carol, http.MethodPost, lane, start("any-1", "queue:any.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Fatalf("an org admin to any host: %d %s", code, body)
	}
	if a := held(t, srv, "any-1"); a == nil || fields(t, a.Input)["_submitter"] != carol.user {
		t.Fatalf("the admin's job: %+v", a)
	}
	if code, body := call(t, h, bob, http.MethodPost, lane, start("any-bob", "queue:any.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Fatalf("an org member to any host: %d %s", code, body)
	}
	if a := held(t, srv, "any-bob"); a == nil || fields(t, a.Input)["_submitter"] != bob.user {
		t.Fatalf("the member's job: %+v", a)
	}
	for _, typ := range []string{"research.bench", "fn.run", "engine.serve", "studio.render"} {
		id := "member-" + strings.ReplaceAll(typ, ".", "-")
		if code, body := call(t, h, bob, http.MethodPost, lane, start(id, "gpu-jobs", typ, map[string]any{"name": "probe"})); code != http.StatusOK {
			t.Fatalf("a member's %s on the shared lane: %d %s, want 200", typ, code, body)
		}
	}
	if code, body := call(t, h, bob, http.MethodPost, lane, start("echo-1", "gpu-jobs", "echo", map[string]any{"name": "probe"})); code != http.StatusOK {
		t.Fatalf("a member's echo on the shared lane: %d %s", code, body)
	}
	if code, _ := call(t, h, bob, http.MethodPost, lane, start("sh-1", "my-app", "hanzod.run", command())); code != http.StatusForbidden {
		t.Errorf("a command with no host named: %d, want 403", code)
	}
	if code, _ := call(t, h, bob, http.MethodPost, lane, start("bad-1", "queue:", "x", map[string]any{})); code != http.StatusForbidden {
		t.Errorf("a name that claims the worker prefix and is not one: %d, want 403", code)
	}
}

// What is for no machine in particular is the org's, as it always was, and reaches the
// engine as it was sent.
func TestAnAppsOwnQueueIsLeftAlone(t *testing.T) {
	srv, h, _ := world(t)
	in := `{"b":2,"a":{"x":[1,2,3]}}`
	body := `{"activityId":"app-1","runId":"app-1","activityType":{"name":"app.task"},"taskQueue":"my-app","identity":"somebody","input":` + in + `}`
	if code, out := call(t, h, bob, http.MethodPost, lane, body); code != http.StatusOK {
		t.Fatalf("an app's own queue: %d %s", code, out)
	}
	a := held(t, srv, "app-1")
	if a == nil || a.Identity != "somebody" || a.TaskQueue != "my-app" {
		t.Fatalf("started %+v", a)
	}
	got := fields(t, a.Input)
	if _, stamped := got["_submitter"]; stamped || len(got) != 2 {
		t.Errorf("an unaddressed job was stamped: %v", got)
	}
}

// Whatever the body says, the worker reads one `_submitter`, the caller's, and the
// gate's seal on it; input that cannot carry one is refused for a machine's queue.
func TestSubmitterIsWrittenByTheGate(t *testing.T) {
	srv, h, _ := world(t)
	body := map[string]any{"name": "probe", "_submitter": "u-bob", "_Submitter": "u-bob", "_SUBMITTER": "u-bob", "_stamp": "00", "_STAMP": "00"}
	if code, out := call(t, h, alice, http.MethodPost, lane, start("s1", "queue:dev_616c6963652d626f7800000000000000.p3", "research.bench", body)); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	in := fields(t, held(t, srv, "s1").Input)
	if in["_submitter"] != alice.user || in["name"] != "probe" || len(in) != 3 || in["_stamp"] == "00" {
		t.Fatalf("input %v: want name, a single _submitter naming alice and the gate's own seal", in)
	}
	for name, input := range map[string]any{"a string": "x", "a list": []int{1}, "a number": 3} {
		if code, out := call(t, h, alice, http.MethodPost, lane, start("n-"+name, "queue:dev_616c6963652d626f7800000000000000.p3", "research.bench", input)); code != http.StatusBadRequest {
			t.Errorf("%s as input to a machine: %d %s, want 400", name, code, out)
		}
	}
	// No input at all is an object of the sender and the seal.
	raw := `{"activityId":"s2","runId":"s2","activityType":{"name":"research.bench"},"taskQueue":"queue:dev_616c6963652d626f7800000000000000.p3"}`
	if code, out := call(t, h, alice, http.MethodPost, lane, raw); code != http.StatusOK {
		t.Fatalf("no input: %d %s", code, out)
	}
	if in := fields(t, held(t, srv, "s2").Input); in["_submitter"] != alice.user || len(in) != 2 {
		t.Errorf("input %v", in)
	}
}

// What a client writes of the gate's fields is dropped from an app's own work too, so that
// no row anywhere carries a sender the gate did not name.
func TestTheGatesFieldsAreNotAClientsToWrite(t *testing.T) {
	srv, h, _ := world(t)
	body := `{"activityId":"app-2","runId":"app-2","activityType":{"name":"app.task"},"taskQueue":"my-app","input":{"a":1,"_SUBMITTER":"u-alice","_stamp":"00"}}`
	if code, out := call(t, h, bob, http.MethodPost, lane, body); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	if in := fields(t, held(t, srv, "app-2").Input); len(in) != 1 || in["a"] != float64(1) {
		t.Errorf("an app's input is %v, want only what the app wrote", in)
	}
}

// A host nobody linked, a host that is somebody else's and a host in another org are
// refused the same way: a refusal does not say which names the org's machines have.
func TestUnknownHostAndAnotherMembersHostAreOneAnswer(t *testing.T) {
	srv, h, _ := world(t)
	codeA, bodyA := call(t, h, bob, http.MethodPost, lane, start("u1", "queue:dev_6e6f7768657265000000000000000000.p3", "hanzod.run", command()))
	codeB, bodyB := call(t, h, bob, http.MethodPost, lane, start("u2", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", command()))
	codeC, bodyC := call(t, h, bob, http.MethodPost, lane, start("u3", "queue:dev_6576652d626f78000000000000000000.p3", "hanzod.run", command()))
	if codeA != http.StatusForbidden || codeB != codeA || codeC != codeA || bodyA != bodyB || bodyA != bodyC {
		t.Fatalf("unknown %d %s / another's %d %s / another org's %d %s", codeA, bodyA, codeB, bodyB, codeC, bodyC)
	}
	if code, _ := call(t, h, alice, http.MethodPost, lane, start("u4", "queue:dev_6e6f7768657265000000000000000000.p3", "hanzod.run", command())); code != http.StatusForbidden {
		t.Errorf("an owner naming a host nobody linked: %d, want 403", code)
	}
	// Another org's admin cannot reach acme's machine from their own shard.
	if code, _ := call(t, h, eve, http.MethodPost, lane, start("u5", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", command())); code != http.StatusForbidden {
		t.Errorf("another org naming acme's machine: %d, want 403", code)
	}
	if code, _ := call(t, h, eve, http.MethodPost, lane, start("u6", "queue:dev_6576652d626f78000000000000000000.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Errorf("another org's own machine: %d, want 200", code)
	}
	nothingStarted(t, srv)
}

// A registry that cannot answer is not "no such host" and not "yes": nothing starts,
// nothing is served. Work that needs no machine's say does not need the registry.
func TestRegistryDownFailsClosed(t *testing.T) {
	srv, h, reg := world(t)
	reg.fail(true)
	if code, body := call(t, h, alice, http.MethodPost, lane, start("d1", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", command())); code != http.StatusServiceUnavailable {
		t.Fatalf("an owner while the registry is down: %d %s, want 503", code, body)
	}
	if code, _ := call(t, h, alice, http.MethodPost, lane+"/claim", map[string]any{"taskQueue": "queue:dev_616c6963652d626f7800000000000000.p3", "identity": "alice"}); code != http.StatusServiceUnavailable {
		t.Errorf("a claim while the registry is down: %d, want 503", code)
	}
	nothingStarted(t, srv)
	echo := start("d2", "queue:dev_616c6963652d626f7800000000000000.p3", "echo", map[string]any{"say": "hi"})
	if code, body := call(t, h, bob, http.MethodPost, lane, echo); code != http.StatusOK {
		t.Errorf("an echo needs no machine's say: %d %s", code, body)
	}
	// A render graph is not an echo: the worker that takes it posts its owner's token to
	// a URL the graph names, so it needs the machine's owner's say like a command.
	render := start("d2r", "queue:dev_616c6963652d626f7800000000000000.p3", "studio.render", map[string]any{"prompt": map[string]any{}})
	if code, body := call(t, h, bob, http.MethodPost, lane, render); code != http.StatusServiceUnavailable {
		t.Errorf("a render job for another's machine with the registry down: %d %s, want 503", code, body)
	}
	if code, body := call(t, h, bob, http.MethodPost, lane, start("d3", "my-app", "app.task", map[string]any{})); code != http.StatusOK {
		t.Errorf("an app's own queue: %d %s", code, body)
	}
}

// The shared lane runs a sender's work on the sender's own machines, and on the org's
// fleet for any authenticated human member of the org (never an app or foreign
// SuperAdmin, and never another person's private laptop). mayRun asks IAM first, so
// this is the second lock on the same door, and it is pinned apart from the first.
func TestTheLaneServesASenderOnlyWhereItsAuthorityReaches(t *testing.T) {
	own := client.HostDevice{Owner: "u-ann"}
	fleet := client.HostDevice{Owner: "u-ops", Fleet: true}
	other := client.HostDevice{Owner: "u-bob"}
	member := who{org: "acme", user: "u-ann"}
	admin := who{org: "acme", user: "u-ann", orgAdmin: true}
	app := who{org: "acme", user: "app:bot", orgAdmin: true, app: true}
	foreignSuper := who{org: "acme", user: "u-root", foreignSuper: true}
	for _, c := range []struct {
		name string
		s    who
		d    client.HostDevice
		want bool
	}{
		{"a member on her own machine", member, own, true},
		{"a member on the fleet", member, fleet, true},
		{"a member on another person's machine", member, other, false},
		{"an admin on the fleet", admin, fleet, true},
		{"an admin on another person's machine", admin, other, false},
		{"an app on the fleet", app, fleet, false},
		{"a foreign superadmin on the fleet", foreignSuper, fleet, false},
		{"nobody on her own machine", who{org: "acme"}, client.HostDevice{}, false},
	} {
		if got := servesLane(c.s, c.d); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Only the machine's owner serves its queue, and a claim names one: an empty name is the
// next job of any queue.
func TestOnlyTheOwnerServesAMachinesQueue(t *testing.T) {
	srv, h, _ := world(t)
	if code, body := call(t, h, alice, http.MethodPost, lane, start("j1", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Fatalf("dispatch: %d %s", code, body)
	}
	claim := func(a actor, body any) (int, string) { return call(t, h, a, http.MethodPost, lane+"/claim", body) }
	worker := map[string]any{"taskQueue": "queue:dev_616c6963652d626f7800000000000000.p3", "identity": "alice-box", "leaseSeconds": 60}

	for _, a := range []actor{bob, carol, grid, root, eve} {
		if code, body := claim(a, worker); code != http.StatusForbidden {
			t.Errorf("%s claiming alice's queue: %d %s, want 403", a.user, code, body)
		}
	}
	for name, raw := range map[string]string{
		"upper case key":        `{"TASKQUEUE":"queue:dev_616c6963652d626f7800000000000000.p3"}`,
		"re-cased after empty":  `{"taskQueue":"","TASKqueue":"queue:dev_616c6963652d626f7800000000000000.p3"}`,
		"legacy spelling":       `{"taskQueue":"gpu:dev_616c6963652d626f7800000000000000"}`,
		"another legacy":        `{"taskQueue":"hanzod:dev_616c6963652d626f7800000000000000.low"}`,
		"padded and upper case": `{"taskQueue":" QUEUE:dev_616c6963652d626f7800000000000000.P3 "}`,
	} {
		if code, body := claim(bob, raw); code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", name, code, body)
		}
	}
	for name, raw := range map[string]string{
		"no body":       ``,
		"no queue":      `{}`,
		"empty queue":   `{"taskQueue":""}`,
		"blank queue":   `{"taskQueue":"   "}`,
		"queue emptied": `{"taskQueue":"queue:dev_616c6963652d626f7800000000000000.p3","taskqueue":""}`,
		"not JSON":      `not json`,
	} {
		for _, a := range []actor{bob, alice} {
			if code, body := claim(a, raw); code != http.StatusBadRequest {
				t.Errorf("%s by %s: %d %s, want 400", name, a.user, code, body)
			}
		}
	}
	if a := held(t, srv, "j1"); a == nil || a.Status == "ACTIVITY_TASK_STATE_STARTED" || a.LeaseToken != "" {
		t.Fatalf("a refused claim took the job: %+v", a)
	}

	// The shared lane is served by the owner of a live machine of the org.
	if code, body := call(t, h, carol, http.MethodPost, lane, start("l1", "gpu-jobs", "research.bench", map[string]any{"n": 1})); code != http.StatusOK {
		t.Fatalf("lane job: %d %s", code, body)
	}
	for _, a := range []actor{bob, carol, root} {
		if code, _ := claim(a, map[string]any{"taskQueue": "gpu-jobs", "identity": "x"}); code != http.StatusForbidden {
			t.Errorf("%s claiming the shared lane with no machine: %d, want 403", a.user, code)
		}
	}

	code, body := claim(alice, worker)
	if code != http.StatusOK {
		t.Fatalf("the owner's claim: %d %s", code, body)
	}
	var got tasks.StandaloneActivity
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.Execution.WorkflowId != "j1" || got.LeaseToken == "" {
		t.Fatalf("claimed %s (%v)", body, err)
	}
	// An admin's benchmark is not alice's to run: neither of her machines is the admin's or
	// the fleet's, so what was sent goes back and she is told there is nothing. A claim of
	// the lane reaches the owner of a machine, and a job reaches a machine only where the
	// lane allows.
	if code, body := claim(alice, map[string]any{"taskQueue": "gpu-jobs", "identity": machineID("alice-box"), "leaseSeconds": 60}); code != http.StatusNoContent {
		t.Errorf("an owner of a machine claiming an admin's job from the shared lane: %d %s, want 204", code, body)
	}
	if a := held(t, srv, "l1"); a == nil || a.Status == "ACTIVITY_TASK_STATE_STARTED" || a.LeaseToken != "" {
		t.Fatalf("an admin's job stayed claimed by a machine that may not run it: %+v", a)
	}

	// Nobody else reports on the claimed job, reads it, cancels it or lists it.
	job := lane + "/j1/j1"
	finish := map[string]any{"result": map[string]any{"ok": true}, "identity": "alice-box", "leaseEpoch": got.LeaseEpoch, "leaseToken": got.LeaseToken}
	for _, a := range []actor{bob, carol, grid, eve} {
		for _, verb := range []string{"complete", "fail", "release", "heartbeat"} {
			if code, _ := call(t, h, a, http.MethodPost, job+"/"+verb, finish); code != http.StatusForbidden && !(a == eve && code == http.StatusNotFound) {
				t.Errorf("%s %s on alice's job: %d, want 403", a.user, verb, code)
			}
		}
	}
	for _, a := range []actor{bob, grid} {
		for _, r := range []struct{ method, path string }{
			{http.MethodGet, job},
			{http.MethodGet, job + "/history"},
			{http.MethodPost, job + "/cancel"},
		} {
			if code, _ := call(t, h, a, r.method, r.path, map[string]any{"reason": "x"}); code != http.StatusForbidden {
				t.Errorf("%s %s %s: %d, want 403", a.user, r.method, r.path, code)
			}
		}
	}
	if code, _ := call(t, h, eve, http.MethodGet, job, nil); code != http.StatusNotFound {
		t.Errorf("another org reading acme's job: %d, want 404", code)
	}
	if a := held(t, srv, "j1"); a == nil || a.Status != "ACTIVITY_TASK_STATE_STARTED" {
		t.Fatalf("a refused report changed the job: %+v", a)
	}

	// An org admin reads and cancels what is on the org's queues, and sees the listing.
	for _, r := range []struct{ method, path string }{{http.MethodGet, job}, {http.MethodGet, job + "/history"}} {
		if code, body := call(t, h, carol, r.method, r.path, nil); code != http.StatusOK {
			t.Errorf("an admin's %s %s: %d %s", r.method, r.path, code, body)
		}
	}
	list := func(a actor) []string {
		code, body := call(t, h, a, http.MethodGet, lane, nil)
		if code != http.StatusOK {
			t.Fatalf("%s listing: %d %s", a.user, code, body)
		}
		return ids(t, body, "activities")
	}
	if got := list(bob); len(got) != 0 {
		t.Errorf("bob lists %v, want nothing: neither is his", got)
	}
	if got := list(carol); !slices.Equal(got, []string{"j1", "l1"}) {
		t.Errorf("an org admin lists %v, want both", got)
	}
	if got := list(alice); !slices.Equal(got, []string{"j1"}) {
		t.Errorf("the machine's owner lists %v, want what is on their own queue and not the lane's", got)
	}

	// And the worker completes what it claimed.
	if code, body := call(t, h, alice, http.MethodPost, job+"/complete", finish); code != http.StatusOK {
		t.Fatalf("the owner's complete: %d %s", code, body)
	}
	if a := held(t, srv, "j1"); a == nil || a.Status != "ACTIVITY_TASK_STATE_COMPLETED" {
		t.Fatalf("after complete: %+v", a)
	}
}

// The sender may read and cancel what they sent, and nobody else but the machine's
// owner and an org admin.
func TestSenderTouchesTheirOwnWork(t *testing.T) {
	srv, h, _ := world(t)
	if code, body := call(t, h, bob, http.MethodPost, lane, start("b1", "queue:dev_7465616d2d626f780000000000000000.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Fatalf("dispatch: %d %s", code, body)
	}
	job := lane + "/b1/b1"
	if code, body := call(t, h, bob, http.MethodGet, job, nil); code != http.StatusOK {
		t.Errorf("the sender reading: %d %s", code, body)
	}
	if code, _ := call(t, h, grid, http.MethodGet, job, nil); code != http.StatusForbidden {
		t.Errorf("another reading: %d, want 403", code)
	}
	if code, body := call(t, h, bob, http.MethodPost, job+"/cancel", map[string]any{"reason": "changed my mind"}); code != http.StatusOK {
		t.Errorf("the sender cancelling: %d %s", code, body)
	}
	if a := held(t, srv, "b1"); a == nil || a.Status != "ACTIVITY_TASK_STATE_CANCELED" {
		t.Errorf("after cancel: %+v", a)
	}
}

// A workflow, a schedule and an MCP call start work as an activity does, and are
// admitted the same way.
func TestWorkflowScheduleAndMCPAreAdmittedLikeAnActivity(t *testing.T) {
	srv, h, _ := world(t)
	view := srv.View(tasks.Org("acme"))
	wf := func(id, queue string) map[string]any {
		return map[string]any{
			"workflowId": id, "runId": id, "workflowType": map[string]string{"name": "hanzod.run"},
			"taskQueue": map[string]string{"name": queue}, "input": command(),
		}
	}
	const workflows = "/v1/workflow/namespaces/gpu-jobs/workflows"
	if code, body := call(t, h, bob, http.MethodPost, workflows, wf("w1", "queue:dev_616c6963652d626f7800000000000000.p3")); code != http.StatusForbidden {
		t.Errorf("a member's workflow on another's host: %d %s, want 403", code, body)
	}
	if code, body := call(t, h, bob, http.MethodPost, workflows+"/signal-with-start",
		`{"workflowId":"w2","WORKFLOWTYPE":{"name":"hanzod.run"},"TASKQUEUE":{"name":"queue:dev_616c6963652d626f7800000000000000.p3"},"signalName":"go"}`); code != http.StatusForbidden {
		t.Errorf("a member's signal-with-start: %d %s, want 403", code, body)
	}
	if code, body := call(t, h, alice, http.MethodPost, workflows, wf("w3", "queue:dev_616c6963652d626f7800000000000000.p3")); code != http.StatusOK {
		t.Fatalf("the owner's workflow: %d %s", code, body)
	}
	if w, ok, err := view.DescribeWorkflow("gpu-jobs", "w3", ""); err != nil || !ok || fields(t, w.Input)["_submitter"] != alice.user {
		t.Fatalf("the owner's workflow input: %+v %v %v", w, ok, err)
	}
	if w, _, _ := view.DescribeWorkflow("gpu-jobs", "w3", ""); true {
		if sent, err := vouch("acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", inputOf(w.Input)); err != nil || sent != alice.user {
			t.Errorf("the workflow's seal: %q, %v, want alice's", sent, err)
		}
	}

	const schedules = "/v1/workflow/namespaces/gpu-jobs/schedules"
	sched := func(id, queue string) map[string]any {
		return map[string]any{
			"scheduleId": id, "spec": map[string]any{"interval": []map[string]string{{"interval": "1h"}}},
			"action": map[string]any{"activityType": map[string]string{"name": "hanzod.run"}, "taskQueue": queue, "input": command()},
		}
	}
	if code, body := call(t, h, bob, http.MethodPost, schedules, sched("s1", "queue:dev_616c6963652d626f7800000000000000.p3")); code != http.StatusForbidden {
		t.Errorf("a member's schedule on another's host: %d %s, want 403", code, body)
	}
	if code, body := call(t, h, alice, http.MethodPost, schedules, sched("s2", "queue:dev_616c6963652d626f7800000000000000.p3")); code != http.StatusOK {
		t.Fatalf("the owner's schedule: %d %s", code, body)
	}
	if s, ok, err := view.DescribeSchedule("gpu-jobs", "s2"); err != nil || !ok || fields(t, s.Action.Input)["_submitter"] != alice.user {
		t.Fatalf("the owner's schedule input: %+v %v %v", s, ok, err)
	}
	if sc, _, _ := view.DescribeSchedule("gpu-jobs", "s2"); true {
		if sent, err := vouch("acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", inputOf(sc.Action.Input)); err != nil || sent != alice.user {
			t.Errorf("the schedule's seal: %q, %v, want alice's", sent, err)
		}
	}
	// Pointing one's own schedule at another's machine is a new address, and refused.
	if code, body := call(t, h, alice, http.MethodPost, schedules+"/s2", sched("s2", "queue:dev_7465616d2d626f780000000000000000.p3")); code != http.StatusOK {
		t.Errorf("an owner moving a schedule between their own machines: %d %s", code, body)
	}
	if code, body := call(t, h, bob, http.MethodPost, schedules+"/s2", sched("s2", "queue:dev_7465616d2d626f780000000000000000.p3")); code != http.StatusForbidden {
		t.Errorf("a member rewriting another's schedule: %d %s, want 403", code, body)
	}
	if code, _ := call(t, h, bob, http.MethodDelete, schedules+"/s2", nil); code != http.StatusForbidden {
		t.Errorf("a member deleting another's schedule: %d, want 403", code)
	}
	if code, body := call(t, h, bob, http.MethodGet, schedules, nil); code != http.StatusOK || strings.Contains(body, "s2") {
		t.Errorf("a member lists another's schedule: %d %s", code, body)
	}

	rpc := func(name string, args map[string]any) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
	}
	const mcp = "/v1/workflow/mcp"
	args := func(id, queue string) map[string]any {
		return map[string]any{"namespace": "gpu-jobs", "workflow_id": id, "workflow_type": "hanzod.run", "task_queue": queue, "input": command()}
	}
	if code, body := call(t, h, bob, http.MethodPost, mcp, rpc("start_workflow", args("m1", "queue:dev_616c6963652d626f7800000000000000.p3"))); code != http.StatusForbidden {
		t.Errorf("a member's MCP start on another's host: %d %s, want 403", code, body)
	}
	if code, body := call(t, h, bob, http.MethodPost, mcp, rpc("create_schedule", map[string]any{
		"namespace": "gpu-jobs", "schedule_id": "m2", "cron": "@every 1h", "activity_type": "hanzod.run", "task_queue": "queue:dev_616c6963652d626f7800000000000000.p3"})); code != http.StatusForbidden {
		t.Errorf("a member's MCP schedule on another's host: %d %s, want 403", code, body)
	}
	if code, body := call(t, h, alice, http.MethodPost, mcp, rpc("start_workflow", args("m3", "queue:dev_616c6963652d626f7800000000000000.p3"))); code != http.StatusOK {
		t.Fatalf("the owner's MCP start: %d %s", code, body)
	}
	if w, ok, err := view.DescribeWorkflow("gpu-jobs", "m3", ""); err != nil || !ok || fields(t, w.Input)["_submitter"] != alice.user {
		t.Fatalf("the owner's MCP workflow input: %+v %v %v", w, ok, err)
	}
	if w, _, _ := view.DescribeWorkflow("gpu-jobs", "m3", ""); true {
		if sent, err := vouch("acme", "hanzod.run", "queue:dev_616c6963652d626f7800000000000000.p3", inputOf(w.Input)); err != nil || sent != alice.user {
			t.Errorf("the MCP workflow's seal: %q, %v, want alice's", sent, err)
		}
	}
	if code, _ := call(t, h, bob, http.MethodPost, mcp, rpc("terminate_workflow", map[string]any{"namespace": "gpu-jobs", "workflow_id": "m3"})); code != http.StatusForbidden {
		t.Errorf("a member terminating work in the fleet's namespace over MCP: %d, want 403", code)
	}
	if w, ok, _ := view.DescribeWorkflow("gpu-jobs", "m3", ""); !ok || w.Status != "WORKFLOW_EXECUTION_STATUS_RUNNING" {
		t.Errorf("the workflow after a refused terminate: %+v", w)
	}
}

// In the namespaces a worker polls, the verbs the gate has not read change state for an
// org admin only; reads, and every other namespace, are the engine's.
func TestFleetNamespacesAreChangedByOrgAdmins(t *testing.T) {
	_, h, _ := world(t)
	for _, ns := range []string{"gpu-jobs", "fleet"} {
		base := "/v1/workflow/namespaces/" + ns
		for _, r := range []struct{ method, path string }{
			{http.MethodDelete, base},
			{http.MethodPost, base + "/batches"},
		} {
			if code, body := call(t, h, bob, r.method, r.path, map[string]any{}); code != http.StatusForbidden {
				t.Errorf("a member's %s %s: %d %s, want 403", r.method, r.path, code, body)
			}
		}
		if code, _ := call(t, h, carol, http.MethodPost, base+"/batches", map[string]any{}); code == http.StatusForbidden {
			t.Errorf("an org admin's batch in %s was refused by the gate", ns)
		}
		if code, _ := call(t, h, bob, http.MethodGet, base+"/workflows", nil); code == http.StatusForbidden {
			t.Errorf("a member's read of %s was refused by the gate", ns)
		}
	}
	if code, _ := call(t, h, bob, http.MethodPost, "/v1/workflow/namespaces/scratch/batches", map[string]any{}); code == http.StatusForbidden {
		t.Errorf("a namespace no worker polls was closed to a member")
	}
}

// A credential whose kind and subject disagree is refused before anything is read.
func TestCredentialKindMustMatchSubject(t *testing.T) {
	_, h, _ := world(t)
	liar := actor{user: "u-mallory", org: "acme", app: true}
	if code, _ := call(t, h, liar, http.MethodPost, lane, start("k1", "my-app", "app.task", map[string]any{})); code != http.StatusForbidden {
		t.Errorf("a person marked as an application: %d, want 403", code)
	}
	liar = actor{user: "app:acme/x", org: "acme"}
	if code, _ := call(t, h, liar, http.MethodPost, lane, start("k2", "my-app", "app.task", map[string]any{})); code != http.StatusForbidden {
		t.Errorf("an application not marked as one: %d, want 403", code)
	}
}

// The plane writes are admitted as the surface is, as the person the call states.
func TestPlaneWritesAreAdmittedLikeTheSurface(t *testing.T) {
	srv, _, _ := world(t)
	as := func(a actor) context.Context {
		t.Helper()
		return zip.WithCaller(context.Background(), zip.Caller{Org: a.org, User: a.user, OrgAdmin: a.admin, Owner: cmp.Or(a.home, a.org)})
	}
	enqueue := func(a actor, id, queue, typ string) error {
		in := job(id)
		in.Queue, in.Type, in.Input = queue, typ, []byte(`{"command":"echo `+sentinel+`"}`)
		_, err := planeEnqueue(as(a), in)
		return err
	}
	if err := enqueue(bob, "p1", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run"); httpStatus(err) != http.StatusForbidden {
		t.Fatalf("a member enqueueing to another's host: %v, want 403", err)
	}
	if err := enqueue(grid, "p2-app", "gpu-jobs", "hanzod.run"); httpStatus(err) != http.StatusForbidden {
		t.Fatalf("an app's command for any host: %v, want 403", err)
	}
	if err := enqueue(root, "p2-root", "gpu-jobs", "hanzod.run"); httpStatus(err) != http.StatusForbidden {
		t.Fatalf("a foreign superadmin's command for any host: %v, want 403", err)
	}
	nothingStarted(t, srv)
	if err := enqueue(bob, "p2", "gpu-jobs", "engine.serve"); err != nil {
		t.Fatalf("a member enqueueing inference to org gpu-jobs: %v", err)
	}
	if err := enqueue(alice, "p3", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run"); err != nil {
		t.Fatalf("the owner: %v", err)
	}
	if err := enqueue(carol, "p4", "gpu-jobs", "hanzod.run"); err != nil {
		t.Fatalf("an org admin's command for any host: %v", err)
	}
	if a := held(t, srv, "p3"); a == nil || fields(t, a.Input)["_submitter"] != alice.user || a.Identity != alice.user {
		t.Fatalf("the owner's job: %+v", a)
	}

	// An id that names another's job is not a retry of one's own.
	if err := enqueue(bob, "p3", "gpu-jobs", "echo"); httpStatus(err) != http.StatusConflict {
		t.Errorf("a member re-using another's job id: %v, want 409", err)
	}
	if err := enqueue(alice, "p3", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run"); err != nil {
		t.Errorf("the owner's own retry: %v", err)
	}

	read := func(a actor, id string) error {
		_, err := planeActivity(as(a), &client.ActivityIn{Namespace: "gpu-jobs", ID: id})
		return err
	}
	cancel := func(a actor, id string) error {
		_, err := planeCancel(as(a), &client.CancelIn{Namespace: "gpu-jobs", ID: id})
		return err
	}
	if err := read(bob, "p3"); httpStatus(err) != http.StatusNotFound {
		t.Errorf("a member reading another's job: %v, want 404", err)
	}
	if err := cancel(bob, "p3"); httpStatus(err) != http.StatusNotFound {
		t.Errorf("a member cancelling another's job: %v, want 404", err)
	}
	if err := read(bob, "p2"); err != nil {
		t.Errorf("a member reading their own lane job: %v", err)
	}
	if err := read(alice, "p3"); err != nil {
		t.Errorf("the owner reading: %v", err)
	}
	if err := read(carol, "p3"); err != nil {
		t.Errorf("an org admin reading: %v", err)
	}
	page := func(a actor) []string {
		out, err := planeActivities(as(a), &client.ActivitiesIn{Namespace: "gpu-jobs"})
		if err != nil {
			t.Fatal(err)
		}
		var rows []tasks.StandaloneActivity
		if err := json.Unmarshal(out.Rows, &rows); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range rows {
			got = append(got, r.Execution.WorkflowId)
		}
		slices.Sort(got)
		return got
	}
	if got := page(bob); !slices.Equal(got, []string{"p2"}) {
		t.Errorf("a member's page holds %v, want their own lane job", got)
	}
	if got := page(alice); !slices.Equal(got, []string{"p3"}) {
		t.Errorf("the owner's page holds %v, want their queue and not the lane's", got)
	}
	if got := page(carol); !slices.Equal(got, []string{"p2", "p3", "p4"}) {
		t.Errorf("an org admin's page holds %v", got)
	}
	if err := cancel(alice, "p3"); err != nil {
		t.Errorf("the owner cancelling: %v", err)
	}
}

// What a worker polls is told from what an app names, in the bytes a worker polls it by.
// A worker's prefix or the lane in any other case, or padded, is refused: the engine matches
// a queue by its bytes, so work forwarded under one would wait for a worker that never
// polls it.
func TestClassifyReadsQueuesAsWorkersPollThem(t *testing.T) {
	dgx := machineID("dgx")
	for raw, want := range map[string]struct {
		q  queue
		ok bool
	}{
		"queue:" + dgx + ".p3":   {queue{shapeHost, dgx}, true},
		"queue:any.p2":           {queue{shapeLane, ""}, true},
		"gpu:" + dgx:             {queue{shapeHost, dgx}, true},
		"gpu:" + dgx + ".high":   {queue{shapeHost, dgx}, true},
		"hanzod:" + dgx + ".low": {queue{shapeHost, dgx}, true},
		"gpu-jobs":               {queue{shapeLane, ""}, true},
		"gpu-jobs.low":           {queue{shapeLane, ""}, true},
		"fleet":                  {queue{}, true},
		"my-app":                 {queue{}, true},
		"default":                {queue{}, true},
		"":                       {queue{}, true},
		// A machine is named by its id and by nothing it is called, and an org is no part of
		// a queue: each of these claims a worker's prefix and addresses nobody.
		"QUEUE:" + strings.ToUpper(dgx) + ".P4": {queue{}, false},
		"Queue:" + dgx + ".p3":                  {queue{}, false},
		" queue:" + dgx + ".p3":                 {queue{}, false},
		"queue:" + dgx + ".p3 ":                 {queue{}, false},
		"queue:" + dgx + ".p3\n":                {queue{}, false},
		"GPU:" + dgx:                            {queue{}, false},
		"gpu:" + dgx + " ":                      {queue{}, false},
		"HANZOD:" + dgx:                         {queue{}, false},
		"GPU-JOBS":                              {queue{}, false},
		"Gpu-Jobs.High":                         {queue{}, false},
		" gpu-jobs":                             {queue{}, false},
		"gpu-jobs ":                             {queue{}, false},
		"QUEUE:ANY.P2":                          {queue{}, false},
		"queue:dgx.p3":                          {queue{}, false},
		"queue:acme.dgx.p1":                     {queue{}, false},
		"queue:acme." + dgx + ".p1":             {queue{}, false},
		"queue:acme.any.p4":                     {queue{}, false},
		"gpu:dgx":                               {queue{}, false},
		"gpu:dgx.high":                          {queue{}, false},
		"hanzod:dgx.low":                        {queue{}, false},
		"gpu:" + dgx + ".p3":                    {queue{}, false},
		"gpu:dev_ABC":                           {queue{}, false},
		"gpu:dg_x":                              {queue{}, false},
		"gpu:My Mac.local":                      {queue{}, false},
		"hanzod:dgx_1":                          {queue{}, false},
		"gpu:":                                  {queue{}, false},
		"queue:":                                {queue{}, false},
		"queue:dgx":                             {queue{}, false},
		"queue:" + dgx:                          {queue{}, false},
		"queue:" + dgx + ".p9":                  {queue{}, false},
		"queue:a.b.c.p1":                        {queue{}, false},
		"queue:dg_x.p1":                         {queue{}, false},
	} {
		if got, ok := classify(raw); got != want.q || ok != want.ok {
			t.Errorf("classify(%q) = %+v %v, want %+v %v", raw, got, ok, want.q, want.ok)
		}
	}
}

// stream is an event stream read as it is written.
type stream struct {
	mu  sync.Mutex
	h   http.Header
	buf bytes.Buffer
}

func (s *stream) Header() http.Header { return s.h }
func (s *stream) WriteHeader(int)     {}
func (s *stream) Flush()              {}

func (s *stream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *stream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// watch opens the event stream as a and returns it with the function that closes it.
func watch(t *testing.T, h http.Handler, a actor) (*stream, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	rq := httptest.NewRequest(http.MethodGet, "/v1/workflow/events", nil).WithContext(ctx)
	a.sign(rq)
	s := &stream{h: http.Header{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(s, rq)
	}()
	waitFor(t, s, "hanzo-tasks event stream")
	return s, func() { cancel(); <-done }
}

func waitFor(t *testing.T, s *stream, want string) {
	t.Helper()
	for range 400 {
		if strings.Contains(s.text(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the stream never carried %q: %s", want, s.text())
}

// The event stream carries each job's whole row, command and lease included. A member
// sees the events of their own work, of work for no machine in particular and of the
// machines they own; never another member's command.
func TestEventStreamHidesAnotherMembersWork(t *testing.T) {
	_, h, _ := world(t)
	forAlice, stopAlice := watch(t, h, alice)
	defer stopAlice()
	forBob, stopBob := watch(t, h, bob)
	defer stopBob()
	forCarol, stopCarol := watch(t, h, carol)
	defer stopCarol()

	if code, body := call(t, h, alice, http.MethodPost, lane, start("e1", "queue:dev_616c6963652d626f7800000000000000.p3", "hanzod.run", command())); code != http.StatusOK {
		t.Fatalf("dispatch: %d %s", code, body)
	}
	code, body := call(t, h, alice, http.MethodPost, lane+"/claim", map[string]any{"taskQueue": "queue:dev_616c6963652d626f7800000000000000.p3", "identity": "alice-box", "leaseSeconds": 60})
	var got tasks.StandaloneActivity
	if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil {
		t.Fatalf("claim: %d %s", code, body)
	}
	beat := map[string]any{"details": map[string]any{"line": sentinel}, "identity": "alice-box", "leaseEpoch": got.LeaseEpoch, "leaseToken": got.LeaseToken}
	if code, body := call(t, h, alice, http.MethodPost, lane+"/e1/e1/heartbeat", beat); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, body)
	}
	if code, body := call(t, h, bob, http.MethodPost, lane, start("e2", "my-app", "app.task", map[string]any{"visible": true})); code != http.StatusOK {
		t.Fatalf("app task: %d %s", code, body)
	}

	// Events reach every stream in order, so once bob has the later one he was shown or
	// refused the earlier ones.
	waitFor(t, forBob, "visible")
	waitFor(t, forAlice, "visible")
	waitFor(t, forCarol, "visible")
	for _, c := range []struct {
		name string
		s    *stream
		sees bool
	}{{"the owner", forAlice, true}, {"an org admin", forCarol, true}, {"another member", forBob, false}} {
		text := c.s.text()
		for _, leak := range []string{sentinel, machineID("alice-box"), "leaseToken", `"_submitter":"u-alice"`} {
			if strings.Contains(text, leak) != c.sees {
				t.Errorf("%s: the stream carrying %q = %v, want %v\n%s", c.name, leak, !c.sees, c.sees, text)
			}
		}
		if !strings.Contains(text, "my-app") {
			t.Errorf("%s: the stream lost an app's own event", c.name)
		}
	}
}

// A job started over HTTP has a run of its own, and the plane cancels the run it is
// told to, by the same rule: the sender or the machine's owner, never another member.
func TestPlaneCancelNamesTheRun(t *testing.T) {
	srv, h, _ := world(t)
	body := map[string]any{
		"activityId": "r1", "runId": "run-9", "activityType": map[string]string{"name": "hanzod.run"},
		"taskQueue": "queue:dev_616c6963652d626f7800000000000000.p3", "input": command(),
	}
	if code, out := call(t, h, alice, http.MethodPost, lane, body); code != http.StatusOK {
		t.Fatalf("dispatch: %d %s", code, out)
	}
	as := func(a actor) context.Context {
		return zip.WithCaller(context.Background(), zip.Caller{Org: a.org, User: a.user, OrgAdmin: a.admin, Owner: cmp.Or(a.home, a.org)})
	}
	cancel := func(a actor, run string) error {
		_, err := planeCancel(as(a), &client.CancelIn{Namespace: "gpu-jobs", ID: "r1", Run: run})
		return err
	}
	if err := cancel(alice, ""); httpStatus(err) != http.StatusNotFound {
		t.Errorf("a cancel that names no run, for a job whose run is not its id: %v, want 404", err)
	}
	if err := cancel(bob, "run-9"); httpStatus(err) != http.StatusNotFound {
		t.Errorf("another member cancelling the run: %v, want 404", err)
	}
	if a, _, _ := srv.View(tasks.Org("acme")).DescribeActivity("gpu-jobs", "r1", "run-9"); a == nil || a.Status == "ACTIVITY_TASK_STATE_CANCELED" {
		t.Fatalf("a refused cancel changed the job: %+v", a)
	}
	if err := cancel(alice, "run-9"); err != nil {
		t.Fatalf("the owner cancelling: %v", err)
	}
	if a, _, _ := srv.View(tasks.Org("acme")).DescribeActivity("gpu-jobs", "r1", "run-9"); a == nil || a.Status != "ACTIVITY_TASK_STATE_CANCELED" {
		t.Fatalf("after the owner's cancel: %+v", a)
	}
}
