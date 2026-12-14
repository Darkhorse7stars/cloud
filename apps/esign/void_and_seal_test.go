package esign

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/digitorus/pdf"
	"hanzo.ai/cloud/internal/sqltest"
)

// TestTwoRecipientSealAndPKCS7AuditFlow exercises the full clean-room e-sign
// lifecycle end to end:
//  1. Upload a real minimal valid PDF.
//  2. Add 2 signing recipients.
//  3. Place 1 TEXT field (recipient 1) and 1 drawn PNG SIGNATURE field (recipient 2).
//  4. Send the document (PENDING).
//  5. Recipient 1 opens, fills TEXT field, completes (remains PENDING, unsealed).
//  6. Recipient 2 opens, fills drawn PNG SIGNATURE field, completes (seals to COMPLETED).
//  7. Download sealed PDF and verify valid PDF structure + real PKCS#7 /ByteRange
//     + /SubFilter /adbe.pkcs7.detached signature dictionary.
//  8. Verify complete chronological audit trail.
//  9. Verify attempting to void a COMPLETED document fails with 409 Conflict.
func TestTwoRecipientSealAndPKCS7AuditFlow(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"

		origPDF, err := os.ReadFile("testdata/example.pdf")
		if err != nil {
			t.Fatalf("read testdata/example.pdf: %v", err)
		}
		if !bytes.HasPrefix(origPDF, []byte("%PDF-")) {
			t.Fatalf("testdata/example.pdf is not a valid PDF")
		}

		// 1. Upload PDF -> DRAFT.
		code, body := do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
			"title":     "Master Services Agreement",
			"pdfBase64": base64.StdEncoding.EncodeToString(origPDF),
			"subject":   "Please review and sign",
		})
		if code != http.StatusCreated {
			t.Fatalf("create document: want 201, got %d (%s)", code, body)
		}
		docID := decode(t, body)["id"].(string)

		// 2. Add 2 recipients.
		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org, map[string]any{
			"email": "alice@acme.test", "name": "Alice Approver", "role": "SIGNER",
		})
		if code != http.StatusCreated {
			t.Fatalf("add recipient 1: want 201, got %d (%s)", code, body)
		}
		rec1 := decode(t, body)
		rec1ID, tok1 := rec1["id"].(string), rec1["token"].(string)

		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org, map[string]any{
			"email": "bob@acme.test", "name": "Bob Signer", "role": "SIGNER",
		})
		if code != http.StatusCreated {
			t.Fatalf("add recipient 2: want 201, got %d (%s)", code, body)
		}
		rec2 := decode(t, body)
		rec2ID, tok2 := rec2["id"].(string), rec2["token"].(string)

		// 3. Place 1 TEXT field for recipient 1 and 1 SIGNATURE field for recipient 2.
		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org, map[string]any{
			"recipientId": rec1ID,
			"type":        "TEXT",
			"page":        1,
			"positionX":   10,
			"positionY":   55,
			"width":       35,
			"height":      6,
		})
		if code != http.StatusCreated {
			t.Fatalf("add text field: want 201, got %d (%s)", code, body)
		}
		textFieldID := decode(t, body)["id"].(string)

		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org, map[string]any{
			"recipientId": rec2ID,
			"type":        "SIGNATURE",
			"page":        1,
			"positionX":   55,
			"positionY":   70,
			"width":       30,
			"height":      8,
		})
		if code != http.StatusCreated {
			t.Fatalf("add signature field: want 201, got %d (%s)", code, body)
		}
		sigFieldID := decode(t, body)["id"].(string)

		// 4. Send -> PENDING with 2 recipient signing links.
		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("send: want 200, got %d (%s)", code, body)
		}
		sent := decode(t, body)
		if sent["status"] != "PENDING" {
			t.Fatalf("send status = %v, want PENDING", sent["status"])
		}
		if links := sent["recipients"].([]any); len(links) != 2 {
			t.Fatalf("send recipients = %d, want 2", len(links))
		}

		// 5. Recipient 1 views, fills TEXT field, and completes (doc still PENDING).
		base1 := "/v1/esign/o/" + org + "/sign/" + tok1
		if code, body = do(t, app, http.MethodGet, base1, "", nil); code != http.StatusOK {
			t.Fatalf("recipient 1 view: want 200, got %d (%s)", code, body)
		}
		if code, body = do(t, app, http.MethodPost, base1+"/fields/"+textFieldID, "", map[string]any{
			"value": "Approved - Section 4.2",
		}); code != http.StatusOK {
			t.Fatalf("recipient 1 sign text field: want 200, got %d (%s)", code, body)
		}
		code, body = do(t, app, http.MethodPost, base1+"/complete", "", map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("recipient 1 complete: want 200, got %d (%s)", code, body)
		}
		cmp1 := decode(t, body)
		if cmp1["documentStatus"] != "PENDING" || cmp1["sealed"] != false {
			t.Fatalf("after recipient 1: want PENDING/unsealed, got %s", body)
		}

		// 6. Recipient 2 views, signs drawn PNG SIGNATURE field, and completes (seals).
		base2 := "/v1/esign/o/" + org + "/sign/" + tok2
		if code, body = do(t, app, http.MethodGet, base2, "", nil); code != http.StatusOK {
			t.Fatalf("recipient 2 view: want 200, got %d (%s)", code, body)
		}
		if code, body = do(t, app, http.MethodPost, base2+"/fields/"+sigFieldID, "", map[string]any{
			"value":    signaturePNG(t),
			"isBase64": true,
		}); code != http.StatusOK {
			t.Fatalf("recipient 2 sign PNG signature: want 200, got %d (%s)", code, body)
		}
		code, body = do(t, app, http.MethodPost, base2+"/complete", "", map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("recipient 2 complete: want 200, got %d (%s)", code, body)
		}
		cmp2 := decode(t, body)
		if cmp2["documentStatus"] != "COMPLETED" || cmp2["sealed"] != true {
			t.Fatalf("after recipient 2: want COMPLETED/sealed, got %s", body)
		}

		// 7. Download sealed PDF and verify valid PDF + real PKCS#7 signature dictionary.
		code, body = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/download", org, nil)
		if code != http.StatusOK {
			t.Fatalf("download: want 200, got %d (%s)", code, body)
		}
		dl := decode(t, body)
		if dl["sealed"] != true || dl["status"] != "COMPLETED" {
			t.Fatalf("download metadata mismatch: %s", body)
		}
		sealedPDF, err := base64.StdEncoding.DecodeString(dl["pdfBase64"].(string))
		if err != nil || len(sealedPDF) == 0 {
			t.Fatalf("decode sealed pdf: %v", err)
		}
		if !bytes.HasPrefix(sealedPDF, []byte("%PDF-")) {
			t.Fatalf("sealed bytes missing %q header", "%PDF-")
		}
		if !bytes.HasSuffix(bytes.TrimSpace(sealedPDF), []byte("%%EOF")) {
			t.Fatalf("sealed bytes missing %q trailer", "%%EOF")
		}
		rdr, err := pdf.NewReader(bytes.NewReader(sealedPDF), int64(len(sealedPDF)))
		if err != nil {
			t.Fatalf("sealed bytes failed PDF parse: %v", err)
		}
		if rdr.NumPage() < 1 {
			t.Fatalf("sealed PDF has %d pages, want >= 1", rdr.NumPage())
		}
		for _, marker := range [][]byte{
			[]byte("/Type /Sig"),
			[]byte("/ByteRange"),
			[]byte("/SubFilter /adbe.pkcs7.detached"),
		} {
			if !bytes.Contains(sealedPDF, marker) {
				t.Fatalf("sealed PDF missing PKCS#7 signature marker %q", marker)
			}
		}
		if len(sealedPDF) <= len(origPDF) {
			t.Fatalf("sealed PDF (%d bytes) not larger than original (%d bytes)", len(sealedPDF), len(origPDF))
		}

		// 8. Verify chronological audit trail covers all lifecycle events.
		code, body = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/audit", org, nil)
		if code != http.StatusOK {
			t.Fatalf("audit: want 200, got %d (%s)", code, body)
		}
		counts := map[string]int{}
		for _, raw := range decode(t, body)["entries"].([]any) {
			em := raw.(map[string]any)
			counts[em["type"].(string)]++
		}
		wantCounts := map[string]int{
			"DOCUMENT_CREATED":             1,
			"RECIPIENT_CREATED":            2,
			"FIELD_CREATED":                2,
			"DOCUMENT_SENT":                1,
			"DOCUMENT_OPENED":              2,
			"DOCUMENT_FIELD_INSERTED":      2,
			"DOCUMENT_RECIPIENT_COMPLETED": 2,
			"DOCUMENT_COMPLETED":           1,
		}
		for ev, want := range wantCounts {
			if counts[ev] != want {
				t.Errorf("audit event %s count = %d, want %d (all=%v)", ev, counts[ev], want, counts)
			}
		}

		// 9. Attempting to void a COMPLETED document must fail with 409 Conflict.
		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/void", org, map[string]any{
			"reason": "too late",
		})
		if code != http.StatusConflict {
			t.Fatalf("void COMPLETED doc: want 409, got %d (%s)", code, body)
		}
		if !strings.Contains(string(body), "COMPLETED") {
			t.Errorf("void COMPLETED error should name COMPLETED: %s", body)
		}
	})
}

// TestVoidDocumentLifecycle verifies POST /v1/esign/documents/:id/void on both
// PENDING and DRAFT documents:
//   - transitions status to VOIDED and returns canonical updated document
//   - invalidates signing tokens so all /o/:org/sign/:token/* calls fail closed (410 Gone)
//   - records DOCUMENT_VOIDED audit event with actor and optional reason
//   - accepts empty request body
//   - rejects re-voiding, re-sending, and mutating a VOIDED document (409 Conflict)
//   - enforces org isolation (404 across orgs)
func TestVoidDocumentLifecycle(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"

		origPDF, err := os.ReadFile("testdata/example.pdf")
		if err != nil {
			t.Fatalf("read testdata/example.pdf: %v", err)
		}
		pdfB64 := base64.StdEncoding.EncodeToString(origPDF)

		// --- Case 1: Void a PENDING document with a reason ---
		code, body := do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
			"title": "Pending Contract", "pdfBase64": pdfB64,
		})
		if code != http.StatusCreated {
			t.Fatalf("create: want 201, got %d (%s)", code, body)
		}
		docID := decode(t, body)["id"].(string)

		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org, map[string]any{
			"email": "signer@acme.test", "name": "Sam Signer", "role": "SIGNER",
		})
		if code != http.StatusCreated {
			t.Fatalf("add recipient: want 201, got %d (%s)", code, body)
		}
		rec := decode(t, body)
		recID, tok := rec["id"].(string), rec["token"].(string)

		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org, map[string]any{
			"recipientId": recID, "type": "SIGNATURE", "page": 1, "positionX": 10, "positionY": 70, "width": 30, "height": 8,
		})
		if code != http.StatusCreated {
			t.Fatalf("add field: want 201, got %d (%s)", code, body)
		}
		fieldID := decode(t, body)["id"].(string)

		if code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, map[string]any{}); code != http.StatusOK {
			t.Fatalf("send: want 200, got %d (%s)", code, body)
		}

		// Cross-org void attempt must fail closed with 404.
		if code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/void", "other-org", map[string]any{"reason": "intruder"}); code != http.StatusNotFound {
			t.Fatalf("cross-org void: want 404, got %d (%s)", code, body)
		}

		// Owner voids the PENDING document with actor headers and reason.
		adminWithIdentity := role{
			name:     "org admin with email",
			org:      org,
			orgAdmin: true,
			headers: map[string]string{
				"X-User-Name":  "Ops Admin",
				"X-User-Email": "ops@acme.test",
			},
		}
		code, body = send(t, app, adminWithIdentity, http.MethodPost, "/v1/esign/documents/"+docID+"/void", map[string]any{
			"reason": "Superseded by revised terms",
		})
		if code != http.StatusOK {
			t.Fatalf("void PENDING: want 200, got %d (%s)", code, body)
		}
		canon, err := canonicalJSON(body)
		if err != nil || string(body) != canon {
			t.Errorf("void response is not canonical alphabetical JSON:\n got:   %s\n canon: %s", body, canon)
		}
		voided := decode(t, body)
		if voided["id"] != docID || voided["status"] != "VOIDED" {
			t.Fatalf("voided document mismatch: %s", body)
		}

		// Every signer route using the recipient token must fail closed with 410 Gone.
		base := "/v1/esign/o/" + org + "/sign/" + tok
		for _, tc := range []struct {
			name, method, path string
			body               any
		}{
			{"view after void", http.MethodGet, base, nil},
			{"sign field after void", http.MethodPost, base + "/fields/" + fieldID, map[string]any{"value": "Sam Signer"}},
			{"complete after void", http.MethodPost, base + "/complete", map[string]any{}},
			{"reject after void", http.MethodPost, base + "/reject", map[string]any{"reason": "nope"}},
		} {
			c, b := do(t, app, tc.method, tc.path, "", tc.body)
			if c != http.StatusGone {
				t.Errorf("%s: want 410 Gone, got %d (%s)", tc.name, c, b)
			}
			if !strings.Contains(string(b), "voided") {
				t.Errorf("%s: expected voided error message, got %s", tc.name, b)
			}
		}

		// Verify recipient readStatus stayed NOT_OPENED (view did not mutate state).
		_, dv := do(t, app, http.MethodGet, "/v1/esign/documents/"+docID, org, nil)
		gotRec := decode(t, dv)["recipients"].([]any)[0].(map[string]any)
		if gotRec["readStatus"] != "NOT_OPENED" {
			t.Errorf("voided view mutated readStatus to %v, want NOT_OPENED", gotRec["readStatus"])
		}

		// Re-voiding and re-sending a VOIDED document fail with 409 Conflict.
		if code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/void", org, nil); code != http.StatusConflict {
			t.Errorf("repeat void: want 409, got %d (%s)", code, body)
		}
		if code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, nil); code != http.StatusConflict {
			t.Errorf("send voided doc: want 409, got %d (%s)", code, body)
		}

		// Audit trail records DOCUMENT_VOIDED with actor and reason.
		code, body = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/audit", org, nil)
		if code != http.StatusOK {
			t.Fatalf("audit: want 200, got %d (%s)", code, body)
		}
		var foundVoid bool
		for _, raw := range decode(t, body)["entries"].([]any) {
			em := raw.(map[string]any)
			if em["type"] != "DOCUMENT_VOIDED" {
				continue
			}
			foundVoid = true
			if em["name"] != "Ops Admin" || em["email"] != "ops@acme.test" {
				t.Errorf("DOCUMENT_VOIDED actor mismatch: name=%v email=%v", em["name"], em["email"])
			}
			data, _ := em["data"].(map[string]any)
			if data["reason"] != "Superseded by revised terms" {
				t.Errorf("DOCUMENT_VOIDED reason = %v, want Superseded by revised terms", data["reason"])
			}
			if data["previousStatus"] != "PENDING" {
				t.Errorf("DOCUMENT_VOIDED previousStatus = %v, want PENDING", data["previousStatus"])
			}
			if data["actor"] != "u_"+org {
				t.Errorf("DOCUMENT_VOIDED data.actor = %v, want u_%s", data["actor"], org)
			}
		}
		if !foundVoid {
			t.Fatalf("audit trail missing DOCUMENT_VOIDED: %s", body)
		}

		// --- Case 2: Void a DRAFT document with an empty body ---
		code, body = do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
			"title": "Draft To Void", "pdfBase64": pdfB64,
		})
		if code != http.StatusCreated {
			t.Fatalf("create draft: want 201, got %d (%s)", code, body)
		}
		draftID := decode(t, body)["id"].(string)

		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+draftID+"/void", org, nil)
		if code != http.StatusOK {
			t.Fatalf("void DRAFT with empty body: want 200, got %d (%s)", code, body)
		}
		if decode(t, body)["status"] != "VOIDED" {
			t.Fatalf("draft void status mismatch: %s", body)
		}
		// Adding recipients to a VOIDED doc is refused with 409.
		if code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+draftID+"/recipients", org, map[string]any{
			"email": "late@acme.test",
		}); code != http.StatusConflict {
			t.Errorf("add recipient to VOIDED doc: want 409, got %d (%s)", code, body)
		}
	})
}

// TestSequentialAndParallelOrderEnforcement proves:
//   - SEQUENTIAL documents sort recipients by numeric signingOrder even when added
//     out of order, refusing both field signing AND completion (403) for step N
//     until step N-1 is SIGNED.
//   - PARALLEL documents ignore recipient signingOrder and allow step 2 to sign
//     and complete before step 1 (backward compatibility).
func TestSequentialAndParallelOrderEnforcement(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"

		origPDF, err := os.ReadFile("testdata/example.pdf")
		if err != nil {
			t.Fatalf("read testdata/example.pdf: %v", err)
		}
		pdfB64 := base64.StdEncoding.EncodeToString(origPDF)

		// --- SEQUENTIAL: register step 2 before step 1 ---
		code, body := do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
			"title": "Sequential Reverse Add", "pdfBase64": pdfB64, "signingOrder": "SEQUENTIAL",
		})
		if code != http.StatusCreated {
			t.Fatalf("create seq: %d (%s)", code, body)
		}
		seqDocID := decode(t, body)["id"].(string)

		_, b2 := do(t, app, http.MethodPost, "/v1/esign/documents/"+seqDocID+"/recipients", org, map[string]any{
			"email": "step2@acme.test", "name": "Step Two", "role": "SIGNER", "signingOrder": 2,
		})
		rec2ID, tok2 := decode(t, b2)["id"].(string), decode(t, b2)["token"].(string)

		_, b1 := do(t, app, http.MethodPost, "/v1/esign/documents/"+seqDocID+"/recipients", org, map[string]any{
			"email": "step1@acme.test", "name": "Step One", "role": "SIGNER", "signingOrder": 1,
		})
		rec1ID, tok1 := decode(t, b1)["id"].(string), decode(t, b1)["token"].(string)

		_, fb1 := do(t, app, http.MethodPost, "/v1/esign/documents/"+seqDocID+"/fields", org, map[string]any{
			"recipientId": rec1ID, "type": "TEXT", "page": 1, "positionX": 10, "positionY": 60, "width": 30, "height": 6,
		})
		field1ID := decode(t, fb1)["id"].(string)

		_, fb2 := do(t, app, http.MethodPost, "/v1/esign/documents/"+seqDocID+"/fields", org, map[string]any{
			"recipientId": rec2ID, "type": "SIGNATURE", "page": 1, "positionX": 50, "positionY": 60, "width": 30, "height": 8,
		})
		field2ID := decode(t, fb2)["id"].(string)

		if c, b := do(t, app, http.MethodPost, "/v1/esign/documents/"+seqDocID+"/send", org, nil); c != http.StatusOK {
			t.Fatalf("send seq: %d (%s)", c, b)
		}

		base1 := "/v1/esign/o/" + org + "/sign/" + tok1
		base2 := "/v1/esign/o/" + org + "/sign/" + tok2

		// Step 2 cannot sign OR complete before step 1 is SIGNED.
		if c, b := do(t, app, http.MethodPost, base2+"/fields/"+field2ID, "", map[string]any{"value": signaturePNG(t), "isBase64": true}); c != http.StatusForbidden {
			t.Fatalf("seq step 2 signField out of turn: want 403, got %d (%s)", c, b)
		}
		if c, b := do(t, app, http.MethodPost, base2+"/complete", "", map[string]any{}); c != http.StatusForbidden {
			t.Fatalf("seq step 2 complete out of turn: want 403, got %d (%s)", c, b)
		}

		// Step 1 signs and completes.
		if c, b := do(t, app, http.MethodPost, base1+"/fields/"+field1ID, "", map[string]any{"value": "OK"}); c != http.StatusOK {
			t.Fatalf("seq step 1 sign: %d (%s)", c, b)
		}
		if c, b := do(t, app, http.MethodPost, base1+"/complete", "", map[string]any{}); c != http.StatusOK {
			t.Fatalf("seq step 1 complete: %d (%s)", c, b)
		}

		// Step 2 can now sign and complete, sealing the PDF.
		if c, b := do(t, app, http.MethodPost, base2+"/fields/"+field2ID, "", map[string]any{"value": signaturePNG(t), "isBase64": true}); c != http.StatusOK {
			t.Fatalf("seq step 2 sign after turn: %d (%s)", c, b)
		}
		c, b := do(t, app, http.MethodPost, base2+"/complete", "", map[string]any{})
		if c != http.StatusOK || decode(t, b)["sealed"] != true {
			t.Fatalf("seq step 2 complete: want 200 sealed, got %d (%s)", c, b)
		}

		// --- PARALLEL: step 2 may complete before step 1 ---
		code, body = do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
			"title": "Parallel Compatibility", "pdfBase64": pdfB64, "signingOrder": "PARALLEL",
		})
		if code != http.StatusCreated {
			t.Fatalf("create par: %d (%s)", code, body)
		}
		parDocID := decode(t, body)["id"].(string)

		_, pb1 := do(t, app, http.MethodPost, "/v1/esign/documents/"+parDocID+"/recipients", org, map[string]any{
			"email": "p1@acme.test", "role": "SIGNER", "signingOrder": 1,
		})
		pRec1, pTok1 := decode(t, pb1)["id"].(string), decode(t, pb1)["token"].(string)

		_, pb2 := do(t, app, http.MethodPost, "/v1/esign/documents/"+parDocID+"/recipients", org, map[string]any{
			"email": "p2@acme.test", "role": "SIGNER", "signingOrder": 2,
		})
		pRec2, pTok2 := decode(t, pb2)["id"].(string), decode(t, pb2)["token"].(string)

		_, pf1 := do(t, app, http.MethodPost, "/v1/esign/documents/"+parDocID+"/fields", org, map[string]any{
			"recipientId": pRec1, "type": "TEXT", "page": 1, "positionX": 10, "positionY": 60,
		})
		pField1 := decode(t, pf1)["id"].(string)

		_, pf2 := do(t, app, http.MethodPost, "/v1/esign/documents/"+parDocID+"/fields", org, map[string]any{
			"recipientId": pRec2, "type": "TEXT", "page": 1, "positionX": 50, "positionY": 60,
		})
		pField2 := decode(t, pf2)["id"].(string)

		if c, b := do(t, app, http.MethodPost, "/v1/esign/documents/"+parDocID+"/send", org, nil); c != http.StatusOK {
			t.Fatalf("send par: %d (%s)", c, b)
		}

		pBase1 := "/v1/esign/o/" + org + "/sign/" + pTok1
		pBase2 := "/v1/esign/o/" + org + "/sign/" + pTok2

		// Step 2 signs & completes FIRST under PARALLEL.
		if c, b := do(t, app, http.MethodPost, pBase2+"/fields/"+pField2, "", map[string]any{"value": "Second first"}); c != http.StatusOK {
			t.Fatalf("parallel step 2 sign: %d (%s)", c, b)
		}
		if c, b := do(t, app, http.MethodPost, pBase2+"/complete", "", map[string]any{}); c != http.StatusOK {
			t.Fatalf("parallel step 2 complete: %d (%s)", c, b)
		}
		// Step 1 finishes second and seals the document.
		if c, b := do(t, app, http.MethodPost, pBase1+"/fields/"+pField1, "", map[string]any{"value": "First second"}); c != http.StatusOK {
			t.Fatalf("parallel step 1 sign: %d (%s)", c, b)
		}
		c, b = do(t, app, http.MethodPost, pBase1+"/complete", "", map[string]any{})
		if c != http.StatusOK || decode(t, b)["sealed"] != true {
			t.Fatalf("parallel step 1 complete: want 200 sealed, got %d (%s)", c, b)
		}
	})
}
