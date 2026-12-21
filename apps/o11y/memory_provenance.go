// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"encoding/json"
	"strings"

	"hanzo.ai/cloud/sdk/memproof"
)

// Canonical OTel / Hanzo AI observability attribute keys carrying verified
// Pure-PQ ML-DSA-65 memory recall & injection provenance onto event.span.
const (
	AttrMemoryReceiptID     = "gen_ai.hanzo.memory.receipt_id"
	AttrMemoryReceiptDigest = "gen_ai.hanzo.memory.receipt_digest"
	AttrMemoryQueryHash     = "gen_ai.hanzo.memory.query_hash"
	AttrMemoryCommits       = "gen_ai.hanzo.memory.commits"
	AttrMemorySignatureAlg  = "gen_ai.hanzo.memory.signature_alg"
	AttrMemoryKeyID         = "gen_ai.hanzo.memory.key_id"
	AttrMemoryVerified      = "gen_ai.hanzo.memory.verified"
	AttrMemoryVerifyError   = "gen_ai.hanzo.memory.verify_error"
	AttrMemoryReceiptJSON   = "gen_ai.hanzo.memory.receipt_json"
)

// MemoryProvenanceAttrs verifies a Pure-PQ ML-DSA-65 Signed Recall Receipt and
// renders the canonical event.span attributes linking an AI trace to the exact
// memory commits and order it saw. Fails closed if the receipt is invalid.
func MemoryProvenanceAttrs(r memproof.RecallReceipt, expectedPubKey string) (map[string]string, error) {
	if err := memproof.VerifyRecallReceipt(r, expectedPubKey); err != nil {
		return nil, err
	}
	attrs := map[string]string{
		AttrMemoryReceiptID:     r.ReceiptID,
		AttrMemoryReceiptDigest: r.Digest,
		AttrMemoryQueryHash:     r.QueryHash,
		AttrMemoryCommits:       strings.Join(memproof.CommitOrder(r), ","),
		AttrMemorySignatureAlg:  r.SignatureAlg,
		AttrMemoryKeyID:         r.KeyID,
		AttrMemoryVerified:      "true",
	}
	if r.SessionID != "" {
		attrs["session.id"] = r.SessionID
	}
	return attrs, nil
}

// verifyMemoryProvenanceAttrs independently verifies any embedded ML-DSA-65
// recall receipt on an incoming span before it lands on event.span. Never
// trusts a client-supplied gen_ai.hanzo.memory.verified claim.
func verifyMemoryProvenanceAttrs(attrs map[string]string) {
	raw, hasReceipt := attrs[AttrMemoryReceiptJSON]
	// Always drop the raw JSON payload after verification so span maps stay compact.
	delete(attrs, AttrMemoryReceiptJSON)
	// Strip any client-claimed verification flag before checking cryptographically.
	delete(attrs, AttrMemoryVerified)
	delete(attrs, AttrMemoryVerifyError)
	if !hasReceipt || strings.TrimSpace(raw) == "" {
		return
	}

	var rcpt memproof.RecallReceipt
	if err := json.Unmarshal([]byte(raw), &rcpt); err != nil {
		attrs[AttrMemoryVerified] = "false"
		attrs[AttrMemoryVerifyError] = "invalid recall receipt JSON"
		return
	}
	verified, err := MemoryProvenanceAttrs(rcpt, "")
	if err != nil {
		attrs[AttrMemoryReceiptID] = rcpt.ReceiptID
		attrs[AttrMemoryVerified] = "false"
		attrs[AttrMemoryVerifyError] = err.Error()
		return
	}
	for k, v := range verified {
		if k == "session.id" && attrs[k] != "" {
			continue
		}
		attrs[k] = v
	}
}
