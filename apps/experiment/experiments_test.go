package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/event"
	"hanzo.ai/cloud/apps/flags"
	"hanzo.ai/cloud/apps/research"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// mountStack mounts the three composed planes — flags (assignment), research
// (evidence), experiments (the composition) — on one app sharing one DataDir, so the
// e2e proof exercises the REAL clients: real deterministic flags assignment, real
// research evidence writes, the real /v1/experiment surface.
func mountStack(t *testing.T) *zip.App {
	t.Helper()
	dir := t.TempDir()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	// cloud.Bridge parks the validated org, the project and the request a typed op
	// reads off its context. The composer installs it once at the root in
	// production (serve.go); this stack composes the same way.
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", dir)
	deps := cloud.Deps{}
	if err := flags.Use(app, deps); err != nil {
		t.Fatalf("flags mount: %v", err)
	}
	if err := research.Use(app, deps); err != nil {
		t.Fatalf("research mount: %v", err)
	}
	if err := Use(app, deps); err != nil {
		t.Fatalf("experiments mount: %v", err)
	}
	t.Cleanup(func() {
		_ = flags.Shutdown(context.Background())
		_ = research.Shutdown()
		_ = Shutdown()
	})
	return app
}

// requireEngine proves the flags engine assigns before a test builds on it.
func requireEngine(t *testing.T) {
	t.Helper()
	def := json.RawMessage(`{"key":"p","active":true,"filters":{"groups":[{"properties":[],"rollout_percentage":100}],"multivariate":{"variants":[{"key":"a","rollout_percentage":100}]}}}`)
	if err := flags.PutDef("health", "", "p", def, "t"); err != nil {
		t.Fatalf("health putdef: %v", err)
	}
	a, err := flags.Assign("health", "", "p", "s1", nil)
	if err != nil {
		t.Fatalf("the flags engine did not assign: %v", err)
	}
	if a.Variant != "a" {
		t.Fatalf("the flags engine assigned %q, want the one variant at 100%%", a.Variant)
	}
}

// do issues an HTTP request with a validated principal (the X-Org-Id + X-User-Id pair
// the gateway sets only from a verified credential); org "" exercises the
// no-principal path.
func do(t *testing.T, app *zip.App, method, path, org, project string, body any) (int, map[string]any) {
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
		req.Header.Set("X-User-Id", "u-"+org)
	}
	if project != "" {
		req.Header.Set("X-Project-Id", project)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m
}

// doAdmin is do with the own-org admin bit set — the caller a decide (winner
// promotion) requires. The gateway mints X-User-IsOrgAdmin only from the verified
// IAM isAdmin claim.
func doAdmin(t *testing.T, app *zip.App, method, path, org, project string, body any) (int, map[string]any) {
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
		req.Header.Set("X-User-Id", "u-"+org)
		req.Header.Set("X-User-IsOrgAdmin", "true")
	}
	if project != "" {
		req.Header.Set("X-Project-Id", project)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m
}

type fakeMetric struct{ outcomes []MetricOutcome }

func (f *fakeMetric) Outcomes(_ context.Context, _, _, _ string, _, _ time.Time) ([]MetricOutcome, error) {
	return f.outcomes, nil
}

func featureExperimentBody() map[string]any {
	return map[string]any{
		"id":            "checkout_cta",
		"name":          "Checkout CTA",
		"metricEvent":   "order_completed",
		"exposureEvent": "checkout_viewed",
		"variants": []map[string]any{
			{"key": "control", "control": true, "weight": 50, "payload": map[string]any{"cta": "Buy now"}},
			{"key": "treatment", "weight": 50, "payload": map[string]any{"cta": "Get started"}},
		},
	}
}

// TestExperiment_FeatureFlagProof is the full end-to-end proof for a FEATURE
// experiment: two variants of an enablement flag -> subjects deterministically
// assigned via flags -> outcomes (faked, keyed by the real assignment) -> analyze
// yields lift + significance -> decide promotes the winner and the flag flips to
// 100% for it.
// Its evidence lands in the research store, which is not on hanzo-sql, so it runs on SQLite alone.
func TestExperiment_FeatureFlagProof(t *testing.T) {
	app := mountStack(t)
	requireEngine(t)
	org, project := "acme", ""
	const flagKey = "exp_checkout_cta"

	// 1. CREATE — writes the multivariate assignment flag + the registry row.
	code, body := do(t, app, http.MethodPost, "/v1/experiment", org, project, featureExperimentBody())
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, body)
	}
	if body["flagKey"] != flagKey || body["status"] != "running" {
		t.Fatalf("create response wrong: %v", body)
	}

	// 2. DETERMINISTIC ASSIGNMENT — subject -> variant is stable and split ~50/50.
	const N = 2000
	variant := map[string]string{}
	counts := map[string]int{}
	for i := range N {
		subj := fmt.Sprintf("user-%d", i)
		v := assignVariant(t, org, project, flagKey, subj)
		if v != "control" && v != "treatment" {
			t.Fatalf("subject %s got unexpected variant %q", subj, v)
		}
		variant[subj] = v
		counts[v]++
	}
	// Stickiness: re-evaluating the same subjects yields the identical variant.
	for i := range 100 {
		subj := fmt.Sprintf("user-%d", i)
		if got := assignVariant(t, org, project, flagKey, subj); got != variant[subj] {
			t.Fatalf("assignment NOT deterministic for %s: %q != %q", subj, got, variant[subj])
		}
	}
	// The HTTP assign route uses the SAME engine (same variant for the same subject).
	code, ab := do(t, app, http.MethodGet, "/v1/experiment/checkout_cta/assign?subject=user-1", org, project, nil)
	if code != http.StatusOK || ab["variant"] != variant["user-1"] {
		t.Fatalf("http assign mismatch: %v vs %s", ab, variant["user-1"])
	}
	if counts["control"] < N/4 || counts["treatment"] < N/4 {
		t.Fatalf("rollout split degenerate: %v", counts)
	}

	// 3. OUTCOMES flow into analytics (faked here): treatment converts ~20%, control
	//    ~10%, keyed by the REAL assignment so the analyze fold re-derives the buckets.
	fake := &fakeMetric{}
	mounted.metric = fake
	for subj, v := range variant {
		n := subjNum(t, subj)
		converted := n%10 < 1 // control ~10%
		if v == "treatment" {
			converted = n%10 < 2 // treatment ~20%
		}
		fake.outcomes = append(fake.outcomes, MetricOutcome{Subject: subj, Exposed: true, Converted: converted})
	}

	// 4. ANALYZE — per-variant lift + significance (the in-process client campaign uses).
	a, err := Analyze(context.Background(), org, project, "checkout_cta", time.Now().Add(-time.Hour), time.Now(), 0.05)
	if err != nil {
		t.Fatalf("analyze: %v", err)
	}
	ctrl, treat := resultFor(t, a, "control"), resultFor(t, a, "treatment")
	if treat.Rate <= ctrl.Rate {
		t.Fatalf("treatment must beat control: treat=%+v ctrl=%+v", treat, ctrl)
	}
	if treat.Lift <= 0 {
		t.Fatalf("treatment lift must be positive, got %v", treat.Lift)
	}
	if !treat.Significant {
		t.Fatalf("treatment must be significant: p=%v exposed=%d", treat.PValue, treat.Exposed)
	}
	if a.Winner != "treatment" {
		t.Fatalf("winner = %q want treatment", a.Winner)
	}

	// analyze over HTTP too (shared *state uses the same fake) — persists evidence.
	code, _ = do(t, app, http.MethodPost, "/v1/experiment/checkout_cta/analyze?days=1", org, project, nil)
	if code != http.StatusOK {
		t.Fatalf("http analyze: %d", code)
	}

	// 5. EVIDENCE — per-variant samples landed in the research plane (kind "ab").
	rows, err := research.List(context.Background(), org, project, "ab")
	if err != nil {
		t.Fatalf("research list: %v", err)
	}
	seen := map[string]bool{}
	for _, r := range rows {
		seen[r.ID] = true
	}
	if !seen["checkout_cta:control"] || !seen["checkout_cta:treatment"] {
		t.Fatalf("research evidence missing per-variant rows: %v", seen)
	}

	// 6a. A non-admin member of the SAME org cannot promote a winner (a prod flag write).
	if code, m := do(t, app, http.MethodPost, "/v1/experiment/checkout_cta/decide", org, project, map[string]any{"winner": "treatment"}); code != http.StatusForbidden {
		t.Fatalf("non-admin decide = %d %v, want 403", code, m)
	}

	// 6. DECIDE — promote treatment (org-admin only); the assignment flag flips to 100% treatment.
	code, dec := doAdmin(t, app, http.MethodPost, "/v1/experiment/checkout_cta/decide", org, project, map[string]any{"winner": "treatment"})
	if code != http.StatusOK || dec["status"] != "decided" || dec["winner"] != "treatment" {
		t.Fatalf("decide: %d %v", code, dec)
	}
	// EVERY subject now resolves to the winner (the flag rollout is 100% treatment).
	for i := range 300 {
		subj := fmt.Sprintf("user-%d", i)
		if v := assignVariant(t, org, project, flagKey, subj); v != "treatment" {
			t.Fatalf("after decide, %s = %q, want treatment (flag not flipped)", subj, v)
		}
	}

	// 7. A decided experiment is not decided again: the second call is refused, the
	// recorded winner stays, and the flag keeps serving it.
	if code, m := doAdmin(t, app, http.MethodPost, "/v1/experiment/checkout_cta/decide", org, project, map[string]any{"winner": "control"}); code != http.StatusConflict {
		t.Fatalf("second decide = %d %v, want 409", code, m)
	}
	if code, got := do(t, app, http.MethodGet, "/v1/experiment/checkout_cta", org, project, nil); code != http.StatusOK || got["winner"] != "treatment" {
		t.Fatalf("recorded winner after a refused decide: %d %v, want treatment", code, got)
	}
	for i := range 300 {
		subj := fmt.Sprintf("user-%d", i)
		if v := assignVariant(t, org, project, flagKey, subj); v != "treatment" {
			t.Fatalf("after a refused decide, %s = %q, want treatment", subj, v)
		}
	}
}

// TestExperiment_CrossTenantDenied proves the org boundary holds on every verb: a
// second org can neither read, assign, analyze, nor decide the first org's
// experiment, and an unvalidated request is refused.
func TestExperiment_CrossTenantDenied(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountStack(t)
		requireEngine(t)

		code, _ := do(t, app, http.MethodPost, "/v1/experiment", "acme", "", featureExperimentBody())
		if code != http.StatusCreated {
			t.Fatalf("create in acme: %d", code)
		}

		// globex sees nothing of acme's experiment on any verb.
		for _, tc := range []struct {
			method, path string
			body         any
			want         int
		}{
			{http.MethodGet, "/v1/experiment/checkout_cta", nil, http.StatusNotFound},
			{http.MethodGet, "/v1/experiment/checkout_cta/assign?subject=u1", nil, http.StatusNotFound},
			{http.MethodPost, "/v1/experiment/checkout_cta/analyze", nil, http.StatusNotFound},
			{http.MethodPost, "/v1/experiment/checkout_cta/decide", map[string]any{"winner": "treatment"}, http.StatusNotFound},
		} {
			if code, _ := do(t, app, tc.method, tc.path, "globex", "", tc.body); code != tc.want {
				t.Fatalf("globex %s %s = %d, want %d", tc.method, tc.path, code, tc.want)
			}
		}

		// globex's list is empty (physical store isolation).
		if code, m := do(t, app, http.MethodGet, "/v1/experiment", "globex", "", nil); code != http.StatusOK || m["total"].(float64) != 0 {
			t.Fatalf("globex list must be empty: %d %v", code, m)
		}

		// An unvalidated request (no principal) is refused.
		if code, _ := do(t, app, http.MethodGet, "/v1/experiment/checkout_cta", "", "", nil); code != http.StatusUnauthorized {
			t.Fatalf("no-principal read = %d, want 401", code)
		}

		// Assignment is org-scoped at the flags plane too: globex evaluating acme's flag
		// key gets NOT-enrolled (its own flag store has no such def), never acme's split.
		if a, _ := flags.Assign("globex", "", "exp_checkout_cta", "user-1", nil); a.On || a.Variant != "" {
			t.Fatalf("globex must not evaluate acme's flag: %+v", a)
		}
	})
}

// TestAnalyzeUsesImmutableExposuresAcrossPolicyChanges is the P1 regression proof:
// Cohort A is assigned under policy_version=1 (50/50 split), emitting immutable
// native-ZAP ExperimentExposure facts; then rollout policy mutates to
// policy_version=2 (100% control, 0% treatment) and later winner promotion
// (policy_version=3, 100% treatment). Analyze must attribute 100% of Cohort A
// strictly to its recorded policy_version=1 immutable exposure variants — zero
// silent retroactive re-assignment and zero legacy fallback.
func TestAnalyzeUsesImmutableExposuresAcrossPolicyChanges(t *testing.T) {
	app := mountStack(t)
	requireEngine(t)
	ctx := context.Background()
	org, project := "acme", ""

	// Capture every internal exposure frame emitted to verify native binary ZAP (zero JSON).
	var (
		sinkMu  sync.Mutex
		frames  [][]byte
	)
	mounted.exposureSink = func(_ context.Context, zapFrame []byte) {
		cp := make([]byte, len(zapFrame))
		copy(cp, zapFrame)
		sinkMu.Lock()
		frames = append(frames, cp)
		sinkMu.Unlock()
	}

	// 1. Create experiment at policy_version=1 (50/50 split).
	code, created := do(t, app, http.MethodPost, "/v1/experiment", org, project, featureExperimentBody())
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, created)
	}
	if created["policyVersion"] != float64(1) {
		t.Fatalf("initial policyVersion = %v, want 1", created["policyVersion"])
	}

	// 2. Assign Cohort A (400 subjects) under policy_version=1: first 10 via HTTP
	//    /assign and remaining via in-process Assign.
	const N = 400
	cohortA := make(map[string]string, N)
	wantCounts := map[string]int{}
	for i := range N {
		subj := fmt.Sprintf("user-%d", i)
		if i < 10 {
			code, ab := do(t, app, http.MethodGet, "/v1/experiment/checkout_cta/assign?subject="+subj, org, project, nil)
			if code != http.StatusOK || ab["on"] != true {
				t.Fatalf("http assign %s: %d %v", subj, code, ab)
			}
			if ab["policyVersion"] != float64(1) {
				t.Fatalf("http assign %s policyVersion = %v, want 1", subj, ab["policyVersion"])
			}
			v, _ := ab["variant"].(string)
			cohortA[subj] = v
			wantCounts[v]++
			continue
		}
		a, err := Assign(ctx, org, project, "checkout_cta", subj, nil)
		if err != nil || !a.On || a.Variant == "" {
			t.Fatalf("Assign %s: %+v err=%v", subj, a, err)
		}
		cohortA[subj] = a.Variant
		wantCounts[a.Variant]++
	}
	if wantCounts["control"] < 100 || wantCounts["treatment"] < 100 {
		t.Fatalf("degenerate v1 split: %v", wantCounts)
	}

	// Verify internal wire emitted native binary ZAP frames (zero JSON) carrying policy_version=1.
	sinkMu.Lock()
	emitted := len(frames)
	firstFrame := frames[0]
	sinkMu.Unlock()
	if emitted != N {
		t.Fatalf("emitted %d exposure frames, want %d", emitted, N)
	}
	if !bytes.HasPrefix(firstFrame, []byte("ZAP")) {
		t.Fatalf("internal exposure sink must emit native binary ZAP, got prefix %q", firstFrame[:min(4, len(firstFrame))])
	}
	var decodedFact event.Fact[event.ExperimentExposure]
	if err := decodedFact.UnmarshalZAP(firstFrame); err != nil {
		t.Fatalf("UnmarshalZAP exposure frame: %v", err)
	}
	if decodedFact.Data.ExperimentID != "checkout_cta" || decodedFact.Data.PolicyVersion != 1 || decodedFact.Data.Variant == "" {
		t.Fatalf("decoded exposure fact wrong: %+v", decodedFact)
	}

	// 3. Mutate rollout policy mid-experiment to policy_version=2: 100% control, 0% treatment.
	updated, err := UpdatePolicy(ctx, org, project, "checkout_cta", []Arm{
		{Key: "control", Control: true, Weight: 100, Payload: json.RawMessage(`{"cta":"Buy now"}`)},
		{Key: "treatment", Weight: 0, Payload: json.RawMessage(`{"cta":"Get started"}`)},
	}, "ops@hanzo.ai")
	if err != nil {
		t.Fatalf("UpdatePolicy: %v", err)
	}
	if updated.PolicyVersion != 2 {
		t.Fatalf("updated PolicyVersion = %d, want 2", updated.PolicyVersion)
	}

	// Confirm the live flag now assigns EVERY Cohort A subject to "control".
	for i := range 50 {
		subj := fmt.Sprintf("user-%d", i)
		live, err := flags.Assign(org, project, "exp_checkout_cta", subj, nil)
		if err != nil || live.Variant != "control" {
			t.Fatalf("after v2 policy shift, live flag for %s = %q (err=%v), want control", subj, live.Variant, err)
		}
	}

	// Even if some Cohort A subjects are re-assigned under policy_version=2, their
	// first-exposure attribution must remain pinned to their policy_version=1 variant.
	for i := range 25 {
		subj := fmt.Sprintf("user-%d", i)
		a2, err := Assign(ctx, org, project, "checkout_cta", subj, nil)
		if err != nil || a2.Variant != "control" {
			t.Fatalf("re-assign under v2 for %s: %+v err=%v", subj, a2, err)
		}
	}

	// 4. Feed Cohort A conversions keyed to their original policy_version=1 variants
	//    (control ~10%, treatment ~30%).
	fake := &fakeMetric{}
	mounted.metric = fake
	for subj, v := range cohortA {
		n := subjNum(t, subj)
		converted := n%10 < 1
		if v == "treatment" {
			converted = n%10 < 3
		}
		fake.outcomes = append(fake.outcomes, MetricOutcome{Subject: subj, Exposed: true, Converted: converted})
	}

	// 5. Analyze AFTER policy_version=2 (100% control): Cohort A must keep its EXACT
	//    policy_version=1 exposed counts and detect treatment as the winner.
	start := time.Now().UTC().Add(-time.Hour)
	end := time.Now().UTC().Add(time.Minute)
	a, err := Analyze(ctx, org, project, "checkout_cta", start, end, 0.05)
	if err != nil {
		t.Fatalf("Analyze after v2 policy shift: %v", err)
	}
	ctrl, treat := resultFor(t, a, "control"), resultFor(t, a, "treatment")
	if ctrl.Exposed != wantCounts["control"] || treat.Exposed != wantCounts["treatment"] {
		t.Fatalf("retroactive re-assignment detected after policy shift! got control=%d treatment=%d, want control=%d treatment=%d",
			ctrl.Exposed, treat.Exposed, wantCounts["control"], wantCounts["treatment"])
	}
	if a.LegacyFallbackCount != 0 {
		t.Fatalf("LegacyFallbackCount = %d, want 0 (all subjects have immutable exposures)", a.LegacyFallbackCount)
	}
	if !slices.Equal(a.PolicyVersions, []uint64{1}) {
		t.Fatalf("PolicyVersions = %v, want [1]", a.PolicyVersions)
	}
	if a.Winner != "treatment" || !treat.Significant {
		t.Fatalf("expected treatment winner after v2 shift, got winner=%q treat=%+v ctrl=%+v", a.Winner, treat, ctrl)
	}

	// 6. Promote winner (policy_version=3, 100% treatment) and re-run Analyze: historical
	//    Cohort A attribution must STILL remain identical to policy_version=1!
	code, dec := doAdmin(t, app, http.MethodPost, "/v1/experiment/checkout_cta/decide", org, project, map[string]any{"winner": "treatment"})
	if code != http.StatusOK || dec["policyVersion"] != float64(3) {
		t.Fatalf("decide: %d %v (want policyVersion 3)", code, dec)
	}
	aAfterDecide, err := Analyze(ctx, org, project, "checkout_cta", start, end, 0.05)
	if err != nil {
		t.Fatalf("Analyze after decide: %v", err)
	}
	ctrl2, treat2 := resultFor(t, aAfterDecide, "control"), resultFor(t, aAfterDecide, "treatment")
	if ctrl2.Exposed != wantCounts["control"] || treat2.Exposed != wantCounts["treatment"] {
		t.Fatalf("retroactive re-assignment after decide! got control=%d treatment=%d, want control=%d treatment=%d",
			ctrl2.Exposed, treat2.Exposed, wantCounts["control"], wantCounts["treatment"])
	}

	// 7. Verify RecordExposureZAP ingests native binary ZAP exposure frames cleanly.
	extFact := event.NewFact(org, project, "zap-user-1", time.Now().UTC(), event.ExperimentExposure{
		ExperimentID:  "checkout_cta",
		FlagKey:       "exp_checkout_cta",
		SubjectID:     "zap-user-1",
		Variant:       "treatment",
		PolicyVersion: 1,
	})
	extWire, err := extFact.MarshalZAP()
	if err != nil {
		t.Fatalf("extFact.MarshalZAP: %v", err)
	}
	if err := RecordExposureZAP(ctx, org, project, extWire); err != nil {
		t.Fatalf("RecordExposureZAP: %v", err)
	}
	fake.outcomes = append(fake.outcomes, MetricOutcome{Subject: "zap-user-1", Exposed: true, Converted: true})
	aExt, err := Analyze(ctx, org, project, "checkout_cta", start, time.Now().UTC().Add(time.Minute), 0.05)
	if err != nil {
		t.Fatalf("Analyze with ZAP exposure: %v", err)
	}
	if resultFor(t, aExt, "treatment").Exposed != wantCounts["treatment"]+1 || aExt.LegacyFallbackCount != 0 {
		t.Fatalf("RecordExposureZAP subject not attributed immutably: %+v", aExt)
	}
}

// ── helpers ────────────────────────────────────────────────────────────────────

func assignVariant(t *testing.T, org, project, flagKey, subject string) string {
	t.Helper()
	a, err := flags.Assign(org, project, flagKey, subject, nil)
	if err != nil {
		t.Fatalf("assign %s: %v", subject, err)
	}
	return a.Variant
}

func subjNum(t *testing.T, subj string) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimPrefix(subj, "user-"))
	if err != nil {
		t.Fatalf("subjNum %s: %v", subj, err)
	}
	return n
}

func resultFor(t *testing.T, a Analysis, variant string) Outcome {
	t.Helper()
	for _, r := range a.Outcomes {
		if r.Arm == variant {
			return r
		}
	}
	t.Fatalf("no result for variant %q in %+v", variant, a.Outcomes)
	return Outcome{}
}
