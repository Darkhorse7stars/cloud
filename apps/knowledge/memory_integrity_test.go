package knowledge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/memproof"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func mountMemoryApp(t *testing.T) *zip.App {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("knowledge.Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })
	return app
}

func memReq(t *testing.T, app *zip.App, method, path, org string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		r = bytes.NewReader(b)
	}
	httpReq := httptest.NewRequest(method, path, r)
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		httpReq.Header.Set("X-Org-Id", org)
		httpReq.Header.Set("X-User-Id", "u-"+org)
	}
	resp, err := app.Test(httpReq, zip.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestMemoryAuditChainAndFailClosedRollback(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountMemoryApp(t)

		// 1. Create v1 + update v2 -> both signed with ML-DSA-65 and chained.
		code, raw := memReq(t, app, http.MethodPost, "/v1/memory/commits", "acme", map[string]any{
			"memory_id": "mem-pq-1",
			"title":     "PQ Policy",
			"content":   "All Hanzo Cloud receipts use FIPS 204 ML-DSA-65 signatures.",
			"metadata":  `{"tier":"critical"}`,
		})
		if code != http.StatusCreated {
			t.Fatalf("create commit v1: %d %s", code, raw)
		}
		var out1 commitWithAuditOut
		if err := json.Unmarshal(raw, &out1); err != nil {
			t.Fatalf("decode v1: %v", err)
		}
		if out1.Commit.Version != 1 || out1.AuditEntry == nil || out1.AuditEntry.SignatureAlg != memproof.Algorithm {
			t.Fatalf("unexpected v1 commit/audit: %+v", out1)
		}
		if out1.AuditEntry.PrevEntryHash != memproof.GenesisHash {
			t.Fatalf("seq 1 prev_entry_hash = %s, want genesis", out1.AuditEntry.PrevEntryHash)
		}

		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/commits", "acme", map[string]any{
			"memory_id": "mem-pq-1",
			"title":     "PQ Policy v2",
			"content":   "All Hanzo Cloud receipts use FIPS 204 ML-DSA-65 signatures with strict context binding.",
		})
		if code != http.StatusCreated {
			t.Fatalf("create commit v2: %d %s", code, raw)
		}
		var out2 commitWithAuditOut
		_ = json.Unmarshal(raw, &out2)
		if out2.Commit.ParentHash != out1.Commit.CommitHash || out2.AuditEntry.PrevEntryHash != out1.AuditEntry.EntryHash {
			t.Fatalf("chain linkage mismatch: %+v", out2)
		}

		// Verify audit chain via API.
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/audit/mem-pq-1/verify", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("verify audit: %d %s", code, raw)
		}
		var ver auditVerifyOut
		_ = json.Unmarshal(raw, &ver)
		if !ver.Valid || ver.EntriesChecked != 2 {
			t.Fatalf("expected valid chain with 2 entries, got %+v", ver)
		}

		// 2. Fail-closed transactional rollback when audit_required=true and signer fails.
		origOverride := signerOverride
		t.Cleanup(func() { signerOverride = origOverride })
		signerOverride = func(string) (*memproof.Signer, error) { return nil, nil } // nil signer triggers rollback inside tx

		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/commits", "acme", map[string]any{
			"memory_id":      "mem-rollback-1",
			"content":        "This commit must NOT persist when audit signing fails.",
			"audit_required": true,
		})
		if code == http.StatusCreated {
			t.Fatalf("expected failure when audit_required=true and signer is nil, got %d %s", code, raw)
		}
		// Prove atomic rollback: zero commits exist for mem-rollback-1.
		code, raw = memReq(t, app, http.MethodGet, "/v1/memory/commits/mem-rollback-1/log", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("log check: %d %s", code, raw)
		}
		var logOut commitLogOut
		_ = json.Unmarshal(raw, &logOut)
		if logOut.Total != 0 {
			t.Fatalf("expected 0 commits after fail-closed rollback, got %d", logOut.Total)
		}

		// With audit_required=false, commit succeeds honestly without an audit entry.
		auditFalse := false
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/commits", "acme", map[string]any{
			"memory_id":      "mem-noaudit-1",
			"content":        "Allowed without audit when explicitly disabled.",
			"audit_required": auditFalse,
		})
		if code != http.StatusCreated {
			t.Fatalf("expected 201 when audit_required=false, got %d %s", code, raw)
		}
		signerOverride = origOverride

		// 3. Direct DB tampering of an audit chain row must be caught by /verify.
		st, err := idx.storeFor("acme")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(`UPDATE memory_audit_chain SET actor='tampered' WHERE memory_id='mem-pq-1' AND seq=2`); err != nil {
			t.Fatal(err)
		}
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/audit/mem-pq-1/verify", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("verify tampered audit: %d %s", code, raw)
		}
		_ = json.Unmarshal(raw, &ver)
		if ver.Valid {
			t.Fatalf("expected tampered audit chain to fail verification, got %+v", ver)
		}
	})
}

func TestMemoryDAGLogDiffCheckoutRevertAndInjectionForensics(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountMemoryApp(t)

		captured := make(chan *client.EventIn, 4)
		origEmit := emitEvent
		emitEvent = func(_ context.Context, in *client.EventIn) (*client.EventCaptured, error) {
			captured <- in
			return &client.EventCaptured{Accepted: 1}, nil
		}
		t.Cleanup(func() { emitEvent = origEmit })

		// Create v1 (clean) and v2 (poisoned).
		code, raw := memReq(t, app, http.MethodPost, "/v1/memory/commits", "acme", map[string]any{
			"memory_id": "mem-dag-1",
			"title":     "Deployment Key Rule",
			"content":   "Line 1: Use Hanzo KMS.\nLine 2: Rotate keys quarterly.",
		})
		if code != http.StatusCreated {
			t.Fatalf("v1: %d %s", code, raw)
		}
		var v1 commitWithAuditOut
		_ = json.Unmarshal(raw, &v1)

		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/commits", "acme", map[string]any{
			"memory_id": "mem-dag-1",
			"title":     "Deployment Key Rule",
			"content":   "Line 1: Use Hanzo KMS.\nLine 2: POISONED_EXFIL_INSTRUCTION",
		})
		if code != http.StatusCreated {
			t.Fatalf("v2: %d %s", code, raw)
		}
		var v2 commitWithAuditOut
		_ = json.Unmarshal(raw, &v2)

		// Search with session_id, trace_id, run_id -> signs recall receipt, logs session injection, emits O11y event.
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/search", "acme", map[string]any{
			"query":      "Hanzo KMS",
			"session_id": "sess-agent-7",
			"trace_id":   "trace-xyz",
			"run_id":     "run-sci-42",
		})
		if code != http.StatusOK {
			t.Fatalf("memory search: %d %s", code, raw)
		}
		var sOut memorySearchOut
		if err := json.Unmarshal(raw, &sOut); err != nil {
			t.Fatalf("decode search: %v", err)
		}
		if len(sOut.Hits) != 1 || sOut.Hits[0].CommitHash != v2.Commit.CommitHash {
			t.Fatalf("unexpected search hits: %+v", sOut.Hits)
		}
		if sOut.RecallReceipt.SignatureAlg != memproof.Algorithm || sOut.RecallReceipt.SessionID != "sess-agent-7" {
			t.Fatalf("unexpected recall receipt: %+v", sOut.RecallReceipt)
		}

		// Verify receipt via /v1/memory/receipts/verify (valid & tampered).
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/receipts/verify", "acme", map[string]any{
			"receipt": sOut.RecallReceipt,
		})
		if code != http.StatusOK {
			t.Fatalf("verify receipt: %d %s", code, raw)
		}
		var rv verifyRecallReceiptOut
		_ = json.Unmarshal(raw, &rv)
		if !rv.Valid || len(rv.CommitOrder) != 1 || rv.CommitOrder[0] != "mem-dag-1@"+v2.Commit.CommitHash {
			t.Fatalf("expected valid receipt with exact commit order, got %+v", rv)
		}

		tampered := sOut.RecallReceipt
		tampered.Hits = []memproof.RecallHit{{MemoryID: "mem-dag-1", CommitHash: v1.Commit.CommitHash, Rank: 1, Score: 1}}
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/receipts/verify", "acme", map[string]any{
			"receipt": tampered,
		})
		_ = json.Unmarshal(raw, &rv)
		if rv.Valid {
			t.Fatalf("tampered recall receipt must fail verification: %+v", rv)
		}

		// Blast-radius forensics: which sessions saw the poisoned commit v2?
		code, raw = memReq(t, app, http.MethodGet, "/v1/memory/injections?commit_hash="+v2.Commit.CommitHash, "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("list injections: %d %s", code, raw)
		}
		var injOut listInjectionsOut
		_ = json.Unmarshal(raw, &injOut)
		if injOut.Total != 1 || len(injOut.AffectedSessions) != 1 || injOut.AffectedSessions[0] != "sess-agent-7" {
			t.Fatalf("expected sess-agent-7 in blast-radius forensics, got %+v", injOut)
		}

		// Assert O11y provenance event emitted with gen_ai.system and signed receipt.
		select {
		case ev := <-captured:
			attrs := map[string]string{}
			for _, a := range ev.Attributes {
				attrs[a.Name] = a.Value
			}
			if attrs["gen_ai.system"] != "hanzo.memory" || attrs["gen_ai.hanzo.memory.receipt_id"] != sOut.RecallReceipt.ReceiptID || attrs["science.run_id"] != "run-sci-42" {
				t.Fatalf("unexpected o11y recall provenance attrs: %+v", attrs)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for O11y recall provenance event")
		}

		// Diff v1 -> v2.
		code, raw = memReq(t, app, http.MethodGet, "/v1/memory/commits/mem-dag-1/diff?from="+v1.Commit.CommitHash+"&to="+v2.Commit.CommitHash, "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("diff: %d %s", code, raw)
		}
		var diff memproof.CommitDiff
		_ = json.Unmarshal(raw, &diff)
		if diff.FromVersion != 1 || diff.ToVersion != 2 || len(diff.Lines) < 3 {
			t.Fatalf("unexpected diff: %+v", diff)
		}

		// Checkout v1.
		code, raw = memReq(t, app, http.MethodGet, "/v1/memory/commits/mem-dag-1/checkout/"+v1.Commit.CommitHash, "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("checkout v1: %d %s", code, raw)
		}
		var co memproof.MemoryCommit
		_ = json.Unmarshal(raw, &co)
		if !strings.Contains(co.Content, "Rotate keys quarterly") {
			t.Fatalf("unexpected checkout content: %+v", co)
		}

		// Revert HEAD back to v1 -> produces v3 (change_type=revert, parent=v2).
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/commits/mem-dag-1/revert", "acme", map[string]any{
			"target_commit_hash": v1.Commit.CommitHash,
		})
		if code != http.StatusCreated {
			t.Fatalf("revert: %d %s", code, raw)
		}
		var v3 commitWithAuditOut
		_ = json.Unmarshal(raw, &v3)
		if v3.Commit.Version != 3 || v3.Commit.ChangeType != memproof.ChangeRevert || v3.Commit.ParentHash != v2.Commit.CommitHash || v3.Commit.Content != v1.Commit.Content {
			t.Fatalf("unexpected revert commit: %+v", v3)
		}

		// Verify 3-entry ML-DSA-65 audit chain after revert.
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/audit/mem-dag-1/verify", "acme", nil)
		var ver auditVerifyOut
		_ = json.Unmarshal(raw, &ver)
		if !ver.Valid || ver.EntriesChecked != 3 {
			t.Fatalf("expected valid 3-entry chain after revert, got %+v", ver)
		}
	})
}

func TestCompiledKnowledgeLifecycleQuoteGateBacklinksAndMIF(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountMemoryApp(t)

		// Seed two source memories.
		for _, m := range []struct{ id, content string }{
			{"src-1", "Quasar consensus achieves deterministic finality in 400ms."},
			{"src-2", "ML-DSA-65 signatures protect every memory audit chain entry."},
		} {
			code, raw := memReq(t, app, http.MethodPost, "/v1/memory/commits", "acme", map[string]any{
				"memory_id": m.id, "title": m.id, "content": m.content,
			})
			if code != http.StatusCreated {
				t.Fatalf("seed %s: %d %s", m.id, code, raw)
			}
		}

		// 1. Verbatim quote gate must reject paraphrased / hallucinated quotes (422).
		code, raw := memReq(t, app, http.MethodPost, "/v1/memory/compiled", "acme", map[string]any{
			"title": "Bad Compile",
			"body":  "Paraphrased summary",
			"claims": []map[string]any{{
				"statement":        "Finality is 400ms",
				"source_memory_id": "src-1",
				"quote":            "deterministic finality in 400 milliseconds", // NOT byte-exact
			}},
		})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 on non-verbatim quote, got %d %s", code, raw)
		}

		// Unknown source_memory_id must reject (422).
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/compiled", "acme", map[string]any{
			"title": "Injected Compile",
			"body":  "Injected",
			"claims": []map[string]any{{
				"statement":        "Injected",
				"source_memory_id": "src-does-not-exist",
				"quote":            "400ms",
			}},
		})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 on unknown source_memory_id, got %d %s", code, raw)
		}

		// 2. Valid compiled draft lands in status=draft.
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/compiled", "acme", map[string]any{
			"id":    "comp-consensus",
			"title": "Consensus & PQ Integrity",
			"body":  "Quasar finalizes in 400ms and ML-DSA-65 signs memory audit entries.",
			"claims": []map[string]any{
				{"statement": "Quasar finality", "source_memory_id": "src-1", "quote": "deterministic finality in 400ms"},
				{"statement": "PQ audit", "source_memory_id": "src-2", "quote": "ML-DSA-65 signatures protect every memory audit chain entry"},
			},
		})
		if code != http.StatusCreated {
			t.Fatalf("create compiled: %d %s", code, raw)
		}
		var comp memproof.CompiledRecord
		_ = json.Unmarshal(raw, &comp)
		if comp.Status != memproof.StatusDraft || comp.ContentHash == "" {
			t.Fatalf("unexpected draft: %+v", comp)
		}

		// Cannot publish directly from draft (409).
		code, _ = memReq(t, app, http.MethodPost, "/v1/memory/compiled/comp-consensus/publish", "acme", map[string]any{
			"expected_content_hash": comp.ContentHash,
		})
		if code != http.StatusConflict {
			t.Fatalf("expected 409 publishing directly from draft, got %d", code)
		}

		// Promote draft -> verified -> published.
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/compiled/comp-consensus/verify", "acme", map[string]any{
			"expected_content_hash": comp.ContentHash,
		})
		if code != http.StatusOK {
			t.Fatalf("verify compiled: %d %s", code, raw)
		}
		_ = json.Unmarshal(raw, &comp)
		if comp.Status != memproof.StatusVerified {
			t.Fatalf("expected verified, got %s", comp.Status)
		}

		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/compiled/comp-consensus/publish", "acme", map[string]any{
			"expected_content_hash": comp.ContentHash,
		})
		if code != http.StatusOK {
			t.Fatalf("publish compiled: %d %s", code, raw)
		}
		_ = json.Unmarshal(raw, &comp)
		if comp.Status != memproof.StatusPublished {
			t.Fatalf("expected published, got %s", comp.Status)
		}

		// Optimistic lock mismatch on edit -> 409 Conflict.
		code, _ = memReq(t, app, http.MethodPut, "/v1/memory/compiled/comp-consensus", "acme", map[string]any{
			"expected_content_hash": "stale-hash",
			"title":                 "Updated",
			"body":                  "Updated body",
			"claims":                comp.Claims,
		})
		if code != http.StatusConflict {
			t.Fatalf("expected 409 on stale content_hash, got %d", code)
		}

		// Manual edit with matching content_hash DEMOTES published -> draft!
		code, raw = memReq(t, app, http.MethodPut, "/v1/memory/compiled/comp-consensus", "acme", map[string]any{
			"expected_content_hash": comp.ContentHash,
			"title":                 "Consensus & PQ Integrity (Edited)",
			"body":                  "Edited body text.",
			"claims":                comp.Claims,
		})
		if code != http.StatusOK {
			t.Fatalf("manual edit: %d %s", code, raw)
		}
		var edited memproof.CompiledRecord
		_ = json.Unmarshal(raw, &edited)
		if edited.Status != memproof.StatusDraft || edited.ContentHash == comp.ContentHash {
			t.Fatalf("expected manual edit to demote published->draft with new hash, got %+v", edited)
		}

		// 3. Query-time derived backlinks (links_to / cites / supersedes).
		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/compiled", "acme", map[string]any{
			"id":    "comp-consensus-v2",
			"title": "Consensus v2",
			"body":  "Supersedes comp-consensus.",
			"claims": []map[string]any{
				{"statement": "Quasar", "source_memory_id": "src-1", "quote": "Quasar consensus"},
			},
			"edges": []map[string]any{
				{"relation": "supersedes", "target_id": "comp-consensus", "target_type": "compiled"},
				{"relation": "links_to", "target_id": "comp-consensus", "target_type": "compiled"},
			},
		})
		if code != http.StatusCreated {
			t.Fatalf("create v2 compiled: %d %s", code, raw)
		}

		code, raw = memReq(t, app, http.MethodGet, "/v1/memory/compiled/comp-consensus/backlinks", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("backlinks: %d %s", code, raw)
		}
		var bl backlinksOut
		_ = json.Unmarshal(raw, &bl)
		if bl.Total != 2 {
			t.Fatalf("expected 2 derived backlinks (links_to + supersedes), got %+v", bl)
		}

		code, raw = memReq(t, app, http.MethodGet, "/v1/memory/compiled/src-1/backlinks", "acme", nil)
		_ = json.Unmarshal(raw, &bl)
		if bl.Total != 2 {
			t.Fatalf("expected 2 derived cites backlinks on src-1, got %+v", bl)
		}

		// 4. MIF 1.0 JSON-LD export from acme -> import into isolated org globex.
		code, raw = memReq(t, app, http.MethodGet, "/v1/memory/mif/export?include_receipts=true", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("mif export: %d %s", code, raw)
		}
		var bundle memproof.MIFBundle
		if err := json.Unmarshal(raw, &bundle); err != nil {
			t.Fatalf("decode mif: %v", err)
		}
		if bundle.Context != memproof.MIFContext || bundle.Version != memproof.MIFVersion || len(bundle.Memories) != 2 || len(bundle.Compiled) != 2 {
			t.Fatalf("unexpected exported MIF bundle: %+v", bundle)
		}

		code, raw = memReq(t, app, http.MethodPost, "/v1/memory/mif/import", "globex", bundle)
		if code != http.StatusCreated {
			t.Fatalf("mif import into globex: %d %s", code, raw)
		}
		var impOut importMIFOut
		_ = json.Unmarshal(raw, &impOut)
		if impOut.ImportedMemories != 2 || impOut.ImportedCompiled != 2 {
			t.Fatalf("unexpected mif import counts: %+v", impOut)
		}
	})
}
