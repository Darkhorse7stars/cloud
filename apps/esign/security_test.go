package esign

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"os"
	"strings"
	"testing"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// TestCrossTenantTokenMismatchOnAllSignerRoutes proves a valid token minted
// under orgA is refused with 404 on EVERY signer endpoint (view, sign field,
// complete, reject) when presented under orgB.
func TestCrossTenantTokenMismatchOnAllSignerRoutes(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, org, docID, token := seeded(t)
		_, dv := do(t, app, http.MethodGet, "/v1/esign/documents/"+docID, org, nil)
		fieldID := decode(t, dv)["fields"].([]any)[0].(map[string]any)["id"].(string)

		wrongBase := "/v1/esign/o/other-org/sign/" + token
		for _, tc := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, wrongBase, nil},
			{http.MethodPost, wrongBase + "/fields/" + fieldID, map[string]any{"value": "Dana Lee"}},
			{http.MethodPost, wrongBase + "/complete", map[string]any{}},
			{http.MethodPost, wrongBase + "/reject", map[string]any{"reason": "nope"}},
		} {
			code, body := do(t, app, tc.method, tc.path, "", tc.body)
			if code != http.StatusNotFound {
				t.Errorf("%s %s: want 404, got %d (%s)", tc.method, tc.path, code, body)
			}
			if !strings.Contains(string(body), "unknown signing token") {
				t.Errorf("%s %s: unexpected body %s", tc.method, tc.path, body)
			}
		}
	})
}

// TestAlreadySignedAndCompletedReplayRefused proves replay attacks are blocked:
//   - signing the same field twice -> 409
//   - completing before all fields are filled -> 400 naming remaining count
//   - completing twice / signing / rejecting after completion -> 409
//   - re-sending a COMPLETED document -> 409
//   - adding recipients or fields after send -> 409
func TestAlreadySignedAndCompletedReplayRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, org, docID, token := seeded(t)
		_, dv := do(t, app, http.MethodGet, "/v1/esign/documents/"+docID, org, nil)
		doc := decode(t, dv)
		fieldID := doc["fields"].([]any)[0].(map[string]any)["id"].(string)
		recID := doc["recipients"].([]any)[0].(map[string]any)["id"].(string)

		// Adding a field after send -> 409.
		if code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org,
			map[string]any{"recipientId": recID, "type": "DATE", "page": 1}); code != http.StatusConflict {
			t.Fatalf("add field after send: want 409, got %d (%s)", code, body)
		}

		// Re-sending PENDING is idempotent -> 200.
		if code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, nil); code != http.StatusOK {
			t.Fatalf("re-send pending: want 200, got %d (%s)", code, body)
		}

		base := "/v1/esign/o/" + org + "/sign/" + token

		// Completing before filling all fields -> 400 naming remaining count.
		code, body := do(t, app, http.MethodPost, base+"/complete", "", map[string]any{})
		if code != http.StatusBadRequest || !strings.Contains(string(body), "1") {
			t.Fatalf("incomplete complete: want 400 naming 1 remaining, got %d (%s)", code, body)
		}

		// Fill the signature field once -> 200.
		if code, body := do(t, app, http.MethodPost, base+"/fields/"+fieldID, "", map[string]any{"value": "Dana Lee"}); code != http.StatusOK {
			t.Fatalf("first sign field: want 200, got %d (%s)", code, body)
		}

		// Replay: fill the same field a second time -> 409.
		if code, body := do(t, app, http.MethodPost, base+"/fields/"+fieldID, "", map[string]any{"value": "Dana Lee"}); code != http.StatusConflict {
			t.Fatalf("replay sign field: want 409, got %d (%s)", code, body)
		}

		// Complete -> 200 and seals to COMPLETED.
		code, body = do(t, app, http.MethodPost, base+"/complete", "", map[string]any{})
		if code != http.StatusOK || decode(t, body)["sealed"] != true {
			t.Fatalf("complete: want 200 sealed, got %d (%s)", code, body)
		}

		// Replays after completion -> all 409.
		for _, tc := range []struct {
			name, path string
			org        string
			body       any
		}{
			{"replay complete", base + "/complete", "", map[string]any{}},
			{"replay field after complete", base + "/fields/" + fieldID, "", map[string]any{"value": "Again"}},
			{"reject after complete", base + "/reject", "", map[string]any{"reason": "too late"}},
			{"send completed doc", "/v1/esign/documents/" + docID + "/send", org, map[string]any{}},
		} {
			if code, body := do(t, app, http.MethodPost, tc.path, tc.org, tc.body); code != http.StatusConflict {
				t.Errorf("%s: want 409, got %d (%s)", tc.name, code, body)
			}
		}
	})
}

// TestCrossRecipientFieldWriteRefused proves a valid signing token for signer A
// cannot fill a field assigned to signer B (refused 401).
func TestCrossRecipientFieldWriteRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"
		pdf, err := os.ReadFile("testdata/example.pdf")
		if err != nil {
			t.Fatal(err)
		}

		_, b := do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
			"title": "Two Party NDA", "pdfBase64": base64.StdEncoding.EncodeToString(pdf),
		})
		docID := decode(t, b)["id"].(string)

		_, b = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org, map[string]any{"email": "a@acme.test", "name": "Alice"})
		recA := decode(t, b)
		_, b = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org, map[string]any{"email": "b@acme.test", "name": "Bob"})
		recB := decode(t, b)

		_, b = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org, map[string]any{
			"recipientId": recA["id"], "type": "SIGNATURE", "page": 1, "positionX": 10, "positionY": 60,
		})
		fieldA := decode(t, b)["id"].(string)
		_, b = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org, map[string]any{
			"recipientId": recB["id"], "type": "SIGNATURE", "page": 1, "positionX": 50, "positionY": 60,
		})
		fieldB := decode(t, b)["id"].(string)

		if code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, nil); code != http.StatusOK {
			t.Fatalf("send: %d (%s)", code, body)
		}

		// Signer A attempts to write Signer B's field -> 401.
		code, body := do(t, app, http.MethodPost,
			"/v1/esign/o/"+org+"/sign/"+recA["token"].(string)+"/fields/"+fieldB, "",
			map[string]any{"value": "Spoofed"})
		if code != http.StatusUnauthorized {
			t.Fatalf("cross-recipient field write: want 401, got %d (%s)", code, body)
		}

		// Signer A's own view never reveals Signer B's field or recipientId.
		code, body = do(t, app, http.MethodGet, "/v1/esign/o/"+org+"/sign/"+recA["token"].(string), "", nil)
		if code != http.StatusOK {
			t.Fatalf("signer A view: %d (%s)", code, body)
		}
		fields := decode(t, body)["fields"].([]any)
		if len(fields) != 1 || fields[0].(map[string]any)["id"] != fieldA {
			t.Fatalf("signer A view leaked fields: %s", body)
		}
		if _, hasRecID := fields[0].(map[string]any)["recipientId"]; hasRecID {
			t.Fatalf("signer view must omit recipientId: %s", body)
		}
	})
}

// TestRejectFlowEndsDocumentForEveryone proves declining transitions the
// document to REJECTED, records the reason and audit event, and blocks all
// further signing, completion, rejection, or re-sending.
func TestRejectFlowEndsDocumentForEveryone(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, org, docID, token := seeded(t)
		_, dv := do(t, app, http.MethodGet, "/v1/esign/documents/"+docID, org, nil)
		fieldID := decode(t, dv)["fields"].([]any)[0].(map[string]any)["id"].(string)

		base := "/v1/esign/o/" + org + "/sign/" + token
		code, body := do(t, app, http.MethodPost, base+"/reject", "", map[string]any{"reason": "Terms changed"})
		if code != http.StatusOK {
			t.Fatalf("reject: want 200, got %d (%s)", code, body)
		}
		if decode(t, body)["status"] != "REJECTED" {
			t.Fatalf("reject status: %s", body)
		}

		// Document status is REJECTED and recipient carries rejectionReason.
		_, dv = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID, org, nil)
		doc := decode(t, dv)
		if doc["status"] != "REJECTED" {
			t.Fatalf("doc status want REJECTED, got %v", doc["status"])
		}
		rec := doc["recipients"].([]any)[0].(map[string]any)
		if rec["signingStatus"] != "REJECTED" || rec["rejectionReason"] != "Terms changed" {
			t.Fatalf("recipient rejection not recorded: %v", rec)
		}

		// Subsequent sign, complete, reject, send are all refused 409.
		for _, tc := range []struct {
			name, path, caller string
			body               any
		}{
			{"sign after reject", base + "/fields/" + fieldID, "", map[string]any{"value": "Dana"}},
			{"complete after reject", base + "/complete", "", map[string]any{}},
			{"repeat reject", base + "/reject", "", map[string]any{"reason": "again"}},
			{"resend rejected", "/v1/esign/documents/" + docID + "/send", org, map[string]any{}},
		} {
			if code, body := do(t, app, http.MethodPost, tc.path, tc.caller, tc.body); code != http.StatusConflict {
				t.Errorf("%s: want 409, got %d (%s)", tc.name, code, body)
			}
		}

		// Audit trail contains DOCUMENT_RECIPIENT_REJECTED with reason.
		_, ab := do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/audit", org, nil)
		var found bool
		for _, e := range decode(t, ab)["entries"].([]any) {
			em := e.(map[string]any)
			if em["type"] == "DOCUMENT_RECIPIENT_REJECTED" {
				if data, ok := em["data"].(map[string]any); ok && data["reason"] == "Terms changed" {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("audit trail missing DOCUMENT_RECIPIENT_REJECTED with reason: %s", ab)
		}
	})
}

// TestFieldFallbacksCCAndDataURLStripping verifies:
//   - data: URL prefixes on PDF upload and drawn signature images are stripped
//   - DATE, NAME, EMAIL fields auto-fill when value is omitted, while TEXT requires one
//   - CC recipients start SENT/SIGNED, are omitted from send links, and do not block sealing
func TestFieldFallbacksCCAndDataURLStripping(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"
		pdf, err := os.ReadFile("testdata/example.pdf")
		if err != nil {
			t.Fatal(err)
		}

		// Upload with data: URL prefix.
		dataURLPDF := "data:application/pdf;base64," + base64.StdEncoding.EncodeToString(pdf)
		code, body := do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
			"title": "Offer Letter.pdf", "pdfBase64": dataURLPDF,
		})
		if code != http.StatusCreated {
			t.Fatalf("create with data url: %d (%s)", code, body)
		}
		docID := decode(t, body)["id"].(string)

		// Sending with 0 recipients -> 400.
		if code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, nil); code != http.StatusBadRequest {
			t.Fatalf("send with no recipients: want 400, got %d (%s)", code, body)
		}

		// Add CC recipient (starts SENT/SIGNED) and SIGNER recipient.
		_, _ = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org, map[string]any{
			"email": "legal@acme.test", "name": "Legal CC", "role": "CC",
		})
		_, b := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org, map[string]any{
			"email": "hire@acme.test", "name": "Casey Hire", "role": "SIGNER",
		})
		rec := decode(t, b)
		recID := rec["id"].(string)
		tok := rec["token"].(string)

		// Sending when signer has 0 fields -> 400 naming email.
		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, nil)
		if code != http.StatusBadRequest || !strings.Contains(string(body), "hire@acme.test") {
			t.Fatalf("send unprepared signer: want 400 naming email, got %d (%s)", code, body)
		}

		// Add SIGNATURE, DATE, NAME, EMAIL, TEXT fields.
		fieldIDs := map[string]string{}
		for i, ft := range []string{"SIGNATURE", "DATE", "NAME", "EMAIL", "TEXT"} {
			c, fb := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org, map[string]any{
				"recipientId": recID, "type": ft, "page": 1, "positionX": 10, "positionY": float64(20 + i*12), "width": 30, "height": 6,
			})
			if c != http.StatusCreated {
				t.Fatalf("add %s field: %d (%s)", ft, c, fb)
			}
			fieldIDs[ft] = decode(t, fb)["id"].(string)
		}

		// Send: only SIGNER gets a link, not CC.
		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, nil)
		if code != http.StatusOK {
			t.Fatalf("send: %d (%s)", code, body)
		}
		links := decode(t, body)["recipients"].([]any)
		if len(links) != 1 || links[0].(map[string]any)["email"] != "hire@acme.test" {
			t.Fatalf("send links should include only SIGNER, got: %s", body)
		}

		base := "/v1/esign/o/" + org + "/sign/" + tok

		// Signature with data:image/png;base64, prefix succeeds.
		if c, fb := do(t, app, http.MethodPost, base+"/fields/"+fieldIDs["SIGNATURE"], "",
			map[string]any{"value": "data:image/png;base64," + signaturePNG(t), "isBase64": true}); c != http.StatusOK {
			t.Fatalf("sign image with data url: %d (%s)", c, fb)
		}

		// DATE, NAME, EMAIL accept omitted value and auto-fill.
		for _, ft := range []string{"DATE", "NAME", "EMAIL"} {
			if c, fb := do(t, app, http.MethodPost, base+"/fields/"+fieldIDs[ft], "", map[string]any{}); c != http.StatusOK {
				t.Fatalf("auto-fill %s: %d (%s)", ft, c, fb)
			}
		}

		// TEXT requires a value -> 400 when omitted, 200 when supplied.
		if c, fb := do(t, app, http.MethodPost, base+"/fields/"+fieldIDs["TEXT"], "", map[string]any{}); c != http.StatusBadRequest {
			t.Fatalf("omitted TEXT: want 400, got %d (%s)", c, fb)
		}
		if c, fb := do(t, app, http.MethodPost, base+"/fields/"+fieldIDs["TEXT"], "", map[string]any{"value": "Accepted"}); c != http.StatusOK {
			t.Fatalf("fill TEXT: %d (%s)", c, fb)
		}

		// Complete seals even with CC recipient present.
		code, body = do(t, app, http.MethodPost, base+"/complete", "", map[string]any{})
		if code != http.StatusOK || decode(t, body)["sealed"] != true {
			t.Fatalf("complete with CC: want sealed, got %d (%s)", code, body)
		}

		// Download filename strips duplicate .pdf and adds _signed.pdf.
		code, body = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/download", org, nil)
		if code != http.StatusOK {
			t.Fatalf("download: %d (%s)", code, body)
		}
		dl := decode(t, body)
		if dl["filename"] != "Offer_Letter_signed.pdf" {
			t.Errorf("filename = %v, want Offer_Letter_signed.pdf", dl["filename"])
		}
		rawPDF, err := base64.StdEncoding.DecodeString(dl["pdfBase64"].(string))
		if err != nil || !bytes.Contains(rawPDF, []byte("adbe.pkcs7.detached")) {
			t.Fatalf("sealed PDF missing PKCS#7 seal (err=%v)", err)
		}
	})
}

// TestHealthOnlyWhenBlobsOrMasterMissing proves esign degrades safely to
// health-only (never falling back to storing PDFs in SQLite or unblinded tokens).
func TestHealthOnlyWhenBlobsOrMasterMissing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		master []byte
		blobs  *memVFS
	}{
		{"nil blobs", testMaster, nil},
		{"nil master key", nil, newMemVFS()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = Shutdown(nil)
			app := zip.New(zip.Config{Logger: luxlog.New("test")})
			t.Setenv("CLOUD_DATA_DIR", t.TempDir())
			var b = tc.blobs
			var err error
			if b == nil {
				err = useWith(app, cloud.Deps{MasterKey: tc.master}, nil, nil)
			} else {
				err = useWith(app, cloud.Deps{MasterKey: tc.master}, b, nil)
			}
			if err != nil {
				t.Fatalf("useWith: %v", err)
			}
			t.Cleanup(func() { _ = Shutdown(nil) })

			code, body := do(t, app, http.MethodGet, "/v1/esign/health", "", nil)
			if code != http.StatusOK || decode(t, body)["status"] != "ok" {
				t.Fatalf("health: want 200 ok, got %d (%s)", code, body)
			}
			code, _ = do(t, app, http.MethodGet, "/v1/esign/documents", "acme", nil)
			if code != http.StatusNotFound {
				t.Fatalf("documents route on health-only boot: want 404, got %d", code)
			}
		})
	}
}
