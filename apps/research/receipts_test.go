package research

// These tests read the ledger the way a verifier does: the run receipts it holds,
// and the one call that answers a receipt's hypothesis registration, the runs that
// have looked at its benchmark and the receipts its lineages cite.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// fileReceipt files a run receipt and answers its content address. A receipt of
// this ledger's schema is made by the server, as the scored-run op makes it; the
// artifact door refuses one. Anything else a harness writes goes through the door.
func fileReceipt(t *testing.T, app *zip.App, run, schema string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"schema": schema, "run_id": run, "role": "report"})
	if strings.HasPrefix(schema, "hanzo-run-receipt/") {
		st, err := storeFor(mountedStores, "acme")
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		hash, err := mountedOps.fileMadeByEval(context.Background(), st, proj, harnessSubject,
			ResearchArtifact{Kind: "result", ArtifactID: "receipt-" + run, MediaType: "application/json"}, raw, nil)
		if err != nil {
			t.Fatalf("receipt %s: %v", run, err)
		}
		return hash
	}
	code, out := asWith(t, app, "harness", "POST", "/v1/research/artifacts", ResearchArtifact{
		Kind: "result", ArtifactID: "receipt-" + run, MediaType: "application/json", Content: base64.StdEncoding.EncodeToString(raw),
	}, inProject)
	if code != http.StatusOK {
		t.Fatalf("receipt %s: %d %v", run, code, out)
	}
	if _, has := out["rolled_up"]; has {
		t.Errorf("an artifact answered before its projection and cannot say it was made: %v", out)
	}
	return out["sha256"].(string)
}

func TestTheLedgerAnswersWhatAVerifierAsks(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)
		studyAndRuns(t, app, runOf("r1", "art-r1", 78, 92))
		hid := fixtureHypothesisID(fixtureGate, fixtureDataset)

		mine := fileReceipt(t, app, "r1", "hanzo-run-receipt/v1")
		fileReceipt(t, app, "not-a-receipt", "somebody-elses/v1")
		if code, out := asWith(t, app, "harness", "POST", "/v1/research/artifacts", ResearchArtifact{Kind: "snapshot", Content: base64.StdEncoding.EncodeToString([]byte("png"))}, inProject); code != http.StatusOK {
			t.Fatalf("snapshot: %d %v", code, out)
		}

		// The listing holds the receipt and nothing that merely resembles one.
		code, out := asWith(t, app, "key", "GET", "/v1/research/receipts", nil, inProject)
		if code != http.StatusOK || out["total"].(float64) != 1 {
			t.Fatalf("receipts: %d %v, want the one receipt", code, out)
		}
		row := rows(out)[0]
		if row["sha256"] != mine || row["ref"] != "sha256:"+mine || row["run"] != "r1" || row["schema"] != "hanzo-run-receipt/v1" || row["artifact_id"] != "receipt-r1" {
			t.Errorf("receipt row = %v", row)
		}
		for q, want := range map[string]int{"?run=r1": 1, "?run=other": 0, "?sha256=sha256:" + mine: 1, "?sha256=" + mine: 1, "?sha256=" + sha([]byte("nope")): 0, "?since=99999999999": 0} {
			if code, out := asWith(t, app, "key", "GET", "/v1/research/receipts"+q, nil, inProject); code != http.StatusOK || int(out["total"].(float64)) != want {
				t.Errorf("receipts%s: %d %v, want %d", q, code, out, want)
			}
		}
		elsewhere := func(r *http.Request) { r.Header.Set("X-Project-Id", "other-project") }
		if code, out := asWith(t, app, "key", "GET", "/v1/research/receipts", nil, elsewhere); code != http.StatusOK || out["total"].(float64) != 0 {
			t.Errorf("another project's receipts: %d %v, want none", code, out)
		}

		// A retracted run still counts as a look at the benchmark.
		ghost := runOf("ghost", "art-ghost", 78, 92)
		ghost.Candidate = ""
		fileRuns(t, app, ghost)
		ghost.Revision = "retracted"
		fileRuns(t, app, ghost)

		code, out = asWith(t, app, "key", "POST", "/v1/research/verify-input", map[string]any{
			"hypothesis_id": hid, "benchmark": "held-out", "receipts": []string{"sha256:" + mine, sha([]byte("never filed"))},
		}, inProject)
		if code != http.StatusOK {
			t.Fatalf("verify-input: %d %v", code, out)
		}
		listed := func() map[string]any {
			_, hs := asWith(t, app, "key", "GET", "/v1/research/hypotheses?id="+hid, nil, inProject)
			return rows(hs)[0]
		}()
		hyp := out["hypotheses"].(map[string]any)[hid].(map[string]any)
		for _, f := range []string{"registered_at", "proposer", "seq"} {
			if hyp[f] == nil || hyp[f] != listed[f] {
				t.Errorf("hypothesis %s = %v, want the registration's %v", f, hyp[f], listed[f])
			}
		}
		if refs, _ := hyp["dataset_refs"].([]any); len(refs) != 1 || refs[0] != fixtureDataset {
			t.Errorf("hypothesis dataset_refs = %v, want [%s]", hyp["dataset_refs"], fixtureDataset)
		}
		touched := map[string]bool{}
		for _, tc := range out["reports"].(map[string]any)["held-out"].([]any) {
			m := tc.(map[string]any)
			if v, has := m["items"]; !has || v != nil {
				t.Errorf("touch %v: items must be present and null, a look at all of them", m)
			}
			touched[m["run"].(string)] = true
		}
		for _, id := range []string{"base", "r1", "r1-repl", "ghost"} {
			if !touched[id] {
				t.Errorf("run %s looked at the benchmark and is not in reports: %v", id, out["reports"])
			}
		}
		got := out["receipts"].(map[string]any)
		if len(got) != 1 || got["sha256:"+mine].(map[string]any)["run_id"] != "r1" {
			t.Errorf("receipts = %v, want the filed receipt under the address as asked", got)
		}

		// What was not asked has no section, and what is not held has no key.
		code, out = asWith(t, app, "key", "POST", "/v1/research/verify-input", map[string]any{"hypothesis_id": "sha256:" + sha([]byte("unregistered")), "benchmark": "never-run"}, inProject)
		if code != http.StatusOK {
			t.Fatalf("verify-input: %d %v", code, out)
		}
		if _, has := out["receipts"]; has {
			t.Errorf("a section nobody asked about: %v", out)
		}
		if hs, has := out["hypotheses"].(map[string]any); !has || len(hs) != 0 {
			t.Errorf("an unregistered hypothesis: %v, want an empty section", out["hypotheses"])
		}
		if rs, has := out["reports"].(map[string]any)["never-run"].([]any); !has || len(rs) != 0 {
			t.Errorf("a benchmark nobody ran: %v, want an empty list", out["reports"])
		}
		if code, out := asWith(t, app, "key", "POST", "/v1/research/verify-input", map[string]any{}, inProject); code != http.StatusOK || len(out) != 0 {
			t.Errorf("asking nothing: %d %v, want nothing", code, out)
		}
		elsewhereRead := map[string]any{"hypothesis_id": hid, "receipts": []string{mine}}
		if code, out := asWith(t, app, "key", "POST", "/v1/research/verify-input", elsewhereRead, elsewhere); code != http.StatusOK || len(out["hypotheses"].(map[string]any)) != 0 || len(out["receipts"].(map[string]any)) != 0 {
			t.Errorf("another project's hypothesis and receipts: %d %v, want none", code, out)
		}
	})
}

// The two ledger routes are in the published document, typed, with the shapes a
// verifier reads described.
func TestTheLedgerRoutesArePublished(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)
		doc, err := spec.Of(app, spec.Info{Title: "research", Version: "v1"})
		if err != nil {
			t.Fatalf("spec: %v", err)
		}
		reg, err := spec.Typed(app)
		if err != nil {
			t.Fatalf("typed: %v", err)
		}
		for path, method := range map[string]string{"/v1/research/receipts": "get", "/v1/research/verify-input": "post"} {
			if _, ok := doc.Paths[path][method]; !ok {
				t.Errorf("%s %s is not in the published document", method, path)
			}
			if _, ok := reg.Ops[strings.ToUpper(method)+" "+path]; !ok {
				t.Errorf("%s %s is not a typed op", method, path)
			}
		}
	})
}
