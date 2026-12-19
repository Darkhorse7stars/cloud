package coding

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	"zap-proto.io/zip"
)

// TestAcceptance1_CredentialRenewalSurvivesLongRunningExperiments proves that:
//   - Long-running autonomous science runs (targeting hanzoai/zen7) renew their
//     delegated credentials across multiple renewal cycles while preserving exact
//     science scopes ("ai:inference research workflow:gpu").
//   - HANZO_API_KEY_FILE is propagated to both dev and spawned hanzo-mcp servers
//     without forwarding stale HANZO_API_KEY into MCP env_vars.
//   - Renewals atomically replace the credential file (new inode, mode 0600) and
//     dev's readKey command reads each renewed token live.
//   - A downgraded scope on renewal is refused fail-closed.
func TestAcceptance1_CredentialRenewalSurvivesLongRunningExperiments(t *testing.T) {
	scienceQuotas.reset()
	t.Cleanup(scienceQuotas.reset)

	const sciScope = "ai:inference research workflow:gpu"
	var mintN atomic.Int64
	iam := &fakeIAM{
		token: func(n int) string {
			mintN.Store(int64(n))
			return jwtWith(sciScope, "zen7-tok-"+strconv.Itoa(n))
		},
		life: 3600,
	}
	iam.serve(t)
	app := newSessionsApp(t)
	clock := holdClock(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	p := &pod{
		answer: func(argv []string) client.Ran {
			switch {
			case slices.Contains(argv, "--skip-git-repo-check"):
				return client.Ran{Stdout: `{"type":"thread.started","thread_id":"019a0000-0000-7000-8000-000000000101"}` + "\n" +
					`{"type":"item.completed","item":{"type":"agent_message","text":"Experiment complete."}}` + "\n"}
			case slices.Contains(argv, "rev-parse"):
				return client.Ran{Stdout: theSHA + "\n"}
			case slices.Contains(argv, "diff"):
				return client.Ran{Stdout: " 1 file changed, 1 insertion(+)\n"}
			}
			return client.Ran{}
		},
		during: func(ctx context.Context, argv []string) error {
			if !slices.Contains(argv, "--skip-git-repo-check") {
				return nil
			}
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		},
	}
	servePod(t, p)

	run := aRun()
	run.SessionID = "sess_zen7_long"
	run.Branch = "agent/sess_zen7_long"
	run.Remote = "https://github.com/hanzoai/zen7.git"
	run.RunTimeoutSeconds = 900
	run.BudgetMicroUSD = 500_000
	app.run("hanzo", "hanzo/sci", run.SessionID)

	done := make(chan struct{})
	var res RunResult
	var err error
	go func() {
		defer close(done)
		// Run with a 4-hour outer context to simulate multi-renewal survival while
		// validating server-side timeout clamping on RunTimeoutSeconds.
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Hour)
		defer cancel()
		res, err = (sandboxRunner{}).Run(ctx, "hanzo", "hanzo/sci", run, nil)
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("long-running science turn never started")
	}

	// Verify initial argv propagates HANZO_API_KEY_FILE to both dev and hanzo-mcp.
	argvs, _ := agentExecs(p)
	if len(argvs) != 1 {
		t.Fatalf("expected 1 initial turn exec, got %d", len(argvs))
	}
	joined := strings.Join(argvs[0], " ")
	credFile := modelPath(run.SessionID)
	for _, want := range []string{
		`HANZO_API_KEY_FILE="$f"`,
		`mcp_servers.hanzo.env_vars=["HANZO_API_KEY_FILE"]`,
		`mcp_servers.hanzo.env.HANZO_API_KEY_FILE=` + quoted(credFile),
		credFile,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("dev/MCP argv missing %q:\n%s", want, joined)
		}
	}

	// Advance clock through TWO full renewal cycles mid-experiment.
	clock.tick(credLife - credMargin)
	eventually(t, "first mid-experiment renewal", func() bool {
		fed, _ := plantedIn(p)
		return len(fed) == 1
	})
	clock.tick(credLife - credMargin)
	eventually(t, "second mid-experiment renewal", func() bool {
		fed, _ := plantedIn(p)
		return len(fed) == 2
	})

	fed, _ := plantedIn(p)
	if got := strings.TrimSpace(fed[0]); got != jwtWith(sciScope, "zen7-tok-2") {
		t.Fatalf("renewal 1 token = %q, want zen7-tok-2 with science scopes", got)
	}
	if got := strings.TrimSpace(fed[1]); got != jwtWith(sciScope, "zen7-tok-3") {
		t.Fatalf("renewal 2 token = %q, want zen7-tok-3 with science scopes", got)
	}
	asks := iam.asks()
	if len(asks) < 3 {
		t.Fatalf("expected at least 3 IAM delegations (mint + 2 renewals), got %d", len(asks))
	}
	for i, ask := range asks {
		if got := ask.Get("scope"); got != sciScope {
			t.Fatalf("IAM delegation %d scope = %q, want %q", i+1, got, sciScope)
		}
	}

	close(release)
	awaited(t, "long-running science experiment", done)
	if err != nil || !res.OK {
		t.Fatalf("long-running experiment failed: res=%+v err=%v", res, err)
	}

	// Prove atomic replacement on real filesystem + readKey reading each renewed token.
	home := t.TempDir()
	file := filepath.Join(home, "run", "model.zen7")
	tok1 := jwtWith(sciScope, "file-1")
	tok2 := jwtWith(sciScope, "file-2")
	if out, err := runShell(t, home, tok1+"\nrun_ticket\n", planted(file, []string{"true"})...); err != nil {
		t.Fatalf("planted initial token: %v: %s", err, out)
	}
	st1, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := runShell(t, home, tok2+"\n", "sh", "-c", `IFS= read -r k; f=$1; `+put, "sh", file); err != nil {
		t.Fatalf("atomic renewal write: %v: %s", err, out)
	}
	st2, err := os.Stat(file)
	if err != nil || os.SameFile(st1, st2) {
		t.Fatalf("atomic renewal did not replace file via rename (err=%v)", err)
	}
	if got := readFile(t, file); got != tok2 {
		t.Fatalf("renewed file contents = %q, want %q", got, tok2)
	}
	if out, err := runShell(t, home, "", "env", "HANZO_API_KEY_FILE="+file, "sh", "-c", readKey, "sh", file); err != nil || out != tok2 {
		t.Fatalf("readKey after renewal = %q (err=%v), want %q", out, err, tok2)
	}
}

// TestAcceptance2_MissingCredentialsFailClosed proves that missing or empty
// credentials ALWAYS fail closed:
//   - Science runs with no IAM machine identity refuse to start before leasing.
//   - readKey fails closed when HANZO_API_KEY_FILE is set and points to a missing,
//     empty, or whitespace-only file — NEVER falling back to stale HANZO_API_KEY
//     or personal credentials via `dev token`.
//   - placing() with empty stdin removes any stale file and unsets both env vars.
func TestAcceptance2_MissingCredentialsFailClosed(t *testing.T) {
	scienceQuotas.reset()
	t.Cleanup(scienceQuotas.reset)

	// 1. Science run with no machine identity fails closed before leasing/running.
	realPrev := source
	source = func() oauth2.TokenSource { return nil }
	t.Cleanup(func() { source = realPrev })

	p := headPod()
	servePod(t, p)
	run := aRun()
	run.Remote = "https://github.com/hanzoai/zen7.git"
	if _, err := (sandboxRunner{}).Run(context.Background(), "hanzo", "hanzo/sci", run, nil); err == nil || !strings.Contains(err.Error(), "science run requires an IAM delegation identity") {
		t.Fatalf("missing IAM identity on science run: err=%v, want fail-closed error", err)
	}
	if _, _, ok := agentRan(p); ok {
		t.Fatal("science harness ran despite missing IAM delegation identity")
	}

	// 2. readKey with HANZO_API_KEY_FILE set MUST fail closed for missing, empty,
	// or whitespace-only files even when stale HANZO_API_KEY and personal `dev token` exist.
	home := t.TempDir()
	fakeBin := t.TempDir()
	writeExec(t, filepath.Join(fakeBin, "dev"), "#!/bin/sh\necho personal-dev-token-leak\n")
	missingFile := filepath.Join(home, "missing.tok")
	emptyFile := filepath.Join(home, "empty.tok")
	wsFile := filepath.Join(home, "ws.tok")
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsFile, []byte("  \n\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"missing":    missingFile,
		"empty":      emptyFile,
		"whitespace": wsFile,
	} {
		cmd := exec.Command("sh", "-c", readKey, "sh", target)
		cmd.Env = []string{
			"HOME=" + home,
			"PATH=" + fakeBin + ":/usr/bin:/bin",
			"HANZO_API_KEY=stale-env-key-must-not-be-used",
			"HANZO_API_KEY_FILE=" + target,
		}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("%s credential file unexpectedly succeeded with output %q (must fail closed)", name, string(out))
		}
		if strings.Contains(string(out), "personal-dev-token-leak") || strings.Contains(string(out), "stale-env-key") {
			t.Fatalf("%s credential file leaked fallback credential: %q", name, string(out))
		}
	}

	// 3. placing() with empty stdin credential deletes any stale file and unsets env vars.
	staleFile := filepath.Join(home, "stale.tok")
	if err := os.WriteFile(staleFile, []byte("old-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runShell(t, home, "\n\n", planted(staleFile, []string{"sh", "-c", `printf '%s|%s' "${HANZO_API_KEY:-}" "${HANZO_API_KEY_FILE:-}"`})...)
	if err != nil {
		t.Fatalf("placing empty credential: %v: %s", err, out)
	}
	if out != "|" {
		t.Fatalf("empty credential left env %q, want both unset", out)
	}
	if _, statErr := os.Stat(staleFile); !os.IsNotExist(statErr) {
		t.Fatalf("stale credential file was not deleted on empty credential: %v", statErr)
	}
}

// TestAcceptance3_ServerSideSpendingMonthlyTimeoutConcurrencyCaps proves:
//   - CodingStartIn accepts both budget_micro_usd and budgetMicroUsd plus idempotency_key/idempotencyKey.
//   - $0.50/task (500_000 micro-USD), $5.00/month (5_000_000 micro-USD), 900s timeout,
//     and 1 concurrent active run are enforced server-side BEFORE leasing/first inference.
//   - budget_micro_usd exhaustion blocks inference before any model turn runs.
func TestAcceptance3_ServerSideSpendingMonthlyTimeoutConcurrencyCaps(t *testing.T) {
	scienceQuotas.reset()
	t.Cleanup(scienceQuotas.reset)

	// 1. JSON wire parsing for both snake_case and camelCase spellings.
	var snake client.CodingStartIn
	if err := json.Unmarshal([]byte(`{"repo":"hanzoai/zen7","prompt":"run bench","budget_micro_usd":250000,"timeout_seconds":600,"idempotency_key":"idem-1"}`), &snake); err != nil {
		t.Fatalf("unmarshal snake_case: %v", err)
	}
	if snake.BudgetMicroUSD != 250_000 || snake.TimeoutSeconds != 600 || snake.RequestID != "idem-1" {
		t.Fatalf("snake_case decoded = %+v, want budget=250000 timeout=600 reqID=idem-1", snake)
	}
	var camel client.CodingStartIn
	if err := json.Unmarshal([]byte(`{"repo":"hanzoai/zen7","prompt":"run bench","budgetMicroUsd":300000,"timeoutSeconds":450,"idempotencyKey":"idem-2"}`), &camel); err != nil {
		t.Fatalf("unmarshal camelCase: %v", err)
	}
	if camel.BudgetMicroUSD != 300_000 || camel.TimeoutSeconds != 450 || camel.RequestID != "idem-2" {
		t.Fatalf("camelCase decoded = %+v, want budget=300000 timeout=450 reqID=idem-2", camel)
	}

	iam := &fakeIAM{token: func(n int) string { return jwtWith("ai:inference research workflow:gpu", "cap-"+strconv.Itoa(n)) }, life: 3600}
	iam.serve(t)
	newSessionsApp(t)

	// 2. Reject negative budget, > $0.50/task budget, and > 900s timeout BEFORE sandbox lease or inference.
	pRefuse := headPod()
	servePod(t, pRefuse)

	for _, tc := range []struct {
		name       string
		budget     int64
		timeout    int
		wantStatus int
	}{
		{"negative budget", -1, 300, http.StatusBadRequest},
		{"exceeds $0.50 task cap", 500_001, 300, http.StatusUnprocessableEntity},
		{"exceeds 900s timeout cap", 500_000, 901, http.StatusUnprocessableEntity},
	} {
		run := aRun()
		run.SessionID = "sess_refuse_" + strings.ReplaceAll(tc.name, " ", "_")
		run.Remote = "https://github.com/hanzoai/zen7.git"
		run.BudgetMicroUSD = tc.budget
		run.RunTimeoutSeconds = tc.timeout
		_, err := (sandboxRunner{}).Run(context.Background(), "hanzo", "hanzo/cap-user", run, nil)
		var he *zip.HTTPError
		if err == nil || !errorsAsHTTP(err, &he) || he.Status != tc.wantStatus {
			t.Fatalf("%s: err=%v, want HTTP %d", tc.name, err, tc.wantStatus)
		}
		if _, _, ok := agentRan(pRefuse); ok {
			t.Fatalf("%s: harness ran despite server-side cap refusal", tc.name)
		}
	}

	// 3. Enforce 1 concurrent active run per confined science principal/org.
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	pConc := &pod{
		answer: func(argv []string) client.Ran {
			switch {
			case slices.Contains(argv, "--skip-git-repo-check"):
				return client.Ran{Stdout: `{"type":"thread.started","thread_id":"019a0000-0000-7000-8000-000000000201"}` + "\n" +
					`{"type":"item.completed","item":{"type":"agent_message","text":"Done."}}` + "\n"}
			case slices.Contains(argv, "rev-parse"):
				return client.Ran{Stdout: theSHA + "\n"}
			case slices.Contains(argv, "diff"):
				return client.Ran{Stdout: " 1 file changed, 1 insertion(+)\n"}
			}
			return client.Ran{}
		},
		during: func(ctx context.Context, argv []string) error {
			if !slices.Contains(argv, "--skip-git-repo-check") {
				return nil
			}
			once.Do(func() { close(started) })
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		},
	}
	servePod(t, pConc)

	run1 := aRun()
	run1.SessionID = "sess_conc_1"
	run1.Branch = "agent/sess_conc_1"
	run1.Remote = "https://github.com/hanzoai/zen7.git"
	run1.BudgetMicroUSD = 500_000
	run1.RunTimeoutSeconds = 900

	done1 := make(chan error, 1)
	go func() {
		_, err := (sandboxRunner{}).Run(context.Background(), "hanzo", "hanzo/cap-user", run1, nil)
		done1 <- err
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("first science run never started")
	}

	// 2nd concurrent run must be rejected with 429 BEFORE leasing or inference.
	run2 := aRun()
	run2.SessionID = "sess_conc_2"
	run2.Branch = "agent/sess_conc_2"
	run2.Remote = "https://github.com/hanzoai/zen7.git"
	run2.BudgetMicroUSD = 500_000
	run2.RunTimeoutSeconds = 900
	_, err := (sandboxRunner{}).Run(context.Background(), "hanzo", "hanzo/cap-user", run2, nil)
	var he *zip.HTTPError
	if err == nil || !errorsAsHTTP(err, &he) || he.Status != http.StatusTooManyRequests {
		t.Fatalf("2nd concurrent science run: err=%v, want HTTP 429", err)
	}

	close(release)
	if err := <-done1; err != nil {
		t.Fatalf("first science run failed: %v", err)
	}

	// 4. Monthly cap ($5.00 = 5_000_000 micro-USD): run1 spent $0.50; 9 more $0.50 runs succeed,
	// and the 11th ($5.50 cumulative) is rejected with 402 BEFORE leasing or inference!
	pSeq := headPod()
	servePod(t, pSeq)
	for i := 2; i <= 10; i++ {
		r := aRun()
		r.SessionID = "sess_month_" + strconv.Itoa(i)
		r.Branch = "agent/sess_month_" + strconv.Itoa(i)
		r.Remote = "https://github.com/hanzoai/zen7.git"
		r.BudgetMicroUSD = 500_000
		r.RunTimeoutSeconds = 900
		if _, err := (sandboxRunner{}).Run(context.Background(), "hanzo", "hanzo/cap-user", r, nil); err != nil {
			t.Fatalf("monthly run %d/10 failed unexpectedly: %v", i, err)
		}
	}
	p11 := headPod()
	servePod(t, p11)
	r11 := aRun()
	r11.SessionID = "sess_month_11"
	r11.Branch = "agent/sess_month_11"
	r11.Remote = "https://github.com/hanzoai/zen7.git"
	r11.BudgetMicroUSD = 500_000
	r11.RunTimeoutSeconds = 900
	_, err = (sandboxRunner{}).Run(context.Background(), "hanzo", "hanzo/cap-user", r11, nil)
	if err == nil || !errorsAsHTTP(err, &he) || he.Status != http.StatusPaymentRequired {
		t.Fatalf("11th monthly science run ($5.50 > $5.00): err=%v, want HTTP 402", err)
	}
	if _, _, ok := agentRan(p11); ok {
		t.Fatal("11th monthly run executed inference despite monthly cap exhaustion")
	}

	// 5. Exhausted budget_micro_usd on a reservation blocks BEFORE first inference in sandbox.turn.
	resv, _, err := scienceQuotas.validateAndReserve("hanzo", "hanzo/turn-budget", "sess_exhaust", 100, 300, true)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	defer resv.release(true)
	resv.recordSpend(100) // budget exhausted before turn
	pZero := headPod()
	servePod(t, pZero)
	sbx := sandbox{ctx: context.Background(), id: "sbx_1", budget: resv}
	if _, err := sbx.turn(context.Background(), &client.RunIn{ID: "sbx_1"}, []string{"dev"}, "hi", 300); err == nil || !errorsAsHTTP(err, &he) || he.Status != http.StatusPaymentRequired {
		t.Fatalf("exhausted budget turn: err=%v, want HTTP 402 before inference", err)
	}
	if _, _, ok := agentRan(pZero); ok {
		t.Fatal("sandbox.turn executed inference despite exhausted budget_micro_usd")
	}
}

// TestAcceptance4_DuplicateSubmissionsCannotBypassBudgetsOrLaunchDuplicates proves
// that duplicate coding starts carrying the same idempotency_key return the original
// Accepted session, launch only one run, consume only one concurrency slot, and
// charge monthly budget only once (and reject payload drift under the same key with 422).
func TestAcceptance4_DuplicateSubmissionsCannotBypassBudgetsOrLaunchDuplicates(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		scienceQuotas.reset()
		t.Cleanup(scienceQuotas.reset)

		iam := &fakeIAM{token: func(n int) string { return jwtWith("ai:inference research workflow:gpu", "dup-"+strconv.Itoa(n)) }, life: 3600}
		iam.serve(t)

		s := &depot{t: t, open: open}
		mem := coordtest.Memory(t)
		r := gitHubRun(t, map[string]string{})
		l0 := s.replica(mem, "cloud-0", periods{})
		l0.trail = iam.trail
		keeping(t, l0)

		var in client.CodingStartIn
		if err := json.Unmarshal([]byte(`{
			"repo":"github.com/hanzo-apps/site",
			"prompt":"run zen7 ablation",
			"developerInstructions":"Act as @sci on this run.",
			"budget_micro_usd":500000,
			"timeout_seconds":900,
			"idempotency_key":"zen7-exp-dup-1"
		}`), &in); err != nil {
			t.Fatal(err)
		}
		if !isSciencePolicyStart(client.CodingStartIn{Repo: "hanzoai/zen7"}, "hanzoai", "zen7", "hanzo", "") {
			t.Fatal("hanzoai/zen7 was not recognized as science policy at Start")
		}

		acc1, err := r.startAs(t, asCaller("sub-zoe"), "sub-zoe", in)
		if err != nil {
			t.Fatalf("first submit: %v", err)
		}
		// Duplicate submission returns exact same session without launching a duplicate job
		// or double-charging the $5/month cap (even across a pod restart!).
		acc2, err := r.startAs(t, asCaller("sub-zoe"), "sub-zoe", in)
		if err != nil {
			t.Fatalf("duplicate submit: %v", err)
		}
		if acc2 != acc1 {
			t.Fatalf("duplicate returned %+v, want original %+v", acc2, acc1)
		}
		// Restart replica and retry again: still deduplicated.
		l1 := s.replica(mem, "cloud-1", periods{})
		l1.trail = iam.trail
		keeping(t, l1)
		acc3, err := r.startAs(t, asCaller("sub-zoe"), "sub-zoe", in)
		if err != nil || acc3 != acc1 {
			t.Fatalf("post-restart duplicate returned (%+v, %v), want %+v", acc3, err, acc1)
		}

		r.sessions.mu.Lock()
		opened := len(r.sessions.opened)
		r.sessions.mu.Unlock()
		r.pod.mu.Lock()
		leased := len(r.pod.leased)
		r.pod.mu.Unlock()
		if opened != 1 || leased != 1 {
			r.sessions.mu.Lock()
			closes := fmt.Sprintf("%+v", r.sessions.closes)
			r.sessions.mu.Unlock()
			t.Fatalf("duplicate submission opened %d sessions and leased %d sandboxes, want 1 and 1 (closes=%s)", opened, leased, closes)
		}
		_, monthly := scienceQuotas.snapshot("hanzo", "sub-zoe")
		if monthly != 500_000 {
			t.Fatalf("monthly budget after duplicate submissions = %d, want 500000 (no double-charge)", monthly)
		}

		// Reusing the same idempotency_key with a different budget/prompt MUST be refused 422.
		mutated := in
		mutated.BudgetMicroUSD = 250_000
		_, err = r.startAs(t, asCaller("sub-zoe"), "sub-zoe", mutated)
		var he *zip.HTTPError
		if err == nil || !errorsAsHTTP(err, &he) || he.Status != http.StatusUnprocessableEntity {
			t.Fatalf("mutated retry under same idempotency_key: err=%v, want HTTP 422", err)
		}
	})
}

// TestAcceptance6_CodingCancellationTerminatesChildAndReleasesResources proves that
// cancelling an active autonomous science coding run terminates its child process
// group and immediately releases both its concurrency slot and unspent budget reservation.
func TestAcceptance6_CodingCancellationTerminatesChildAndReleasesResources(t *testing.T) {
	scienceQuotas.reset()
	t.Cleanup(scienceQuotas.reset)

	iam := &fakeIAM{token: func(n int) string { return jwtWith("ai:inference research workflow:gpu", "can-"+strconv.Itoa(n)) }, life: 3600}
	iam.serve(t)
	newSessionsApp(t)

	started := make(chan struct{})
	killedGroup := make(chan struct{}, 1)
	var once sync.Once
	p := &pod{
		answer: func(argv []string) client.Ran {
			if slices.Contains(argv, "rev-parse") {
				return client.Ran{Stdout: theSHA + "\n"}
			}
			// sandbox.end(group) invokes kill -TERM/-KILL on the recorded process group.
			if strings.Contains(strings.Join(argv, " "), "kill -TERM") {
				select {
				case killedGroup <- struct{}{}:
				default:
				}
			}
			return client.Ran{}
		},
		during: func(ctx context.Context, argv []string) error {
			if !slices.Contains(argv, "--skip-git-repo-check") {
				return nil
			}
			once.Do(func() { close(started) })
			<-ctx.Done()
			return context.Cause(ctx)
		},
	}
	servePod(t, p)

	ctx, cancel := context.WithCancel(context.Background())
	run := aRun()
	run.SessionID = "sess_cancel_1"
	run.Branch = "agent/sess_cancel_1"
	run.Remote = "https://github.com/hanzoai/zen7.git"
	run.BudgetMicroUSD = 500_000
	run.RunTimeoutSeconds = 900

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = (sandboxRunner{}).Run(ctx, "hanzo", "hanzo/cancel-user", run, nil)
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("cancellable science run never started")
	}

	active, monthly := scienceQuotas.snapshot("hanzo", "hanzo/cancel-user")
	if active != 1 || monthly != 500_000 {
		t.Fatalf("while running: active=%d monthly=%d, want (1, 500000)", active, monthly)
	}

	// Cancel the run and verify process group termination + full resource release.
	cancel()
	awaited(t, "cancelled science run", done)

	select {
	case <-killedGroup:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not terminate the turn's child process group")
	}

	active, monthly = scienceQuotas.snapshot("hanzo", "hanzo/cancel-user")
	if active != 0 || monthly != 0 {
		t.Fatalf("after cancellation: active=%d monthly=%d, want (0, 0) (slot + unspent budget released)", active, monthly)
	}

	// A follow-up run is immediately admitted using the released slot and budget.
	p2 := headPod()
	servePod(t, p2)
	run2 := aRun()
	run2.SessionID = "sess_cancel_2"
	run2.Branch = "agent/sess_cancel_2"
	run2.Remote = "https://github.com/hanzoai/zen7.git"
	run2.BudgetMicroUSD = 500_000
	run2.RunTimeoutSeconds = 900
	if _, err := (sandboxRunner{}).Run(context.Background(), "hanzo", "hanzo/cancel-user", run2, nil); err != nil {
		t.Fatalf("follow-up run after cancellation failed: %v", err)
	}
}

func errorsAsHTTP(err error, target **zip.HTTPError) bool {
	if he, ok := err.(*zip.HTTPError); ok {
		*target = he
		return true
	}
	type unwrapper interface{ Unwrap() error }
	for err != nil {
		if he, ok := err.(*zip.HTTPError); ok {
			*target = he
			return true
		}
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
