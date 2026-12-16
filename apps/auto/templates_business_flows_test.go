package auto

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func TestBusinessFlowsCatalogValid(t *testing.T) {
	specs := BusinessFlows()
	wantKeys := []string{
		"hanzo-ops-synthetic-qualify",
		"hanzo-ops-backup-health-digest",
		"hanzo-ops-incident-triage",
		"hanzo-ops-security-posture-audit",
		"hanzo-ops-cost-capacity-watchdog",
		"hanzo-eng-release-launch-pipeline",
		"hanzo-eng-pr-triage-reviewer",
		"hanzo-eng-stale-pr-issue-sweeper",
		"hanzo-eng-nightly-eval-digest",
		"hanzo-sales-inbound-lead-enrichment",
		"hanzo-sales-demo-followup-sequence",
		"hanzo-sales-support-ticket-triage",
		"hanzo-sales-usage-upgrade-nudge",
		"hanzo-fin-failed-payment-dunning",
		"hanzo-fin-daily-revenue-credit-digest",
		"hanzo-fin-weekly-exec-board-brief",
	}
	if len(specs) != len(wantKeys) {
		t.Fatalf("BusinessFlows() count = %d, want %d", len(specs), len(wantKeys))
	}

	seen := make(map[string]bool, len(specs))
	validPrefixes := []string{"hanzo-ops-", "hanzo-eng-", "hanzo-sales-", "hanzo-fin-"}
	validFolders := map[string]bool{"ops": true, "eng": true, "sales": true, "fin": true}
	validPriorities := map[string]bool{"low": true, "normal": true, "high": true, "urgent": true}

	for _, s := range specs {
		if seen[s.Key] {
			t.Fatalf("duplicate business flow key %q", s.Key)
		}
		seen[s.Key] = true

		hasPrefix := false
		for _, p := range validPrefixes {
			if strings.HasPrefix(s.Key, p) {
				hasPrefix = true
				break
			}
		}
		if !hasPrefix {
			t.Errorf("key %q does not use an authorized business prefix (%v)", s.Key, validPrefixes)
		}
		if !validFolders[s.Folder] {
			t.Errorf("key %q has invalid folder %q", s.Key, s.Folder)
		}
		if !validPriorities[s.InboxPriority] {
			t.Errorf("key %q has invalid inbox priority %q", s.Key, s.InboxPriority)
		}
		if !strings.Contains(s.Instructions, "/v1/inbox/requests") {
			t.Errorf("key %q instructions must queue human review via /v1/inbox/requests", s.Key)
		}
		if !strings.Contains(s.Instructions, "/v1/inbox/overview") {
			t.Errorf("key %q instructions must reference /v1/inbox/overview", s.Key)
		}

		f, v, err := s.BuildFlow("hanzo", 1700000000000)
		if err != nil {
			t.Fatalf("BuildFlow(%q): %v", s.Key, err)
		}
		if f.Status != FlowDisabled {
			t.Errorf("flow %q status = %q, want %q", s.Key, f.Status, FlowDisabled)
		}
		if v.State != VersionDraft || !v.Valid || v.SchemaVersion != LatestFlowSchemaVersion {
			t.Errorf("flow %q version invalid: state=%q valid=%v schema=%q", s.Key, v.State, v.Valid, v.SchemaVersion)
		}
		d, ok := definitionOf(&v)
		if !ok {
			t.Fatalf("flow %q failed definitionOf", s.Key)
		}
		if d.Permissions != PermissionAsk {
			t.Errorf("flow %q permissions = %q, want %q", s.Key, d.Permissions, PermissionAsk)
		}
		if d.Source != "workflow" {
			t.Errorf("flow %q source = %q, want workflow", s.Key, d.Source)
		}
		steps := flattenSteps(&v)
		if len(steps) != 1 || steps[0].ProviderName != coreProvider || steps[0].ActionName != agentAction {
			t.Errorf("flow %q steps = %+v, want single core.agent step", s.Key, steps)
		}
		// Must have either a valid polling cron OR a valid webhook trigger.
		_, polling := pollingCron(v, nil)
		src, ev, webhook := webhookKey(v, nil)
		if !polling && !webhook {
			t.Errorf("flow %q must have either a cron schedule or a webhook event trigger", s.Key)
		}
		if webhook && (src == "" || ev == "") {
			t.Errorf("flow %q has empty webhook source/event (%q/%q)", s.Key, src, ev)
		}
		// Verify structured metadata includes human_queue binding.
		var meta businessFlowMetadata
		if err := json.Unmarshal(f.Metadata, &meta); err != nil {
			t.Fatalf("flow %q metadata unmarshal: %v", s.Key, err)
		}
		if !meta.PausedByDefault || !meta.HumanQueue.Enabled || meta.HumanQueue.RequestsPath != "/v1/inbox/requests" {
			t.Errorf("flow %q metadata missing paused/human_queue contract: %+v", s.Key, meta)
		}
	}

	for _, k := range wantKeys {
		if !seen[k] {
			t.Errorf("missing expected business flow key %q", k)
		}
	}
}

func TestSeedBusinessFlowsIdempotentAndEditable(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := newApp(t)
		ctx := context.Background()
		owner := Person{Sub: "admin-hanzo", Email: "admin@hanzo.test"}

		n, err := SeedBusinessFlows(ctx, mounted.State.store, "hanzo", owner)
		if err != nil {
			t.Fatalf("SeedBusinessFlows: %v", err)
		}
		if n != len(businessFlowCatalog) {
			t.Fatalf("seeded = %d, want %d", n, len(businessFlowCatalog))
		}

		// Second call is strictly idempotent.
		n2, err := SeedBusinessFlows(ctx, mounted.State.store, "hanzo", owner)
		if err != nil {
			t.Fatalf("SeedBusinessFlows (2nd): %v", err)
		}
		if n2 != 0 {
			t.Fatalf("second seed = %d, want 0", n2)
		}

		// List via /v1/auto/automations: every flow is visible, disabled, ask-mode, editable.
		res := askAs(t, app, http.MethodGet, "/v1/auto/automations", "hanzo", owner.Sub, nil)
		if res.Code != http.StatusOK {
			t.Fatalf("GET /v1/auto/automations = %d (%s)", res.Code, res.Body)
		}
		page := decode[automationPage](t, res)
		if len(page.Data) != len(businessFlowCatalog) {
			t.Fatalf("automations listed = %d, want %d", len(page.Data), len(businessFlowCatalog))
		}
		for _, a := range page.Data {
			if a.Enabled {
				t.Errorf("seeded automation %q is enabled; MUST be disabled/paused", a.ID)
			}
			if a.Permissions != PermissionAsk {
				t.Errorf("seeded automation %q permissions = %q, want %q", a.ID, a.Permissions, PermissionAsk)
			}
			if a.Next != nil {
				t.Errorf("disabled automation %q must not schedule a next run, got %q", a.ID, *a.Next)
			}
		}

		// List via /v1/auto/flows: every flow is DISABLED.
		fres := askAs(t, app, http.MethodGet, "/v1/auto/flows", "hanzo", owner.Sub, nil)
		if fres.Code != http.StatusOK {
			t.Fatalf("GET /v1/auto/flows = %d (%s)", fres.Code, fres.Body)
		}
		fpage := decode[flowPage](t, fres)
		if len(fpage.Data) != len(businessFlowCatalog) {
			t.Fatalf("flows listed = %d, want %d", len(fpage.Data), len(businessFlowCatalog))
		}
		for _, f := range fpage.Data {
			if f.Status != FlowDisabled {
				t.Errorf("seeded flow %q status = %q, want DISABLED", f.ID, f.Status)
			}
		}

		// Verify zero webhook triggers are armed while disabled.
		for _, s := range businessFlowCatalog {
			if s.Event == nil {
				continue
			}
			subs, err := mounted.State.store.MatchTriggers(ctx, "hanzo", s.Event.Source, s.Event.Name)
			if err != nil {
				t.Fatalf("MatchTriggers(%s/%s): %v", s.Event.Source, s.Event.Name, err)
			}
			if len(subs) != 0 {
				t.Errorf("disabled event flow %q must have 0 armed triggers, got %d", s.Key, len(subs))
			}
		}

		// Verify a seeded flow can be edited via PATCH /v1/auto/automations/:id while staying disabled.
		newName := "Synthetic Production Qualification (Customized)"
		pres := askAs(t, app, http.MethodPatch, "/v1/auto/automations/hanzo-ops-synthetic-qualify", "hanzo", owner.Sub, map[string]any{
			"name":    newName,
			"enabled": false,
		})
		if pres.Code != http.StatusOK {
			t.Fatalf("PATCH /v1/auto/automations/hanzo-ops-synthetic-qualify = %d (%s)", pres.Code, pres.Body)
		}
		edited := decode[Automation](t, pres)
		if edited.Name != newName || edited.Enabled {
			t.Fatalf("edited automation = %+v, want name=%q enabled=false", edited, newName)
		}
	})
}
