package science

import (
	"fmt"
	"slices"

	"hanzo.ai/cloud/sdk/memproof"
)

// validateOperationMemoryReceipts verifies every attached Pure-PQ ML-DSA-65
// recall receipt fail-closed before a Science operation is recorded.
func validateOperationMemoryReceipts(receipts []memproof.RecallReceipt) error {
	for i, r := range receipts {
		if err := memproof.VerifyRecallReceipt(r, ""); err != nil {
			return fmt.Errorf("memory_receipts[%d] (%s) failed ML-DSA-65 verification: %w", i, r.ReceiptID, err)
		}
	}
	return nil
}

// collectLineageMemoryProvenance aggregates verified recall receipt IDs and the
// ordered memory_id@commit_hash commits observed across all operations in a run.
func collectLineageMemoryProvenance(opsList []Operation) (receiptIDs []string, commits []string) {
	receiptIDs = []string{}
	commits = []string{}
	for _, op := range opsList {
		for _, r := range op.MemoryReceipts {
			if r.ReceiptID != "" && !slices.Contains(receiptIDs, r.ReceiptID) {
				receiptIDs = append(receiptIDs, r.ReceiptID)
			}
			for _, ref := range memproof.CommitOrder(r) {
				if ref != "" && !slices.Contains(commits, ref) {
					commits = append(commits, ref)
				}
			}
		}
	}
	return receiptIDs, commits
}
