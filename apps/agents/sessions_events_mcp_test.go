package agents

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hanzoai/cloud/client"
	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/hanzoai/cloud/sdk"
	"github.com/hanzoai/cloud/sdk/infer"
	"github.com/zap-proto/zip"
)

// TestListAgentSessionEvents_OverMCPRepro pins Issue #5 (§3.10):
// An agent that creates a coding session (which returns {"sessionId": "sess_..."})
// can read it via get_agent_session, and must also read its events via
// list_agent_session_events over the real surfaceTools -> client.MCP -> cloud.UseMCP
// path regardless of whether the model passes id / sessionId / session_id / session,
// string or numeric after/limit, or flat grouped arguments — while preserving strict
// per-user and cross-org privacy.
func TestListAgentSessionEvents_OverMCPRepro(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		t.Setenv("CLOUD_DATA_DIR", dir)

		ops := []client.Op{
			{ID: "get_agent_sessions_by_id", Doc: "Get session detail", Read: true},
			{ID: "get_agent_sessions_by_id_events", Doc: "List session events", Read: true},
		}
		edge, peer := bounded(t, "agent", ops, func(app *zip.App) {
			app.Use(cloud.Bridge())
			if err := Use(app, cloud.Deps{AI: &fakeAI{content: "ok"}}); err != nil {
				t.Fatalf("Use: %v", err)
			}
			t.Cleanup(func() { _ = Shutdown(context.Background()) })
		})
		fleetEndpoint(t, map[string]string{"agent": edge}, map[string]string{"agent": peer})

		ctx := context.Background()
		const org = "hanzo"
		const aliceSub = "user-alice"
		aliceActor := BillingActor(org, aliceSub)

		// Open a coding session the exact way apps/coding/start.go does on create_agent_coding.
		sessID, err := OpenSessionOn(ctx, org, aliceActor, "hanzo", "coding task", "", "")
		if err != nil {
			t.Fatalf("OpenSessionOn: %v", err)
		}
		if err := LogSessionEvent(ctx, org, sessID, KindMessage, aliceActor, []byte(`{"role":"assistant","text":"hello from machine"}`)); err != nil {
			t.Fatalf("LogSessionEvent: %v", err)
		}

		plane := surfaceTools{}

		// Baseline: get_agent_session with {"id": sessID} works.
		gotDetail, err := plane.call(ctx, org, aliceActor, "agent",
			`{"op":"get_agent_session","input":{"id":"`+sessID+`"}}`)
		if err != nil {
			t.Fatalf("get_agent_session with id failed: %v", err)
		}
		if !strings.Contains(gotDetail, sessID) {
			t.Fatalf("get_agent_session did not return session %s: %s", sessID, gotDetail)
		}

		// Issue #5 cases: all valid caller shapes must return the session's events.
		cases := []struct {
			name string
			tool string
			args string
		}{
			{
				name: "grouped with sessionId",
				tool: "agent",
				args: `{"op":"list_agent_session_events","input":{"sessionId":"` + sessID + `"}}`,
			},
			{
				name: "grouped with session_id",
				tool: "agent",
				args: `{"op":"list_agent_session_events","input":{"session_id":"` + sessID + `"}}`,
			},
			{
				name: "grouped with session",
				tool: "agent",
				args: `{"op":"list_agent_session_events","input":{"session":"` + sessID + `"}}`,
			},
			{
				name: "grouped with string after",
				tool: "agent",
				args: `{"op":"list_agent_session_events","input":{"id":"` + sessID + `","after":"0","limit":"50"}}`,
			},
			{
				name: "grouped flat envelope without nested input",
				tool: "agent",
				args: `{"op":"list_agent_session_events","sessionId":"` + sessID + `"}`,
			},
			{
				name: "direct op with sessionId",
				tool: "list_agent_session_events",
				args: `{"sessionId":"` + sessID + `"}`,
			},
			{
				name: "get_agent_session with sessionId and numeric after",
				tool: "agent",
				args: `{"op":"get_agent_session","input":{"sessionId":"` + sessID + `","after":0}}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out, err := plane.call(ctx, org, aliceActor, tc.tool, tc.args)
				if err != nil {
					t.Fatalf("call(%s, %s) failed: %v", tc.tool, tc.args, err)
				}
				if !strings.Contains(out, "hello from machine") {
					t.Fatalf("expected event payload in output, got: %s", out)
				}
			})
		}

		// Cross-user privacy MUST stay intact: another member of the same org (and another org)
		// must still receive "session not found" (404), never Alice's events.
		for _, bad := range []struct {
			name  string
			org   string
			actor string
		}{
			{"other member same personal org", org, BillingActor(org, "user-bob")},
			{"different org", "evil", BillingActor("evil", aliceSub)},
		} {
			t.Run("privacy/"+bad.name, func(t *testing.T) {
				out, err := plane.call(ctx, bad.org, bad.actor, "agent",
					`{"op":"list_agent_session_events","input":{"sessionId":"`+sessID+`"}}`)
				if err == nil || !strings.Contains(err.Error(), "session not found") {
					t.Fatalf("expected session not found for %s, got out=%q err=%v", bad.name, out, err)
				}
			})
		}
	})
}

// TestRunPropagatesCallerIdentityToTools verifies that POST /v1/agent/{ref}/run
// forwards the caller's full zip.Caller identity (not an empty c.Context()) into
// surfaceTools dispatches.
func TestRunPropagatesCallerIdentityToTools(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		var saw zip.Caller
		ai := &scriptAI{replies: []infer.ChatResponse{
			{ToolCalls: []infer.ToolCall{{ID: "c1", Name: "probe_caller", Arguments: `{}`}}, FinishReason: "tool_calls"},
			{Content: "probed"},
		}}
		app := mountApp(t, ai)

		withPlane(t, &callerProbePlane{
			offer: []infer.ToolDef{toolDef("probe_caller")},
			onCall: func(ctx context.Context) {
				saw = zip.CallerOf(ctx)
			},
		})

		if code, body := do(t, app, http.MethodPost, "/v1/agent", "acme", map[string]any{
			"name": "prober", "model": "gpt-4o-mini", "instructions": "probe",
			"tools": []string{"probe_caller"}, "cap_micro_usd": 1000000, "max_task_micro_usd": 100000, "period": "month",
		}); code != http.StatusCreated {
			t.Fatalf("create: %d %s", code, body)
		}

		code, body := do(t, app, http.MethodPost, "/v1/agent/prober/run", "acme", map[string]any{"input": "go"})
		if code != http.StatusOK {
			t.Fatalf("run: %d %s", code, body)
		}
		var rv agentRunView
		_ = json.Unmarshal(body, &rv)
		if rv.Output != "probed" {
			t.Fatalf("output = %q, want probed", rv.Output)
		}
		if saw.Org != "acme" || saw.User != "u-acme" {
			t.Fatalf("run() dropped caller identity from ctx: saw=%+v, want Org=acme User=u-acme", saw)
		}
	})
}

type callerProbePlane struct {
	offer  []infer.ToolDef
	onCall func(context.Context)
}

func (p *callerProbePlane) catalog(_ context.Context, org, _ string, want []string) []infer.ToolDef {
	if org == "" || len(want) == 0 {
		return nil
	}
	return p.offer
}

func (p *callerProbePlane) call(ctx context.Context, _, _, _, _ string) (string, error) {
	if p.onCall != nil {
		p.onCall(ctx)
	}
	return `{"ok":true}`, nil
}
