package o11y

import (
	"encoding/json"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/event"
	"hanzo.ai/cloud/sdk/memproof"
	"hanzo.ai/o11y/pkg/types/llmobstypes"
)

func TestSpanRowVerifiesPurePQMemoryRecallProvenance(t *testing.T) {
	signer, err := memproof.NewSigner(nil)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	rcpt := memproof.RecallReceipt{
		ReceiptID: "mrcpt-1",
		Tenant:    "acme",
		SessionID: "sess-o11y-1",
		QueryHash: memproof.HashQuery("rotate signing key"),
		Hits: []memproof.RecallHit{
			{MemoryID: "mem-1", CommitHash: "aaa111", Rank: 1, Score: 0.95},
			{MemoryID: "mem-2", CommitHash: "bbb222", Rank: 2, Score: 0.80},
		},
		Timestamp: "2026-12-21T19:00:00Z",
	}
	if err := memproof.SignRecallReceipt(signer, &rcpt); err != nil {
		t.Fatalf("SignRecallReceipt: %v", err)
	}
	rawReceipt, _ := json.Marshal(rcpt)

	// 1. Valid ML-DSA-65 recall receipt projects onto event.span as verified=true with exact commit order.
	sp := event.SpanEvent{
		MessageID: "m-mem-1",
		Time:      time.Unix(1700000000, 0).UTC(),
		Name:      "memory_recall",
		TraceID:   "trace-mem-1",
		SpanID:    "span-mem-1",
		Product:   "knowledge",
		Properties: map[string]any{
			llmobstypes.GenAISystem: "hanzo.memory",
			AttrMemoryReceiptJSON:   string(rawReceipt),
		},
	}
	row, ok := spanRow("acme", sp)
	if !ok {
		t.Fatal("expected hanzo.memory span to project")
	}
	attrs := spanCol(t, row, "attributes").(map[string]string)
	if attrs[AttrMemoryVerified] != "true" {
		t.Fatalf("expected verified=true, got %+v", attrs)
	}
	if attrs[AttrMemoryCommits] != "mem-1@aaa111,mem-2@bbb222" {
		t.Fatalf("expected exact commit order, got %q", attrs[AttrMemoryCommits])
	}
	if attrs[AttrMemorySignatureAlg] != memproof.Algorithm || attrs[AttrMemoryReceiptID] != "mrcpt-1" {
		t.Fatalf("unexpected signature/id attrs: %+v", attrs)
	}
	if _, hasRaw := attrs[AttrMemoryReceiptJSON]; hasRaw {
		t.Fatal("raw receipt_json must be stripped after verification")
	}

	// 2. Tampered recall receipt fails closed with verified=false.
	tampered := rcpt
	tampered.Hits = []memproof.RecallHit{{MemoryID: "mem-1", CommitHash: "poisoned", Rank: 1, Score: 0.95}}
	rawTampered, _ := json.Marshal(tampered)
	spTampered := sp
	spTampered.Properties = map[string]any{
		llmobstypes.GenAISystem: "hanzo.memory",
		AttrMemoryVerified:      "true", // client spoof attempt
		AttrMemoryReceiptJSON:   string(rawTampered),
	}
	row2, ok := spanRow("acme", spTampered)
	if !ok {
		t.Fatal("expected span row")
	}
	attrs2 := spanCol(t, row2, "attributes").(map[string]string)
	if attrs2[AttrMemoryVerified] != "false" || attrs2[AttrMemoryVerifyError] == "" {
		t.Fatalf("expected tampered receipt to fail closed with verified=false, got %+v", attrs2)
	}

	// 3. Client spoofing verified=true without a receipt is stripped.
	spSpoof := sp
	spSpoof.Properties = map[string]any{
		llmobstypes.GenAISystem: "hanzo.memory",
		AttrMemoryVerified:      "true",
	}
	row3, _ := spanRow("acme", spSpoof)
	attrs3 := spanCol(t, row3, "attributes").(map[string]string)
	if _, exists := attrs3[AttrMemoryVerified]; exists {
		t.Fatalf("spoofed verified flag without receipt must be stripped: %+v", attrs3)
	}
}
