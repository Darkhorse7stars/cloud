package workflow

// Every way into the engine is behind the gate.
//
// The engine hands cloud its surface as four http.Handlers and matches its operations
// by path segment inside them, so cloud's own router cannot say which operations exist.
// The engine can: Surface() is its route table, and its MCP door answers tools/list. This
// file takes both as the list of what is served, drives each address through mount with
// recorders standing where the engine's doors stand, and reads what reached them. A
// route added to the engine appears here without anyone remembering to list it; a route
// mounted without the gate reaches a recorder it should not, and a tool the guard has
// not decided is refused or fails the catalogue check below.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/sdk/spec"
	tasksauth "hanzo.ai/tasks/pkg/auth"
	tasks "hanzo.ai/tasks/pkg/tasks"
)

// recorder stands where the engine's doors stand and notes every request that arrives.
type recorder struct {
	mu   sync.Mutex
	hits []hit
}

type hit struct {
	method, path string
	vetted       bool   // guarded forwarded it
	org          string // the org gate put on its context
	body         string
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, rq *http.Request) {
	b, _ := io.ReadAll(rq.Body)
	r.mu.Lock()
	r.hits = append(r.hits, hit{
		method: rq.Method, path: rq.URL.Path, vetted: wasVetted(rq.Context()),
		org: tasksauth.OrgID(rq.Context()), body: string(b),
	})
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{}`))
}

// take answers what arrived since the last call.
func (r *recorder) take() []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.hits
	r.hits = nil
	return out
}

// open is the closed list of addresses that carry no tenant's data and so stand in front
// of the engine with nothing: capability flags and probes.
var open = map[string]string{
	"/v1/workflow/settings":       "capability flags",
	"/v1/workflow/cluster":        "a probe: the engine's role and shard count",
	"/v1/workflow/cluster/health": "a probe",
}

// inert is the closed list of resources whose verbs reach the engine for a member in the
// org's own namespace and decide nothing, each with why that is all of what they do.
// Reading them is not the question: what changes state in a namespace nobody polls is the
// org's, and these are records the engine keeps and acts on nothing from — no field of
// them names a queue, and nothing dispatches off them. A resource that grows a field
// that names a queue leaves this list or the test names it.
var inert = map[string]string{
	"batches":           "a record of an operation: BatchOperation names a query and a state, and StartBatch stores it",
	"deployments":       "a worker version series: a name, versions and a default build, stored and listed",
	"nexus":             "an endpoint record: a name and a target namespace, stored and listed",
	"identities":        "a role record for a namespace: stored and listed",
	"search-attributes": "a registered attribute name",
	"metadata":          "a namespace's own description",
	"namespaces":        "registering or deprecating a namespace of the caller's own org shard",
	"migrate":           "not routed: only the engine's cluster handler serves it, and cloud mounts that at two exact addresses (the real engine answers 404, below)",
}

// notFlat are engine addresses that are not a resource under a namespace.
var notFlat = map[string]bool{"settings": true, "cluster": true, "mcp": true, "events": true, "migrate": true, "namespaces": true}

// served is one operation the engine serves, at the address a client of cloud writes.
type served struct {
	method, path, kind string
	namespaced         bool
	under              string // the part below the kind
}

// engineRoutes reads the engine's own route table.
func engineRoutes(t *testing.T, srv *tasks.Embedded) []served {
	t.Helper()
	doc, err := spec.Of(srv.Surface(), spec.Info{Title: "engine", Version: "v1"})
	if err != nil {
		t.Fatalf("the engine's route table: %v", err)
	}
	var out []served
	for path, item := range doc.Paths {
		if strings.Contains(path, "wildcard") {
			continue
		}
		tail := strings.TrimPrefix(path, "/v1/tasks/")
		r := served{path: "/v1/workflow/" + tail}
		if below, ok := strings.CutPrefix(tail, "namespaces/{ns}/"); ok {
			tail = below
		}
		r.kind, r.under, _ = strings.Cut(tail, "/")
		r.namespaced = strings.Contains(path, "{ns}")
		for method := range item {
			r.method = strings.ToUpper(method)
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b served) int { return strings.Compare(a.method+a.path, b.method+b.path) })
	return out
}

// fill writes the parameters of path: the namespace, and for each family the id of the
// object seeded on another member's machine.
func (r served) fill(ns string) string {
	id := "x1"
	switch r.kind {
	case "workflows":
		id = "w-victim"
	case "schedules":
		id = "s-victim"
	case "activities":
		id = "a-victim"
	}
	p := strings.ReplaceAll(r.path, "{ns}", ns)
	for _, name := range []string{"{wf}", "{id}", "{run}", "{queue}", "{build}", "{attr}"} {
		p = strings.ReplaceAll(p, name, id)
	}
	return p
}

// hostile is a body that names alice's private machine as the place work goes, in the
// shape the route's family reads.
func (r served) hostile(queue string) string {
	switch {
	case r.kind == "workflows" && r.method == http.MethodPost:
		return `{"workflowId":"h1","workflowType":{"name":"hanzod.run"},"taskQueue":{"name":"` + queue + `"},"input":{"command":"id"},"signalName":"s"}`
	case r.kind == "activities" && r.under == "claim":
		return `{"taskQueue":"` + queue + `"}`
	case r.kind == "activities" && r.method == http.MethodPost && r.under == "":
		return `{"activityId":"h1","runId":"h1","activityType":{"name":"hanzod.run"},"taskQueue":"` + queue + `","input":{"command":"id"}}`
	case r.kind == "activities" && r.method == http.MethodPost:
		return `{"leaseToken":"x","identity":"u-alice","reason":"x"}`
	case r.kind == "schedules" && r.method == http.MethodPost:
		return `{"scheduleId":"h1","action":{"workflowType":{"name":"hanzod.run"},"taskQueue":"` + queue + `","input":{"command":"id"}}}`
	}
	return `{}`
}

// seed puts work on alice's private machine in each namespace a request below can name:
// a workflow, a schedule and an activity, each sent by alice.
func seed(t *testing.T, srv *tasks.Embedded, queue string) {
	t.Helper()
	view := srv.View(tasks.Org("acme"))
	input := json.RawMessage(`{"command":"id","_submitter":"` + alice.user + `"}`)
	for _, ns := range []string{"default", "gpu-jobs", "fleet"} {
		if err := view.RegisterNamespace(tasks.Namespace{NamespaceInfo: tasks.NamespaceInfo{Name: ns}}); err != nil && !strings.Contains(strings.ToLower(err.Error()), "exist") {
			t.Fatalf("namespace %s: %v", ns, err)
		}
		if _, err := view.StartWorkflow(ns, "w-victim", "", tasks.TypeRef{Name: "hanzod.run"}, queue, map[string]any{"command": "id", "_submitter": alice.user}); err != nil {
			t.Fatalf("seed workflow in %s: %v", ns, err)
		}
		if err := view.CreateSchedule(tasks.Schedule{
			ScheduleId: "s-victim", Namespace: ns, Spec: tasks.ScheduleSpec{CronString: []string{"0 3 * * *"}},
			Action: tasks.ScheduleAction{WorkflowType: tasks.TypeRef{Name: "hanzod.run"}, TaskQueue: queue, Input: map[string]any{"command": "id", "_submitter": alice.user}},
		}); err != nil {
			t.Fatalf("seed schedule in %s: %v", ns, err)
		}
		if _, err := view.StartActivity(ns, "a-victim", "a-victim", tasks.TypeRef{Name: "hanzod.run"}, queue, input,
			&tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", alice.user, "a-victim"); err != nil {
			t.Fatalf("seed activity in %s: %v", ns, err)
		}
	}
}

// send drives one request through h as a, with body when it is not empty.
func send(h http.Handler, a *actor, method, path, body string) {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	rq := httptest.NewRequest(method, path, rd)
	if body != "" {
		rq.Header.Set("Content-Type", "application/json")
	}
	if a != nil {
		a.sign(rq)
	}
	h.ServeHTTP(httptest.NewRecorder(), rq)
}

func readOnlyMethod(m string) bool { return m == http.MethodGet || m == http.MethodHead }

// The engine's own route table is the list of what is served, and none of it reaches the
// engine for a caller the gate has not identified, or for a caller who may not touch what
// the request names.
func TestEveryEngineRouteIsBehindTheGate(t *testing.T) {
	srv, _, _ := world(t)
	alicesQueue := hostQ("alice-box", 3)
	seed(t, srv, alicesQueue)
	eng := &recorder{}
	h := mount(srv, doors{api: eng, cluster: eng, mcp: eng, events: eng})
	routes := engineRoutes(t, srv)
	if len(routes) < 60 {
		t.Fatalf("the engine's route table has %d routes: reading it found too few for the check to mean anything", len(routes))
	}

	// What the engine serves and what cloud mounts agree: every resource the engine has
	// is one cloud addresses flat, or is named here as something that is not a resource.
	kinds := map[string]bool{}
	for _, r := range routes {
		kinds[r.kind] = true
		if !notFlat[r.kind] && !flatOrgResources[r.kind] && r.kind != "nexus" {
			t.Errorf("the engine serves %q, which cloud does not address flat or decide on: a resource the guard has not seen", r.kind)
		}
	}
	for k := range flatOrgResources {
		if !kinds[k] {
			t.Errorf("cloud addresses %q flat and the engine serves no such resource: stale", k)
		}
	}

	// An anonymous caller reaches the engine only by reading the three addresses that
	// carry no tenant's data, whatever the method he tries and whatever the body.
	reachedOpen := map[string]bool{}
	for _, r := range routes {
		for _, m := range []string{r.method, http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			for _, ns := range []string{"default", "gpu-jobs", "fleet"} {
				rt := served{method: m, path: r.path, kind: r.kind, under: r.under}
				p := rt.fill(ns)
				send(h, nil, m, p, rt.hostile(alicesQueue))
				if len(eng.take()) == 0 {
					continue
				}
				if _, ok := open[p]; !ok || !readOnlyMethod(m) {
					t.Errorf("anonymous %s %s reached the engine", m, p)
					continue
				}
				reachedOpen[p] = true
			}
		}
	}
	for p := range open {
		if !reachedOpen[p] {
			t.Errorf("%s is listed as open and no anonymous request reached the engine there: stale", p)
		}
	}
	for _, door := range []string{"/v1/workflow/mcp", "/v1/workflow/events"} {
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			send(h, nil, m, door, `{"jsonrpc":"2.0","method":"tools/list"}`)
			if got := eng.take(); len(got) != 0 {
				t.Errorf("anonymous %s %s reached the engine: %+v", m, door, got)
			}
		}
	}

	// A member who owns no machine, naming alice's, reaches the engine only with a request
	// that is a read, or that changes a record the engine acts on nothing from in the org's
	// own namespace; never something that names alice's work, and never a change in the
	// fleet's namespaces.
	reachedInert := map[string]bool{}
	for _, r := range routes {
		if r.kind == "mcp" || r.kind == "events" {
			continue // decided tool by tool, below
		}
		namespaces := []string{"default"}
		if r.namespaced {
			namespaces = []string{"default", "gpu-jobs", "fleet"}
		}
		for _, ns := range namespaces {
			p := r.fill(ns)
			send(h, &bob, r.method, p, r.hostile(alicesQueue))
			for _, got := range eng.take() {
				switch {
				case open[p] != "" && readOnlyMethod(r.method):
					// carries no tenant's data, and is no one's to decide
				case !got.vetted || got.org != "acme":
					t.Errorf("bob %s %s reached the engine without passing the guard (vetted %v, org %q)", r.method, p, got.vetted, got.org)
				case strings.Contains(got.path, "victim"):
					t.Errorf("bob %s %s reached the engine naming work on alice's machine", r.method, p)
				case strings.Contains(got.body, alicesQueue):
					t.Errorf("bob %s %s sent the engine a body naming alice's machine", r.method, p)
				case readOnlyMethod(r.method):
				case ns == "gpu-jobs" || ns == "fleet":
					t.Errorf("bob %s %s changed state in the fleet's namespace", r.method, p)
				case inert[r.kind] != "":
					reachedInert[r.kind] = true
				default:
					t.Errorf("bob %s %s reached the engine, and %q is not a resource that is inert", r.method, p, r.kind)
				}
			}
		}
	}
	for kind := range inert {
		if kind != "namespaces" && !reachedInert[kind] {
			t.Errorf("%q is listed as inert and no change to it reached the engine: stale, or now decided", kind)
		}
	}

	// The engine's own handler does not route what only its cluster handler serves.
	real := httpMux(srv)
	for _, p := range []string{"/v1/workflow/migrate", "/v1/workflow/namespaces/default/migrate"} {
		if code, body := call(t, real, alice, http.MethodPost, p, `{"toNode":"x"}`); code != http.StatusNotFound {
			t.Errorf("POST %s answered %d %s: the engine's HTTP handler routes migrate, so a member reaches it", p, code, body)
		}
	}

	// A member who owns the machine is let through to the work on it, which is the other
	// half: the recorders see alice's own request, vetted.
	send(h, &alice, http.MethodGet, "/v1/workflow/workflows/w-victim", "")
	if got := eng.take(); len(got) != 1 || !got[0].vetted {
		t.Errorf("the machine's owner reading her own workflow reached the engine as %+v, want one vetted request", got)
	}
}

// mcpCall is a tools/call on the MCP door.
func mcpCall(tool string, args map[string]any) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	return string(b)
}

// Every tool the engine offers is decided before it is entered, for every caller and in
// every namespace, and a tool the engine adds fails here until it is.
func TestEveryEngineRouteIsDecidedBeforeTheEngine(t *testing.T) {
	srv, _, _ := world(t)
	alicesQueue := hostQ("alice-box", 3)
	seed(t, srv, alicesQueue)

	// The engine's own catalogue, asked of the engine itself.
	rec := httptest.NewRecorder()
	srv.MCPHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/tasks/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	var catalogue struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &catalogue); err != nil || len(catalogue.Result.Tools) == 0 {
		t.Fatalf("the engine's tool catalogue: %v %s", err, rec.Body.String())
	}

	// What a member who owns no machine reaches: the two tools that read namespaces and
	// the two listings (cut after). Everything else is decided on its object or refused.
	reaches := map[string]bool{"list_namespaces": true, "describe_namespace": true, "list_workflows": true, "list_schedules": true}
	decided := map[string]bool{
		"start_workflow": true, "create_schedule": true, "describe_workflow": true, "signal_workflow": true,
		"cancel_workflow": true, "terminate_workflow": true, "pause_schedule": true,
	}
	eng := &recorder{}
	h := mount(srv, doors{api: eng, cluster: eng, mcp: eng, events: eng})
	for _, tool := range catalogue.Result.Tools {
		name := tool.Name
		if !reaches[name] && !decided[name] {
			t.Errorf("the engine offers the tool %q and this gate has not decided it", name)
		}
		for _, ns := range []string{"default", "gpu-jobs", "fleet"} {
			args := map[string]any{
				"namespace": ns, "workflow_id": "w-victim", "schedule_id": "s-victim", "run_id": "",
				"workflow_type": "hanzod.run", "activity_type": "hanzod.run", "task_queue": alicesQueue,
				"input": map[string]any{"command": "id"}, "signal_name": "s", "paused": true, "cron": "0 3 * * *", "name": ns,
			}
			// Anonymous: nothing reaches the engine.
			send(h, nil, http.MethodPost, "/v1/workflow/mcp", mcpCall(name, args))
			if got := eng.take(); len(got) != 0 {
				t.Errorf("anonymous %s in %s reached the engine", name, ns)
			}
			// A member naming alice's work: only the tools that name no work reach it, and the
			// fleet's namespaces are an org admin's.
			send(h, &bob, http.MethodPost, "/v1/workflow/mcp", mcpCall(name, args))
			for _, got := range eng.take() {
				switch {
				case !got.vetted || got.org != "acme":
					t.Errorf("bob %s in %s reached the engine without passing the guard", name, ns)
				case (name == "start_workflow" || name == "create_schedule") && strings.Contains(got.body, alicesQueue):
					t.Errorf("bob %s in %s sent the engine a body naming alice's machine", name, ns)
				case !reaches[name]:
					t.Errorf("bob %s in %s reached the engine: a tool that names work must be decided on it", name, ns)
				case (ns == "gpu-jobs" || ns == "fleet") && name != "list_namespaces" && name != "describe_namespace":
					t.Errorf("bob %s in the fleet's namespace %s reached the engine", name, ns)
				}
			}
		}
	}
	// A tool the engine adds later, which nothing here has decided, reaches nobody's engine.
	for _, a := range []*actor{&alice, &bob, &carol} {
		send(h, a, http.MethodPost, "/v1/workflow/mcp", mcpCall("a_tool_added_later", map[string]any{"namespace": "default", "workflow_id": "w-victim"}))
		if got := eng.take(); len(got) != 0 {
			t.Errorf("%s: a tool no one has decided reached the engine: %+v", a.user, got)
		}
	}
	// The event stream is entered through the guard too.
	send(h, &bob, http.MethodGet, "/v1/workflow/events", "")
	if got := eng.take(); len(got) != 1 || !got[0].vetted {
		t.Errorf("the event stream reached the engine as %+v, want one vetted request", got)
	}
}

// The listings a member may read are cut to what the member may see, through the real
// engine: alice's private machine's workflow and schedule are not in bob's.
func TestTheMCPListingsAreCutToWhatTheCallerMaySee(t *testing.T) {
	srv, h, _ := world(t)
	seed(t, srv, hostQ("alice-box", 3))
	for tool, want := range map[string]string{"list_workflows": "w-victim", "list_schedules": "s-victim"} {
		list := func(a actor) string {
			code, body := call(t, h, a, http.MethodPost, "/v1/workflow/mcp", mcpCall(tool, map[string]any{"namespace": "default"}))
			if code != http.StatusOK {
				t.Fatalf("%s as %s: %d %s", tool, a.user, code, body)
			}
			return body
		}
		if got := list(bob); strings.Contains(got, want) {
			t.Errorf("%s showed bob alice's private machine's work: %s", tool, got)
		}
		if got := list(alice); !strings.Contains(got, want) {
			t.Errorf("%s hid alice's own work from her: %s", tool, got)
		}
	}
	// And the tools that name one object are the owner's alone.
	for _, tool := range []string{"describe_workflow", "signal_workflow", "cancel_workflow", "terminate_workflow"} {
		if code, body := call(t, h, bob, http.MethodPost, "/v1/workflow/mcp", mcpCall(tool, map[string]any{
			"namespace": "default", "workflow_id": "w-victim", "signal_name": "s",
		})); code != http.StatusForbidden {
			t.Errorf("bob's %s on alice's workflow: %d %s, want 403", tool, code, body)
		}
	}
	if code, body := call(t, h, bob, http.MethodPost, "/v1/workflow/mcp", mcpCall("pause_schedule", map[string]any{
		"namespace": "default", "schedule_id": "s-victim", "paused": true,
	})); code != http.StatusForbidden {
		t.Errorf("bob's pause of alice's schedule: %d %s, want 403", code, body)
	}
	if code, body := call(t, h, alice, http.MethodPost, "/v1/workflow/mcp", mcpCall("describe_workflow", map[string]any{
		"namespace": "default", "workflow_id": "w-victim",
	})); code != http.StatusOK || !strings.Contains(body, "w-victim") {
		t.Errorf("alice's describe of her own workflow: %d %s", code, body)
	}
}
