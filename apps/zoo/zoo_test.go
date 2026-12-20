package zoo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// ── Test doubles ─────────────────────────────────────────────────────────────

type stubResearch struct {
	data ResearchData
	err  error
}

func (s stubResearch) Snapshot(_ context.Context, org string, includePrivate bool) (ResearchData, error) {
	if s.err != nil {
		return ResearchData{Org: org, PublicOnly: !includePrivate}, s.err
	}
	d := s.data
	d.Org = org
	d.PublicOnly = !includePrivate
	if !includePrivate {
		return filterPublicResearch(d), nil
	}
	return d, nil
}

type stubModels struct {
	rows []CatalogModelEntry
	err  error
}

func (s stubModels) ListModels(_ context.Context) ([]CatalogModelEntry, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.rows, nil
}

type stubChain struct {
	snap ChainSnapshot
	err  error
}

func (s stubChain) State(_ context.Context) (ChainSnapshot, error) {
	return s.snap, s.err
}

func intPtr(v int) *int       { return &v }
func boolPtr(v bool) *bool    { return &v }
func floatPtr(v float64) *float64 { return &v }

func fixtureResearch() ResearchData {
	return ResearchData{
		Org: "hanzo",
		Runs: []researchRun{
			{
				Project:         "default",
				ID:              "gpqa-baseline-frontier",
				Benchmark:       "gpqa_diamond",
				Split:           "test",
				System:          "claude-4-sonnet",
				Baseline:        true,
				Study:           "zen7-frontier-eval",
				DatasetDigest:   "sha256:aaaa1111",
				Questions:       intPtr(198),
				Answered:        intPtr(198),
				When:            "2026-12-18T10:00:00Z",
				Ended:           "2026-12-18T10:20:00Z",
				By:              "hanzo-eval-harness",
				ProvenanceClean: boolPtr(true),
				Completion:      "complete",
				Visibility:      "public",
				Measures: []ZooMeasure{
					{Category: "all", Metric: "accuracy", Value: 0.72},
				},
			},
			{
				Project:         "default",
				ID:              "gpqa-zen7-public",
				Benchmark:       "gpqa_diamond",
				Split:           "test",
				System:          "zen7-pro",
				Study:           "zen7-frontier-eval",
				DatasetDigest:   "sha256:aaaa1111",
				Questions:       intPtr(198),
				Answered:        intPtr(198),
				When:            "2026-12-19T12:00:00Z",
				Ended:           "2026-12-19T12:15:00Z",
				By:              "alice.smith@external.org",
				AgentHarness:    "hanzo-dev",
				EvidenceRefs:    []string{"sha256:ev01"},
				ProvenanceClean: boolPtr(true),
				DiscoveryKind:   "confirmed_improvement",
				Completion:      "complete",
				Visibility:      "public",
				Notes:           "ran on dgx.local 10.0.0.19 with key sk-secret1234567890 contact bob@corp.io",
				Measures: []ZooMeasure{
					{Category: "all", Metric: "accuracy", Value: 0.785},
					{Category: "all", Metric: "tok_per_sec", Value: 140.0},
					{Category: "all", Metric: "ttft_ms", Value: 200.0},
					{Category: "all", Metric: "rss_gb", Value: 18.5},
					{Category: "all", Metric: "kv_cache_gb", Value: 2.4},
				},
			},
			{
				Project:         "default",
				ID:              "swe-smith-zen7-public",
				Benchmark:       "swe-smith-verified",
				Split:           "test",
				System:          "zen7-pro",
				Study:           "zen7-frontier-eval",
				DatasetDigest:   "sha256:bbbb2222",
				Questions:       intPtr(500),
				Answered:        intPtr(500),
				When:            "2026-12-19T14:00:00Z",
				Ended:           "2026-12-19T15:00:00Z",
				By:              "hanzo-ci",
				ProvenanceClean: boolPtr(true),
				Completion:      "complete",
				Visibility:      "public",
				Measures: []ZooMeasure{
					{Category: "all", Metric: "pass@1", Value: 64.0},
				},
			},
			{
				Project:         "default",
				ID:              "aime26-zen7-public",
				Benchmark:       "aime_2026",
				Split:           "all",
				System:          "zen7-pro",
				Study:           "zen7-frontier-eval",
				DatasetDigest:   "sha256:cccc3333",
				Questions:       intPtr(30),
				Answered:        intPtr(30),
				When:            "2026-12-19T16:00:00Z",
				Ended:           "2026-12-19T16:10:00Z",
				By:              "hanzo-ci",
				Completion:      "complete",
				Visibility:      "public",
				Measures: []ZooMeasure{
					{Category: "all", Metric: "accuracy", Value: 0.90},
				},
			},
			{
				Project:       "default",
				ID:            "hmem-locomo-public",
				Benchmark:     "locomo",
				Split:         "all",
				System:        "zen7-pro",
				Study:         "hmem-v2-public",
				StoreDigest:   "sha256:hmem9999",
				Questions:     intPtr(282),
				Answered:      intPtr(282),
				When:          "2026-12-19T17:00:00Z",
				Ended:         "2026-12-19T17:30:00Z",
				By:            "zoo-team",
				Completion:    "complete",
				Visibility:    "public",
				DiscoveryKind: "confirmed_improvement",
				Measures: []ZooMeasure{
					{Category: "all", Metric: "f1", Value: 0.82},
				},
			},
			{
				Project:       "default",
				ID:            "leak-audit-public",
				Benchmark:     "contaminated_eval",
				Split:         "test",
				System:        "zen6-mini",
				Study:         "zen7-frontier-eval",
				Questions:     intPtr(100),
				Answered:      intPtr(100),
				When:          "2026-12-19T18:00:00Z",
				Ended:         "2026-12-19T18:05:00Z",
				By:            "hanzo-audit",
				DiscoveryKind: "leaked_holdout",
				Completion:    "complete",
				Visibility:    "public",
				Measures: []ZooMeasure{
					{Category: "all", Metric: "accuracy", Value: 0.55},
				},
			},
			// PRIVATE lab run (MUST NEVER appear in public responses!)
			{
				Project:       "satori",
				ID:            "satori-m0-latent-ttt-wave1",
				Benchmark:     "satori_ttt_holdout",
				Split:         "holdout",
				System:        "satori-m0",
				Study:         "satori-m0-latent-ttt",
				StoreDigest:   "sha256:private1111",
				Questions:     intPtr(64),
				Answered:      intPtr(64),
				When:          "2026-12-20T01:00:00Z",
				Ended:         "2026-12-20T01:30:00Z",
				By:            "internal-lab-researcher",
				Completion:    "complete",
				Visibility:    "org",
				DiscoveryKind: "confirmed_improvement",
				Notes:         "internal satori wave on 10.42.0.19",
				Measures: []ZooMeasure{
					{Category: "all", Metric: "retention", Value: 0.91},
				},
			},
			// Base model run (MUST NEVER appear in public responses!)
			{
				Project:    "default",
				ID:         "qwen3.5-397b-gpqa",
				Benchmark:  "gpqa_diamond",
				Split:      "test",
				System:     "qwen3.5-397b",
				Study:      "zen7-frontier-eval",
				Questions:  intPtr(198),
				Answered:   intPtr(198),
				When:       "2026-12-19T11:00:00Z",
				Ended:      "2026-12-19T11:10:00Z",
				Completion: "complete",
				Visibility: "public",
				Measures: []ZooMeasure{
					{Category: "all", Metric: "accuracy", Value: 0.70},
				},
			},
		},
		Studies: []researchStudy{
			{ID: "zen7-frontier-eval", Title: "Zen 7 Frontier Evaluation", Question: "How does Zen 7 compare to frontier baselines?", Finding: "Zen 7 beats baseline on GPQA Diamond (+6.5pp)."},
			{ID: "hmem-v2-public", Title: "HMEM v2 Long-Horizon Recall", Question: "Does HMEM v2 improve LoCoMo F1?"},
			{ID: "satori-m0-latent-ttt", Title: "Satori M0 Latent TTT (Private)", Question: "Internal latent TTT continual adaptation wave."},
		},
		Benchmarks: []researchBenchmark{
			{
				ID:      "gpqa_diamond",
				Title:   "GPQA Diamond",
				Dataset: "Idavidrein/gpqa",
				License: "CC-BY-4.0",
				Origin:  "https://huggingface.co/datasets/Idavidrein/gpqa",
				Metric:  "accuracy",
				Splits:  []DatasetSplit{{Name: "test", Items: 198, Definition: "Diamond subset"}},
			},
			{
				ID:      "satori_ttt_holdout",
				Title:   "Satori Private TTT Holdout",
				Dataset: "internal/satori-ttt",
				Metric:  "retention",
				Splits:  []DatasetSplit{{Name: "holdout", Items: 64}},
			},
		},
		Artifacts: []researchArtifact{
			{SHA256: "deadbeef01", ArtifactID: "poai-anchor-zen7", Kind: "poai_anchor", Ref: "sha256:deadbeef01", RunID: "gpqa-zen7-public", Visibility: "public"},
			{SHA256: "secretart02", ArtifactID: "satori-private-delta", Kind: "neural_edit", Ref: "sha256:secretart02", RunID: "satori-m0-latent-ttt-wave1", Visibility: "private"},
		},
	}
}

func fixtureCatalog() []CatalogModelEntry {
	return []CatalogModelEntry{
		{
			ID:            "zen7-pro",
			Name:          "Zen 7 Pro",
			Family:        "zen",
			Class:         "ours",
			ContextWindow: 1000000,
			Pricing: &struct {
				PromptPer1M     float64 `json:"prompt_per_1m"`
				CompletionPer1M float64 `json:"completion_per_1m"`
				Prompt          string  `json:"prompt"`
				Completion      string  `json:"completion"`
			}{PromptPer1M: 1.5, CompletionPer1M: 6.0},
		},
		{
			ID:            "enso-flash",
			Name:          "Enso Flash",
			Family:        "enso",
			Class:         "ours",
			ContextWindow: 1000000,
		},
		{
			ID:            "zoo-dso-7b",
			Name:          "Zoo DSO 7B",
			Family:        "zoo",
			OwnedBy:       "zoo",
			Class:         "free",
			Free:          true,
			ContextWindow: 128000,
		},
	}
}

func fixtureChain() ChainSnapshot {
	return ChainSnapshot{
		FetchedAt: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC),
		ZooMainnet: &ChainNetworkState{
			Key: "zoo/mainnet", Brand: "zoo", Network: "mainnet", NetworkID: 1, ChainID: 200200,
			Height: 4200, Quorum: 4, CommitteeSize: 5, PeersConnected: 4, PeersExpected: 4, HasQuorum: true,
		},
		HanzoMainnet: &ChainNetworkState{
			Key: "hanzo/mainnet", Brand: "hanzo", Network: "mainnet", NetworkID: 1, ChainID: 36963,
			Height: 9001, Quorum: 4, CommitteeSize: 5, PeersConnected: 4, PeersExpected: 4, HasQuorum: true,
		},
		QChain: &QChainState{Height: 2343, TipHash: "0x48fe", Epoch: 1, EpochCommitmentRoot: "0x8e52"},
		Quasar: &QuasarState{
			Height: 200, HeadHash: "f358", StateRoot: "ea46504e", PublicStateHash: "29bc360d",
			QuorumTerm: 702, HasQuorum: true, CommitteeMembersAlive: 3, QuorumThreshold: 2,
			KV:  &QuasarServiceLease{Service: "kv", Epoch: 114, OwnerID: "node-5fa1"},
			SQL: &QuasarServiceLease{Service: "sql", Epoch: 177, OwnerID: "node-5fa1"},
		},
	}
}

// mountTestApp sets up a zip.App with cloud.Bridge and zoo routes.
func mountTestApp(t *testing.T, opt Options) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{
		AppName:               "zoo-test",
		DisableStartupMessage: true,
		ErrorHandler:          cloud.ErrorHandler,
	})
	app.Use(cloud.Bridge())
	if err := UseWithOptions(app, cloud.Deps{}, opt); err != nil {
		t.Fatalf("UseWithOptions: %v", err)
	}
	return app
}

func doGET(t *testing.T, app *zip.App, path string) (int, []byte) {
	return doGETHeaders(t, app, path, nil)
}

func doGETHeaders(t *testing.T, app *zip.App, path string, headers map[string]string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp.StatusCode, body
}

// ── Tests ────────────────────────────────────────────────────────────────────

func TestPublicVsSuperAdminVisibilityIsolation(t *testing.T) {
	opt := Options{
		Research: stubResearch{data: fixtureResearch()},
		Models:   stubModels{rows: fixtureCatalog()},
		Chain:    stubChain{snap: fixtureChain()},
	}

	// 1. Public unauthenticated caller MUST NEVER see private runs, studies,
	//    base models, internal hostnames, LAN IPs, secrets, or engineer names.
	pubApp := mountTestApp(t, opt)

	status, rawOverview := doGET(t, pubApp, "/v1/zoo/overview")
	if status != http.StatusOK {
		t.Fatalf("public overview status = %d: %s", status, rawOverview)
	}
	var ov OverviewOut
	if err := json.Unmarshal(rawOverview, &ov); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	if ov.Visibility != "public" {
		t.Fatalf("visibility = %q, want public", ov.Visibility)
	}
	// M0 must NOT leak private satori-m0-latent-ttt study/runs to public callers!
	if ov.SatoriMilestones[0].EvidenceRuns != 0 || len(ov.SatoriMilestones[0].StudyIDs) != 0 {
		t.Fatalf("public M0 leaked private satori data: %+v", ov.SatoriMilestones[0])
	}
	if ov.MemoryBanks.Endpoint != "/v1/zoo/memory-banks" || ov.MemoryBanks.CommonsEndpoint != "/v1/zoo/commons" {
		t.Fatalf("overview missing memory bank / commons endpoints: %+v", ov.MemoryBanks)
	}

	// Public /v1/zoo/runs must exclude private run, base model run, and sanitize notes/scientist.
	status, rawRuns := doGET(t, pubApp, "/v1/zoo/runs")
	if status != http.StatusOK {
		t.Fatalf("public runs status = %d: %s", status, rawRuns)
	}
	bodyStr := string(rawRuns)
	for _, forbidden := range []string{
		"satori-m0-latent-ttt",
		"qwen3.5-397b",
		"10.0.0.19",
		"10.42.0.19",
		"dgx.local",
		"sk-secret1234567890",
		"alice.smith@external.org",
		"bob@corp.io",
		"internal-lab-researcher",
	} {
		if strings.Contains(bodyStr, forbidden) {
			t.Errorf("public /v1/zoo/runs leaked forbidden string %q in: %s", forbidden, bodyStr)
		}
	}

	// Public /v1/zoo/datasets must exclude private satori_ttt_holdout.
	status, rawDS := doGET(t, pubApp, "/v1/zoo/datasets")
	if status != http.StatusOK {
		t.Fatalf("public datasets status = %d", status)
	}
	if strings.Contains(string(rawDS), "satori_ttt_holdout") {
		t.Fatalf("public /v1/zoo/datasets leaked private dataset: %s", rawDS)
	}

	// Public /v1/zoo/memory-banks must ONLY return scope=="zoo.network".
	status, rawMB := doGET(t, pubApp, "/v1/zoo/memory-banks")
	if status != http.StatusOK {
		t.Fatalf("public memory-banks status = %d", status)
	}
	var mbOut MemoryBanksOut
	if err := json.Unmarshal(rawMB, &mbOut); err != nil {
		t.Fatalf("unmarshal memory-banks: %v", err)
	}
	if mbOut.Total == 0 {
		t.Fatalf("expected public memory banks > 0")
	}
	for _, b := range mbOut.Data {
		if b.Scope != ScopeZooNetwork {
			t.Errorf("public memory bank %q leaked non-public scope %q", b.ID, b.Scope)
		}
		if b.PrivacyGuarantee != PrivacyGuaranteeOptIn {
			t.Errorf("memory bank %q privacy_guarantee = %q", b.ID, b.PrivacyGuarantee)
		}
		if b.Monetization.Network != ScopeZooNetwork || b.Monetization.ChainID != 200200 || b.Monetization.Asset != "ZOO" {
			t.Errorf("unexpected monetization on %q: %+v", b.ID, b.Monetization)
		}
	}
	if strings.Contains(string(rawMB), "satori-m0-latent-ttt") {
		t.Fatalf("public memory-banks leaked private satori memory bank")
	}

	// Unauthenticated ?include_private=true MUST fail closed with 403!
	for _, path := range []string{
		"/v1/zoo/overview?include_private=true",
		"/v1/zoo/models?include_private=true",
		"/v1/zoo/datasets?include_private=true",
		"/v1/zoo/runs?include_private=true",
		"/v1/zoo/federated?include_private=true",
		"/v1/zoo/memory-banks?include_private=true",
		"/v1/zoo/commons?include_private=true",
	} {
		st, b := doGET(t, pubApp, path)
		if st != http.StatusForbidden {
			t.Errorf("anonymous %s status = %d, want 403 (%s)", path, st, b)
		}
	}

	// Cross-org caller acting in "acme" requesting private "hanzo" MUST fail closed with 403!
	acmeHeaders := map[string]string{"X-Org-Id": "acme", "X-User-Id": "u1", "X-User-Owner": "acme"}
	st, _ := doGETHeaders(t, pubApp, "/v1/zoo/runs?org=hanzo&include_private=true", acmeHeaders)
	if st != http.StatusForbidden {
		t.Fatalf("cross-org include_private status = %d, want 403", st)
	}

	// Same-org authenticated caller acting in "hanzo" with ?include_private=true IS allowed for hanzo!
	hanzoHeaders := map[string]string{"X-Org-Id": "hanzo", "X-User-Id": "u-hanzo", "X-User-Owner": "hanzo"}
	st, rawOrgRuns := doGETHeaders(t, pubApp, "/v1/zoo/runs?include_private=true", hanzoHeaders)
	if st != http.StatusOK {
		t.Fatalf("same-org include_private status = %d, want 200: %s", st, rawOrgRuns)
	}
	if !strings.Contains(string(rawOrgRuns), "satori-m0-latent-ttt-wave1") {
		t.Fatalf("same-org private runs missing satori run: %s", rawOrgRuns)
	}

	// 2. SuperAdmin (owner == "admin") with ?include_private=true MUST see private
	//    Satori M0 runs, studies, and org-scoped memory banks!
	superHeaders := map[string]string{
		"X-Org-Id":       "hanzo",
		"X-User-Id":      "admin-1",
		"X-User-Owner":   "admin",
		"X-User-IsAdmin": "true",
	}

	status, rawSuperOv := doGETHeaders(t, pubApp, "/v1/zoo/overview?include_private=true", superHeaders)
	if status != http.StatusOK {
		t.Fatalf("super overview status = %d: %s", status, rawSuperOv)
	}
	var superOv OverviewOut
	if err := json.Unmarshal(rawSuperOv, &superOv); err != nil {
		t.Fatalf("unmarshal super overview: %v", err)
	}
	if superOv.Visibility != "private_included" {
		t.Fatalf("super visibility = %q, want private_included", superOv.Visibility)
	}
	if superOv.SatoriMilestones[0].EvidenceRuns != 1 || superOv.SatoriMilestones[0].Status != "achieved" {
		t.Fatalf("super M0 should reflect live satori-m0-latent-ttt run: %+v", superOv.SatoriMilestones[0])
	}

	status, rawSuperMB := doGETHeaders(t, pubApp, "/v1/zoo/memory-banks?include_private=true", superHeaders)
	if status != http.StatusOK {
		t.Fatalf("super memory-banks status = %d", status)
	}
	if !strings.Contains(string(rawSuperMB), "satori-m0-latent-ttt-wave1") {
		t.Fatalf("super memory-banks should include private satori memory bank: %s", rawSuperMB)
	}
}

func TestRadarNormalizationAndNullUnmeasuredAxes(t *testing.T) {
	opt := Options{
		Research: stubResearch{data: fixtureResearch()},
		Models:   stubModels{rows: fixtureCatalog()},
		Chain:    stubChain{snap: fixtureChain()},
	}
	app := mountTestApp(t, opt)

	status, body := doGET(t, app, "/v1/zoo/models/zen7-pro")
	if status != http.StatusOK {
		t.Fatalf("GET /v1/zoo/models/zen7-pro status = %d: %s", status, body)
	}
	var detail ModelDetailOut
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("unmarshal model detail: %v", err)
	}
	m := detail.Model
	if m.Family != FamilyZen7 {
		t.Errorf("family = %q, want %q", m.Family, FamilyZen7)
	}
	// Math: 0.90 -> 90.0
	if m.Radar.Math == nil || *m.Radar.Math != 90.0 {
		t.Errorf("radar.math = %v, want 90.0", m.Radar.Math)
	}
	// Science: 0.785 -> 78.5
	if m.Radar.Science == nil || *m.Radar.Science != 78.5 {
		t.Errorf("radar.science = %v, want 78.5", m.Radar.Science)
	}
	// Coding: 64.0 -> 64.0
	if m.Radar.Coding == nil || *m.Radar.Coding != 64.0 {
		t.Errorf("radar.coding = %v, want 64.0", m.Radar.Coding)
	}
	// ContinualLearning: 0.82 -> 82.0
	if m.Radar.ContinualLearning == nil || *m.Radar.ContinualLearning != 82.0 {
		t.Errorf("radar.continual_learning = %v, want 82.0", m.Radar.ContinualLearning)
	}
	// Speed: mean(140/2=70, 100-200/20=90) = 80.0
	if m.Radar.Speed == nil || *m.Radar.Speed != 80.0 {
		t.Errorf("radar.speed = %v, want 80.0", m.Radar.Speed)
	}
	// Efficiency and Safety were NOT measured — MUST be nil / JSON null!
	if m.Radar.Efficiency != nil {
		t.Errorf("radar.efficiency = %v, want nil (unmeasured)", *m.Radar.Efficiency)
	}
	if m.Radar.Safety != nil {
		t.Errorf("radar.safety = %v, want nil (unmeasured)", *m.Radar.Safety)
	}
	if !strings.Contains(string(body), `"efficiency":null`) || !strings.Contains(string(body), `"safety":null`) {
		t.Errorf("expected explicit JSON null for unmeasured radar axes in: %s", body)
	}

	// Benchmark delta_pp vs baseline (78.5 - 72.0 = +6.5)
	gpqa, ok := m.Benchmarks["gpqa_diamond"]
	if !ok {
		t.Fatalf("missing gpqa_diamond benchmark on zen7-pro")
	}
	if gpqa.DeltaPP == nil || *gpqa.DeltaPP != 6.5 {
		t.Errorf("gpqa delta_pp = %v, want 6.5", gpqa.DeltaPP)
	}
	if !gpqa.Verified {
		t.Errorf("gpqa expected verified=true")
	}

	// Telemetry present when measured
	if m.Telemetry == nil || m.Telemetry.TokPerSec == nil || *m.Telemetry.TokPerSec != 140.0 {
		t.Errorf("unexpected telemetry: %+v", m.Telemetry)
	}

	// Shared memory banks linked on model detail
	if len(m.SharedMemoryBanks) == 0 {
		t.Errorf("expected shared_memory_banks refs on zen7-pro")
	}
}

func TestRunsPaginationAndCommonsEndpoints(t *testing.T) {
	opt := Options{
		Research: stubResearch{data: fixtureResearch()},
		Models:   stubModels{rows: fixtureCatalog()},
		Chain:    stubChain{snap: fixtureChain()},
	}
	app := mountTestApp(t, opt)

	// Paginate public runs 2 per page.
	st, b1 := doGET(t, app, "/v1/zoo/runs?limit=2")
	if st != http.StatusOK {
		t.Fatalf("runs page 1 status = %d", st)
	}
	var p1 RunsOut
	if err := json.Unmarshal(b1, &p1); err != nil {
		t.Fatalf("unmarshal p1: %v", err)
	}
	if len(p1.Data) != 2 || p1.NextCursor == "" || p1.Total < 4 {
		t.Fatalf("unexpected page 1: len=%d total=%d next=%q", len(p1.Data), p1.Total, p1.NextCursor)
	}

	st, b2 := doGET(t, app, "/v1/zoo/runs?limit=2&cursor="+p1.NextCursor)
	if st != http.StatusOK {
		t.Fatalf("runs page 2 status = %d", st)
	}
	var p2 RunsOut
	if err := json.Unmarshal(b2, &p2); err != nil {
		t.Fatalf("unmarshal p2: %v", err)
	}
	if len(p2.Data) == 0 || p2.Data[0].ID == p1.Data[0].ID {
		t.Fatalf("page 2 overlapped page 1: %+v", p2.Data)
	}

	// Invalid cursor -> 422.
	st, _ = doGET(t, app, "/v1/zoo/runs?cursor=not-valid")
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("invalid cursor status = %d, want 422", st)
	}

	// Unified Open Network Social Commons (/v1/zoo/commons + /v1/zoo/commons/:id)
	st, rawCommons := doGET(t, app, "/v1/zoo/commons")
	if st != http.StatusOK {
		t.Fatalf("commons status = %d: %s", st, rawCommons)
	}
	var commonsOut CommonsOut
	if err := json.Unmarshal(rawCommons, &commonsOut); err != nil {
		t.Fatalf("unmarshal commons: %v", err)
	}
	if commonsOut.Total == 0 {
		t.Fatalf("expected commons artifacts > 0")
	}
	for _, wantKind := range []string{ArtifactKindWeight, ArtifactKindMem, ArtifactKindAgent, ArtifactKindDataset, ArtifactKindStudy} {
		if commonsOut.ByKind[wantKind] == 0 {
			t.Errorf("expected at least 1 commons artifact of kind %q, got %+v", wantKind, commonsOut.ByKind)
		}
	}
	for _, a := range commonsOut.Data {
		if a.Scope != ScopeZooNetwork {
			t.Errorf("public commons artifact %q leaked scope %q", a.ID, a.Scope)
		}
		if a.PrivacyGuarantee != PrivacyGuaranteeOptIn {
			t.Errorf("commons artifact %q missing opt-in privacy guarantee", a.ID)
		}
	}

	// Single commons item lookup
	firstID := commonsOut.Data[0].ID
	st, rawItem := doGET(t, app, "/v1/zoo/commons/"+firstID)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/commons/%s status = %d: %s", firstID, st, rawItem)
	}

	// Single memory bank lookup (canonical mem-commons-episodic-v2 + backwards-compat alias)
	st, rawMBItem := doGET(t, app, "/v1/zoo/memory-banks/mem-commons-episodic-v2")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/memory-banks/mem-commons-episodic-v2 status = %d: %s", st, rawMBItem)
	}
	var mbItem MemoryBank
	if err := json.Unmarshal(rawMBItem, &mbItem); err != nil {
		t.Fatalf("unmarshal mem-commons-episodic-v2: %v", err)
	}
	if mbItem.Kind != MemoryKindMemEpisodic || mbItem.SchemaVersion != "mem.v2" {
		t.Fatalf("unexpected mem bank contract: kind=%q schema=%q", mbItem.Kind, mbItem.SchemaVersion)
	}
	st, _ = doGET(t, app, "/v1/zoo/memory-banks/hmem-commons-episodic-v2")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/memory-banks/hmem-commons-episodic-v2 compat alias status = %d, want 200", st)
	}

	// Federated honest spec_and_reference when no federated rounds recorded
	st, rawFed := doGET(t, app, "/v1/zoo/federated")
	if st != http.StatusOK {
		t.Fatalf("federated status = %d", st)
	}
	var fed FederatedOut
	if err := json.Unmarshal(rawFed, &fed); err != nil {
		t.Fatalf("unmarshal federated: %v", err)
	}
	if fed.Mode != "spec_and_reference" || fed.TotalRounds != 0 {
		t.Fatalf("expected honest spec_and_reference with 0 rounds, got %+v", fed)
	}
}

func TestChainTTLCacheAndResilientDegradation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"qchain": {"height": 2343, "tipHash": "0x48fe", "epoch": 1, "epochCommitmentRoot": "0x8e52"},
			"ha": {"height": 200, "head_hash": "f358", "state_root": "ea46504e", "public_state_hash": "29bc360d", "quorum_term": 702, "has_quorum": true, "committee_members_alive": 3, "quorum_threshold": 2, "kv": {"service": "kv", "epoch": 114, "owner_id": "node-1"}, "sql": {"service": "sql", "epoch": 177, "owner_id": "node-1"}},
			"committee": {"chains": [
				{"key": "zoo/mainnet", "brand": "zoo", "network": "mainnet", "networkId": 1, "chainId": 200200, "height": 512, "quorum": 4, "committeeSize": 5, "peersConnected": 4, "peersExpected": 4, "hasQuorum": true},
				{"key": "hanzo/mainnet", "brand": "hanzo", "network": "mainnet", "networkId": 1, "chainId": 36963, "height": 777, "quorum": 4, "committeeSize": 5, "peersConnected": 4, "peersExpected": 4, "hasQuorum": true}
			]}
		}`))
	}))
	defer srv.Close()

	cs := &cachedChainSource{
		url:        srv.URL,
		ttl:        15 * time.Second,
		httpClient: srv.Client(),
		now:        time.Now,
	}
	app := mountTestApp(t, Options{
		Research: stubResearch{data: fixtureResearch()},
		Models:   stubModels{rows: fixtureCatalog()},
		Chain:    cs,
	})

	// 1st call fetches live
	st, b1 := doGET(t, app, "/v1/zoo/chain")
	if st != http.StatusOK {
		t.Fatalf("chain 1st call status = %d: %s", st, b1)
	}
	var c1 ChainOut
	if err := json.Unmarshal(b1, &c1); err != nil {
		t.Fatalf("unmarshal chain: %v", err)
	}
	if c1.Status != "live" || c1.Cached || c1.ZooMainnet == nil || c1.ZooMainnet.ChainID != 200200 || c1.HanzoMainnet == nil || c1.HanzoMainnet.ChainID != 36963 {
		t.Fatalf("unexpected chain 1st response: %+v", c1)
	}
	if c1.Quasar == nil || c1.Quasar.KV == nil || c1.Quasar.SQL == nil || !c1.Quasar.HasQuorum {
		t.Fatalf("missing quasar HA fields: %+v", c1.Quasar)
	}
	if len(c1.PoAIAnchors) != 1 || c1.PoAIAnchors[0].ArtifactSHA != "deadbeef01" {
		t.Fatalf("unexpected PoAI anchors: %+v", c1.PoAIAnchors)
	}

	// 2nd call hits 15s TTL cache
	st, b2 := doGET(t, app, "/v1/zoo/chain")
	if st != http.StatusOK {
		t.Fatalf("chain 2nd call status = %d", st)
	}
	var c2 ChainOut
	_ = json.Unmarshal(b2, &c2)
	if !c2.Cached || hits.Load() != 1 {
		t.Fatalf("expected cached hit with 1 upstream request, got cached=%v hits=%d", c2.Cached, hits.Load())
	}

	// Degraded upstream resilience: timeouts/errors MUST NOT cause 500s!
	degradedApp := mountTestApp(t, Options{
		Research: stubResearch{err: errors.New("research peer timeout")},
		Models:   stubModels{err: errors.New("models timeout")},
		Chain:    stubChain{err: context.DeadlineExceeded},
	})
	for _, ep := range []string{"/v1/zoo/health", "/v1/zoo/overview", "/v1/zoo/models", "/v1/zoo/datasets", "/v1/zoo/runs", "/v1/zoo/federated", "/v1/zoo/chain", "/v1/zoo/memory-banks", "/v1/zoo/commons"} {
		st, body := doGET(t, degradedApp, ep)
		if st != http.StatusOK {
			t.Errorf("degraded %s returned %d (want graceful 200): %s", ep, st, body)
		}
	}
}

func TestFederatedLiveRoundsDatasetsAndFilters(t *testing.T) {
	data := fixtureResearch()
	data.Runs = append(data.Runs,
		researchRun{
			Project:       "zoo",
			ID:            "dso-zip-0410-round-01",
			Benchmark:     "dso_semantic_round",
			System:        "zoo-dso-7b",
			Study:         "zip-0410-dso",
			DatasetDigest: "sha256:fed001",
			Questions:     intPtr(100),
			Answered:      intPtr(100),
			When:          "2026-12-20T02:00:00Z",
			Ended:         "2026-12-20T02:30:00Z",
			Completion:    "complete",
			Visibility:    "public",
			DiscoveryKind: "confirmed_improvement",
			Measures:      []ZooMeasure{{Category: "all", Metric: "accuracy", Value: 0.84}},
		},
		researchRun{
			Project:       "zoo",
			ID:            "dso-zip-0410-round-02-byzantine",
			Benchmark:     "dso_semantic_round",
			System:        "zoo-dso-7b",
			Study:         "zip-0410-dso",
			Questions:     intPtr(100),
			Answered:      intPtr(100),
			When:          "2026-12-20T03:00:00Z",
			Ended:         "2026-12-20T03:10:00Z",
			Completion:    "complete",
			Visibility:    "public",
			DiscoveryKind: "contradicted_claim",
			Measures:      []ZooMeasure{{Category: "all", Metric: "accuracy", Value: 0.40}},
		},
	)
	app := mountTestApp(t, Options{
		Research: stubResearch{data: data},
		Models:   stubModels{rows: fixtureCatalog()},
		Chain:    stubChain{snap: fixtureChain()},
	})

	// Federated live_rounds with Byzantine verified + rejected receipts
	st, rawFed := doGET(t, app, "/v1/zoo/federated")
	if st != http.StatusOK {
		t.Fatalf("federated status = %d: %s", st, rawFed)
	}
	var fed FederatedOut
	if err := json.Unmarshal(rawFed, &fed); err != nil {
		t.Fatalf("unmarshal federated: %v", err)
	}
	if fed.Mode != "live_rounds" || fed.TotalRounds != 2 {
		t.Fatalf("expected live_rounds with 2 rounds, got %+v", fed)
	}
	if fed.Aggregation.VerifiedReceipts != 1 || fed.Aggregation.RejectedReceipts != 1 {
		t.Fatalf("unexpected aggregation receipts: %+v", fed.Aggregation)
	}

	// Datasets decontamination status & domain filter
	st, rawDS := doGET(t, app, "/v1/zoo/datasets")
	if st != http.StatusOK {
		t.Fatalf("datasets status = %d", st)
	}
	var dsOut DatasetsOut
	if err := json.Unmarshal(rawDS, &dsOut); err != nil {
		t.Fatalf("unmarshal datasets: %v", err)
	}
	dsByID := map[string]ZooDataset{}
	for _, d := range dsOut.Data {
		dsByID[d.ID] = d
	}
	if dsByID["gpqa_diamond"].DecontaminationStatus != "verified_clean" {
		t.Errorf("gpqa_diamond decontamination = %q, want verified_clean", dsByID["gpqa_diamond"].DecontaminationStatus)
	}
	if dsByID["contaminated_eval"].DecontaminationStatus != "flagged" {
		t.Errorf("contaminated_eval decontamination = %q, want flagged", dsByID["contaminated_eval"].DecontaminationStatus)
	}

	// Model family filter & 404 lookups
	st, rawZen7 := doGET(t, app, "/v1/zoo/models?family=Zen+7")
	if st != http.StatusOK {
		t.Fatalf("models family filter status = %d", st)
	}
	var zen7 ModelsOut
	_ = json.Unmarshal(rawZen7, &zen7)
	if zen7.Total != 1 || zen7.Data[0].ID != "zen7-pro" {
		t.Fatalf("unexpected Zen 7 filter result: %+v", zen7)
	}
	for _, missing := range []string{"/v1/zoo/models/does-not-exist", "/v1/zoo/memory-banks/does-not-exist", "/v1/zoo/commons/does-not-exist"} {
		st, _ := doGET(t, app, missing)
		if st != http.StatusNotFound {
			t.Errorf("%s status = %d, want 404", missing, st)
		}
	}

	// Commons kind filter: both canonical ?kind=mem and backwards-compat alias ?kind=hmem
	for _, qKind := range []string{"mem", "hmem"} {
		st, rawMem := doGET(t, app, "/v1/zoo/commons?kind="+qKind+"&compatible_model=zen7-pro")
		if st != http.StatusOK {
			t.Fatalf("commons kind=%s status = %d", qKind, st)
		}
		var memOut CommonsOut
		_ = json.Unmarshal(rawMem, &memOut)
		if memOut.Total == 0 {
			t.Fatalf("expected >=1 mem commons artifact for kind=%s compatible with zen7-pro", qKind)
		}
		for _, a := range memOut.Data {
			if a.Kind != ArtifactKindMem {
				t.Errorf("kind=%s returned %q, want %q", qKind, a.Kind, ArtifactKindMem)
			}
		}
	}

	// Memory banks kind filter: both mem_episodic and backwards-compat hmem_episodic
	for _, qKind := range []string{"mem_episodic", "hmem_episodic"} {
		st, rawMB := doGET(t, app, "/v1/zoo/memory-banks?kind="+qKind)
		if st != http.StatusOK {
			t.Fatalf("memory-banks kind=%s status = %d", qKind, st)
		}
		var mbOut MemoryBanksOut
		_ = json.Unmarshal(rawMB, &mbOut)
		if mbOut.Total == 0 {
			t.Fatalf("expected >=1 memory bank for kind=%s", qKind)
		}
		for _, b := range mbOut.Data {
			if b.Kind != MemoryKindMemEpisodic {
				t.Errorf("memory-banks kind=%s returned %q, want %q", qKind, b.Kind, MemoryKindMemEpisodic)
			}
		}
	}

	// Health reports ready upstreams
	st, rawHealth := doGET(t, app, "/v1/zoo/health")
	if st != http.StatusOK {
		t.Fatalf("health status = %d", st)
	}
	var h HealthOut
	_ = json.Unmarshal(rawHealth, &h)
	if !h.OK || h.Subsystem != "zoo" || h.Upstreams.Research.Status != "ready" || h.Upstreams.Models.Status != "ready" || h.Upstreams.Chain.Status != "ready" {
		t.Fatalf("unexpected health output: %+v", h)
	}
}
