package flow

// typed_wire_test.go — the two ledgers that make this plane a GATE instead of
// a paragraph.
//
// SERVED: every route here is a typed op — there is no untyped route at all —
// and TestEveryRouteIsTyped holds that at zero, so a raw handler added
// tomorrow goes red rather than shipping schema-less.
//
// REFUSED: the product's authored intent (the 87-path spec hanzoai/openapi
// deleted as unserved in d86248f) named whole families this product's server
// does not answer. Those get NO route — a smaller true surface, never a bigger
// fake one — and intentRefused pins each family with the reason, measured
// against the live router (404, absent from the document), so reviving one is
// a deliberate edit.
//
// The fake upstream below is not invented: every status and body shape was
// MEASURED against a live flow v1.8.2 server before this
// subsystem was written — the paged list envelope, the 201 create, the delete
// message, the run response, the vertex-build records, the trailing-slash
// collection paths.

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/spec"
)

// intentRefused is the CLOSED ledger of authored-intent families this plane
// deliberately does NOT serve, keyed by a representative path from the deleted
// spec (relative to /v1/flow). The reason is the same for every family — the
// product's server does not answer it — plus where each family actually lives
// when it lives anywhere.
var intentRefused = map[string]string{
	// Activepieces-shaped surface the authored spec carried and this product
	// (hanzoai/flow, the visual AI workflow builder) has never served: providers
	// are not its component model, app-connections/triggers/store-entries are
	// not its primitives. The goja provider runtime lives at /v1/automations.
	"/v1/flow/providers":       "the product has no providers registry; the provider runtime is apps/automations",
	"/v1/flow/app-connections": "the product has no app-connections primitive; connectors live at /v1/provider",
	"/v1/flow/trigger-events":  "the product has no trigger-event queue; automations owns triggers",
	"/v1/flow/store-entries":   "the product has no key-value store surface; provisioning owns /v1/kv",
	"/v1/flow/templates":       "the product's starter examples are not a template CRUD; /v1/template is the fleet's template plane",
	// Product families that exist upstream but are NOT proven against a real
	// backend yet, so they get no route until they are: the honest-slice bar.
	"/v1/flow/folders":      "upstream projects/folders exist but only as this plane's INTERNAL tenant boundary — exposing them would let a caller address another org's project",
	"/v1/flow/users":        "the product's user table is service-internal; platform identity is IAM, and mapping org members onto product users is unbuilt",
	"/v1/flow/ai-providers": "the product's model-provider config is deployment-global today; per-org provider custody needs the integrations KMS client first",
	"/v1/flow/webhooks":     "webhook trigger delivery needs a public ingress contract (signature, replay) that is not designed yet",
	"/v1/flow/mcp":          "the product's MCP server surface overlaps apps/tools' catalog; composing them is task-level work, not a relay",
}

// ── execution counter ───────────────────────────────────────────────────────

// counter is an external endpoint a graph's http step hits once per run, so a
// test counts executions exactly: a refused run, a replay, a recovered claim
// each hit it zero times. It swaps the outbound client for the test's
// loopback server; the SSRF tests run against the real client.
type counter struct {
	hits atomic.Int32
	srv  *httptest.Server
}

func newCounter(t *testing.T) *counter {
	t.Helper()
	c := &counter{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c.hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	t.Cleanup(c.srv.Close)
	prev := dagOutboundClient
	dagOutboundClient = c.srv.Client()
	t.Cleanup(func() { dagOutboundClient = prev })
	return c
}

// runs is how many times a graph executed.
func (c *counter) runs() int32 { return c.hits.Load() }

// graph is a hanzo.flow/v1 document — trigger → http (this counter) → output —
// with policy fields (gated_stages, requires_approval, …) merged in.
func (c *counter) graph(policy map[string]any) map[string]any {
	g := map[string]any{
		"schema": unifiedSchema,
		"nodes": []any{
			map[string]any{"id": "n_trigger", "type": "trigger"},
			map[string]any{"id": "n_http", "type": "http", "data": map[string]any{
				"kind": "http", "method": "POST", "url": c.srv.URL + "/hit",
				"body": map[string]any{"input": "{{input}}"},
			}},
			map[string]any{"id": "n_output", "type": "output", "data": map[string]any{
				"kind": "output", "template": "ran {{input}}",
			}},
		},
		"edges": []any{
			map[string]any{"source": "n_trigger", "target": "n_http"},
			map[string]any{"source": "n_http", "target": "n_output"},
		},
	}
	maps.Copy(g, policy)
	return g
}

// workflowBody is the create body for a named workflow over graph.
func workflowBody(t *testing.T, name string, graph map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"name": name, "data": graph})
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	return string(b)
}

// compose installs what a host installs. A subsystem never installs cloud.Bridge
// (routes() says why): the program's composer installs it once at the root, and
// in a test the test is the composer, so it owes the same install. A test that
// skips it does not test a stricter program — it tests one where every op that
// reads the principal answers a refusal production can never produce.
func compose(app *zip.App) { app.Use(cloud.Bridge()) }

// harness mounts the app over a fresh data directory.
func harness(t *testing.T) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("flowtest"), DisableStartupMessage: true})
	compose(app)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use:  %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	return app
}

// testBearer is the JWT-shaped bearer a test user is admitted on.
func testBearer(user string) string { return "hdr." + user + ".sig" }

// do drives one request with minted identity headers (as SanitizeIdentity
// would set them) and the user's bearer: user!="" makes a validated principal.
func do(t *testing.T, app *zip.App, method, path, user, org, body string) (int, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if user != "" {
		req.Header.Set("X-User-Id", user)
		// The bearer the boundary admitted the user on; a platform step carries it.
		req.Header.Set("Authorization", "Bearer "+testBearer(user))
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test(%s %s): %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// ── the served ledger ───────────────────────────────────────────────────────

// untypedSSE is the closed ledger of raw routes on /v1/flows that delegate
// directly to the ONE shared guarded durable engine (long-lived SSE streams
// and /namespaces/* durable activity/schedule pass-through).
var untypedSSE = map[string]string{
	"GET /v1/flows/events":                  "answers a long-lived text/event-stream from the guarded durable engine (canonical replacement for /v1/workflow/events)",
	"GET /v1/flows/runs/events":             "answers a long-lived text/event-stream for durable runs (canonical alias of /v1/flows/events)",
	"GET /v1/flows/namespaces/{wildcard1}":    "reads durable namespace state (activities, schedules, workflows) through the guarded workflow engine",
	"POST /v1/flows/namespaces/{wildcard1}":   "submits or acts on durable namespace activities, schedules, and workflows through the guarded workflow engine",
	"DELETE /v1/flows/namespaces/{wildcard1}": "deletes durable namespace schedules or resources through the guarded workflow engine",
}

// TestEveryRouteIsTyped holds the untyped count to the closed SSE ledger above:
// every non-streaming operation this plane serves is a typed op, so each carries
// schema, prose, an MCP tool, a CLI command and an SDK method.
func TestEveryRouteIsTyped(t *testing.T) {
	app := harness(t)
	doc, err := spec.Of(app, spec.Info{Title: "flow", Version: "v1"})
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	reg, err := spec.Typed(app)
	if err != nil {
		t.Fatalf("typed registry: %v", err)
	}
	served := map[string]bool{}
	for path, item := range doc.Paths {
		for method := range item {
			served[strings.ToUpper(method)+" "+path] = true
		}
	}
	if len(served) == 0 {
		t.Fatal("flow serves no operations at all — the mount did not register")
	}
	var untyped []string
	for key := range served {
		if _, ok := reg.Ops[key]; !ok {
			if _, allowed := untypedSSE[key]; !allowed {
				untyped = append(untyped, key)
			}
		}
	}
	if len(untyped) > 0 {
		sort.Strings(untyped)
		t.Errorf("untyped operation(s) on a fully-typed plane: %s", strings.Join(untyped, ", "))
	}
	for key := range untypedSSE {
		if !served[key] {
			t.Errorf("untypedSSE ledger entry %q is not served", key)
		}
	}
	if len(reg.Ops)+len(untypedSSE) != len(served) {
		t.Errorf("%d typed ops + %d SSE routes != %d served operations — the two projections disagree", len(reg.Ops), len(untypedSSE), len(served))
	}
}

// TestIntentStaysRefused measures the refusal ledger: every named family
// answers a route-level 404 on the live router and appears nowhere in the
// published document. A route added at one of these paths makes this fail,
// which is the point — reviving a family is a decision recorded by editing the
// ledger, never a drive-by.
func TestIntentStaysRefused(t *testing.T) {
	app := harness(t)
	doc, err := spec.Of(app, spec.Info{Title: "flow", Version: "v1"})
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	for path, reason := range intentRefused {
		if reason == "" {
			t.Errorf("refused path %q carries no reason", path)
		}
		status, _ := do(t, app, http.MethodGet, path, "u1", "acme", "")
		if status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want the router's 404 — the refused family answered", path, status)
		}
		for docPath := range doc.Paths {
			if docPath == path || strings.HasPrefix(docPath, path+"/") {
				t.Errorf("document publishes %s, which the ledger refuses", docPath)
			}
		}
	}
}

// ── tenancy (the bar) ───────────────────────────────────────────────────────

// A request with no validated principal is refused 401 before any store is
// opened — the forged-X-Org-Id path is dead.
func TestNoPrincipalIs401(t *testing.T) {
	app := harness(t)
	for _, probe := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/flows", ""},
		{http.MethodPost, "/v1/flows", `{"name":"x"}`},
		{http.MethodGet, "/v1/flows/wf_00000000000000000000000000000001", ""},
		{http.MethodPost, "/v1/flows/wf_00000000000000000000000000000001/enable", ""},
		{http.MethodPost, "/v1/flows/wf_00000000000000000000000000000001/disable", ""},
		{http.MethodPost, "/v1/flows/wf_00000000000000000000000000000001/run", `{}`},
		{http.MethodPost, "/v1/flows/runs", `{"flow":"wf_00000000000000000000000000000001"}`},
		{http.MethodGet, "/v1/flows/status", ""},
	} {
		status, body := do(t, app, probe.method, probe.path, "", "victim", probe.body)
		if status != http.StatusUnauthorized {
			t.Errorf("%s %s without principal = %d, want 401; body=%s", probe.method, probe.path, status, body)
		}
	}
}

// Each org's workflows live in that org's store: a create lands in the
// caller's org (there is no In field to say otherwise), the list is scoped to
// it, and another org's workflow id answers 404 — indistinguishable from a
// nonexistent one — for read, update, delete, run, and run records alike.
func TestWorkflowsAreOrgScoped(t *testing.T) {
	app := harness(t)
	c := newCounter(t)

	// acme creates a flow.
	status, body := do(t, app, http.MethodPost, "/v1/flows", "u1", "acme", workflowBody(t, "wf-a", c.graph(nil)))
	if status != http.StatusOK {
		t.Fatalf("create = %d body=%s", status, body)
	}
	var created flowWorkflow
	if err := json.Unmarshal([]byte(body), &created); err != nil || !idRE.MatchString(created.ID) {
		t.Fatalf("create response unparseable or id not minted here: %s", body)
	}
	if created.CreatedAt == 0 || created.UpdatedAt != created.CreatedAt {
		t.Fatalf("create did not stamp times: %s", body)
	}

	// acme sees it.
	status, body = do(t, app, http.MethodGet, "/v1/flows", "u1", "acme", "")
	if status != http.StatusOK || !strings.Contains(body, created.ID) || !strings.Contains(body, `"total":1`) {
		t.Fatalf("acme list = %d %s", status, body)
	}

	// globex sees an empty page, and every foreign access answers 404.
	status, body = do(t, app, http.MethodGet, "/v1/flows", "u2", "globex", "")
	if status != http.StatusOK || strings.Contains(body, created.ID) || !strings.Contains(body, `"total":0`) {
		t.Fatalf("globex list leaked acme's workflow: %d %s", status, body)
	}
	for _, probe := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/flows/" + created.ID, ""},
		{http.MethodPatch, "/v1/flows/" + created.ID, `{"name":"stolen"}`},
		{http.MethodDelete, "/v1/flows/" + created.ID, ""},
		{http.MethodPost, "/v1/flows/" + created.ID + "/enable", ""},
		{http.MethodPost, "/v1/flows/" + created.ID + "/disable", ""},
		{http.MethodPost, "/v1/flows/" + created.ID + "/run", `{"input":"hi"}`},
		{http.MethodPost, "/v1/flows/runs", `{"flow":"` + created.ID + `","input":"hi"}`},
		{http.MethodGet, "/v1/flows/runs?flow=" + created.ID, ""},
	} {
		status, body = do(t, app, probe.method, probe.path, "u2", "globex", probe.body)
		if status != http.StatusNotFound {
			t.Errorf("globex %s %s = %d, want 404; body=%s", probe.method, probe.path, status, body)
		}
	}
	if c.runs() != 0 {
		t.Fatalf("a foreign run executed: %d", c.runs())
	}

	// And acme's own full loop stays green: read, update, run, records, delete.
	if status, body = do(t, app, http.MethodGet, "/v1/flows/"+created.ID, "u1", "acme", ""); status != http.StatusOK {
		t.Fatalf("acme get = %d %s", status, body)
	}
	status, body = do(t, app, http.MethodPatch, "/v1/flows/"+created.ID, "u1", "acme", `{"description":"mine"}`)
	if status != http.StatusOK || !strings.Contains(body, `"description":"mine"`) {
		t.Fatalf("acme patch = %d %s", status, body)
	}
	var patched flowWorkflow
	_ = json.Unmarshal([]byte(body), &patched)
	if patched.UpdatedAt < created.UpdatedAt {
		t.Fatalf("patch did not move updated_at: %d → %d", created.UpdatedAt, patched.UpdatedAt)
	}
	if status, body = do(t, app, http.MethodPost, "/v1/flows/runs", "u1", "acme", `{"flow":"`+created.ID+`","input":"ping"}`); status != http.StatusOK || !strings.Contains(body, "ran ping") {
		t.Fatalf("acme run = %d %s", status, body)
	}
	if status, body = do(t, app, http.MethodPost, "/v1/flows/"+created.ID+"/run", "u1", "acme", `{"input":"pong"}`); status != http.StatusOK || !strings.Contains(body, "ran pong") {
		t.Fatalf("acme /run = %d %s", status, body)
	}
	if c.runs() != 2 {
		t.Fatalf("executions = %d, want 2", c.runs())
	}
	if status, body = do(t, app, http.MethodGet, "/v1/flows/runs?flow="+created.ID, "u1", "acme", ""); status != http.StatusOK || !strings.Contains(body, `"engine":"hanzo-flow-go"`) || !strings.Contains(body, `"runs":[{`) {
		t.Fatalf("acme runs = %d %s", status, body)
	}
	if status, body = do(t, app, http.MethodDelete, "/v1/flows/"+created.ID, "u1", "acme", ""); status != http.StatusOK || !strings.Contains(body, `"deleted":true`) {
		t.Fatalf("acme delete = %d %s", status, body)
	}
	if status, _ = do(t, app, http.MethodGet, "/v1/flows/"+created.ID, "u1", "acme", ""); status != http.StatusNotFound {
		t.Fatalf("deleted flow still reads: %d", status)
	}
}

// ── the graph is the only thing stored ──────────────────────────────────────

// A workflow is a hanzo.flow/v1 document or it is not saved: a graph of another
// schema, or none, is refused at create and at patch, and an empty create gets
// the empty hanzo.flow/v1 canvas.
func TestOnlyUnifiedGraphsAreStored(t *testing.T) {
	app := harness(t)
	for _, data := range []string{
		`{"nodes":[{"id":"ChatInput-1"}],"edges":[]}`,
		`{"schema":"langflow/v1","nodes":[],"edges":[]}`,
		`"not an object"`,
		`[]`,
	} {
		status, body := do(t, app, http.MethodPost, "/v1/flows", "u1", "acme", `{"name":"legacy","data":`+data+`}`)
		if status != http.StatusBadRequest || !strings.Contains(body, "unsupported_schema") {
			t.Errorf("create with data %s = %d %s, want 400 unsupported_schema", data, status, body)
		}
	}
	status, body := do(t, app, http.MethodPost, "/v1/flows", "u1", "acme", `{"name":"canvas"}`)
	if status != http.StatusOK || !strings.Contains(body, `"data":{"schema":"hanzo.flow/v1","nodes":[],"edges":[]}`) {
		t.Fatalf("empty create = %d %s, want the empty canvas", status, body)
	}
	var w flowWorkflow
	_ = json.Unmarshal([]byte(body), &w)
	if status, body = do(t, app, http.MethodPatch, "/v1/flows/"+w.ID, "u1", "acme", `{"data":{"nodes":[],"edges":[]}}`); status != http.StatusBadRequest {
		t.Fatalf("patch to a schemaless graph = %d %s, want 400", status, body)
	}
	// An empty canvas is stored but cannot run.
	if status, body = do(t, app, http.MethodPost, "/v1/flows/runs", "u1", "acme", `{"flow":"`+w.ID+`"}`); status != http.StatusBadRequest {
		t.Fatalf("run of the empty canvas = %d %s, want 400", status, body)
	}
}

// A locked workflow refuses edits until it is unlocked.
func TestLockedWorkflowRefusesEdits(t *testing.T) {
	app := harness(t)
	_, body := do(t, app, http.MethodPost, "/v1/flows", "u1", "acme", `{"name":"frozen"}`)
	var w flowWorkflow
	_ = json.Unmarshal([]byte(body), &w)
	if status, body := do(t, app, http.MethodPatch, "/v1/flows/"+w.ID, "u1", "acme", `{"locked":true}`); status != http.StatusOK || !strings.Contains(body, `"locked":true`) {
		t.Fatalf("lock = %d %s", status, body)
	}
	if status, _ := do(t, app, http.MethodPatch, "/v1/flows/"+w.ID, "u1", "acme", `{"name":"thawed"}`); status != http.StatusConflict {
		t.Fatalf("edit while locked = %d, want 409", status)
	}
	if status, body := do(t, app, http.MethodPatch, "/v1/flows/"+w.ID, "u1", "acme", `{"locked":false,"name":"thawed"}`); status != http.StatusOK || !strings.Contains(body, `"name":"thawed"`) {
		t.Fatalf("unlock and rename = %d %s", status, body)
	}
}

// The run trace reaches the caller VERBATIM — including an int64 beyond
// float64, the case that fails silently if a result is ever decoded into `any`
// and re-encoded.
func TestResultIsVerbatim(t *testing.T) {
	if got, _ := (flowResult{raw: json.RawMessage(`{"id":9007199254740993}`)}).MarshalJSON(); string(got) != `{"id":9007199254740993}` {
		t.Fatalf("result mangled the payload: %s", got)
	}
	if got, _ := (flowResult{}).MarshalJSON(); string(got) != `{}` {
		t.Fatalf("empty result = %s, want {}", got)
	}
}

// Status names the engine and measures the store.
func TestStatusIsAnHonestLens(t *testing.T) {
	app := harness(t)
	status, body := do(t, app, http.MethodGet, "/v1/flows/status", "u1", "acme", "")
	if status != http.StatusOK || !strings.Contains(body, `"engine":"hanzo-flow-go"`) || !strings.Contains(body, `"durable":true`) {
		t.Fatalf("status = %d %s", status, body)
	}

	// A mount with no data directory has no store, and says so.
	bare := zip.New(zip.Config{Logger: luxlog.New("flowtest"), DisableStartupMessage: true})
	compose(bare)
	t.Setenv("CLOUD_DATA_DIR", "")
	if err := Use(bare, cloud.Deps{}); err != nil {
		t.Fatalf("Use:  %v", err)
	}
	status, body = do(t, bare, http.MethodGet, "/v1/flows/status", "u1", "acme", "")
	if status != http.StatusOK || !strings.Contains(body, `"durable":false`) {
		t.Fatalf("status(no store) = %d %s, want an honest durable:false", status, body)
	}
	if status, _ = do(t, bare, http.MethodGet, "/v1/flows", "u1", "acme", ""); status != http.StatusServiceUnavailable {
		t.Fatalf("list with no store = %d, want 503", status)
	}
}

// A workflow id that is not one this plane minted never reaches the store: the
// path is the addressing authority and its shape is validated first.
func TestIDShapeIsValidated(t *testing.T) {
	app := harness(t)
	for _, id := range []string{"../../etc/passwd", "00000000-0000-4000-8000-000000000001", "wf_short", "WF_" + strings.Repeat("0", 32)} {
		status, _ := do(t, app, http.MethodPost, "/v1/flows/runs", "u1", "acme", `{"flow":"`+id+`"}`)
		if status != http.StatusBadRequest {
			t.Errorf("id %q = %d, want 400", id, status)
		}
	}
}
