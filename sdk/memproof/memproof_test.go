package memproof

import (
	"errors"
	"strings"
	"testing"
)

func TestSignerMLDSA65RoundTripAndTamper(t *testing.T) {
	s1, err := DeriveOrgSigner([]byte("master-test-seed"), "acme")
	if err != nil {
		t.Fatalf("DeriveOrgSigner: %v", err)
	}
	s2, err := DeriveOrgSigner([]byte("master-test-seed"), "acme")
	if err != nil {
		t.Fatalf("DeriveOrgSigner repeat: %v", err)
	}
	if s1.KeyID != s2.KeyID || s1.PublicKeyB64 != s2.PublicKeyB64 {
		t.Fatalf("deterministic derivation diverged: %s vs %s", s1.KeyID, s2.KeyID)
	}
	other, err := DeriveOrgSigner([]byte("master-test-seed"), "globex")
	if err != nil {
		t.Fatalf("DeriveOrgSigner globex: %v", err)
	}
	if s1.KeyID == other.KeyID {
		t.Fatal("distinct orgs must derive distinct ML-DSA-65 keys")
	}

	msg := []byte("memory-commit-digest-abc123")
	sig, err := s1.Sign(ContextAudit, msg)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := Verify(s1.PublicKeyB64, ContextAudit, msg, sig); err != nil {
		t.Fatalf("Verify valid: %v", err)
	}
	if err := Verify(s1.PublicKeyB64, ContextRecall, msg, sig); err == nil {
		t.Fatal("Verify must reject wrong FIPS 204 domain context")
	}
	if err := Verify(other.PublicKeyB64, ContextAudit, msg, sig); err == nil {
		t.Fatal("Verify must reject wrong public key")
	}
	if err := Verify(s1.PublicKeyB64, ContextAudit, []byte("tampered"), sig); err == nil {
		t.Fatal("Verify must reject tampered message")
	}
}

func TestAuditChainSignVerifyAndTamperDetection(t *testing.T) {
	signer, err := NewSigner(nil)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	e1 := AuditEntry{
		ID: "aud-1", MemoryID: "mem-1", Seq: 1, Operation: "create",
		CommitHash: "aaa", Actor: "alice", Timestamp: "2026-12-21T00:00:01Z", PayloadHash: "p1",
	}
	if err := SignAuditEntry(signer, GenesisHash, &e1); err != nil {
		t.Fatalf("SignAuditEntry 1: %v", err)
	}
	e2 := AuditEntry{
		ID: "aud-2", MemoryID: "mem-1", Seq: 2, Operation: "update",
		CommitHash: "bbb", Actor: "alice", Timestamp: "2026-12-21T00:00:02Z", PayloadHash: "p2",
	}
	if err := SignAuditEntry(signer, e1.EntryHash, &e2); err != nil {
		t.Fatalf("SignAuditEntry 2: %v", err)
	}

	if err := VerifyAuditChain([]AuditEntry{e1, e2}); err != nil {
		t.Fatalf("VerifyAuditChain valid: %v", err)
	}

	// Tampering payload breaks entry_hash.
	tampered := e2
	tampered.Actor = "mallory"
	if err := VerifyAuditChain([]AuditEntry{e1, tampered}); err == nil {
		t.Fatal("expected VerifyAuditChain to reject tampered actor")
	}

	// Broken link fails closed.
	broken := e2
	broken.PrevEntryHash = GenesisHash
	if err := VerifyAuditChain([]AuditEntry{e1, broken}); err == nil {
		t.Fatal("expected VerifyAuditChain to reject broken prev_entry_hash")
	}

	// Tampered signature fails closed.
	badSig := e2
	badSig.Signature = "AAAA" + badSig.Signature[4:]
	if err := VerifyAuditChain([]AuditEntry{e1, badSig}); err == nil {
		t.Fatal("expected VerifyAuditChain to reject corrupted ML-DSA-65 signature")
	}
}

func TestRecallReceiptSignVerifyAndTamperDetection(t *testing.T) {
	signer, err := NewSigner(nil)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	r := RecallReceipt{
		ReceiptID: "rcpt-1",
		Tenant:    "acme",
		SessionID: "sess-42",
		QueryHash: HashQuery("how do we rotate signing keys"),
		Hits: []RecallHit{
			{MemoryID: "mem-a", CommitHash: "c111", Rank: 1, Score: 0.942},
			{MemoryID: "mem-b", CommitHash: "c222", Rank: 2, Score: 0.815},
		},
		Timestamp: "2026-12-21T12:00:00Z",
	}
	if err := SignRecallReceipt(signer, &r); err != nil {
		t.Fatalf("SignRecallReceipt: %v", err)
	}
	if err := VerifyRecallReceipt(r, signer.PublicKeyB64); err != nil {
		t.Fatalf("VerifyRecallReceipt valid: %v", err)
	}

	// Reordering hits must fail digest verification.
	reordered := r
	reordered.Hits = []RecallHit{r.Hits[1], r.Hits[0]}
	if err := VerifyRecallReceipt(reordered, ""); err == nil {
		t.Fatal("expected reordered hits to fail recall receipt verification")
	}

	// Mutating commit_hash must fail.
	badCommit := r
	badCommit.Hits = []RecallHit{{MemoryID: "mem-a", CommitHash: "poisoned", Rank: 1, Score: 0.942}, r.Hits[1]}
	if err := VerifyRecallReceipt(badCommit, ""); err == nil {
		t.Fatal("expected mutated commit_hash to fail verification")
	}

	// Mutating session_id must fail.
	badSess := r
	badSess.SessionID = "sess-other"
	if err := VerifyRecallReceipt(badSess, ""); err == nil {
		t.Fatal("expected mutated session_id to fail verification")
	}

	// Key mismatch must fail when pinning expected public key.
	other, _ := NewSigner(nil)
	if err := VerifyRecallReceipt(r, other.PublicKeyB64); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("expected ErrKeyMismatch, got %v", err)
	}
}

func TestCommitHashAndDiff(t *testing.T) {
	c1 := MemoryCommit{
		MemoryID: "m1", Version: 1, ChangeType: ChangeCreate,
		Title: "Old", Content: "line1\nline2\nline3", Metadata: `{"a":1}`, Timestamp: "2026-12-21T00:00:00Z",
	}
	c1.CommitHash = ComputeCommitHash(c1.MemoryID, c1.Version, c1.Content, c1.Metadata, c1.Timestamp)
	if err := VerifyCommitHash(c1); err != nil {
		t.Fatalf("VerifyCommitHash: %v", err)
	}
	c2 := MemoryCommit{
		MemoryID: "m1", Version: 2, ParentHash: c1.CommitHash, ChangeType: ChangeUpdate,
		Title: "New", Content: "line1\nline2-edited\nline3\nline4", Metadata: `{"a":2}`, Timestamp: "2026-12-21T00:01:00Z",
	}
	c2.CommitHash = ComputeCommitHash(c2.MemoryID, c2.Version, c2.Content, c2.Metadata, c2.Timestamp)
	d := DiffCommits(c1, c2)
	if !d.TitleChanged || !d.MetadataChanged {
		t.Fatalf("expected title and metadata changes: %+v", d)
	}
	var adds, dels int
	for _, l := range d.Lines {
		if l.Op == "add" {
			adds++
		}
		if l.Op == "del" {
			dels++
		}
	}
	if adds != 2 || dels != 1 {
		t.Fatalf("expected 2 adds and 1 del, got adds=%d dels=%d lines=%+v", adds, dels, d.Lines)
	}
}

func TestValidateCompiledDraftsVerbatimQuoteGate(t *testing.T) {
	sources := map[string]SourceMemory{
		"mem-1": {MemoryID: "mem-1", CommitHash: "h1", Content: "ML-DSA-65 is mandated by FIPS 204 for post-quantum signatures."},
		"mem-2": {MemoryID: "mem-2", CommitHash: "h2", Content: "Keys rotate every 90 days via Hanzo KMS."},
	}

	valid := CompiledRecord{
		ID:    "comp-1",
		Title: "PQ Signing Policy",
		Body:  "All signatures use ML-DSA-65 and rotate every 90 days.",
		Claims: []CompiledClaim{
			{
				Statement:      "ML-DSA-65 is required by FIPS 204.",
				SourceMemoryID: "mem-1",
				Quote:          "ML-DSA-65 is mandated by FIPS 204",
				StartOffset:    0,
				EndOffset:      33,
			},
			{
				Statement:      "KMS rotates keys every 90 days.",
				SourceMemoryID: "mem-2",
				Quote:          "Keys rotate every 90 days",
			},
		},
		Edges: []CompiledEdge{{Relation: EdgeCites, TargetID: "mem-1", TargetType: "memory"}},
	}
	if err := ValidateCompiledDrafts([]CompiledRecord{valid}, sources); err != nil {
		t.Fatalf("expected valid draft to pass: %v", err)
	}

	// Hallucinated / paraphrased quote must fail closed.
	paraphrased := valid
	paraphrased.Claims = []CompiledClaim{{
		Statement:      "ML-DSA-65 is required.",
		SourceMemoryID: "mem-1",
		Quote:          "ML-DSA-65 is required by FIPS 204", // "required" != "mandated"
	}}
	if err := ValidateCompiledDrafts([]CompiledRecord{paraphrased}, sources); !errors.Is(err, ErrQuoteNotVerbatim) {
		t.Fatalf("expected ErrQuoteNotVerbatim, got %v", err)
	}

	// Unknown / prompt-injected source_memory_id must fail closed.
	unknownSrc := valid
	unknownSrc.Claims = []CompiledClaim{{
		Statement:      "Injected claim.",
		SourceMemoryID: "mem-injected",
		Quote:          "ML-DSA-65",
	}}
	if err := ValidateCompiledDrafts([]CompiledRecord{unknownSrc}, sources); !errors.Is(err, ErrUnknownSourceMemory) {
		t.Fatalf("expected ErrUnknownSourceMemory, got %v", err)
	}

	// Empty claims must fail closed.
	empty := valid
	empty.Claims = nil
	if err := ValidateCompiledDrafts([]CompiledRecord{empty}, sources); !errors.Is(err, ErrNoClaims) {
		t.Fatalf("expected ErrNoClaims, got %v", err)
	}

	// Wrong byte offsets must fail closed.
	badOffset := valid
	badOffset.Claims = []CompiledClaim{{
		Statement:      "Bad offset.",
		SourceMemoryID: "mem-1",
		Quote:          "FIPS 204",
		StartOffset:    0,
		EndOffset:      8,
	}}
	if err := ValidateCompiledDrafts([]CompiledRecord{badOffset}, sources); !errors.Is(err, ErrInvalidQuoteOffsets) {
		t.Fatalf("expected ErrInvalidQuoteOffsets, got %v", err)
	}
}

func TestDeriveBacklinksAndMIFRoundTrip(t *testing.T) {
	signer, err := NewSigner(nil)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mem := MemoryCommit{
		MemoryID: "mem-1", Version: 1, ChangeType: ChangeCreate,
		Title: "Root", Content: "Quasar consensus finalizes blocks in sub-second latency.",
		Timestamp: "2026-12-21T00:00:00Z",
	}
	mem.CommitHash = ComputeCommitHash(mem.MemoryID, mem.Version, mem.Content, mem.Metadata, mem.Timestamp)

	compA := CompiledRecord{
		ID: "comp-a", Title: "Consensus", Body: "Summary", Status: StatusPublished,
		Claims: []CompiledClaim{{Statement: "Sub-second finality", SourceMemoryID: "mem-1", Quote: "sub-second latency"}},
		Edges:  []CompiledEdge{{Relation: EdgeLinksTo, TargetID: "comp-b", TargetType: "compiled"}},
	}
	compB := CompiledRecord{
		ID: "comp-b", Title: "Consensus v2", Body: "Supersedes v1", Status: StatusVerified,
		Claims: []CompiledClaim{{Statement: "Quasar", SourceMemoryID: "mem-1", Quote: "Quasar consensus"}},
		Edges:  []CompiledEdge{{Relation: EdgeSupersedes, TargetID: "comp-a", TargetType: "compiled"}},
	}

	blMem := DeriveBacklinks("mem-1", []CompiledRecord{compA, compB})
	if len(blMem) != 2 || blMem[0].Relation != EdgeCites {
		t.Fatalf("expected 2 cites backlinks to mem-1, got %+v", blMem)
	}
	blCompA := DeriveBacklinks("comp-a", []CompiledRecord{compA, compB})
	if len(blCompA) != 1 || blCompA[0].SourceID != "comp-b" || blCompA[0].Relation != EdgeSupersedes {
		t.Fatalf("expected supersedes backlink from comp-b to comp-a, got %+v", blCompA)
	}

	rcpt := RecallReceipt{
		ReceiptID: "rcpt-mif", Tenant: "acme", QueryHash: HashQuery("quasar"),
		Hits:      []RecallHit{{MemoryID: "mem-1", CommitHash: mem.CommitHash, Rank: 1, Score: 0.99}},
		Timestamp: "2026-12-21T00:05:00Z",
	}
	if err := SignRecallReceipt(signer, &rcpt); err != nil {
		t.Fatalf("SignRecallReceipt: %v", err)
	}

	raw, err := ExportMIF("acme", "2026-12-21T00:10:00Z", []MemoryCommit{mem}, []CompiledRecord{compA, compB}, []RecallReceipt{rcpt})
	if err != nil {
		t.Fatalf("ExportMIF: %v", err)
	}
	if !strings.Contains(string(raw), MIFContext) {
		t.Fatalf("exported MIF missing @context: %s", string(raw))
	}
	imported, err := ImportMIF(raw)
	if err != nil {
		t.Fatalf("ImportMIF: %v", err)
	}
	if len(imported.Memories) != 1 || len(imported.Compiled) != 2 || len(imported.Receipts) != 1 || len(imported.Edges) < 3 {
		t.Fatalf("unexpected imported MIF bundle: %+v", imported)
	}

	// Corrupting quote inside MIF JSON must fail import via verbatim quote gate.
	corrupted := strings.Replace(string(raw), "sub-second latency", "hallucinated latency", 1)
	if _, err := ImportMIF([]byte(corrupted)); err == nil {
		t.Fatal("expected ImportMIF to reject non-verbatim quote in compiled record")
	}
}
