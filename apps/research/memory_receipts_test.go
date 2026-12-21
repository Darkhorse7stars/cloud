package research

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/memproof"
)

func TestResearchVerifyInputChecksEmbeddedMemoryReceipts(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		quietDelivery(t)
		app := mountThread(t)

		signer, err := memproof.NewSigner(nil)
		if err != nil {
			t.Fatalf("NewSigner: %v", err)
		}
		validRcpt := memproof.RecallReceipt{
			ReceiptID: "mrcpt-res-1",
			Tenant:    "acme",
			SessionID: "sess-res-1",
			QueryHash: memproof.HashQuery("gpqa diamond priors"),
			Hits: []memproof.RecallHit{
				{MemoryID: "mem-a", CommitHash: "hash-a", Rank: 1, Score: 0.91},
				{MemoryID: "mem-b", CommitHash: "hash-b", Rank: 2, Score: 0.77},
			},
			Timestamp: "2026-12-21T19:35:00Z",
		}
		if err := memproof.SignRecallReceipt(signer, &validRcpt); err != nil {
			t.Fatalf("SignRecallReceipt: %v", err)
		}
		tamperedRcpt := validRcpt
		tamperedRcpt.ReceiptID = "mrcpt-res-bad"
		tamperedRcpt.Hits = []memproof.RecallHit{{MemoryID: "mem-a", CommitHash: "poisoned", Rank: 1, Score: 0.91}}

		raw, _ := json.Marshal(map[string]any{
			"schema":          "hanzo-run-receipt/v1",
			"run_id":          "run-mem-verify",
			"role":            "report",
			"memory_receipts": []memproof.RecallReceipt{validRcpt, tamperedRcpt},
		})
		st, err := storeFor(mountedStores, "acme")
		if err != nil {
			t.Fatalf("storeFor: %v", err)
		}
		hash, err := mountedOps.fileMadeByEval(context.Background(), st, proj, harnessSubject,
			ResearchArtifact{Kind: "result", ArtifactID: "receipt-run-mem-verify", MediaType: "application/json"}, raw, nil)
		if err != nil {
			t.Fatalf("fileMadeByEval: %v", err)
		}

		ref := "sha256:" + hash
		code, out := asWith(t, app, "key", http.MethodPost, "/v1/research/verify-input", map[string]any{
			"receipts": []string{ref},
		}, inProject)
		if code != http.StatusOK {
			t.Fatalf("verify-input: %d %v", code, out)
		}
		mp, _ := out["memory_provenance"].(map[string]any)
		proofs, _ := mp[ref].([]any)
		if len(proofs) != 2 {
			t.Fatalf("expected 2 memory provenance proofs, got %v", out["memory_provenance"])
		}
		p0 := proofs[0].(map[string]any)
		p1 := proofs[1].(map[string]any)
		if p0["valid"] != true || p0["receipt_id"] != "mrcpt-res-1" || p0["algorithm"] != memproof.Algorithm {
			t.Fatalf("expected first memory receipt to verify, got %v", p0)
		}
		order, _ := p0["commit_order"].([]any)
		if len(order) != 2 || order[0] != "mem-a@hash-a" || order[1] != "mem-b@hash-b" {
			t.Fatalf("expected exact commit_order, got %v", p0["commit_order"])
		}
		if p1["valid"] != false || p1["error"] == "" {
			t.Fatalf("expected second tampered memory receipt to fail verification, got %v", p1)
		}
	})
}
