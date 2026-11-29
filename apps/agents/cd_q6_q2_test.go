package agents

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/hanzoai/cloud/sdk/infer"
)

// TestCarbonDistrictAgentFixes verifies Q6 (async run + wait_agent_session),
// Q2 (sandbox/readOnly on routed claims), Q10 (instructionsHash on targets),
// and §3.3 (actionable error hints on claim_agent_target and create_agent_session).
func TestCarbonDistrictAgentFixes(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t, &scriptAI{replies: []infer.ChatResponse{{Content: "async answer"}}})

		// Create agent
		if code, body := do(t, app, http.MethodPost, "/v1/agent", "acme", map[string]any{
			"name": "watchdog", "model": "gpt-4o-mini", "instructions": "watch",
			"cap_micro_usd": 1000000, "max_task_micro_usd": 100000, "period": "month",
		}); code != http.StatusCreated {
			t.Fatalf("create agent: %d %s", code, body)
		}

		// Q6: POST /v1/agent/{ref}/run with async:true returns 202 and completes in background
		code, body := do(t, app, http.MethodPost, "/v1/agent/watchdog/run", "acme", map[string]any{
			"input": "check orders",
			"async": true,
		})
		if code != http.StatusAccepted {
			t.Fatalf("async run want 202, got %d (%s)", code, body)
		}
		var started agentRunView
		if err := json.Unmarshal(body, &started); err != nil || started.ID == "" {
			t.Fatalf("decode async run: %v (%s)", err, body)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			c2, b2 := do(t, app, http.MethodGet, "/v1/agent/watchdog/runs/"+started.ID, "acme", nil)
			if c2 == http.StatusOK {
				var cur agentRunView
				if json.Unmarshal(b2, &cur) == nil && cur.Status == "ok" && cur.Output == "async answer" {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		cFinal, bFinal := do(t, app, http.MethodGet, "/v1/agent/runs/"+started.ID, "acme", nil)
		if cFinal != http.StatusOK || !strings.Contains(string(bFinal), "async answer") {
			t.Fatalf("poll GET /v1/agent/runs/%s: %d %s", started.ID, cFinal, bFinal)
		}

		// Q6: wait_agent_session returns immediately once terminal with final message
		sessID, err := OpenSessionOn(context.Background(), "acme", BillingActor("acme", "u-acme"), "watchdog", "routed check", "", "")
		if err != nil {
			t.Fatalf("OpenSessionOn: %v", err)
		}
		_ = LogSessionEvent(context.Background(), "acme", sessID, KindMessage, BillingActor("acme", "u-acme"), []byte(`{"role":"assistant","text":"10 open orders"}`))
		_ = CloseSession(context.Background(), "acme", sessID, StatusDone, "")

		wCode, wBody := do(t, app, http.MethodPost, "/v1/agent/sessions/"+sessID+"/wait", "acme", map[string]any{"timeoutSeconds": 5})
		if wCode != http.StatusOK || !strings.Contains(string(wBody), "10 open orders") {
			t.Fatalf("wait session: %d %s", wCode, wBody)
		}

		// Q10: instructionsHash stored on target registration and returned on list
		tCode, tBody := do(t, app, http.MethodPost, "/v1/agent/targets", "acme", map[string]any{
			"label":            "Charlies-Mac-mini",
			"host":             "charlies-mac-mini.local",
			"kind":             "gpu",
			"instructionsHash": "sha256:27b3fb97055ccde6",
		})
		if tCode != http.StatusCreated || !strings.Contains(string(tBody), "27b3fb97055ccde6") {
			t.Fatalf("register target with instructionsHash: %d %s", tCode, tBody)
		}
		var tv struct {
			ID       string `json:"id"`
			ClaimKey string `json:"claimKey"`
		}
		_ = json.Unmarshal(tBody, &tv)

		// §3.3: claim_agent_target without X-Target-Key names create_agent_coding + hanzo link
		cCode, cBody := do(t, app, http.MethodPost, "/v1/agent/targets/"+tv.ID+"/claim", "acme", nil)
		if cCode != http.StatusForbidden || !strings.Contains(string(cBody), "create_agent_coding") || !strings.Contains(string(cBody), "hanzo link") {
			t.Fatalf("claim hint: %d %s", cCode, cBody)
		}

		// §3.3: create_agent_session without agent names create_agent_coding
		sCode, sBody := do(t, app, http.MethodPost, "/v1/agent/sessions", "acme", map[string]any{"title": "missing agent"})
		if sCode != http.StatusBadRequest || !strings.Contains(string(sBody), "create_agent_coding") {
			t.Fatalf("create_agent_session hint: %d %s", sCode, sBody)
		}

		// Q2: routed claim carries sandbox + readOnly
		off := OfferRoutedRun(RoutedRun{
			Org:       "acme",
			TargetID:  tv.ID,
			SessionID: sessID,
			Prompt:    "inspect orders",
			Dir:       "/Users/JamesBurns/CarbonDistrict-HQ",
			ReadOnly:  true,
			Sandbox:   "read-only",
		})
		defer off.Close()
		claimed, ok := routedMailbox.Claim(context.Background(), "acme", tv.ID)
		if !ok || !claimed.ReadOnly || claimed.Sandbox != "read-only" {
			t.Fatalf("claimed routed run missing readOnly/sandbox: ok=%v run=%+v", ok, claimed)
		}
	})
}
