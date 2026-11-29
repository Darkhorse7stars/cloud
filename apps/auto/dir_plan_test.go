package auto

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hanzoai/cloud/client"
	"github.com/hanzoai/cloud/internal/sqltest"
)

// TestAutomationDirReadOnlySandboxAndPlanOnlyMetadata covers the Carbon District
// fixes on this repo's shape of an automation:
//  1. dir/readOnly/sandbox persist and reach the dispatched coding run, with
//     invalid dirs and sandbox policies refused at the boundary.
//  2. A plan-only ("ask") run keeps RunSucceeded but reports mode=plan and
//     planOnly=true on the run and its page, so a plan is never read as a build.
func TestAutomationDirReadOnlySandboxAndPlanOnlyMetadata(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		app := newApp(t)
		engineFor(ctx, t, "acme")

		// A folder needs a target and must be an absolute, clean path.
		if r := ask(t, app, http.MethodPost, "/v1/auto/automations", "acme", map[string]any{
			"name": "bad-no-target", "instructions": "check", "dir": "/Users/JamesBurns/CarbonDistrict-HQ",
		}); r.Code != http.StatusBadRequest {
			t.Fatalf("dir without target want 400, got %d (%s)", r.Code, r.Body)
		}
		for _, raw := range []string{"relative/path", "/Users/JamesBurns/../escape"} {
			if r := ask(t, app, http.MethodPost, "/v1/auto/automations", "acme", map[string]any{
				"name": "bad-dir", "instructions": "check", "target": "tgt_16ed", "dir": raw,
			}); r.Code != http.StatusBadRequest {
				t.Fatalf("unsafe dir %q want 400, got %d (%s)", raw, r.Code, r.Body)
			}
		}
		if r := ask(t, app, http.MethodPost, "/v1/auto/automations", "acme", map[string]any{
			"name": "bad-sandbox", "instructions": "check", "sandbox": "anything-goes",
		}); r.Code != http.StatusBadRequest || !strings.Contains(string(r.Body), "sandbox must be") {
			t.Fatalf("bad sandbox want 400, got %d (%s)", r.Code, r.Body)
		}

		dev := devPlane(t, client.TurnEvents{
			Next:    2,
			Outcome: client.TurnCompleted,
			Events:  []client.TurnEvent{{Seq: 2, Kind: client.TurnAnswer, Text: "10 open orders"}},
		})

		created := decode[Automation](t, ask(t, app, http.MethodPost, "/v1/auto/automations", "acme", map[string]any{
			"name":         "Watchdog Check",
			"instructions": "Check late Shopify orders.",
			"permissions":  "auto",
			"target":       "tgt_16ed",
			"dir":          "/Users/JamesBurns/CarbonDistrict-HQ",
			"readOnly":     true,
			"sandbox":      "read-only",
		}))
		if created.Dir == nil || *created.Dir != "/Users/JamesBurns/CarbonDistrict-HQ" || !created.ReadOnly || created.Sandbox != "read-only" {
			t.Fatalf("created automation missing fields: %+v", created)
		}

		started := decode[runStarted](t, ask(t, app, http.MethodPost, "/v1/auto/automations/"+created.ID+"/run", "acme", nil))
		got := until(t, "acme", started.Run.ID)
		if got.Status != RunSucceeded {
			t.Fatalf("targeted run status = %s", got.Status)
		}
		if got.Mode != modeBuild {
			t.Fatalf("build run mode = %q, want %q", got.Mode, modeBuild)
		}
		dev.mu.Lock()
		if len(dev.starts) == 0 {
			dev.mu.Unlock()
			t.Fatal("expected devPlane coding start call")
		}
		lastStart := dev.starts[len(dev.starts)-1]
		dev.mu.Unlock()
		if lastStart.Dir != "/Users/JamesBurns/CarbonDistrict-HQ" || !lastStart.ReadOnly || lastStart.Sandbox != "read-only" {
			t.Fatalf("CodingStartIn did not forward dir/readOnly/sandbox: %+v", lastStart)
		}

		// A patch replaces the folder and clears readOnly; sandbox is normalized.
		patched := decode[Automation](t, ask(t, app, http.MethodPatch, "/v1/auto/automations/"+created.ID, "acme", map[string]any{
			"dir":      "/Users/JamesBurns/CarbonDistrict-HQ/sub",
			"readOnly": false,
			"sandbox":  " WORKSPACE-WRITE ",
		}))
		if patched.Dir == nil || *patched.Dir != "/Users/JamesBurns/CarbonDistrict-HQ/sub" || patched.ReadOnly || patched.Sandbox != "workspace-write" {
			t.Fatalf("patched automation = %+v", patched)
		}

		// Plan-only ("ask") preserves RunSucceeded but says it planned, both on
		// the run record and on the page.
		planAuto := decode[Automation](t, ask(t, app, http.MethodPost, "/v1/auto/automations", "acme", map[string]any{
			"name": "Plan Check", "instructions": "Propose updates.", "permissions": "ask",
		}))
		startedPlan := decode[runStarted](t, ask(t, app, http.MethodPost, "/v1/auto/automations/"+planAuto.ID+"/run", "acme", nil))
		plan := until(t, "acme", startedPlan.Run.ID)
		if plan.Status != RunSucceeded || plan.Mode != modePlan {
			t.Fatalf("plan-only run = %+v, want status=SUCCEEDED mode=plan", plan)
		}
		var page struct {
			Data []AutomationRun `json:"data"`
		}
		page = decode[struct {
			Data []AutomationRun `json:"data"`
		}](t, ask(t, app, http.MethodGet, "/v1/auto/automations/"+planAuto.ID+"/runs", "acme", nil))
		if len(page.Data) == 0 || !page.Data[0].PlanOnly || page.Data[0].Mode != modePlan {
			t.Fatalf("automation runs view missing planOnly/mode: %+v", page.Data)
		}
		if last := decode[Automation](t, ask(t, app, http.MethodGet, "/v1/auto/automations/"+planAuto.ID, "acme", nil)).Last; last == nil || last.Mode != modePlan || !last.PlanOnly {
			t.Fatalf("last run is not marked as a plan: %+v", last)
		}
	})
}
