package auto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// inboxCaller extends caller with optional multi-org memberships (X-User-Orgs).
type inboxCaller struct {
	caller
	orgs string // comma-separated X-User-Orgs membership set
}

func (c inboxCaller) do(t *testing.T, app *zip.App, method, path string, body any) httpResult {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	rq := httptest.NewRequest(method, path, rd)
	if body != nil {
		rq.Header.Set("Content-Type", "application/json")
	}
	rq.Header.Set("X-Org-Id", c.org)
	rq.Header.Set("X-User-Id", c.user)
	rq.Header.Set(zip.HeaderUserEmail, c.user+"@"+c.org+".test")
	if c.orgs != "" {
		rq.Header.Set("X-User-Orgs", c.orgs)
	}
	if c.admin {
		rq.Header.Set("X-User-IsOrgAdmin", "true")
	}
	if c.app {
		rq.Header.Set("X-User-IsApp", "true")
		rq.Header.Set("X-Test-Kind", "app")
	}
	if c.agent != "" {
		rq.Header.Set("X-Test-Agent", c.agent)
	}
	if c.key {
		rq.Header.Set("X-Test-Kind", "key")
	}
	if c.holder != "" {
		rq.Header.Set("X-Test-Holder", c.holder)
	}
	if c.idToken {
		rq.Header.Set("X-Test-IdToken", "1")
	}
	if c.super {
		rq.Header.Set("X-User-IsAdmin", "true")
		rq.Header.Set("X-User-Owner", c.owner)
	}
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 0})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return httpResult{Code: resp.StatusCode, Body: b}
}

func mustDecode[T any](t *testing.T, res httpResult) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("decode %T (status %d, body %s): %v", out, res.Code, string(res.Body), err)
	}
	return out
}

// inboxApp mounts auto behind a minting boundary that also parks X-User-Orgs.
func inboxApp(t *testing.T, dataDir string) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(zip.Handler(func(c *zip.Ctx) error {
		kind, holder := principal.Person, c.Header("X-Test-Holder")
		if holder == "" {
			holder = c.Header("X-Org-Id") + "/" + c.User()
		}
		switch {
		case c.Header("X-Test-Kind") == "app":
			kind = principal.App
		case c.Header("X-Test-Kind") == "key":
			kind, holder = principal.Key, ""
		case c.Header("X-Test-IdToken") != "":
			holder = ""
		}
		principal.Mint(c, principal.Principal{
			Org: c.Header("X-Org-Id"), User: c.User(), Subject: c.User(),
			Kind: kind, Stable: true, Agent: c.Header("X-Test-Agent"), Holder: holder,
		})
		return c.Continue()
	}))
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	return app
}

var (
	inboxAgent    = inboxCaller{caller: caller{org: "acme", user: "u-acme", agent: "hanzo-dev"}}
	inboxAdmin    = inboxCaller{caller: caller{org: "acme", user: "admin-bob", admin: true}}
	inboxAdminTwo = inboxCaller{caller: caller{org: "acme", user: "admin-alice", admin: true}}
	inboxMember   = inboxCaller{caller: caller{org: "acme", user: "u-member"}}
	inboxOutsider = inboxCaller{caller: caller{org: "globex", user: "admin-eve", admin: true}}
)

func sandboxDecisionReq(taskID string) CreateInboxCardIn {
	return CreateInboxCardIn{
		Type:              CardTypeDecision,
		Title:             "Approve sandbox Factory build for candidate test improvements",
		Summary:           "Candidate improves unit test coverage from 71% to 94% under identical test flags. Requesting one sandbox Factory build only (no deploy).",
		Agent:             "hanzo-dev",
		Workspace:         "sandbox-repo",
		SessionID:         "sess_dev_001",
		TaskID:            taskID,
		WorkflowRunID:     "wfrun_001",
		RecommendedAction: "Approve scoped sandbox Factory build (factory.build.sandbox)",
		Why:               "Baseline and candidate suites both pass; building sandbox image verifies packaging without touching production.",
		Scope:             ScopeFactoryBuildSandbox,
		Evidence: []EvidenceItem{
			{
				Kind:    "test_report",
				Label:   "Baseline vs Candidate Go test report",
				URL:     "/v1/space/acme/artifacts/test-report-abc123.json",
				Ref:     "commit:abc1234",
				Digest:  "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				Command: "go test ./... -race -count=1",
				Summary: "Baseline 18/18 passed; candidate 27/27 passed (+9 regression tests).",
				Passed:  boolPtr(true),
			},
			{
				Kind:    "diff",
				Label:   "Candidate diffstat (+142 -12)",
				URL:     "/v1/git/acme/sandbox-repo/commit/abc1234",
				Ref:     "abc1234",
				Summary: "4 test files added, zero production config changes.",
			},
		},
		Continuation: &ContinuationPayload{
			Action:      ScopeFactoryBuildSandbox,
			Environment: "sandbox",
			Repo:        "https://git.hanzo.ai/acme/sandbox-repo.git",
			SHA:         "abc1234def5678901234567890abcdef12345678",
			Branch:      "feat/candidate-tests",
			Image:       "ghcr.io/acme/sandbox-repo:sandbox-abc1234",
			Dockerfile:  "Dockerfile",
			ResumeToken: "resume_tok_001",
		},
	}
}

// TestInboxFullSandboxToFactoryLoop proves the complete end-to-end Home + Inbox
// loop:
//  1. Baseline + candidate test evidence read card posted into Inbox.
//  2. Decision card created for task -> durably pauses task with continuation.
//  3. Store reload / process restart preserves paused task & pending decision.
//  4. Single authorized human approve -> resumes task once, dispatches exactly
//     one scoped sandbox Factory build, and posts receipt read card to Inbox.
//  5. Home Pulse summary reflects real live counts before and after approval.
func TestInboxFullSandboxToFactoryLoop(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		var capturedReq FactoryBuildRequest
		restore := SetFactoryBuildExecutor(func(_ context.Context, req FactoryBuildRequest) (FactoryBuildReceipt, error) {
			buildCalls.Add(1)
			capturedReq = req
			return FactoryBuildReceipt{
				BuildJobID:     "bld_sandbox_001",
				Status:         "queued",
				RunnerPool:     "sandbox-pool",
				Image:          req.Image,
				Digest:         "sha256:9999999999999999999999999999999999999999999999999999999999999999",
				Repo:           req.Repo,
				SHA:            req.SHA,
				Scope:          req.Scope,
				ApprovalID:     req.ApprovalID,
				IdempotencyKey: req.IdempotencyKey,
				DispatchedAt:   time.Now().UTC().Format(time.RFC3339),
				LogsURL:        "/v1/build/bld_sandbox_001/logs",
			}, nil
		})
		t.Cleanup(restore)

		// Step 1: Agent posts baseline + candidate test evidence as a Read card.
		evRes := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", CreateInboxCardIn{
			Type:          CardTypeRead,
			Title:         "Sandbox test suite benchmark: baseline vs candidate",
			Summary:       "Ran identical test command on baseline (18/18) and candidate (27/27). Next experiment: scoped sandbox Factory build.",
			Agent:         "hanzo-dev",
			Workspace:     "sandbox-repo",
			SessionID:     "sess_dev_001",
			TaskID:        "task_sandbox_1",
			WorkflowRunID: "wfrun_001",
			Evidence: []EvidenceItem{
				{Kind: "test_report", Label: "Baseline run", Command: "go test ./... -count=1", Passed: boolPtr(true), Summary: "18/18 passed"},
				{Kind: "test_report", Label: "Candidate run", Command: "go test ./... -count=1", Passed: boolPtr(true), Summary: "27/27 passed"},
			},
		})
		if evRes.Code != http.StatusCreated {
			t.Fatalf("create evidence read card = %d (%s)", evRes.Code, evRes.Body)
		}
		evCard := mustDecode[InboxCard](t, evRes)
		if evCard.Type != CardTypeRead || evCard.Status != CardStatusNeedsYou {
			t.Fatalf("unexpected evidence card: %+v", evCard)
		}

		// Step 2: Agent emits Decision card requesting ONE scoped sandbox Factory build.
		decRes := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_sandbox_1"))
		if decRes.Code != http.StatusCreated {
			t.Fatalf("create decision card = %d (%s)", decRes.Code, decRes.Body)
		}
		decCard := mustDecode[InboxCard](t, decRes)
		if decCard.ApprovalID == "" || decCard.ParamsDigest == "" || decCard.Status != CardStatusNeedsYou {
			t.Fatalf("decision card missing approval binding: %+v", decCard)
		}
		if decCard.Scope != ScopeFactoryBuildSandbox {
			t.Fatalf("want scope %q, got %q", ScopeFactoryBuildSandbox, decCard.Scope)
		}

		// Verify Home Pulse summary before reload.
		homeRes := inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/home", nil)
		if homeRes.Code != http.StatusOK {
			t.Fatalf("home before reload = %d (%s)", homeRes.Code, homeRes.Body)
		}
		home := mustDecode[HomeSummary](t, homeRes)
		if home.Counts.NeedsYou != 1 || home.Counts.Working != 1 || home.Counts.Completed != 0 {
			t.Fatalf("unexpected Home counts before approval: %+v", home.Counts)
		}
		if len(home.Inbox) != 2 || home.Inbox[0].Type != CardTypeDecision {
			t.Fatalf("expected prioritized Inbox with decision card first, got %+v", home.Inbox)
		}
		if home.Briefing.PendingDecisions != 1 || home.Briefing.UnreadReads != 1 {
			t.Fatalf("unexpected Briefing summary: %+v", home.Briefing)
		}

		// Step 3: Simulate FULL store reload / process restart while task is paused!
		if err := Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		app = inboxApp(t, dir)

		// Verify paused continuation survived restart intact.
		contRes := inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox/tasks/task_sandbox_1", nil)
		if contRes.Code != http.StatusOK {
			t.Fatalf("get task continuation after reload = %d (%s)", contRes.Code, contRes.Body)
		}
		cont := mustDecode[TaskContinuationView](t, contRes)
		if cont.Status != TaskStatusPaused || cont.Continuation.ResumeToken != "resume_tok_001" || cont.Continuation.SHA != "abc1234def5678901234567890abcdef12345678" {
			t.Fatalf("continuation did not survive reload cleanly: %+v", cont)
		}
		if buildCalls.Load() != 0 {
			t.Fatalf("expected 0 builds before approval, got %d", buildCalls.Load())
		}

		// Step 4: Authorized human org admin approves the decision card.
		apprRes := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope:        ScopeFactoryBuildSandbox,
			ParamsDigest: decCard.ParamsDigest,
			Note:         "Reviewed baseline vs candidate test report; approved sandbox build.",
		})
		if apprRes.Code != http.StatusOK {
			t.Fatalf("approve decision = %d (%s)", apprRes.Code, apprRes.Body)
		}
		outcome := mustDecode[DecisionOutcome](t, apprRes)
		if outcome.Decision != approvalApproved || outcome.TaskStatus != TaskStatusCompleted || outcome.Idempotent || !outcome.Resumed {
			t.Fatalf("unexpected approve outcome: %+v", outcome)
		}
		if buildCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 Factory build dispatch, got %d", buildCalls.Load())
		}
		if capturedReq.Org != "acme" || capturedReq.Scope != ScopeFactoryBuildSandbox || capturedReq.TaskID != "task_sandbox_1" || capturedReq.ApprovalID != decCard.ApprovalID {
			t.Fatalf("captured Factory build request mismatch: %+v", capturedReq)
		}
		if outcome.BuildReceipt == nil || outcome.BuildReceipt.BuildJobID != "bld_sandbox_001" {
			t.Fatalf("missing build receipt in outcome: %+v", outcome)
		}
		if outcome.ReceiptCard == nil || outcome.ReceiptCard.Type != CardTypeRead || outcome.ReceiptCard.BuildReceipt == nil {
			t.Fatalf("missing receipt read card in outcome: %+v", outcome)
		}

		// Step 5: Verify receipt read card is persisted in Inbox and Home counts updated!
		inboxRes := inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox?taskId=task_sandbox_1", nil)
		if inboxRes.Code != http.StatusOK {
			t.Fatalf("list inbox after approve = %d (%s)", inboxRes.Code, inboxRes.Body)
		}
		list := mustDecode[InboxList](t, inboxRes)
		if len(list.Data) != 3 {
			t.Fatalf("expected 3 cards (evidence read, answered decision, receipt read), got %d", len(list.Data))
		}
		homeAfter := mustDecode[HomeSummary](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/home", nil))
		if homeAfter.Counts.NeedsYou != 0 || homeAfter.Counts.Working != 0 || homeAfter.Counts.Completed != 1 {
			t.Fatalf("unexpected Home counts after completion: %+v", homeAfter.Counts)
		}
	})
}

// TestInboxDuplicateAndConcurrentApproveAtMostOnce proves that concurrent
// double-clicks AND sequential duplicate approves (including across store
// reload) execute the Factory build AT MOST ONCE and return identical receipts.
func TestInboxDuplicateAndConcurrentApproveAtMostOnce(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		restore := SetFactoryBuildExecutor(func(_ context.Context, req FactoryBuildRequest) (FactoryBuildReceipt, error) {
			n := buildCalls.Add(1)
			time.Sleep(40 * time.Millisecond) // widen race window for concurrent callers
			return FactoryBuildReceipt{
				BuildJobID:     fmt.Sprintf("bld_once_%d", n),
				Status:         "queued",
				RunnerPool:     "sandbox-pool",
				Image:          req.Image,
				Repo:           req.Repo,
				SHA:            req.SHA,
				Scope:          req.Scope,
				ApprovalID:     req.ApprovalID,
				IdempotencyKey: req.IdempotencyKey,
				DispatchedAt:   time.Now().UTC().Format(time.RFC3339),
			}, nil
		})
		t.Cleanup(restore)

		decRes := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_race_1"))
		if decRes.Code != http.StatusCreated {
			t.Fatalf("create decision = %d (%s)", decRes.Code, decRes.Body)
		}
		decCard := mustDecode[InboxCard](t, decRes)

		const concurrency = 16
		start := make(chan struct{})
		results := make([]httpResult, concurrency)
		var wg sync.WaitGroup
		for i := range concurrency {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx] = inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
					Scope:        ScopeFactoryBuildSandbox,
					ParamsDigest: decCard.ParamsDigest,
				})
			}(i)
		}
		close(start)
		wg.Wait()

		var freshCount int
		for i, res := range results {
			if res.Code != http.StatusOK {
				t.Fatalf("concurrent approve[%d] = %d (%s)", i, res.Code, res.Body)
			}
			out := mustDecode[DecisionOutcome](t, res)
			if out.ApprovalID != decCard.ApprovalID {
				t.Fatalf("concurrent approve[%d] approvalId=%q want %q", i, out.ApprovalID, decCard.ApprovalID)
			}
			if out.BuildReceipt == nil || out.BuildReceipt.BuildJobID != "bld_once_1" {
				t.Fatalf("concurrent approve[%d] got receipt %+v, want bld_once_1", i, out.BuildReceipt)
			}
			if !out.Idempotent {
				freshCount++
			}
		}
		if freshCount != 1 {
			t.Fatalf("expected exactly 1 non-idempotent winner across %d concurrent clicks, got %d", concurrency, freshCount)
		}
		if buildCalls.Load() != 1 {
			t.Fatalf("Factory build executed %d times, MUST be exactly 1", buildCalls.Load())
		}

		// Sequential duplicate approve.
		dupRes := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: ScopeFactoryBuildSandbox,
		})
		if dupRes.Code != http.StatusOK {
			t.Fatalf("duplicate approve = %d (%s)", dupRes.Code, dupRes.Body)
		}
		dupOut := mustDecode[DecisionOutcome](t, dupRes)
		if !dupOut.Idempotent || dupOut.BuildReceipt == nil || dupOut.BuildReceipt.BuildJobID != "bld_once_1" {
			t.Fatalf("duplicate approve did not replay receipt idempotently: %+v", dupOut)
		}

		// Reload store (process restart) and send another duplicate approve.
		if err := Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		app = inboxApp(t, dir)
		postRestart := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: ScopeFactoryBuildSandbox,
		})
		if postRestart.Code != http.StatusOK {
			t.Fatalf("post-restart duplicate approve = %d (%s)", postRestart.Code, postRestart.Body)
		}
		postOut := mustDecode[DecisionOutcome](t, postRestart)
		if !postOut.Idempotent || postOut.BuildReceipt == nil || postOut.BuildReceipt.BuildJobID != "bld_once_1" {
			t.Fatalf("post-restart duplicate approve mismatch: %+v", postOut)
		}
		if buildCalls.Load() != 1 {
			t.Fatalf("Factory build executed %d times after reload replay, MUST be 1", buildCalls.Load())
		}
	})
}

// TestInboxDenyHoldsTaskZeroBuilds proves denial marks the decision denied,
// leaves the task held with zero Factory builds, blocks subsequent approves,
// and requires a new decision for any new request.
func TestInboxDenyHoldsTaskZeroBuilds(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		restore := SetFactoryBuildExecutor(func(_ context.Context, _ FactoryBuildRequest) (FactoryBuildReceipt, error) {
			buildCalls.Add(1)
			return FactoryBuildReceipt{BuildJobID: "must_never_run"}, nil
		})
		t.Cleanup(restore)

		decCard := mustDecode[InboxCard](t, inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_deny_1")))

		// Deny decision.
		denyRes := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/deny", DecideInboxCardIn{
			Note: "Need broader fuzz coverage before sandbox build.",
		})
		if denyRes.Code != http.StatusOK {
			t.Fatalf("deny = %d (%s)", denyRes.Code, denyRes.Body)
		}
		denyOut := mustDecode[DecisionOutcome](t, denyRes)
		if denyOut.Decision != approvalDenied || denyOut.TaskStatus != TaskStatusHeld || denyOut.Card.Status != CardStatusHeld || denyOut.Resumed {
			t.Fatalf("unexpected deny outcome: %+v", denyOut)
		}
		if buildCalls.Load() != 0 {
			t.Fatalf("deny must dispatch 0 builds, got %d", buildCalls.Load())
		}

		// Duplicate deny is idempotent.
		dupDeny := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/deny", DecideInboxCardIn{})
		if dupDeny.Code != http.StatusOK || !mustDecode[DecisionOutcome](t, dupDeny).Idempotent {
			t.Fatalf("duplicate deny must be idempotent 200, got %d (%s)", dupDeny.Code, dupDeny.Body)
		}

		// Approving an already-denied card is refused 409 and dispatches 0 builds.
		lateApprove := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: ScopeFactoryBuildSandbox,
		})
		if lateApprove.Code != http.StatusConflict {
			t.Fatalf("approve after deny must be 409, got %d (%s)", lateApprove.Code, lateApprove.Body)
		}

		// Continuation stays held.
		cont := mustDecode[TaskContinuationView](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox/tasks/task_deny_1", nil))
		if cont.Status != TaskStatusHeld {
			t.Fatalf("expected task continuation held, got %q", cont.Status)
		}
		home := mustDecode[HomeSummary](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/home", nil))
		if home.Counts.NeedsYou != 0 || home.Briefing.HeldTasks != 1 {
			t.Fatalf("unexpected Home counts after deny: counts=%+v briefing=%+v", home.Counts, home.Briefing)
		}
		if buildCalls.Load() != 0 {
			t.Fatalf("total builds after deny path must be 0, got %d", buildCalls.Load())
		}
	})
}

// TestInboxScopeEnforcementRejectsOutOfScopeAndProdDeploy proves wildcards,
// production deploy scopes, smuggled deploy payloads, scope mismatches on
// approve, and tampered approval payloads are all rejected fail-closed with
// zero builds dispatched.
func TestInboxScopeEnforcementRejectsOutOfScopeAndProdDeploy(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		restore := SetFactoryBuildExecutor(func(_ context.Context, _ FactoryBuildRequest) (FactoryBuildReceipt, error) {
			buildCalls.Add(1)
			return FactoryBuildReceipt{BuildJobID: "must_never_run"}, nil
		})
		t.Cleanup(restore)

		// 1. Wildcard scopes rejected 400.
		for _, badScope := range []string{"*", "factory.*", "factory.build.*"} {
			req := sandboxDecisionReq("task_bad_wildcard")
			req.Scope = badScope
			res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", req)
			if res.Code != http.StatusBadRequest {
				t.Fatalf("wildcard scope %q must be 400, got %d (%s)", badScope, res.Code, res.Body)
			}
		}

		// 2. Production deploy scopes rejected 403.
		for _, prodScope := range []string{"factory.deploy.prod", "deploy.prod", "platform.deploy.production", "factory.release.prod"} {
			req := sandboxDecisionReq("task_bad_prod")
			req.Scope = prodScope
			req.Continuation.Action = prodScope
			res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", req)
			if res.Code != http.StatusForbidden {
				t.Fatalf("prod/deploy scope %q must be 403, got %d (%s)", prodScope, res.Code, res.Body)
			}
		}

		// 3. Smuggled deploy flag or prod environment inside continuation rejected 403.
		smuggledDeploy := sandboxDecisionReq("task_smuggled_deploy")
		smuggledDeploy.Continuation.Deploy = true
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", smuggledDeploy); res.Code != http.StatusForbidden {
			t.Fatalf("smuggled deploy=true must be 403, got %d (%s)", res.Code, res.Body)
		}
		smuggledProdEnv := sandboxDecisionReq("task_smuggled_env")
		smuggledProdEnv.Continuation.Environment = "prod"
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", smuggledProdEnv); res.Code != http.StatusForbidden {
			t.Fatalf("smuggled environment=prod must be 403, got %d (%s)", res.Code, res.Body)
		}

		// 4. Attempting to approve a sandbox-build decision with an out-of-scope action (prod deploy) is rejected 403.
		decCard := mustDecode[InboxCard](t, inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_scope_guard")))
		outOfScope := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: "factory.deploy.prod",
		})
		if outOfScope.Code != http.StatusForbidden {
			t.Fatalf("approve with mismatched prod deploy scope must be 403, got %d (%s)", outOfScope.Code, outOfScope.Body)
		}
		// Decision must remain untouched (needs_you / pending).
		stillOpen := mustDecode[InboxCard](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox/"+decCard.ID, nil))
		if stillOpen.Status != CardStatusNeedsYou {
			t.Fatalf("card must remain needs_you after out-of-scope refusal, got %q", stillOpen.Status)
		}

		// 5. Wrong paramsDigest rejected 409.
		badDigest := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope:        ScopeFactoryBuildSandbox,
			ParamsDigest: "0000000000000000000000000000000000000000000000000000000000000000",
		})
		if badDigest.Code != http.StatusConflict {
			t.Fatalf("wrong paramsDigest must be 409, got %d (%s)", badDigest.Code, badDigest.Body)
		}

		if buildCalls.Load() != 0 {
			t.Fatalf("expected 0 Factory builds across all scope rejections, got %d", buildCalls.Load())
		}
	})
}

// TestInboxAuthzExpiryAndMultiOrgIsolation proves:
//   - agents, apps, API keys, non-admin members, and self-approving humans cannot approve,
//   - cross-tenant callers get 404 on another org's card,
//   - multi-org Home/Inbox reads aggregate only authorized orgs and refuse unauthorized ?org=,
//   - expired approvals answer 410 Gone and never execute builds,
//   - read acknowledgement never approves a decision card.
func TestInboxAuthzExpiryAndMultiOrgIsolation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		restore := SetFactoryBuildExecutor(func(_ context.Context, req FactoryBuildRequest) (FactoryBuildReceipt, error) {
			buildCalls.Add(1)
			return FactoryBuildReceipt{BuildJobID: "bld_authz", Status: "queued", Scope: req.Scope}, nil
		})
		t.Cleanup(restore)

		// Human admin creates a decision card directly (human-originated request).
		humanReq := sandboxDecisionReq("task_self_approve")
		humanReq.Agent = ""
		humanCard := mustDecode[InboxCard](t, inboxAdminTwo.do(t, app, http.MethodPost, "/v1/auto/inbox", humanReq))

		// Self-approval refused 403.
		if res := inboxAdminTwo.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("human self-approval must be 403, got %d (%s)", res.Code, res.Body)
		}
		// Agent trying to approve refused 403.
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("agent approving must be 403, got %d (%s)", res.Code, res.Body)
		}
		// App trying to approve refused 403.
		appCaller := inboxCaller{caller: caller{org: "acme", user: "app:acme/bot", app: true}}
		if res := appCaller.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("app approving must be 403, got %d (%s)", res.Code, res.Body)
		}
		// API key trying to approve refused 403.
		keyCaller := inboxCaller{caller: caller{org: "acme", user: "admin-bob", admin: true, key: true}}
		if res := keyCaller.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("api key approving must be 403, got %d (%s)", res.Code, res.Body)
		}
		// Ordinary non-admin org member refused 403.
		if res := inboxMember.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("non-admin member approving must be 403, got %d (%s)", res.Code, res.Body)
		}
		// Cross-tenant admin gets 404 (never leaks existence).
		if res := inboxOutsider.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant approve must be 404, got %d (%s)", res.Code, res.Body)
		}
		// Read endpoint NEVER approves a decision card.
		if res := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/read", AckInboxCardIn{}); res.Code != http.StatusConflict {
			t.Fatalf("read ack on decision card must be 409, got %d (%s)", res.Code, res.Body)
		}

		// Expiry test: force expires_at in the past and confirm 410 Gone + zero builds.
		expCard := mustDecode[InboxCard](t, inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_expired")))
		if _, err := mounted.State.store.db.ExecContext(context.Background(),
			`UPDATE automations_approvals SET expires_at=$1 WHERE org='acme' AND id=$2`,
			time.Now().Add(-time.Minute).UnixMilli(), expCard.ApprovalID,
		); err != nil {
			t.Fatalf("backdate expiry: %v", err)
		}
		if res := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+expCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusGone {
			t.Fatalf("expired decision approve must be 410, got %d (%s)", res.Code, res.Body)
		}
		if buildCalls.Load() != 0 {
			t.Fatalf("expected 0 builds after authz & expiry tests, got %d", buildCalls.Load())
		}

		// Multi-org Home summary isolation: create a card in beta and a card in globex.
		betaAgent := inboxCaller{caller: caller{org: "beta", user: "u-beta", agent: "hanzo-dev"}}
		globexAgent := inboxCaller{caller: caller{org: "globex", user: "u-globex", agent: "hanzo-dev"}}
		_ = betaAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", CreateInboxCardIn{
			Type: CardTypeTodo, Title: "Beta todo item", Agent: "hanzo-dev",
		})
		_ = globexAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", CreateInboxCardIn{
			Type: CardTypeTodo, Title: "Globex secret todo", Agent: "hanzo-dev",
		})

		multiOrgUser := inboxCaller{
			caller: caller{org: "acme", user: "admin-bob", admin: true},
			orgs:   "acme,beta",
		}
		home := mustDecode[HomeSummary](t, multiOrgUser.do(t, app, http.MethodGet, "/v1/auto/home", nil))
		for _, c := range home.Inbox {
			if c.Org == "globex" {
				t.Fatalf("multi-org Home leaked unauthorized org globex card: %+v", c)
			}
		}
		// Must include beta's todo alongside acme's cards.
		sawBeta := false
		for _, c := range home.Inbox {
			if c.Org == "beta" && c.Title == "Beta todo item" {
				sawBeta = true
			}
		}
		if !sawBeta {
			t.Fatalf("multi-org Home missing authorized beta org card: %+v", home.Inbox)
		}
		// Explicit unauthorized ?org=globex refused 403.
		if res := multiOrgUser.do(t, app, http.MethodGet, "/v1/auto/home?org=globex", nil); res.Code != http.StatusForbidden {
			t.Fatalf("unauthorized ?org=globex must be 403, got %d (%s)", res.Code, res.Body)
		}
	})
}

// TestInboxFactoryBuildFailureHonestOutcome proves a Factory build error is
// reported honestly (502, continuation status failed, failure read card in
// Inbox) rather than faking success.
func TestInboxFactoryBuildFailureHonestOutcome(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		restore := SetFactoryBuildExecutor(func(_ context.Context, _ FactoryBuildRequest) (FactoryBuildReceipt, error) {
			return FactoryBuildReceipt{}, errors.New("runner pool saturated")
		})
		t.Cleanup(restore)

		decCard := mustDecode[InboxCard](t, inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_fail_1")))
		res := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: ScopeFactoryBuildSandbox,
		})
		if res.Code != http.StatusBadGateway {
			t.Fatalf("expected 502 on Factory build failure, got %d (%s)", res.Code, res.Body)
		}
		cont := mustDecode[TaskContinuationView](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox/tasks/task_fail_1", nil))
		if cont.Status != TaskStatusFailed || cont.Error == "" {
			t.Fatalf("expected failed continuation with honest error, got %+v", cont)
		}
	})
}

// TestInboxServiceContinuationScopesApproveWithoutFactoryBuild proves that
// explicit non-Factory decision scopes (mail.send and
// markets.packet.publish_external) succeed under signed human org-admin
// approval, persist the signed approval receipt and mark the continuation
// dispatched without ever invoking FactoryBuildExecutor, replay idempotently,
// and still reject wildcards, prod-deploy scopes, and unknown scopes.
func TestInboxServiceContinuationScopesApproveWithoutFactoryBuild(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		restore := SetFactoryBuildExecutor(func(_ context.Context, _ FactoryBuildRequest) (FactoryBuildReceipt, error) {
			buildCalls.Add(1)
			return FactoryBuildReceipt{BuildJobID: "must_never_run"}, nil
		})
		t.Cleanup(restore)

		cases := []struct {
			name   string
			scope  string
			taskID string
			agent  string
			title  string
		}{
			{
				name:   "mail.send",
				scope:  ScopeMailSend,
				taskID: "task_mail_send_1",
				agent:  "mail",
				title:  "Approve outbound email send to external recipient",
			},
			{
				name:   "markets.packet.publish_external",
				scope:  ScopeMarketsPacketPublishExternal,
				taskID: "task_markets_publish_1",
				agent:  "markets",
				title:  "Approve external research packet distribution",
			},
		}

		for _, tc := range cases {
			req := CreateInboxCardIn{
				Type:              CardTypeDecision,
				Title:             tc.title,
				Summary:           "Policy-gated service action awaiting human org-admin approval.",
				Agent:             tc.agent,
				Workspace:         "default",
				TaskID:            tc.taskID,
				RecommendedAction: "Approve " + tc.scope,
				Why:               "Scoped action requires explicit signed human org-admin sign-off.",
				Scope:             tc.scope,
				Continuation: &ContinuationPayload{
					Action:      tc.scope,
					ResumeToken: "resume_" + tc.taskID,
					Metadata:    map[string]string{"ownerService": tc.agent},
				},
			}
			createRes := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", req)
			if createRes.Code != http.StatusCreated {
				t.Fatalf("%s create decision = %d (%s)", tc.name, createRes.Code, createRes.Body)
			}
			card := mustDecode[InboxCard](t, createRes)
			if card.Scope != tc.scope || card.ApprovalID == "" || card.Status != CardStatusNeedsYou {
				t.Fatalf("%s unexpected decision card: %+v", tc.name, card)
			}

			// Mismatched scope on approve is refused 403.
			if mis := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/approve", DecideInboxCardIn{
				Scope: ScopeFactoryBuildSandbox,
			}); mis.Code != http.StatusForbidden {
				t.Fatalf("%s scope mismatch approve must be 403, got %d (%s)", tc.name, mis.Code, mis.Body)
			}

			// Non-admin member cannot approve (403).
			if mem := inboxMember.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/approve", DecideInboxCardIn{
				Scope: tc.scope,
			}); mem.Code != http.StatusForbidden {
				t.Fatalf("%s non-admin approve must be 403, got %d (%s)", tc.name, mem.Code, mem.Body)
			}

			// Signed human org admin approves.
			apprRes := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/approve", DecideInboxCardIn{
				Scope:        tc.scope,
				ParamsDigest: card.ParamsDigest,
				Note:         "Reviewed and approved.",
			})
			if apprRes.Code != http.StatusOK {
				t.Fatalf("%s approve = %d (%s)", tc.name, apprRes.Code, apprRes.Body)
			}
			out := mustDecode[DecisionOutcome](t, apprRes)
			if out.Decision != approvalApproved || out.TaskStatus != TaskStatusDispatched || out.Idempotent || !out.Resumed {
				t.Fatalf("%s unexpected approve outcome: %+v", tc.name, out)
			}
			if out.BuildReceipt != nil {
				t.Fatalf("%s must not carry a Factory BuildReceipt, got %+v", tc.name, out.BuildReceipt)
			}
			if out.ReceiptCard == nil || out.ReceiptCard.Type != CardTypeRead || out.ReceiptCard.ApprovalID != card.ApprovalID || out.ReceiptCard.Scope != tc.scope {
				t.Fatalf("%s missing or mismatched approval receipt card: %+v", tc.name, out.ReceiptCard)
			}
			if out.Card.Status != CardStatusAnswered || out.Card.Resolution != approvalApproved || out.Card.ReceiptCardID != out.ReceiptCard.ID {
				t.Fatalf("%s decision card not updated with receipt: %+v", tc.name, out.Card)
			}

			// Durable continuation is marked dispatched with no Factory build receipt.
			contRes := inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox/tasks/"+tc.taskID, nil)
			if contRes.Code != http.StatusOK {
				t.Fatalf("%s get continuation = %d (%s)", tc.name, contRes.Code, contRes.Body)
			}
			cont := mustDecode[TaskContinuationView](t, contRes)
			if cont.Status != TaskStatusDispatched || cont.ResumedAt == "" || cont.BuildReceipt != nil || cont.Error != "" {
				t.Fatalf("%s unexpected continuation state: %+v", tc.name, cont)
			}

			// Duplicate approve replays idempotently without re-dispatching.
			dupRes := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/approve", DecideInboxCardIn{
				Scope: tc.scope,
			})
			if dupRes.Code != http.StatusOK {
				t.Fatalf("%s duplicate approve = %d (%s)", tc.name, dupRes.Code, dupRes.Body)
			}
			dupOut := mustDecode[DecisionOutcome](t, dupRes)
			if !dupOut.Idempotent || dupOut.TaskStatus != TaskStatusDispatched || dupOut.BuildReceipt != nil || dupOut.ReceiptCard == nil || dupOut.ReceiptCard.ID != out.ReceiptCard.ID {
				t.Fatalf("%s duplicate approve did not replay cleanly: %+v", tc.name, dupOut)
			}
		}

		// Unknown and prod-deploy/publish scopes remain rejected 403; wildcards remain rejected 400.
		for _, rejected403 := range []string{
			"mail.delete",
			"markets.trade.execute",
			"markets.packet.publish_prod",
			"mail.deploy.prod",
			"factory.publish",
		} {
			req := CreateInboxCardIn{
				Type:   CardTypeDecision,
				Title:  "Rejected scope " + rejected403,
				TaskID: "task_reject_" + rejected403,
				Scope:  rejected403,
				Continuation: &ContinuationPayload{
					Action: rejected403,
				},
			}
			if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", req); res.Code != http.StatusForbidden {
				t.Fatalf("scope %q must be rejected 403, got %d (%s)", rejected403, res.Code, res.Body)
			}
		}
		for _, wildcard := range []string{"mail.*", "markets.*", "*"} {
			req := CreateInboxCardIn{
				Type:   CardTypeDecision,
				Title:  "Wildcard scope " + wildcard,
				TaskID: "task_wild",
				Scope:  wildcard,
				Continuation: &ContinuationPayload{
					Action: wildcard,
				},
			}
			if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", req); res.Code != http.StatusBadRequest {
				t.Fatalf("wildcard scope %q must be rejected 400, got %d (%s)", wildcard, res.Code, res.Body)
			}
		}

		if buildCalls.Load() != 0 {
			t.Fatalf("FactoryBuildExecutor must NEVER be invoked for non-Factory scopes, got %d calls", buildCalls.Load())
		}
	})
}

// TestInboxProviderCredentialTodoDedupeAndAutoResolve proves that missing
// provider integration credentials emit a single deduplicated, org- and
// scope-bound Inbox to-do card (action: "hanzo provider connect cloudflare")
// over the internal peer plane, isolate strictly by org, and auto-resolve once
// configured.
func TestInboxProviderCredentialTodoDedupeAndAutoResolve(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		cloud.ResetPlane()
		t.Cleanup(cloud.ResetPlane)

		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		callSync := func(ctx context.Context, in client.InboxTodoSyncIn) (*client.InboxTodoSyncOut, error) {
			return zip.Here[client.InboxTodoSyncIn, client.InboxTodoSyncOut](ctx, cloud.Plane(), client.AutoInboxTodoSync, &in)
		}

		hanzoAdmin := inboxCaller{caller: caller{org: "hanzo", user: "admin-hanzo", admin: true}}
		globexAdmin := inboxCaller{caller: caller{org: "globex", user: "admin-globex", admin: true}}

		// Reject unauthenticated plane call (missing org).
		todoIn := ProviderCredentialTodo(
			"cloudflare",
			"edge",
			"Cloudflare edge token missing; publishes wait for edge TTL.",
			"Connect Cloudflare to restore instant cache invalidation.",
			false,
		)
		if todoIn.Action != "hanzo provider connect cloudflare" {
			t.Fatalf("Action = %q, want %q", todoIn.Action, "hanzo provider connect cloudflare")
		}
		if _, err := callSync(context.Background(), todoIn); err == nil {
			t.Fatal("expected plane call without org to fail")
		}

		// Reject wildcard scope.
		badScope := todoIn
		badScope.Scope = "provider.*"
		if _, err := callSync(cloud.For(context.Background(), "hanzo"), badScope); err == nil {
			t.Fatal("expected wildcard scope to be refused")
		}

		// First report creates one open todo card for org hanzo.
		hanzoCtx := cloud.For(context.Background(), "hanzo")
		first, err := callSync(hanzoCtx, todoIn)
		if err != nil {
			t.Fatalf("first AutoInboxTodoSync: %v", err)
		}
		if !first.Created || first.CardID == "" || first.Status != CardStatusNeedsYou {
			t.Fatalf("first sync = %+v, want created=true status=needs_you non-empty cardId", first)
		}

		// Repeated missing-credential reports deduplicate to the exact same open card.
		for i := 0; i < 4; i++ {
			dup, err := callSync(hanzoCtx, todoIn)
			if err != nil {
				t.Fatalf("dup %d AutoInboxTodoSync: %v", i, err)
			}
			if dup.Created || dup.CardID != first.CardID || dup.Status != CardStatusNeedsYou {
				t.Fatalf("dup %d sync = %+v, want created=false cardId=%q", i, dup, first.CardID)
			}
		}

		// Verify hanzo admin sees exactly 1 open todo with the exact connect action;
		// another org (globex) sees 0.
		hanzoList := mustDecode[InboxList](t, hanzoAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox?type=todo&status=needs_you", nil))
		if len(hanzoList.Data) != 1 {
			t.Fatalf("hanzo open todo count = %d, want 1 (%+v)", len(hanzoList.Data), hanzoList.Data)
		}
		got := hanzoList.Data[0]
		if got.ID != first.CardID || got.Org != "hanzo" || got.Scope != "provider.connect.cloudflare" || got.RecommendedAction != "hanzo provider connect cloudflare" {
			t.Fatalf("unexpected todo card: %+v", got)
		}
		hanzoHome := mustDecode[HomeSummary](t, hanzoAdmin.do(t, app, http.MethodGet, "/v1/auto/home", nil))
		if hanzoHome.Counts.NeedsYou != 1 {
			t.Fatalf("hanzo Home NeedsYou = %d, want 1", hanzoHome.Counts.NeedsYou)
		}
		globexList := mustDecode[InboxList](t, globexAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox?type=todo", nil))
		if len(globexList.Data) != 0 {
			t.Fatalf("globex must not see hanzo todo card, got %+v", globexList.Data)
		}

		// Auto-resolve once the credential is configured.
		resolveIn := ProviderCredentialTodo("cloudflare", "edge", "", "", true)
		resolved, err := callSync(hanzoCtx, resolveIn)
		if err != nil {
			t.Fatalf("resolve AutoInboxTodoSync: %v", err)
		}
		if resolved.ResolvedCount != 1 || resolved.CardID != first.CardID || resolved.Status != CardStatusAnswered {
			t.Fatalf("resolved = %+v, want resolvedCount=1 cardId=%q status=answered", resolved, first.CardID)
		}

		// Home NeedsYou drops back to 0 and card is answered/completed.
		hanzoHomeAfter := mustDecode[HomeSummary](t, hanzoAdmin.do(t, app, http.MethodGet, "/v1/auto/home", nil))
		if hanzoHomeAfter.Counts.NeedsYou != 0 {
			t.Fatalf("hanzo Home NeedsYou after resolve = %d, want 0", hanzoHomeAfter.Counts.NeedsYou)
		}
		allCards := mustDecode[InboxList](t, hanzoAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox?type=todo", nil))
		if len(allCards.Data) != 1 || allCards.Data[0].Status != CardStatusAnswered || allCards.Data[0].Resolution != "completed" {
			t.Fatalf("card after resolve = %+v, want 1 answered/completed card", allCards.Data)
		}

		// Re-resolving when already resolved is an idempotent no-op.
		noop, err := callSync(hanzoCtx, resolveIn)
		if err != nil {
			t.Fatalf("noop resolve: %v", err)
		}
		if noop.ResolvedCount != 0 {
			t.Fatalf("noop resolve count = %d, want 0", noop.ResolvedCount)
		}
	})
}

// TestInboxApprovalConsumeAtomicSingleUseAndSecurity proves that
// POST /v1/auto/inbox/:id/consume atomically transitions ONE row in
// automations_approvals from approved -> consumed with zero parallel tables,
// enforces cross-org 403, scope mismatch 403, forged digest 409, self-approval
// 409, replay 409, expired 410, and allows exact 1 winner under a 10-goroutine
// concurrent race.
func TestInboxApprovalConsumeAtomicSingleUseAndSecurity(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()
		mounted.State.receiptKey = []byte("test-signing-key-32-bytes-012345")

		createAndApprove := func(taskID string, requester inboxCaller) InboxCard {
			t.Helper()
			res := requester.do(t, app, http.MethodPost, "/v1/auto/inbox", CreateInboxCardIn{
				Type:   CardTypeDecision,
				Title:  "Approve outbound email " + taskID,
				TaskID: taskID,
				Scope:  ScopeMailSend,
				Continuation: &ContinuationPayload{
					Action:      ScopeMailSend,
					ResumeToken: "tok_" + taskID,
				},
			})
			if res.Code != http.StatusCreated {
				t.Fatalf("create decision %s = %d (%s)", taskID, res.Code, res.Body)
			}
			card := mustDecode[InboxCard](t, res)
			apprRes := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/approve", DecideInboxCardIn{
				Scope:        ScopeMailSend,
				ParamsDigest: card.ParamsDigest,
			})
			if apprRes.Code != http.StatusOK {
				t.Fatalf("approve %s = %d (%s)", taskID, apprRes.Code, apprRes.Body)
			}
			return card
		}

		// 1. Pending approval cannot be consumed (409).
		pendingRes := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", CreateInboxCardIn{
			Type:   CardTypeDecision,
			Title:  "Pending only",
			TaskID: "task_consume_pending",
			Scope:  ScopeMailSend,
			Continuation: &ContinuationPayload{
				Action: ScopeMailSend,
			},
		})
		if pendingRes.Code != http.StatusCreated {
			t.Fatalf("create pending = %d (%s)", pendingRes.Code, pendingRes.Body)
		}
		pendingCard := mustDecode[InboxCard](t, pendingRes)
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+pendingCard.ID+"/consume", ConsumeInboxApprovalIn{
			Scope:        ScopeMailSend,
			ParamsDigest: pendingCard.ParamsDigest,
		}); res.Code != http.StatusConflict {
			t.Fatalf("consume pending want 409, got %d (%s)", res.Code, res.Body)
		}

		// 2. Approved card: negative security checks BEFORE consumption.
		card := createAndApprove("task_consume_sec", inboxAgent)

		// Cross-org caller (globex) attempting to consume acme's approval -> 403.
		if res := inboxOutsider.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/consume", ConsumeInboxApprovalIn{
			Scope:        ScopeMailSend,
			ParamsDigest: card.ParamsDigest,
		}); res.Code != http.StatusForbidden {
			t.Fatalf("cross-org consume want 403, got %d (%s)", res.Code, res.Body)
		}

		// Explicit mismatched orgId -> 403.
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/consume", ConsumeInboxApprovalIn{
			OrgID:        "globex",
			Scope:        ScopeMailSend,
			ParamsDigest: card.ParamsDigest,
		}); res.Code != http.StatusForbidden {
			t.Fatalf("mismatched orgId consume want 403, got %d (%s)", res.Code, res.Body)
		}

		// Mismatched scope -> 403.
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/consume", ConsumeInboxApprovalIn{
			Scope:        ScopeMarketsPacketPublishExternal,
			ParamsDigest: card.ParamsDigest,
		}); res.Code != http.StatusForbidden {
			t.Fatalf("scope mismatch consume want 403, got %d (%s)", res.Code, res.Body)
		}

		// Forged digest -> 409.
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/consume", ConsumeInboxApprovalIn{
			Scope:        ScopeMailSend,
			ParamsDigest: "0000000000000000000000000000000000000000000000000000000000000000",
		}); res.Code != http.StatusConflict {
			t.Fatalf("forged digest consume want 409, got %d (%s)", res.Code, res.Body)
		}

		// Policy version mismatch -> 409.
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/consume", ConsumeInboxApprovalIn{
			Scope:         ScopeMailSend,
			ParamsDigest:  card.ParamsDigest,
			PolicyVersion: card.PolicyVersion + 99,
		}); res.Code != http.StatusConflict {
			t.Fatalf("wrong policyVersion consume want 409, got %d (%s)", res.Code, res.Body)
		}

		// Nonexistent ID -> 404.
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/card_does_not_exist/consume", ConsumeInboxApprovalIn{
			Scope:        ScopeMailSend,
			ParamsDigest: card.ParamsDigest,
		}); res.Code != http.StatusNotFound {
			t.Fatalf("unknown id consume want 404, got %d (%s)", res.Code, res.Body)
		}

		// Valid consume succeeds 200 with authoritative receipt and flips automations_approvals -> consumed.
		okRes := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/consume", ConsumeInboxApprovalIn{
			OrgID:         "acme",
			Scope:         ScopeMailSend,
			ParamsDigest:  card.ParamsDigest,
			PolicyVersion: card.PolicyVersion,
		})
		if okRes.Code != http.StatusOK {
			t.Fatalf("valid consume want 200, got %d (%s)", okRes.Code, okRes.Body)
		}
		receipt := mustDecode[InboxApprovalConsumeReceipt](t, okRes)
		if receipt.ApprovalID != card.ApprovalID || receipt.CardID != card.ID || receipt.Org != "acme" ||
			receipt.Scope != ScopeMailSend || receipt.Status != approvalConsumed || receipt.DecidedBy != "admin-bob" ||
			len(receipt.ReceiptHash) != 64 || len(receipt.ReceiptSignature) != 64 {
			t.Fatalf("unexpected consume receipt: %+v", receipt)
		}

		// Verify authoritative automations_approvals row is now consumed.
		row, err := mounted.State.store.Approval(context.Background(), "acme", card.ApprovalID)
		if err != nil || row.Status != approvalConsumed {
			t.Fatalf("automations_approvals row = (%+v, %v), want status=consumed", row, err)
		}

		// Replay by card ID AND by approval ID both return 409 Conflict.
		if replay := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ID+"/consume", ConsumeInboxApprovalIn{
			Scope:        ScopeMailSend,
			ParamsDigest: card.ParamsDigest,
		}); replay.Code != http.StatusConflict {
			t.Fatalf("replay consume by card ID want 409, got %d (%s)", replay.Code, replay.Body)
		}
		if replay := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+card.ApprovalID+"/consume", ConsumeInboxApprovalIn{
			Scope:        ScopeMailSend,
			ParamsDigest: card.ParamsDigest,
		}); replay.Code != http.StatusConflict {
			t.Fatalf("replay consume by approval ID want 409, got %d (%s)", replay.Code, replay.Body)
		}

		// 3. Self-approval integrity guard: if a row somehow has decided_by == actor -> 409.
		selfCard := createAndApprove("task_consume_self", inboxAdminTwo)
		if _, err := mounted.State.store.db.ExecContext(context.Background(),
			`UPDATE automations_approvals SET decided_by=actor WHERE org=$1 AND id=$2`, "acme", selfCard.ApprovalID); err != nil {
			t.Fatalf("simulate self-approval row: %v", err)
		}
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+selfCard.ID+"/consume", ConsumeInboxApprovalIn{
			Scope:        ScopeMailSend,
			ParamsDigest: selfCard.ParamsDigest,
		}); res.Code != http.StatusConflict {
			t.Fatalf("self-approved row consume want 409, got %d (%s)", res.Code, res.Body)
		}

		// 4. Expired approval returns 410 Gone.
		expCard := createAndApprove("task_consume_expired", inboxAgent)
		if _, err := mounted.State.store.db.ExecContext(context.Background(),
			`UPDATE automations_approvals SET expires_at=$1 WHERE org=$2 AND id=$3`,
			time.Now().Add(-time.Minute).UnixMilli(), "acme", expCard.ApprovalID); err != nil {
			t.Fatalf("backdate expires_at: %v", err)
		}
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+expCard.ID+"/consume", ConsumeInboxApprovalIn{
			Scope:        ScopeMailSend,
			ParamsDigest: expCard.ParamsDigest,
		}); res.Code != http.StatusGone {
			t.Fatalf("expired approval consume want 410, got %d (%s)", res.Code, res.Body)
		}

		// 5. Concurrent 10-goroutine race -> EXACTLY 1 winner (200) and 9 losers (409).
		raceCard := createAndApprove("task_consume_race", inboxAgent)
		const workers = 10
		var wg sync.WaitGroup
		var winners, conflicts, other atomic.Int32
		start := make(chan struct{})
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				<-start
				res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+raceCard.ApprovalID+"/consume", ConsumeInboxApprovalIn{
					Scope:        ScopeMailSend,
					ParamsDigest: raceCard.ParamsDigest,
				})
				switch res.Code {
				case http.StatusOK:
					winners.Add(1)
				case http.StatusConflict:
					conflicts.Add(1)
				default:
					other.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if winners.Load() != 1 || conflicts.Load() != workers-1 || other.Load() != 0 {
			t.Fatalf("10-goroutine race = (%d winners, %d conflicts, %d other), want (1, %d, 0)",
				winners.Load(), conflicts.Load(), other.Load(), workers-1)
		}
	})
}
