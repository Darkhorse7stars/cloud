package science

import (
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/memproof"
)

func TestScienceOperationVerifiesMemoryRecallReceiptsAndLineage(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountScience(t)
		signer, err := memproof.NewSigner(nil)
		if err != nil {
			t.Fatalf("NewSigner: %v", err)
		}

		rcpt := memproof.RecallReceipt{
			ReceiptID: "mrcpt-sci-1",
			Tenant:    "acme",
			SessionID: "sess-sci-1",
			QueryHash: memproof.HashQuery("eval benchmark protocol"),
			Hits: []memproof.RecallHit{
				{MemoryID: "mem-proto", CommitHash: "c001", Rank: 1, Score: 0.99},
				{MemoryID: "mem-guard", CommitHash: "c002", Rank: 2, Score: 0.88},
			},
			Timestamp: "2026-12-21T19:30:00Z",
		}
		if err := memproof.SignRecallReceipt(signer, &rcpt); err != nil {
			t.Fatalf("SignRecallReceipt: %v", err)
		}

		// 1. Tampered recall receipt is rejected fail-closed with 422.
		bad := rcpt
		bad.Hits = []memproof.RecallHit{{MemoryID: "mem-proto", CommitHash: "tampered", Rank: 1, Score: 0.99}}
		code, resp := do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
			"kind":           "execute",
			"surface":        "/v1/eval",
			"runRef":         map[string]any{"runId": "run-mem-bad"},
			"memoryReceipts": []memproof.RecallReceipt{bad},
		})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for tampered memory recall receipt, got %d %v", code, resp)
		}

		// 2. Valid ML-DSA-65 recall receipt lands and surfaces exact commit order in run lineage.
		code, resp = do(t, app, http.MethodPost, "/v1/science/operations", "acme", "", map[string]any{
			"kind":           "execute",
			"surface":        "/v1/eval",
			"runRef":         map[string]any{"runId": "run-mem-ok", "traceId": "trace-sci-1"},
			"memoryReceipts": []memproof.RecallReceipt{rcpt},
		})
		if code != http.StatusCreated {
			t.Fatalf("expected 201 for valid memory recall receipt, got %d %v", code, resp)
		}

		code, lin := do(t, app, http.MethodGet, "/v1/science/runs/run-mem-ok", "acme", "", nil)
		if code != http.StatusOK {
			t.Fatalf("get run lineage: %d %v", code, lin)
		}
		rids, _ := lin["memoryReceiptIds"].([]any)
		commits, _ := lin["memoryCommits"].([]any)
		if len(rids) != 1 || rids[0] != "mrcpt-sci-1" {
			t.Fatalf("expected memoryReceiptIds=[mrcpt-sci-1], got %v", lin["memoryReceiptIds"])
		}
		if len(commits) != 2 || commits[0] != "mem-proto@c001" || commits[1] != "mem-guard@c002" {
			t.Fatalf("expected exact commit order [mem-proto@c001 mem-guard@c002], got %v", lin["memoryCommits"])
		}
	})
}
