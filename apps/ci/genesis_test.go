package ci

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
)

func TestDependenciesTriggerOnceWaitForInflightAndRecover(t *testing.T) {
	dir := t.TempDir()
	base := cloud.Base{DataDir: dir, Log: luxlog.New("test")}
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	sha := "1111111111111111111111111111111111111111"

	var inflight atomic.Bool
	inflight.Store(true)

	fc := newMockForgeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/actions/runs") {
			status := "completed"
			if inflight.Load() {
				status = "in_progress"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workflow_runs": []map[string]any{
					{"id": 1002, "status": status, "conclusion": "success", "head_sha": sha, "head_branch": "main"},
				},
			})
			return
		}
		http.NotFound(w, r)
	})

	var (
		mu       sync.Mutex
		failAuto atomic.Bool
		depEvs   []*client.ProductEvent
	)
	st := state{
		stores:    cloud.NewOrgStore[*eventStore](base, "ci", openEventStore),
		now:       func() time.Time { return now },
		dialForge: func(context.Context) (*forge.Client, error) { return fc, nil },
		emitEvent: func(_ context.Context, ev *client.ProductEvent) (*client.ProductEventDelivered, error) {
			if ev.Name == EventNameDependencySatisfied {
				if failAuto.Load() {
					return nil, errors.New("auto peer unavailable")
				}
				mu.Lock()
				depEvs = append(depEvs, ev)
				mu.Unlock()
			}
			return &client.ProductEventDelivered{Matched: 1}, nil
		},
	}
	app := testCIApp(t, st)
	hanzoHeaders := map[string]string{"X-User-Id": "alice", "X-Org-Id": "hanzo"}

	// Validation refusals: self-dependency, cross-org, duplicate.
	body, _ := json.Marshal(DependencyIn{Upstream: "hanzo-inc/cloud", Downstream: "hanzo-inc/cloud", Qualification: "integration"})
	if code, _ := postJSON(t, app, "/v1/ci/dependencies", body, hanzoHeaders); code != http.StatusBadRequest {
		t.Fatalf("self-dependency: got %d, want 400", code)
	}
	body, _ = json.Marshal(DependencyIn{Upstream: "hanzo-inc/cloud", Downstream: "luxfi/node", Qualification: "integration"})
	if code, _ := postJSON(t, app, "/v1/ci/dependencies", body, hanzoHeaders); code != http.StatusForbidden {
		t.Fatalf("cross-org dependency: got %d, want 403", code)
	}

	// Declare dependency hanzo-inc/cloud -> hanzo-inc/universe (ref: main).
	depBody, _ := json.Marshal(DependencyIn{
		Upstream:      "hanzo-inc/cloud",
		Downstream:    "hanzo-inc/universe",
		Qualification: "integration",
		Ref:           "main",
	})
	code, resp := postJSON(t, app, "/v1/ci/dependencies", depBody, hanzoHeaders)
	if code != http.StatusOK {
		t.Fatalf("declare dependency: got %d: %s", code, resp)
	}
	var dep Dependency
	if err := json.Unmarshal([]byte(resp), &dep); err != nil {
		t.Fatalf("unmarshal dep: %v", err)
	}
	if dep.ID == "" || dep.Org != "hanzo" {
		t.Fatalf("unexpected dep: %+v", dep)
	}

	// Duplicate declaration -> 409 Conflict.
	if code, _ := postJSON(t, app, "/v1/ci/dependencies", depBody, hanzoHeaders); code != http.StatusConflict {
		t.Fatalf("duplicate dependency: got %d, want 409", code)
	}

	// List dependencies returns the declared row.
	code, resp = get(t, app, "/v1/ci/dependencies?upstream=hanzo-inc/cloud", hanzoHeaders)
	if code != http.StatusOK {
		t.Fatalf("list dependencies: got %d: %s", code, resp)
	}
	var list DependencyList
	if err := json.Unmarshal([]byte(resp), &list); err != nil || len(list.Data) != 1 {
		t.Fatalf("expected 1 dependency, got %s", resp)
	}

	// Workflow 1 completes while workflow 2 is still in_progress on Forge -> MUST NOT fire yet!
	run1, _ := json.Marshal(RunCompletedEventIn{
		RunID: 1001, Attempt: 1, Repo: "hanzo-inc/cloud", Ref: "main",
		SHA: sha, Workflow: "unit.yml", Status: "completed", Conclusion: "success",
	})
	if code, resp := postJSON(t, app, "/v1/ci/events/run-completed", run1, hanzoHeaders); code != http.StatusOK {
		t.Fatalf("ingest run1: %d %s", code, resp)
	}
	mu.Lock()
	if len(depEvs) != 0 {
		mu.Unlock()
		t.Fatalf("dependency fired while another workflow was in_progress: %+v", depEvs)
	}
	mu.Unlock()

	// Workflow 2 finishes, Auto transiently fails -> persisted as owed, then recovered on recoverPending.
	inflight.Store(false)
	failAuto.Store(true)
	run2, _ := json.Marshal(RunCompletedEventIn{
		RunID: 1002, Attempt: 1, Repo: "hanzo-inc/cloud", Ref: "main",
		SHA: sha, Workflow: "smoke.yml", Status: "completed", Conclusion: "success",
	})
	if code, resp := postJSON(t, app, "/v1/ci/events/run-completed", run2, hanzoHeaders); code != http.StatusOK {
		t.Fatalf("ingest run2: %d %s", code, resp)
	}
	mu.Lock()
	if len(depEvs) != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 delivered while Auto down, got %d", len(depEvs))
	}
	mu.Unlock()

	// Auto comes back; recovery loop pays the owed ci.dependency.satisfied ONCE.
	failAuto.Store(false)
	if n := st.recoverPending(context.Background(), "hanzo"); n != 1 {
		t.Fatalf("recoverPending delivered %d, want 1", n)
	}
	if n := st.recoverPending(context.Background(), "hanzo"); n != 0 {
		t.Fatalf("second recoverPending delivered %d, want 0 (idempotent once)", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(depEvs) != 1 {
		t.Fatalf("expected exactly 1 ci.dependency.satisfied event, got %d", len(depEvs))
	}
	wantKey := "dep/" + dep.ID + "/" + sha
	if depEvs[0].Key != wantKey || depEvs[0].Name != EventNameDependencySatisfied {
		t.Fatalf("unexpected dependency event: %+v", depEvs[0])
	}
}

func TestGenesisLedgerSixStatesAttestationsAndProvenance(t *testing.T) {
	dir := t.TempDir()
	base := cloud.Base{DataDir: dir, Log: luxlog.New("test")}
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	commit := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	otherCommit := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	digest := "sha256:" + strings.Repeat("c", 64)
	unbuiltDigest := "sha256:" + strings.Repeat("d", 64)

	var (
		merged    atomic.Bool
		forgeDown atomic.Bool
	)
	fc := newMockForgeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if forgeDown.Load() {
			http.Error(w, `{"message":"upstream unavailable"}`, http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case p == "/v1/repos/hanzo-inc/cloud":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "cloud", "default_branch": "main"})
		case p == "/v1/repos/hanzo-inc/cloud/git/commits/"+commit || p == "/v1/repos/hanzo-inc/cloud/commits/"+commit:
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": commit})
		case strings.HasPrefix(p, "/v1/repos/hanzo-inc/cloud/compare/"):
			if merged.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{"commits": []any{}, "total_commits": 0})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"commits": []map[string]any{{"sha": commit}}, "total_commits": 1})
			}
		case p == "/v1/repos/hanzo-inc/cloud/git/refs/tags/smoked/sha256-"+strings.Repeat("c", 64):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"ref":    "refs/tags/smoked/sha256-" + strings.Repeat("c", 64),
					"object": map[string]any{"type": "commit", "sha": commit},
				},
			})
		case p == "/v1/repos/hanzo-inc/cloud/git/refs/tags/smoked/sha256-"+strings.Repeat("d", 64):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"ref":    "refs/tags/smoked/sha256-" + strings.Repeat("d", 64),
					"object": map[string]any{"type": "commit", "sha": otherCommit},
				},
			})
		case strings.HasPrefix(p, "/v1/repos/hanzo-inc/cloud/git/refs/"):
			_ = json.NewEncoder(w).Encode([]any{})
		default:
			http.NotFound(w, r)
		}
	})

	st := state{
		stores:    cloud.NewOrgStore[*eventStore](base, "ci", openEventStore),
		now:       func() time.Time { return now },
		dialForge: func(context.Context) (*forge.Client, error) { return fc, nil },
		emitEvent: func(context.Context, *client.ProductEvent) (*client.ProductEventDelivered, error) {
			return &client.ProductEventDelivered{Matched: 0}, nil
		},
	}
	app := testCIApp(t, st)
	humanHdr := map[string]string{"X-User-Id": "alice", "X-Org-Id": "hanzo"}
	botHdr := map[string]string{"X-User-Id": "bot:ci-runner", "X-Org-Id": "hanzo"}
	adminHdr := map[string]string{"X-User-Id": "z", "X-Org-Id": "admin", "X-User-IsAdmin": "true"}

	readLedger := func() GenesisLedger {
		t.Helper()
		code, body := get(t, app, "/v1/ci/ledger?repo=hanzo-inc/cloud&commit="+commit, humanHdr)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/ci/ledger: got %d: %s", code, body)
		}
		var g GenesisLedger
		if err := json.Unmarshal([]byte(body), &g); err != nil {
			t.Fatalf("unmarshal ledger: %v", err)
		}
		return g
	}

	// Stage 0: Unmerged commit -> reached "".
	if g := readLedger(); g.Reached != "" || len(g.States) != 6 {
		t.Fatalf("stage 0: reached=%q states=%d", g.Reached, len(g.States))
	}

	// Forge outage MUST propagate 502, never Met: false.
	forgeDown.Store(true)
	if code, _ := get(t, app, "/v1/ci/ledger?repo=hanzo-inc/cloud&commit="+commit, humanHdr); code != http.StatusBadGateway {
		t.Fatalf("forge outage ledger: got %d, want 502", code)
	}
	forgeDown.Store(false)

	// Stage 1: Merged on default branch -> source_merged.
	merged.Store(true)
	if g := readLedger(); g.Reached != StateSourceMerged {
		t.Fatalf("stage 1: reached=%q, want %q", g.Reached, StateSourceMerged)
	}

	// Stage 2: Manual qualification — bot refused (403), human accepted, idempotent on repeat.
	manualBody, _ := json.Marshal(AttestIn{Repo: "hanzo-inc/cloud", Commit: commit, Kind: attestManual, Note: "reviewed diff"})
	if code, _ := postJSON(t, app, "/v1/ci/attestations", manualBody, botHdr); code != http.StatusForbidden {
		t.Fatalf("bot manual qualification: got %d, want 403", code)
	}
	code, resp := postJSON(t, app, "/v1/ci/attestations", manualBody, humanHdr)
	if code != http.StatusOK {
		t.Fatalf("human manual qualification: got %d: %s", code, resp)
	}
	var att1, att2 Attestation
	_ = json.Unmarshal([]byte(resp), &att1)
	code, resp = postJSON(t, app, "/v1/ci/attestations", manualBody, humanHdr)
	if code != http.StatusOK {
		t.Fatalf("repeat manual qualification: got %d: %s", code, resp)
	}
	_ = json.Unmarshal([]byte(resp), &att2)
	if att1.ID != att2.ID {
		t.Fatalf("attestation not idempotent: %s vs %s", att1.ID, att2.ID)
	}
	if g := readLedger(); g.Reached != StateManualQualified {
		t.Fatalf("stage 2: reached=%q, want %q", g.Reached, StateManualQualified)
	}

	// Release authorization refused (409) before Native CI qualifies, and refused (403) for non-SuperAdmin.
	authBody, _ := json.Marshal(AttestIn{Repo: "hanzo-inc/cloud", Commit: commit, Kind: attestAuthorized, Note: "approved"})
	if code, _ := postJSON(t, app, "/v1/ci/attestations", authBody, humanHdr); code != http.StatusForbidden {
		t.Fatalf("non-admin release auth: got %d, want 403", code)
	}
	if code, _ := postJSON(t, app, "/v1/ci/attestations", authBody, adminHdr); code != http.StatusConflict {
		t.Fatalf("unqualified release auth: got %d, want 409", code)
	}

	// Stage 3: Native CI — attempt 1 fails, attempt 2 succeeds -> native_ci_qualified!
	failRun, _ := json.Marshal(RunCompletedEventIn{
		RunID: 500, Attempt: 1, Repo: "hanzo-inc/cloud", Ref: "main",
		SHA: commit, Workflow: "cicd.yml", Status: "completed", Conclusion: "failure",
	})
	if code, resp := postJSON(t, app, "/v1/ci/events/run-completed", failRun, humanHdr); code != http.StatusOK {
		t.Fatalf("ingest failRun: %d %s", code, resp)
	}
	if g := readLedger(); g.Reached != StateManualQualified || g.States[2].Met {
		t.Fatalf("after failed run: expected native_ci_qualified=false, got %+v", g.States[2])
	}
	passRun, _ := json.Marshal(RunCompletedEventIn{
		RunID: 500, Attempt: 2, Repo: "hanzo-inc/cloud", Ref: "main",
		SHA: commit, Workflow: "cicd.yml", Status: "completed", Conclusion: "success",
	})
	if code, resp := postJSON(t, app, "/v1/ci/events/run-completed", passRun, humanHdr); code != http.StatusOK {
		t.Fatalf("ingest passRun: %d %s", code, resp)
	}
	if g := readLedger(); g.Reached != StateNativeCI {
		t.Fatalf("stage 3: reached=%q, want %q", g.Reached, StateNativeCI)
	}

	// Stage 4: Release authorization by SuperAdmin -> release_authorization.
	if code, resp := postJSON(t, app, "/v1/ci/attestations", authBody, adminHdr); code != http.StatusOK {
		t.Fatalf("admin release auth: got %d: %s", code, resp)
	}
	if g := readLedger(); g.Reached != StateReleaseAuth {
		t.Fatalf("stage 4: reached=%q, want %q", g.Reached, StateReleaseAuth)
	}

	// Stage 5: Deployed — digest built from ANOTHER commit refused (409); matching digest accepted.
	badDeploy, _ := json.Marshal(AttestIn{Repo: "hanzo-inc/cloud", Commit: commit, Kind: attestDeployed, Digest: unbuiltDigest, Service: "cloud"})
	if code, _ := postJSON(t, app, "/v1/ci/attestations", badDeploy, adminHdr); code != http.StatusConflict {
		t.Fatalf("mismatched smoked digest: got %d, want 409", code)
	}
	// Live acceptance before deployment -> 409.
	liveBody, _ := json.Marshal(AttestIn{Repo: "hanzo-inc/cloud", Commit: commit, Kind: attestLive, Digest: digest, Note: "canary 5xx=0"})
	if code, _ := postJSON(t, app, "/v1/ci/attestations", liveBody, adminHdr); code != http.StatusConflict {
		t.Fatalf("live acceptance before deployed: got %d, want 409", code)
	}
	deployBody, _ := json.Marshal(AttestIn{Repo: "hanzo-inc/cloud", Commit: commit, Kind: attestDeployed, Digest: digest, Service: "cloud"})
	if code, resp := postJSON(t, app, "/v1/ci/attestations", deployBody, adminHdr); code != http.StatusOK {
		t.Fatalf("deployed attestation: got %d: %s", code, resp)
	}
	if g := readLedger(); g.Reached != StateDeployed {
		t.Fatalf("stage 5: reached=%q, want %q", g.Reached, StateDeployed)
	}

	// Stage 6: Live acceptance verified -> live_acceptance_verified!
	if code, resp := postJSON(t, app, "/v1/ci/attestations", liveBody, adminHdr); code != http.StatusOK {
		t.Fatalf("live attestation: got %d: %s", code, resp)
	}
	if g := readLedger(); g.Reached != StateLiveAcceptance {
		t.Fatalf("stage 6: reached=%q, want %q", g.Reached, StateLiveAcceptance)
	}

	// Image provenance resolves digest -> commit, qualified=true, 1 run, 1 deployment.
	code, resp = get(t, app, "/v1/ci/provenance?repo=hanzo-inc/cloud&digest="+digest, humanHdr)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/provenance: got %d: %s", code, resp)
	}
	var prov ImageProvenance
	if err := json.Unmarshal([]byte(resp), &prov); err != nil {
		t.Fatalf("unmarshal provenance: %v", err)
	}
	if prov.Commit != commit || !prov.Qualified || len(prov.Runs) != 1 || len(prov.Deployments) != 1 {
		t.Fatalf("unexpected provenance: %+v", prov)
	}

	// Unknown digest -> 404.
	unknownDigest := "sha256:" + strings.Repeat("e", 64)
	if code, _ := get(t, app, "/v1/ci/provenance?repo=hanzo-inc/cloud&digest="+unknownDigest, humanHdr); code != http.StatusNotFound {
		t.Fatalf("unknown digest provenance: got %d, want 404", code)
	}

	// Cross-org isolation -> 403.
	if code, _ := get(t, app, "/v1/ci/provenance?repo=hanzo-inc/cloud&digest="+digest, map[string]string{"X-User-Id": "eve", "X-Org-Id": "other"}); code != http.StatusForbidden {
		t.Fatalf("cross-org provenance: got %d, want 403", code)
	}
}

// A commit qualifies as forge.Counted judges it: every workflow on every ref,
// its latest run not superseded. A superseded run's cancel neither blocks the
// commit nor qualifies it; a plain cancel, or a red run on another ref, blocks.
func TestQualificationPassesOverSupersededRuns(t *testing.T) {
	run := func(id int64, ref, conclusion string, by int64) RunEventRecord {
		return RunEventRecord{RunID: id, Attempt: 1, Repo: "hanzo-inc/cloud", Ref: ref, Workflow: "cicd.yml", Conclusion: conclusion, SupersededBy: by}
	}
	for _, c := range []struct {
		name string
		runs []RunEventRecord
		want bool
	}{
		{"a superseded branch run after the green tag run", []RunEventRecord{run(10, "v1.2.3", "success", 0), run(11, "main", "cancelled", 12)}, true},
		{"a superseded run after a green run of its ref", []RunEventRecord{run(10, "main", "success", 0), run(11, "main", "cancelled", 12)}, true},
		{"only a superseded run", []RunEventRecord{run(11, "main", "cancelled", 12)}, false},
		{"a plain cancel after the green tag run", []RunEventRecord{run(10, "v1.2.3", "success", 0), run(11, "main", "cancelled", 0)}, false},
		{"a red branch run beside a green tag run", []RunEventRecord{run(10, "main", "failure", 0), run(11, "v1.2.3", "success", 0)}, false},
	} {
		if got, _ := qualifiedRuns(c.runs); got != c.want {
			t.Errorf("%s: qualified = %v, want %v", c.name, got, c.want)
		}
	}
}
