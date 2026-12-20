package research

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestResearchSnapshotVisibilityEnforcement(t *testing.T) {
	base := cloud.Base{DataDir: t.TempDir(), Log: luxlog.New("test")}
	stores := cloud.NewOrgStore(base, "research", openStore)
	t.Cleanup(func() { _ = stores.CloseAll() })

	st, err := storeFor(stores, "hanzo")
	if err != nil {
		t.Fatalf("open hanzo store: %v", err)
	}
	ctx := context.Background()
	q := 10
	if _, err := st.putStudies(ctx, "default", []Study{
		{ID: "pub-study", Title: "Public Study", Question: "Q1"},
		{ID: "satori-m0-latent-ttt", Title: "Private Satori Study", Question: "Q2"},
	}); err != nil {
		t.Fatalf("putStudies: %v", err)
	}
	if _, err := st.putRuns(ctx, "default", []Run{
		{ID: "pub-run-1", Benchmark: "gpqa_diamond", System: "zen7-pro", Study: "pub-study", Questions: &q, Answered: &q, Ended: "2026-12-20T01:00:00Z"},
		{ID: "priv-satori-1", Benchmark: "satori_ttt", System: "satori-m0", Study: "satori-m0-latent-ttt", Questions: &q, Answered: &q, Ended: "2026-12-20T01:00:00Z"},
	}); err != nil {
		t.Fatalf("putRuns: %v", err)
	}
	pub := "public"
	if _, err := st.setGrant(ctx, "default", "run", "pub-run-1", &pub, nil, nil, true); err != nil {
		t.Fatalf("setGrant public: %v", err)
	}

	o := ops{s: &cloud.Service[state]{Base: base, State: state{stores: stores}}}

	// 1. Public snapshot returns ONLY pub-run-1 and pub-study.
	snap, err := o.snapshot(ctx, &client.ResearchSnapshotIn{Org: "hanzo", IncludePrivate: false})
	if err != nil {
		t.Fatalf("public snapshot failed: %v", err)
	}
	var pubRuns []Run
	if err := json.Unmarshal(snap.Runs, &pubRuns); err != nil {
		t.Fatalf("unmarshal pub runs: %v", err)
	}
	if len(pubRuns) != 1 || pubRuns[0].ID != "pub-run-1" {
		t.Fatalf("public snapshot runs = %+v, want only pub-run-1", pubRuns)
	}
	var pubStudies []Study
	_ = json.Unmarshal(snap.Studies, &pubStudies)
	if len(pubStudies) != 1 || pubStudies[0].ID != "pub-study" {
		t.Fatalf("public snapshot studies = %+v, want only pub-study", pubStudies)
	}

	// 2. Unauthenticated IncludePrivate MUST fail closed 403.
	if _, err := o.snapshot(ctx, &client.ResearchSnapshotIn{Org: "hanzo", IncludePrivate: true}); err == nil {
		t.Fatalf("expected 403 for unauthenticated IncludePrivate")
	} else if he, ok := err.(*zip.HTTPError); !ok || he.Status != http.StatusForbidden {
		t.Fatalf("expected 403 HTTPError, got %v", err)
	}

	// 3. SuperAdmin IncludePrivate sees both runs and both studies.
	superCtx := zip.WithCaller(ctx, zip.Caller{Org: "hanzo", User: "admin-1", Admin: true})
	privSnap, err := o.snapshot(superCtx, &client.ResearchSnapshotIn{Org: "hanzo", IncludePrivate: true})
	if err != nil {
		t.Fatalf("super snapshot failed: %v", err)
	}
	var allRuns []Run
	_ = json.Unmarshal(privSnap.Runs, &allRuns)
	if len(allRuns) != 2 {
		t.Fatalf("super snapshot runs = %d, want 2", len(allRuns))
	}
	var allStudies []Study
	_ = json.Unmarshal(privSnap.Studies, &allStudies)
	if len(allStudies) != 2 {
		t.Fatalf("super snapshot studies = %d, want 2", len(allStudies))
	}

	// 4. Non-existent org returns empty snapshot without minting a store.
	emptySnap, err := o.snapshot(ctx, &client.ResearchSnapshotIn{Org: "nonexistent-org", IncludePrivate: false})
	if err != nil {
		t.Fatalf("nonexistent org snapshot failed: %v", err)
	}
	if string(emptySnap.Runs) != "[]" {
		t.Fatalf("expected empty runs for nonexistent org, got %s", emptySnap.Runs)
	}
	ns, _ := principal.OrgNamespace("nonexistent-org", "")
	if stores.Has(ns) {
		t.Fatalf("public snapshot minted a store for nonexistent org")
	}
}
