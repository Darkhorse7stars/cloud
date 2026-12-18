// Copyright © 2026 Hanzo AI. MIT License.

package cyber

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	luxlog "lux.network/log"
	"zap-proto.io/zip"

	_ "hanzo.ai/cloud/sdk/kit/master"
)

var testCfg = zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true}

func mountApp(t *testing.T, check alphaChecker) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("CLOUD_DOMAIN", "api.hanzo.test")
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	if check != nil {
		mounted.State.alphaCheck = check
	}
	// Disable live plane calls by default in unit tests unless a test wires a fake plane.
	mounted.State.aiChat = nil
	t.Cleanup(func() { _ = Shutdown() })
	return app
}

func do(t *testing.T, app *zip.App, method, path, org string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "u_"+org)
	}
	resp, err := app.Test(req, testCfg)
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestAlphaAuthAndSeedDemoRemoved(t *testing.T) {
	grants := map[string]bool{"partner": true}
	app := mountApp(t, func(ctx context.Context, org string) (bool, error) {
		if hanzoInternalOrgs[strings.ToLower(org)] {
			return true, nil
		}
		return grants[org], nil
	})

	// 1. Health is public.
	code, _ := do(t, app, http.MethodGet, "/v1/cyber/health", "", nil)
	if code != http.StatusOK {
		t.Fatalf("health = %d, want 200", code)
	}

	// 2. Unauthenticated caller is refused (401).
	code, _ = do(t, app, http.MethodGet, "/v1/cyber/dashboard", "", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated dashboard = %d, want 401", code)
	}

	// 3. External org without beta.cyber grant is refused (403).
	code, _ = do(t, app, http.MethodGet, "/v1/cyber/dashboard", "random-external", nil)
	if code != http.StatusForbidden {
		t.Fatalf("ungranted external dashboard = %d, want 403", code)
	}

	// 4. seed-demo endpoint must no longer exist (404 or 405).
	code, body := do(t, app, http.MethodPost, "/v1/cyber/engagements/seed-demo", "hanzo", nil)
	if code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		t.Fatalf("seed-demo = %d (%s), want 404 or 405", code, body)
	}
}

func TestStrictCrossTenantIsolation(t *testing.T) {
	grants := map[string]bool{"partner": true}
	app := mountApp(t, func(ctx context.Context, org string) (bool, error) {
		if hanzoInternalOrgs[strings.ToLower(org)] {
			return true, nil
		}
		return grants[org], nil
	})
	mounted.State.sandboxLease = func(ctx context.Context, in *client.LeaseIn) (*client.Leased, error) {
		org, err := principal.Acting(ctx)
		if err != nil {
			return nil, err
		}
		id := in.ID
		if id == "" {
			id = "sbx_" + org
		}
		return &client.Leased{ID: id, Class: in.Class, Status: "running", Workdir: "/mnt/data"}, nil
	}
	mounted.State.sandboxRun = func(ctx context.Context, in *client.RunIn) (*client.Ran, error) {
		return &client.Ran{ExitCode: 0, Stdout: "ok", Stderr: ""}, nil
	}

	// Org A ("hanzo") creates full set of resources.
	code, body := do(t, app, http.MethodPost, "/v1/cyber/engagements", "hanzo", createEngagementReq{
		Name: "Org A Workspace", Target: "api.orga.test", Scope: []string{"api.orga.test", "*.orga.test"},
	})
	if code != http.StatusCreated {
		t.Fatalf("orgA create engagement = %d (%s)", code, body)
	}
	var engA engagementView
	_ = json.Unmarshal(body, &engA)

	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+engA.ID+"/sandbox", "hanzo", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("orgA provision sandbox = %d (%s)", code, body)
	}

	code, body = do(t, app, http.MethodPost, "/v1/cyber/tasks", "hanzo", createTaskReq{
		EngagementID: engA.ID, Title: "Org A Task", Goal: "Verify Org A",
	})
	if code != http.StatusCreated {
		t.Fatalf("orgA create task = %d (%s)", code, body)
	}
	var taskA taskView
	_ = json.Unmarshal(body, &taskA)

	code, body = do(t, app, http.MethodPost, "/v1/cyber/traffic", "hanzo", recordTrafficReq{
		EngagementID: engA.ID, TaskID: taskA.ID, Method: "GET",
		URL: "https://api.orga.test/debug", StatusCode: 200, ResponseBody: `{"secret":"orga"}`,
	})
	if code != http.StatusCreated {
		t.Fatalf("orgA record traffic = %d (%s)", code, body)
	}
	var trA trafficView
	_ = json.Unmarshal(body, &trA)

	code, body = do(t, app, http.MethodPost, "/v1/cyber/findings", "hanzo", createFindingReq{
		EngagementID: engA.ID, TaskID: taskA.ID, Title: "Org A Finding", Severity: "high",
		Target: "https://api.orga.test/debug", EvidenceQuote: `"secret":"orga"`, TrafficID: trA.ID,
	})
	if code != http.StatusCreated {
		t.Fatalf("orgA create finding = %d (%s)", code, body)
	}
	var fndA findingView
	_ = json.Unmarshal(body, &fndA)

	code, body = do(t, app, http.MethodPost, "/v1/cyber/approvals", "hanzo", submitApprovalReq{
		EngagementID: engA.ID, TaskID: taskA.ID, Action: "sqlmap -u https://api.orga.test/login --dump",
		Command: "sqlmap -u https://api.orga.test/login --dump", Target: "api.orga.test", Tool: "cyber-sandbox",
	})
	if code != http.StatusCreated {
		t.Fatalf("orgA submit approval = %d (%s)", code, body)
	}
	var aprA approvalView
	_ = json.Unmarshal(body, &aprA)

	code, body = do(t, app, http.MethodPost, "/v1/cyber/intercept/rules", "hanzo", createRuleReq{
		EngagementID: engA.ID, Name: "Org A Rule", MatchHost: "api.orga.test", Action: "require_approval",
	})
	if code != http.StatusCreated {
		t.Fatalf("orgA create rule = %d (%s)", code, body)
	}
	var rulA ruleView
	_ = json.Unmarshal(body, &rulA)

	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+engA.ID+"/chat", "hanzo", map[string]any{
		"message": "Check headers", "command": "echo orgA-probe",
	})
	if code != http.StatusOK {
		t.Fatalf("orgA chat = %d (%s)", code, body)
	}

	// Org B ("partner") creates its own engagement and finding so we can also test cross-tenant ID binding.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements", "partner", createEngagementReq{
		Name: "Org B Workspace", Target: "api.orgb.test",
	})
	if code != http.StatusCreated {
		t.Fatalf("orgB create engagement = %d (%s)", code, body)
	}
	var engB engagementView
	_ = json.Unmarshal(body, &engB)

	code, body = do(t, app, http.MethodPost, "/v1/cyber/findings", "partner", createFindingReq{
		EngagementID: engB.ID, Title: "Org B Finding", Severity: "low", Target: "api.orgb.test",
	})
	if code != http.StatusCreated {
		t.Fatalf("orgB create finding = %d (%s)", code, body)
	}
	var fndB findingView
	_ = json.Unmarshal(body, &fndB)

	// Org B's engagement list must contain ONLY Org B's engagement.
	code, body = do(t, app, http.MethodGet, "/v1/cyber/engagements", "partner", nil)
	if code != http.StatusOK {
		t.Fatalf("orgB list engagements = %d (%s)", code, body)
	}
	var listB engagementList
	_ = json.Unmarshal(body, &listB)
	if len(listB.Data) != 1 || listB.Data[0].ID != engB.ID {
		t.Fatalf("orgB saw wrong engagements: %+v", listB.Data)
	}

	// Every single endpoint targeting Org A's resource IDs as Org B MUST return 404.
	crossTenantCases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"provision orgA sandbox", http.MethodPost, "/v1/cyber/engagements/" + engA.ID + "/sandbox", map[string]any{}},
		{"list orgA messages", http.MethodGet, "/v1/cyber/engagements/" + engA.ID + "/messages", nil},
		{"chat orgA engagement", http.MethodPost, "/v1/cyber/engagements/" + engA.ID + "/chat", map[string]any{"message": "hi", "command": "id"}},
		{"chat orgB with orgA approvalId", http.MethodPost, "/v1/cyber/engagements/" + engB.ID + "/chat", map[string]any{"message": "hi", "approvalId": aprA.ID}},
		{"dashboard orgA engagementId", http.MethodGet, "/v1/cyber/dashboard?engagementId=" + engA.ID, nil},
		{"list tasks orgA engagementId", http.MethodGet, "/v1/cyber/tasks?engagementId=" + engA.ID, nil},
		{"create task in orgA engagement", http.MethodPost, "/v1/cyber/tasks", createTaskReq{EngagementID: engA.ID, Title: "hijack"}},
		{"get orgA task graph", http.MethodGet, "/v1/cyber/tasks/" + taskA.ID + "/graph", nil},
		{"add node to orgA task", http.MethodPost, "/v1/cyber/tasks/" + taskA.ID + "/nodes", map[string]any{"kind": "hint", "label": "hijack"}},
		{"list findings orgA engagementId", http.MethodGet, "/v1/cyber/findings?engagementId=" + engA.ID, nil},
		{"create finding in orgA engagement", http.MethodPost, "/v1/cyber/findings", createFindingReq{EngagementID: engA.ID, Title: "hijack"}},
		{"create finding in orgB bound to orgA task", http.MethodPost, "/v1/cyber/findings", createFindingReq{EngagementID: engB.ID, TaskID: taskA.ID, Title: "hijack"}},
		{"create finding in orgB bound to orgA traffic", http.MethodPost, "/v1/cyber/findings", createFindingReq{EngagementID: engB.ID, TrafficID: trA.ID, Title: "hijack"}},
		{"update orgA finding", http.MethodPatch, "/v1/cyber/findings/" + fndA.ID, map[string]any{"status": "remediated"}},
		{"update orgB finding with orgA traffic", http.MethodPatch, "/v1/cyber/findings/" + fndB.ID, map[string]any{"trafficId": trA.ID}},
		{"verify orgA finding", http.MethodPost, "/v1/cyber/findings/" + fndA.ID + "/verify", map[string]any{}},
		{"verify orgB finding with orgA traffic", http.MethodPost, "/v1/cyber/findings/" + fndB.ID + "/verify", map[string]any{"trafficId": trA.ID, "evidenceQuote": `"secret":"orga"`}},
		{"list traffic orgA engagementId", http.MethodGet, "/v1/cyber/traffic?engagementId=" + engA.ID, nil},
		{"record traffic in orgA engagement", http.MethodPost, "/v1/cyber/traffic", recordTrafficReq{EngagementID: engA.ID, URL: "https://api.orga.test/x"}},
		{"record traffic in orgB bound to orgA task", http.MethodPost, "/v1/cyber/traffic", recordTrafficReq{EngagementID: engB.ID, TaskID: taskA.ID, URL: "https://api.orgb.test/x"}},
		{"list approvals orgA engagementId", http.MethodGet, "/v1/cyber/approvals?engagementId=" + engA.ID, nil},
		{"submit approval in orgA engagement", http.MethodPost, "/v1/cyber/approvals", submitApprovalReq{EngagementID: engA.ID, Action: "scan", Target: "api.orga.test"}},
		{"decide orgA approval", http.MethodPost, "/v1/cyber/approvals/" + aprA.ID + "/decide", map[string]any{"decision": "approved"}},
		{"list rules orgA engagementId", http.MethodGet, "/v1/cyber/intercept/rules?engagementId=" + engA.ID, nil},
		{"create rule in orgA engagement", http.MethodPost, "/v1/cyber/intercept/rules", createRuleReq{EngagementID: engA.ID, Name: "hijack"}},
		{"delete orgA rule", http.MethodDelete, "/v1/cyber/intercept/rules/" + rulA.ID, nil},
		{"attack orgA engagementId", http.MethodGet, "/v1/cyber/attack?engagementId=" + engA.ID, nil},
		{"coa orgA engagementId", http.MethodGet, "/v1/cyber/coa?engagementId=" + engA.ID, nil},
		{"hardening orgA engagementId", http.MethodGet, "/v1/cyber/hardening?engagementId=" + engA.ID, nil},
	}

	for _, tc := range crossTenantCases {
		t.Run(tc.name, func(t *testing.T) {
			c, b := do(t, app, tc.method, tc.path, "partner", tc.body)
			if c != http.StatusNotFound {
				t.Fatalf("%s (%s %s) as partner = %d (%s), want 404", tc.name, tc.method, tc.path, c, b)
			}
		})
	}

	// Store-level defense-in-depth: attempting to overwrite Org A's engagement ID as Org B MUST fail.
	err := mounted.State.store.SaveEngagement(context.Background(), Engagement{
		ID: engA.ID, Org: "partner", Name: "Overwritten", Target: "evil.test",
		Status: "active", Mode: "enclave", CreatedAt: nowMS(), UpdatedAt: nowMS(),
	})
	if err != errNotFound {
		t.Fatalf("cross-tenant store SaveEngagement = %v, want errNotFound", err)
	}
	gotA, err := mounted.State.store.GetEngagement(context.Background(), "hanzo", engA.ID)
	if err != nil || gotA.Name != "Org A Workspace" {
		t.Fatalf("orgA engagement corrupted after cross-tenant write attempt: err=%v eng=%+v", err, gotA)
	}
}

func TestEndToEndVerbatimProofAndRiskGate(t *testing.T) {
	app := mountApp(t, nil)

	// Create engagement.
	code, body := do(t, app, http.MethodPost, "/v1/cyber/engagements", "hanzo", createEngagementReq{
		Name: "Alpha Enclave", Target: "api.alpha.test", Scope: []string{"api.alpha.test"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create engagement = %d (%s)", code, body)
	}
	var eng engagementView
	_ = json.Unmarshal(body, &eng)

	// Capture traffic with verbatim proof token.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/traffic", "hanzo", recordTrafficReq{
		EngagementID: eng.ID, Method: "GET", URL: "https://api.alpha.test/debug",
		StatusCode: 200, ResponseBody: `{"ok":true,"role":"admin_bypass"}`,
	})
	if code != http.StatusCreated {
		t.Fatalf("record traffic = %d (%s)", code, body)
	}
	var tr trafficView
	_ = json.Unmarshal(body, &tr)

	// Create finding bound to traffic.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/findings", "hanzo", createFindingReq{
		EngagementID: eng.ID, Title: "Debug Bypass Exposed", Severity: "critical",
		Category: "Broken Access Control", CWE: "CWE-284", MitreTechnique: "T1190", MitreTactic: "Initial Access",
		Target: "https://api.alpha.test/debug", EvidenceQuote: `"role":"admin_bypass"`, TrafficID: tr.ID,
	})
	if code != http.StatusCreated {
		t.Fatalf("create finding = %d (%s)", code, body)
	}
	var f findingView
	_ = json.Unmarshal(body, &f)
	if f.Verified {
		t.Fatal("finding should start unverified before explicit verify call")
	}

	// Deterministic verbatim proof verification succeeds on exact substring.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/findings/"+f.ID+"/verify", "hanzo", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("verify finding = %d (%s)", code, body)
	}
	_ = json.Unmarshal(body, &f)
	if !f.Verified || f.Status != "verified" {
		t.Fatalf("expected verified finding, got verified=%v status=%q note=%q", f.Verified, f.Status, f.VerificationNote)
	}

	// Non-matching quote must fail verification cleanly (verified=false).
	code, body = do(t, app, http.MethodPost, "/v1/cyber/findings/"+f.ID+"/verify", "hanzo", map[string]any{
		"evidenceQuote": "NOT_IN_RESPONSE_BODY",
	})
	if code != http.StatusOK {
		t.Fatalf("verify mismatch = %d (%s)", code, body)
	}
	_ = json.Unmarshal(body, &f)
	if f.Verified {
		t.Fatal("mismatched quote must never verify")
	}

	// Risk scoring & human decision — zero "Kai" copy anywhere.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/approvals", "hanzo", submitApprovalReq{
		EngagementID: eng.ID, Action: "Run active exploit payload injection test",
		Target: "api.alpha.test", Tool: "opencyber-mcp:http_exploit",
	})
	if code != http.StatusCreated {
		t.Fatalf("submit approval = %d (%s)", code, body)
	}
	if strings.Contains(string(body), "Kai") {
		t.Fatalf("approval response must not contain 'Kai' branding: %s", body)
	}
	var apr approvalView
	_ = json.Unmarshal(body, &apr)
	if apr.RiskScore < 70 || (apr.RiskLevel != "high" && apr.RiskLevel != "critical") {
		t.Fatalf("expected high/critical risk score, got %d (%s)", apr.RiskScore, apr.RiskLevel)
	}
	if !strings.HasPrefix(apr.Rationale, "Risk gate: ") {
		t.Fatalf("expected rationale starting with 'Risk gate: ', got %q", apr.Rationale)
	}

	code, body = do(t, app, http.MethodPost, "/v1/cyber/approvals/"+apr.ID+"/decide", "hanzo", map[string]any{
		"decision": "always_allow",
	})
	if code != http.StatusOK {
		t.Fatalf("decide approval = %d (%s)", code, body)
	}
	if strings.Contains(string(body), "Kai") {
		t.Fatalf("decide approval response must not contain 'Kai' branding: %s", body)
	}
	_ = json.Unmarshal(body, &apr)
	if apr.Status != "always_allow" || apr.DecidedBy == "" {
		t.Fatalf("expected always_allow + decidedBy, got %+v", apr)
	}

	// Verify ATT&CK, CoA, Hardening, and Dashboard projections (and zero "Kai" in hardening).
	for _, ep := range []string{"/v1/cyber/attack", "/v1/cyber/coa", "/v1/cyber/hardening", "/v1/cyber/dashboard"} {
		code, body = do(t, app, http.MethodGet, ep+"?engagementId="+eng.ID, "hanzo", nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d (%s)", ep, code, body)
		}
		if strings.Contains(string(body), "Kai") {
			t.Fatalf("GET %s must not contain 'Kai' branding: %s", ep, body)
		}
	}
}

func TestSandboxChatAndApprovalExecution(t *testing.T) {
	app := mountApp(t, nil)

	var (
		mu         sync.Mutex
		leaseCalls []client.LeaseIn
		leaseOrgs  []string
		runCalls   []client.RunIn
		runOrgs    []string
	)
	mounted.State.sandboxLease = func(ctx context.Context, in *client.LeaseIn) (*client.Leased, error) {
		org, err := principal.Acting(ctx)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		leaseCalls = append(leaseCalls, *in)
		leaseOrgs = append(leaseOrgs, org)
		mu.Unlock()
		id := in.ID
		if id == "" {
			id = "sbx_" + org + "_01"
		}
		return &client.Leased{
			ID:      id,
			Class:   in.Class,
			Runtime: "gvisor",
			Status:  "running",
			Workdir: "/mnt/data",
		}, nil
	}
	mounted.State.sandboxRun = func(ctx context.Context, in *client.RunIn) (*client.Ran, error) {
		org, err := principal.Acting(ctx)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		runCalls = append(runCalls, *in)
		runOrgs = append(runOrgs, org)
		mu.Unlock()
		if strings.Contains(in.Command, "curl") {
			return &client.Ran{
				ExitCode: 0,
				Stdout:   "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nX-Target: alpha\r\n\r\n{\"status\":\"exposed\"}",
				Stderr:   "",
			}, nil
		}
		return &client.Ran{
			ExitCode: 0,
			Stdout:   "executed: " + in.Command,
			Stderr:   "trace: ok",
		}, nil
	}

	// 1. Create engagement.
	code, body := do(t, app, http.MethodPost, "/v1/cyber/engagements", "hanzo", createEngagementReq{
		Name: "Live Sandbox Engagement", Target: "api.alpha.test", Scope: []string{"api.alpha.test", "*.alpha.test"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create engagement = %d (%s)", code, body)
	}
	var eng engagementView
	_ = json.Unmarshal(body, &eng)

	// 2. Provision org-scoped sandbox explicitly.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+eng.ID+"/sandbox", "hanzo", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("provision sandbox = %d (%s)", code, body)
	}
	var sbx sandboxView
	_ = json.Unmarshal(body, &sbx)
	if sbx.EngagementID != eng.ID || sbx.SandboxID != "sbx_hanzo_01" || sbx.Status != "running" || sbx.Image == "" {
		t.Fatalf("unexpected sandboxView: %+v", sbx)
	}

	// Calling provision again resumes the same sandbox ID.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+eng.ID+"/sandbox", "hanzo", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("resume sandbox = %d (%s)", code, body)
	}
	mu.Lock()
	if len(leaseCalls) != 2 || leaseCalls[1].ID != "sbx_hanzo_01" || leaseOrgs[0] != "hanzo" {
		mu.Unlock()
		t.Fatalf("expected resume with sbx_hanzo_01 for org hanzo, got calls=%+v orgs=%+v", leaseCalls, leaseOrgs)
	}
	mu.Unlock()

	// 3. Low-risk recon command runs immediately in sandbox, records verbatim HTTP traffic + graph node + messages.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+eng.ID+"/chat", "hanzo", map[string]any{
		"message": "Inspect health endpoint headers",
		"command": "curl -si https://api.alpha.test/health",
	})
	if code != http.StatusOK {
		t.Fatalf("low-risk chat = %d (%s)", code, body)
	}
	var chatRes chatEngagementRes
	_ = json.Unmarshal(body, &chatRes)
	if chatRes.Status != "completed" || chatRes.SandboxID != "sbx_hanzo_01" {
		t.Fatalf("unexpected low-risk chat response: %+v", chatRes)
	}
	if !strings.Contains(chatRes.AssistantMessage.Stdout, `"status":"exposed"`) || chatRes.AssistantMessage.ExitCode != 0 {
		t.Fatalf("expected verbatim stdout captured, got %+v", chatRes.AssistantMessage)
	}

	// Verify HTTP traffic was automatically captured from curl -si output!
	code, body = do(t, app, http.MethodGet, "/v1/cyber/traffic?engagementId="+eng.ID, "hanzo", nil)
	if code != http.StatusOK {
		t.Fatalf("list traffic = %d (%s)", code, body)
	}
	var trList trafficList
	_ = json.Unmarshal(body, &trList)
	if len(trList.Data) != 1 || !strings.Contains(trList.Data[0].ResponseBody, `"status":"exposed"`) {
		t.Fatalf("expected captured HTTP traffic record, got %+v", trList.Data)
	}

	// 4. Out-of-scope target is blocked without invoking sandbox execution.
	mu.Lock()
	runsBeforeBlocked := len(runCalls)
	mu.Unlock()
	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+eng.ID+"/chat", "hanzo", map[string]any{
		"message": "Probe external host",
		"command": "curl -si https://evil.outside.test",
		"target":  "evil.outside.test",
	})
	if code != http.StatusOK {
		t.Fatalf("out-of-scope chat = %d (%s)", code, body)
	}
	var blockedRes chatEngagementRes
	_ = json.Unmarshal(body, &blockedRes)
	if blockedRes.Status != "blocked" {
		t.Fatalf("expected blocked status for out-of-scope target, got %+v", blockedRes)
	}
	mu.Lock()
	if len(runCalls) != runsBeforeBlocked {
		mu.Unlock()
		t.Fatal("out-of-scope command must NOT execute in sandbox")
	}
	mu.Unlock()

	// 5. High-risk command hits the Risk Gate and returns pending_approval (no execution yet).
	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+eng.ID+"/chat", "hanzo", map[string]any{
		"message": "Test login SQLi",
		"command": "sqlmap -u https://api.alpha.test/login --dump",
	})
	if code != http.StatusOK {
		t.Fatalf("high-risk chat = %d (%s)", code, body)
	}
	if strings.Contains(string(body), "Kai") {
		t.Fatalf("high-risk chat approval response must not contain 'Kai': %s", body)
	}
	var heldRes chatEngagementRes
	_ = json.Unmarshal(body, &heldRes)
	if heldRes.Status != "pending_approval" || heldRes.Approval == nil {
		t.Fatalf("expected pending_approval with approval record, got %+v", heldRes)
	}
	if heldRes.Approval.RiskScore < 70 || !strings.HasPrefix(heldRes.Approval.Rationale, "Risk gate: ") {
		t.Fatalf("unexpected risk gate approval: %+v", heldRes.Approval)
	}
	mu.Lock()
	if len(runCalls) != runsBeforeBlocked {
		mu.Unlock()
		t.Fatal("high-risk command must NOT execute before approval")
	}
	mu.Unlock()

	// 6. Attempting to execute with an unapproved approvalId is refused (403).
	code, _ = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+eng.ID+"/chat", "hanzo", map[string]any{
		"approvalId": heldRes.Approval.ID,
	})
	if code != http.StatusForbidden {
		t.Fatalf("chat with pending approvalId = %d, want 403", code)
	}

	// 7. Approve the held action, then execute via /chat with approvalId.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/approvals/"+heldRes.Approval.ID+"/decide", "hanzo", map[string]any{
		"decision": "approved",
	})
	if code != http.StatusOK {
		t.Fatalf("approve = %d (%s)", code, body)
	}
	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+eng.ID+"/chat", "hanzo", map[string]any{
		"approvalId": heldRes.Approval.ID,
	})
	if code != http.StatusOK {
		t.Fatalf("approved chat exec = %d (%s)", code, body)
	}
	var approvedRes chatEngagementRes
	_ = json.Unmarshal(body, &approvedRes)
	if approvedRes.Status != "completed" || !strings.Contains(approvedRes.AssistantMessage.Stdout, "sqlmap -u https://api.alpha.test/login --dump") {
		t.Fatalf("expected approved command stdout, got %+v", approvedRes)
	}
	if approvedRes.AssistantMessage.Stderr != "trace: ok" {
		t.Fatalf("expected stderr captured, got %q", approvedRes.AssistantMessage.Stderr)
	}

	// 8. Verify chronological message history persistence.
	code, body = do(t, app, http.MethodGet, "/v1/cyber/engagements/"+eng.ID+"/messages", "hanzo", nil)
	if code != http.StatusOK {
		t.Fatalf("list messages = %d (%s)", code, body)
	}
	var msgs messageList
	_ = json.Unmarshal(body, &msgs)
	if len(msgs.Data) != 8 { // 4 chat turns * 2 (user + assistant)
		t.Fatalf("expected 8 persisted messages, got %d", len(msgs.Data))
	}
	for i := 1; i < len(msgs.Data); i++ {
		if msgs.Data[i].CreatedAt < msgs.Data[i-1].CreatedAt {
			t.Fatalf("messages not ordered chronologically: %d < %d", msgs.Data[i].CreatedAt, msgs.Data[i-1].CreatedAt)
		}
	}

	// 9. Verify AI-planned command flows through the same sandbox + risk gate.
	mounted.State.aiChat = func(ctx context.Context, in *client.ChatIn) (*client.Chat, error) {
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{
					"content": `{"reply":"Checking DNS","command":"dig +short api.alpha.test"}`,
				}},
			},
		})
		return &client.Chat{Status: http.StatusOK, Body: payload}, nil
	}
	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+eng.ID+"/chat", "hanzo", map[string]any{
		"message": "Check DNS for the target",
	})
	if code != http.StatusOK {
		t.Fatalf("ai-planned chat = %d (%s)", code, body)
	}
	var aiRes chatEngagementRes
	_ = json.Unmarshal(body, &aiRes)
	if aiRes.Status != "completed" || aiRes.AssistantMessage.Command != "dig +short api.alpha.test" {
		t.Fatalf("expected AI-planned command executed, got %+v", aiRes)
	}

	// 10. Verify decideApproval with execute=true executes queued command directly.
	code, body = do(t, app, http.MethodPost, "/v1/cyber/engagements/"+eng.ID+"/chat", "hanzo", map[string]any{
		"message": "Run exploit test",
		"command": "exploit-check --target api.alpha.test",
	})
	if code != http.StatusOK {
		t.Fatalf("second high-risk chat = %d (%s)", code, body)
	}
	var held2 chatEngagementRes
	_ = json.Unmarshal(body, &held2)
	if held2.Status != "pending_approval" || held2.Approval == nil {
		t.Fatalf("expected second pending_approval, got %+v", held2)
	}
	mu.Lock()
	runsBeforeDecideExec := len(runCalls)
	mu.Unlock()
	code, body = do(t, app, http.MethodPost, "/v1/cyber/approvals/"+held2.Approval.ID+"/decide", "hanzo", map[string]any{
		"decision": "approved",
		"execute":  true,
	})
	if code != http.StatusOK {
		t.Fatalf("decide+execute = %d (%s)", code, body)
	}
	mu.Lock()
	if len(runCalls) != runsBeforeDecideExec+1 || runOrgs[len(runOrgs)-1] != "hanzo" {
		mu.Unlock()
		t.Fatalf("expected decide(execute=true) to execute in sandbox for hanzo, runs=%d", len(runCalls))
	}
	mu.Unlock()
}

func TestEveryRouteIsTypedAndDescribed(t *testing.T) {
	app := mountApp(t, nil)
	doc, err := spec.Of(app, spec.Info{Title: "cyber", Version: "v1"})
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	reg, err := spec.Typed(app)
	if err != nil {
		t.Fatalf("typed registry: %v", err)
	}
	ours := func(p string) bool { return strings.HasPrefix(p, "/v1/cyber") }
	served, typed := map[string]bool{}, map[string]string{}
	for path, item := range doc.Paths {
		if !ours(path) {
			continue
		}
		for method := range item {
			served[strings.ToUpper(method)+" "+path] = true
		}
	}
	for key, op := range reg.Ops {
		if i := strings.Index(key, " "); i > 0 && ours(key[i+1:]) {
			typed[key] = op.Description
		}
	}
	if len(served) != 26 {
		t.Errorf("cyber serves %d operations, expected 26", len(served))
	}
	var untyped []string
	for key := range served {
		if _, ok := typed[key]; !ok {
			untyped = append(untyped, key)
		}
	}
	if len(untyped) > 0 {
		sort.Strings(untyped)
		t.Errorf("untyped ops: %s", strings.Join(untyped, ", "))
	}
	for key, desc := range typed {
		if strings.TrimSpace(desc) == "" {
			t.Errorf("%s has no description — run: go generate -run zipdoc ./apps/cyber/...", key)
		}
	}
}
