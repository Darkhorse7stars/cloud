package research

import (
	"encoding/json"

	"hanzo.ai/cloud/sdk/memproof"
)

// MemoryReceiptProof reports the independent Pure-PQ ML-DSA-65 verification
// result of one memory recall receipt embedded in a filed research run receipt.
type MemoryReceiptProof struct {
	// ReceiptID uniquely identifies the verified recall receipt.
	ReceiptID string `json:"receipt_id"`
	// Digest is the canonical SHA-256 recall digest over query_hash, ordered hits, timestamp, tenant, and session_id.
	Digest string `json:"digest,omitempty"`
	// Algorithm is the cryptographic signature algorithm ("ML-DSA-65").
	Algorithm string `json:"algorithm,omitempty"`
	// KeyID is the signer's mldsa65 fingerprint.
	KeyID string `json:"key_id,omitempty"`
	// SessionID is the agent session bound inside the receipt, if any.
	SessionID string `json:"session_id,omitempty"`
	// CommitOrder lists the exact ordered memory_id@commit_hash sequence the run observed.
	CommitOrder []string `json:"commit_order,omitempty"`
	// Valid is true when the canonical digest and ML-DSA-65 signature both verify.
	Valid bool `json:"valid"`
	// Error explains why verification failed when Valid is false.
	Error string `json:"error,omitempty"`
}

// verifyEmbeddedMemoryReceipts inspects a filed run receipt JSON for an optional
// "memory_receipts" array of Pure-PQ ML-DSA-65 recall receipts and cryptographically
// verifies every entry.
func verifyEmbeddedMemoryReceipts(raw json.RawMessage) ([]MemoryReceiptProof, bool) {
	var envelope struct {
		MemoryReceipts []memproof.RecallReceipt `json:"memory_receipts"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.MemoryReceipts) == 0 {
		return nil, false
	}
	proofs := make([]MemoryReceiptProof, 0, len(envelope.MemoryReceipts))
	for _, r := range envelope.MemoryReceipts {
		verr := memproof.VerifyRecallReceipt(r, "")
		p := MemoryReceiptProof{
			ReceiptID:   r.ReceiptID,
			Digest:      r.Digest,
			Algorithm:   r.SignatureAlg,
			KeyID:       r.KeyID,
			SessionID:   r.SessionID,
			CommitOrder: memproof.CommitOrder(r),
			Valid:       verr == nil,
		}
		if verr != nil {
			p.Error = verr.Error()
		}
		proofs = append(proofs, p)
	}
	return proofs, true
}
