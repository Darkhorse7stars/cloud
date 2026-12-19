package agents

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestOpenSessionWithBudget_ExplicitInheritedAndMutable(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t, &tokenAI{prompt: 10, completion: 10})
		ctx := context.Background()

		// Negative budgets are rejected before touching the store.
		if _, err := OpenSessionWithBudget(ctx, "acme", "acme/u1", "hanzo", "bad", "", "", -1); err == nil {
			t.Fatal("negative budget must be refused")
		}

		// Create a budgeted agent in acme with MaxTaskMicroUSD = 500_000 ($0.50).
		code, body := do(t, app, http.MethodPost, "/v1/agent", "acme", map[string]any{
			"name": "zen7-research", "model": "gpt-4o-mini", "instructions": "x",
			"cap_micro_usd": 5_000_000, "max_task_micro_usd": 500_000, "period": "month",
		})
		if code != http.StatusCreated {
			t.Fatalf("create agent want 201, got %d (%s)", code, body)
		}
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &created); err != nil || created.ID == "" {
			t.Fatalf("decode agent id: %s (%v)", body, err)
		}

		// 1. Explicit budget on a bare label persists and can be raised and removed via HTTP.
		explicitID, err := OpenSessionWithBudget(ctx, "acme", "acme/u-acme", "hanzo", "explicit", "", "", 250_000)
		if err != nil {
			t.Fatalf("open explicit: %v", err)
		}
		got, err := storeOf(t, &mounted.State, "acme").GetSession(ctx, "acme", explicitID)
		if err != nil || got.BudgetMicroUSD != 250_000 {
			t.Fatalf("explicit session budget = %d (%v), want 250000", got.BudgetMicroUSD, err)
		}
		if code, out := do(t, app, http.MethodPost, "/v1/agent/sessions/"+explicitID+"/budget", "acme",
			map[string]any{"budget_micro_usd": 600_000}); code != http.StatusOK || !strings.Contains(string(out), `"budget_micro_usd":600000`) {
			t.Fatalf("raise explicit session budget want 200/600000, got %d (%s)", code, out)
		}
		if code, out := do(t, app, http.MethodPost, "/v1/agent/sessions/"+explicitID+"/budget", "acme",
			map[string]any{"budget_micro_usd": nil}); code != http.StatusOK || !strings.Contains(string(out), `"budget_removed":true`) {
			t.Fatalf("remove explicit session budget want 200/removed, got %d (%s)", code, out)
		}

		// 2. Zero explicit budget inherits MaxTaskMicroUSD from a registered agent (by ID or name).
		for _, ref := range []string{created.ID, "zen7-research"} {
			inheritedID, err := OpenSessionWithBudget(ctx, "acme", "acme/u-acme", ref, "inherited", "", "", 0)
			if err != nil {
				t.Fatalf("open inherited (%s): %v", ref, err)
			}
			got, err := storeOf(t, &mounted.State, "acme").GetSession(ctx, "acme", inheritedID)
			if err != nil || got.BudgetMicroUSD != 500_000 {
				t.Fatalf("inherited (%s) budget = %d (%v), want 500000", ref, got.BudgetMicroUSD, err)
			}
			if code, out := do(t, app, http.MethodPost, "/v1/agent/sessions/"+inheritedID+"/budget", "acme",
				map[string]any{"budget_micro_usd": 750_000}); code != http.StatusOK || !strings.Contains(string(out), `"budget_micro_usd":750000`) {
				t.Fatalf("raise inherited (%s) budget want 200/750000, got %d (%s)", ref, code, out)
			}
		}

		// 3. Bare label with zero explicit budget remains uncapped (preserving the 409 invariant).
		bareID, err := OpenSessionOn(ctx, "acme", "acme/u-acme", "hanzo", "bare", "", "")
		if err != nil {
			t.Fatalf("open bare: %v", err)
		}
		got, err = storeOf(t, &mounted.State, "acme").GetSession(ctx, "acme", bareID)
		if err != nil || got.BudgetMicroUSD != 0 {
			t.Fatalf("bare session budget = %d (%v), want 0", got.BudgetMicroUSD, err)
		}
		if code, out := do(t, app, http.MethodPost, "/v1/agent/sessions/"+bareID+"/budget", "acme",
			map[string]any{"budget_micro_usd": 100_000}); code != http.StatusConflict {
			t.Fatalf("adding budget to bare session want 409, got %d (%s)", code, out)
		}
	})
}
