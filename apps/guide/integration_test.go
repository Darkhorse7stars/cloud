package guide

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/apps/auto"
	"hanzo.ai/cloud/apps/content"
	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/infer"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// integration_test.go is the end-to-end proof of the module-install wiring fix: a
// Guide "do it for me" step whose action needs the marketing module COMPLETES on an
// org that never installed it. It mounts the REAL plane — framework + content +
// automations + guide — with the real invoke client (auto.InvokeTool), so the
// positioning step runs content_generate through the per-principal MCP plane exactly
// as in production. Before the always-on fix this returned
// "content: marketing module not installed for org"; now it drafts, generates a real
// Campaign, and marks the step done.

// mountFullPlane wires the four real subsystems that a Guide content step traverses,
// with a fake AI for both the agent's draft and content's generator.
func mountFullPlane(t *testing.T, ai infer.Client) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := framework.Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("framework.Use:  %v", err)
	}
	t.Setenv("CLOUD_DOMAIN", "api.test")
	t.Setenv("CLOUD_ENV", "testnet")
	if err := content.Use(app, cloud.Deps{AI: ai}); err != nil {
		t.Fatalf("content.Use:  %v", err)
	}
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := auto.Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("auto.Use:  %v", err)
	}
	// guide with the REAL invoke client (auto.InvokeTool) — no fake.
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := Use(app, cloud.Deps{AI: ai, MasterKey: testMaster}); err != nil {
		t.Fatalf("guide.Use:  %v", err)
	}
	// Keep only the store-backed "acted" detector so the read never hits a live warehouse.
	mounted.State.detectors = map[string]Detector{"acted": mounted.State.detectors["acted"]}
	t.Cleanup(func() {
		_ = Shutdown()
		_ = auto.Shutdown(context.Background())
		_ = content.Shutdown()
		_ = framework.Shutdown()
	})
	return app
}

// TestDoStepCompletesWithoutModuleInstall: a content_generate "do it for me" step
// (doctype Campaign) COMPLETES for a fresh org that never installed marketing — the fix
// for the live "module not installed for org" gap. The real content.Generate runs
// through the always-on marketing module and writes a Campaign. The step is supplied as
// a per-org override curriculum (the tier-1 override path) so the test drives the
// content_generate agent path directly.
// A do-step lands its effect in the framework store, which is not on hanzo-sql, so it runs on SQLite alone.
func TestDoStepCompletesWithoutModuleInstall(t *testing.T) {
	const org = "freshco" // never runs POST /v1/framework/modules/marketing/install
	ai := &fakeAI{content: "The one-line positioning that seeds every asset.\n\n- point a\n- point b\n- point c"}
	app := mountFullPlane(t, ai)

	// Override the curriculum with a single root content_generate step, then do it.
	override := map[string]any{"version": "org-1", "steps": []map[string]any{{
		"id": "positioning", "title": "Nail your positioning",
		"tool": "content_generate", "draftInto": "brief",
		"draft": "Write a one-line positioning statement plus three bullets. Return plain text.",
		"args":  map[string]any{"doctype": "marketing.Campaign", "title": "Positioning"},
	}}}
	if r := req(t, app, http.MethodPut, "/v1/guide/curriculum", org, override); r.Code != http.StatusOK {
		t.Fatalf("put override curriculum want 200, got %d (%s)", r.Code, r.Body)
	}

	// "Do it for me" on positioning — the exact path the user hit.
	r := req(t, app, http.MethodPost, "/v1/guide/steps/positioning/do", org, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("do positioning want 200, got %d (%s)", r.Code, r.Body)
	}
	var resp struct {
		State  string  `json:"state"`
		Events []event `json:"events"`
		Error  string  `json:"error"`
	}
	if err := json.Unmarshal(r.Body, &resp); err != nil {
		t.Fatalf("decode do: %v (%s)", err, r.Body)
	}
	if resp.Error != "" {
		t.Fatalf("do must not error (was: %q) — the module gate should be gone", resp.Error)
	}
	if resp.State != string(StateDone) {
		t.Fatalf("do must complete the step, got state %q (events: %+v)", resp.State, resp.Events)
	}
	// No event may carry the module-not-installed error.
	for _, e := range resp.Events {
		if e.Type == "error" {
			t.Fatalf("do produced an error event: %q", e.Error)
		}
	}

	// The real effect landed: a Campaign document now exists in the org's framework
	// store — created WITHOUT any explicit marketing install.
	docs, err := framework.Search(context.Background(), org, content.DocTypeCampaign, nil, 10)
	if err != nil {
		t.Fatalf("search campaigns: %v", err)
	}
	if len(docs) == 0 {
		t.Fatal("a Campaign must have been created by the Guide's do-action (module auto-available)")
	}

	// The overview now shows positioning done, and the acted signal keeps it done.
	v := decode[overviewView](t, req(t, app, http.MethodGet, "/v1/guide", org, nil).Body)
	for _, s := range v.Steps {
		if s.ID == "positioning" && s.State != StateDone {
			t.Fatalf("positioning must be done after do, got %q", s.State)
		}
	}
}
