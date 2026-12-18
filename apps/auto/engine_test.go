package auto

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/outbound"

	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	tasksworker "hanzo.ai/tasks/pkg/sdk/worker"
)

// probe is a TEST-ONLY connector (registered only in _test builds) whose record
// action captures the resolved input it received — so a durable flow can PROVE, end
// to end, that a later step saw an earlier step's threaded output.
var (
	probeMu   sync.Mutex
	probeSeen []string
)

func init() {
	provider.RegisterActions("probe", "Probe", map[string]*provider.Action{
		"record": {
			Name: "record", DisplayName: "Record", Description: "test probe: record resolved input",
			Run: func(_ context.Context, rc provider.RunContext) (any, error) {
				probeMu.Lock()
				probeSeen = append(probeSeen, strInput(rc.Input, "seen"))
				probeMu.Unlock()
				return map[string]any{"recorded": strInput(rc.Input, "seen")}, nil
			},
		},
	}, nil)
}

func probeReset() { probeMu.Lock(); probeSeen = nil; probeMu.Unlock() }
func probeSnapshot() []string {
	probeMu.Lock()
	defer probeMu.Unlock()
	return append([]string(nil), probeSeen...)
}

// TestDurableFlowRunSucceeds proves a flow runs DURABLY on hanzoai/tasks: it embeds a
// real tasks engine (like examples/embed.go), registers FlowRunWorkflow +
// ExecuteStepActivity on a worker, runs a flow of core steps (code + delay + a test
// probe), and asserts the run reaches SUCCEEDED with the step outputs THREADED (the
// probe saw the code step's output resolved through {{step1.greeting}}).
func TestDurableFlowRunSucceeds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	srv, addr := embedEngine(ctx, t, "acme")
	defer func() { _ = srv.Stop(context.Background()) }()

	cli, err := tasksclient.Dial(tasksclient.Options{
		Address: addr, Namespace: "acme",
		DialTimeout: 5 * time.Second, CallTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cli.Close()

	w := tasksworker.New(cli, taskQueue, tasksworker.Options{})
	w.RegisterWorkflow(FlowRunWorkflow)
	w.RegisterActivity(ExecuteStepActivity)
	w.RegisterActivity(RecordRunStartActivity)
	w.RegisterActivity(RecordRunEndActivity)
	if err := w.Start(); err != nil {
		t.Fatalf("worker start: %v", err)
	}
	defer w.Stop()

	probeReset()
	in := FlowRunInput{
		Owner: "acme", FlowID: "f1", FlowVersionID: "v1", RunID: "run_durable_1",
		Steps: []FlowStep{
			{Name: "step1", ProviderName: coreProvider, ActionName: "code", Input: map[string]any{"greeting": "hi"}},
			{Name: "delay1", ProviderName: coreProvider, ActionName: "delay", Input: map[string]any{"seconds": 0.01}},
			{Name: "probe1", ProviderName: "probe", ActionName: "record", Input: map[string]any{"seen": "{{step1.greeting}} there"}},
		},
	}
	run, err := cli.ExecuteWorkflow(ctx, tasksclient.StartWorkflowOptions{ID: in.RunID, TaskQueue: taskQueue}, FlowRunWorkflow, in)
	if err != nil {
		t.Fatalf("execute workflow: %v", err)
	}
	// Get(nil) blocks until a terminal state; a non-Completed terminal returns an error.
	if err := run.Get(ctx, nil); err != nil {
		t.Fatalf("flow did not reach SUCCEEDED: %v", err)
	}

	info, err := cli.DescribeWorkflow(ctx, in.RunID, "")
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if got := mapWorkflowStatus(info.Status); got != RunSucceeded {
		t.Fatalf("run status want SUCCEEDED, got %q (engine status %d)", got, info.Status)
	}

	// Threading proven end-to-end: the probe step saw step1's output.
	seen := probeSnapshot()
	if len(seen) != 1 || seen[0] != "hi there" {
		t.Fatalf("step outputs not threaded through the durable run: probe saw %v", seen)
	}
}

// TestTokenIsolation is the cross-tenant credential-leak test RED must scrutinize: an
// activity's ONLY credential scope is in.Owner (the VALIDATED org). A FORGED
// in.Input.owner cannot widen it. The step's connector id is the ONLY provider.
func TestTokenIsolation(t *testing.T) {
	type call struct{ org, provider string }
	var (
		mu    sync.Mutex
		calls []call
	)
	orig := tokenSource
	tokenSource = func(_ context.Context, org, provider, _ string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, call{org, provider})
		mu.Unlock()
		return nil, fmt.Errorf("not connected")
	}
	t.Cleanup(func() { tokenSource = orig })

	// Org A runs a slack step; a hostile Input carries owner=globex to try to smuggle
	// another tenant's scope. The activity must tokenize ONLY as (acme, slack).
	in := StepInput{
		Owner: "acme", ProviderName: "slack", ActionName: "send_message",
		Input: map[string]any{"owner": "globex", "org": "globex", "channel": "C1", "text": "hi"},
	}
	if _, err := ExecuteStepActivity(context.Background(), in); err == nil {
		t.Fatal("slack step must fail closed when not connected")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("expected exactly one credential fetch, got %d: %+v", len(calls), calls)
	}
	if calls[0].org != "acme" {
		t.Fatalf("credential scope MUST be in.Owner=acme; forged input widened it to %q", calls[0].org)
	}
	if calls[0].provider != "slack" {
		t.Fatalf("credential provider MUST be the step's connector=slack, got %q", calls[0].provider)
	}
}

// TestStepOutputsThreaded proves the reference-resolution mechanism directly: an
// activity resolves {{step.path}} against the threaded prior outputs, preserving type
// for a whole-string reference.
func TestStepOutputsThreaded(t *testing.T) {
	// String-embedded reference → string substitution.
	out, err := ExecuteStepActivity(context.Background(), StepInput{
		Owner: "acme", ProviderName: coreProvider, ActionName: "code", Name: "step2",
		Input:       map[string]any{"echo": "{{step1.greeting}} world"},
		PrevOutputs: map[string]any{"step1": map[string]any{"greeting": "hello"}},
	})
	if err != nil {
		t.Fatalf("code activity: %v", err)
	}
	m, ok := out.Output.(map[string]any)
	if !ok || m["echo"] != "hello world" {
		t.Fatalf("embedded reference not threaded, got %+v", out.Output)
	}

	// Whole-string reference → value with type preserved (number stays number).
	out2, err := ExecuteStepActivity(context.Background(), StepInput{
		Owner: "acme", ProviderName: coreProvider, ActionName: "code", Name: "step3",
		Input:       map[string]any{"n": "{{step1.count}}"},
		PrevOutputs: map[string]any{"step1": map[string]any{"count": float64(5)}},
	})
	if err != nil {
		t.Fatalf("code activity 2: %v", err)
	}
	m2 := out2.Output.(map[string]any)
	if m2["n"] != float64(5) {
		t.Fatalf("whole-string reference must preserve type, got %T %v", m2["n"], m2["n"])
	}
}

// TestHTTPRequestSSRFBlocked proves the http_request client is the outbound guard:
// a non-public target is refused at the dial (after resolution, so a rebound name
// is judged on the address it actually connects to).
func TestHTTPRequestSSRFBlocked(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:9/x", "http://169.254.169.254/latest/meta-data/", "http://[64:ff9b::a9fe:a9fe]/"} {
		_, err := runHTTPRequest(context.Background(), provider.RunContext{Input: map[string]any{"url": u}})
		if !errors.Is(err, outbound.ErrRefused) {
			t.Fatalf("%s must be refused, got err=%v", u, err)
		}
	}
}

// TestHTTPRequestHappyPath proves the success path against a loopback stub, which
// the guard refuses, so the test swaps in the stub's own client: status + body are
// returned.
func TestHTTPRequestHappyPath(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()
	prev := httpClient
	httpClient = ts.Client()
	t.Cleanup(func() { httpClient = prev })

	out, err := runHTTPRequest(context.Background(), provider.RunContext{Input: map[string]any{"url": ts.URL}})
	if err != nil {
		t.Fatalf("http_request: %v", err)
	}
	m := out.(map[string]any)
	if m["status"] != http.StatusOK {
		t.Fatalf("status want 200, got %v", m["status"])
	}
	if !strings.Contains(m["body"].(string), "ok") {
		t.Fatalf("body want ok, got %v", m["body"])
	}
}

// TestResumeEnabledSchedulesReRegistersOrphanedSchedules proves that an ENABLED
// scheduled flow stored in automations_flows whose schedule is missing from the
// active embedded hanzoai/tasks engine (e.g. after migrating from tasks-auto to
// the shared tasks-workflow engine) is re-registered idempotently at startup.
func TestResumeEnabledSchedulesReRegistersOrphanedSchedules(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	app := newApp(t)
	engineFor(ctx, t, "acme")

	a := decode[Automation](t, askAs(t, app, http.MethodPost, "/v1/auto/automations", "acme", "alice", map[string]any{
		"name":         "Morning digest",
		"instructions": "Summarize overnight activity.",
		"schedule":     map[string]any{"kind": "cron", "cron": "*/10 * * * *", "tz": "UTC"},
	}))
	schedID := "flow-" + a.ID

	cli, err := engineClient("acme")
	if err != nil {
		t.Fatalf("engineClient: %v", err)
	}
	if _, err := cli.DescribeSchedule(ctx, schedID); err != nil {
		t.Fatalf("schedule %s not armed on create: %v", schedID, err)
	}

	// Simulate an engine migration: swap in a brand-new empty tasks engine while
	// automations_flows still marks the flow ENABLED.
	cli = engineFor(ctx, t, "acme")
	if _, err := cli.DescribeSchedule(ctx, schedID); err == nil {
		t.Fatalf("expected schedule %s to be absent in fresh engine before recovery", schedID)
	}

	// First recovery pass MUST re-arm the orphaned schedule.
	armed, existing, failed := resumeEnabledSchedules(ctx, mounted)
	if armed != 1 || existing != 0 || failed != 0 {
		t.Fatalf("first resumeEnabledSchedules = (armed=%d, existing=%d, failed=%d), want (1, 0, 0)", armed, existing, failed)
	}
	if _, err := cli.DescribeSchedule(ctx, schedID); err != nil {
		t.Fatalf("recovered schedule %s missing from engine: %v", schedID, err)
	}

	// Second recovery pass MUST be idempotent (preserve existing schedule without re-creating).
	armed, existing, failed = resumeEnabledSchedules(ctx, mounted)
	if armed != 0 || existing != 1 || failed != 0 {
		t.Fatalf("second resumeEnabledSchedules = (armed=%d, existing=%d, failed=%d), want (0, 1, 0)", armed, existing, failed)
	}
}
