package esign

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"zap-proto.io/zip"
)

// TestTheSendersWholeLifecycle drives the sender's surface the way a console does,
// through the real router as a validated admin: an empty org lists nothing (an empty
// list, not a 404), a document is created, read, given recipients and fields, sent,
// signed by everyone and read back as evidence, and another document is voided.
func TestTheSendersWholeLifecycle(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"

		// A new org has no documents, and says so as a list.
		code, body := send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents", nil)
		if code != http.StatusOK || string(body) != `{"documents":[]}` {
			t.Fatalf("an empty org's list: %d %s, want 200 {\"documents\":[]}", code, body)
		}

		// Create.
		docID, _ := draft(t, app, org, "Consulting Agreement", "PARALLEL")
		code, body = send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents/"+docID, nil)
		got := decode(t, body)
		if code != http.StatusOK || got["status"] != "DRAFT" || got["title"] != "Consulting Agreement" ||
			len(got["recipients"].([]any)) != 0 || len(got["fields"].([]any)) != 0 {
			t.Fatalf("a new document: %d %s", code, body)
		}

		// Recipients and fields, and a send that cannot yet work: no one has anything
		// to fill.
		aliceID, aliceTok := recipient(t, app, org, docID, "alice@example.test", "Alice")
		bobID, bobTok := recipient(t, app, org, docID, "bob@example.test", "Bob")
		if code, body := send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents/"+docID+"/send", map[string]any{}); code != http.StatusBadRequest ||
			!strings.Contains(string(body), "alice@example.test has no fields") {
			t.Errorf("send with an unplaced signer: %d %s", code, body)
		}
		if code, body := send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents/"+docID+"/fields",
			map[string]any{"recipientId": "someone-elses", "type": "TEXT"}); code != http.StatusNotFound {
			t.Errorf("a field for a stranger: %d %s, want 404", code, body)
		}
		if code, body := send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents/"+docID+"/fields",
			map[string]any{"recipientId": aliceID, "type": "SCRIBBLE"}); code != http.StatusBadRequest {
			t.Errorf("a field of no kind: %d %s, want 400", code, body)
		}
		aliceField := place(t, app, org, docID, aliceID, "TEXT", 50)
		bobField := place(t, app, org, docID, bobID, "SIGNATURE", 60)

		// The list now carries it, newest first, with its parties.
		code, body = send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents", nil)
		list := decode(t, body)["documents"].([]any)
		if code != http.StatusOK || len(list) != 1 || list[0].(map[string]any)["id"] != docID ||
			len(list[0].(map[string]any)["recipients"].([]any)) != 2 || len(list[0].(map[string]any)["fields"].([]any)) != 2 {
			t.Fatalf("list after setup: %d %s", code, body)
		}

		// Send, then no more changes to who signs what.
		code, body = send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents/"+docID+"/send", map[string]any{})
		if code != http.StatusOK || decode(t, body)["status"] != "PENDING" || len(decode(t, body)["recipients"].([]any)) != 2 {
			t.Fatalf("send: %d %s", code, body)
		}
		if code, body := send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients",
			map[string]any{"email": "late@example.test"}); code != http.StatusConflict {
			t.Errorf("a recipient after send: %d %s, want 409", code, body)
		}

		// Everyone signs.
		for _, s := range []struct{ tok, field, value string }{
			{aliceTok, aliceField, "Net 30"},
			{bobTok, bobField, "Bob"},
		} {
			base := "/v1/esign/o/" + org + "/sign/" + s.tok
			if code, body := do(t, app, http.MethodPost, base+"/fields/"+s.field, "", map[string]any{"value": s.value}); code != http.StatusOK {
				t.Fatalf("fill: %d %s", code, body)
			}
			if code, body := do(t, app, http.MethodPost, base+"/complete", "", map[string]any{}); code != http.StatusOK {
				t.Fatalf("complete: %d %s", code, body)
			}
		}

		// Read back: completed, with the evidence.
		code, body = send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents/"+docID, nil)
		done := decode(t, body)
		if code != http.StatusOK || done["status"] != "COMPLETED" || done["completedAt"] == nil {
			t.Fatalf("after signing: %d %s", code, body)
		}
		for _, r := range done["recipients"].([]any) {
			if m := r.(map[string]any); m["signingStatus"] != "SIGNED" || m["signedAt"] == nil {
				t.Errorf("recipient after signing = %v", m)
			}
			if _, leaked := r.(map[string]any)["token"]; leaked {
				t.Errorf("a listed recipient carries a token: %v", r)
			}
		}
		code, body = send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents/"+docID+"/download", nil)
		if dl := decode(t, body); code != http.StatusOK || dl["sealed"] != true || dl["status"] != "COMPLETED" || dl["filename"] != "Consulting_Agreement_signed.pdf" {
			t.Errorf("download: %d %s", code, body[:min(len(body), 200)])
		}
		counts := trail(t, app, org, docID)
		for typ, n := range map[string]int{
			"DOCUMENT_CREATED": 1, "RECIPIENT_CREATED": 2, "FIELD_CREATED": 2, "DOCUMENT_SENT": 1,
			"DOCUMENT_FIELD_INSERTED": 2, "DOCUMENT_RECIPIENT_COMPLETED": 2, "DOCUMENT_COMPLETED": 1, "DOCUMENT_SEALED": 1,
		} {
			if counts[typ] != n {
				t.Errorf("trail has %d %s, want %d (%v)", counts[typ], typ, n, counts)
			}
		}

		// A completed document cannot be voided; a draft and a pending one can.
		if code, body := send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents/"+docID+"/void", map[string]any{}); code != http.StatusConflict {
			t.Errorf("void a completed document: %d %s, want 409", code, body)
		}
		pending, _ := draft(t, app, org, "Superseded", "PARALLEL")
		rid, tok := recipient(t, app, org, pending, "carol@example.test", "Carol")
		place(t, app, org, pending, rid, "TEXT", 50)
		sendDoc(t, app, org, pending)
		code, body = send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents/"+pending+"/void", map[string]any{"reason": "replaced"})
		if code != http.StatusOK || decode(t, body)["status"] != "VOIDED" {
			t.Fatalf("void: %d %s", code, body)
		}
		if code, _ := do(t, app, http.MethodGet, "/v1/esign/o/"+org+"/sign/"+tok, "", nil); code != http.StatusGone {
			t.Errorf("a voided document's link: %d, want 410", code)
		}
		_, body = send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents", nil)
		if n := len(decode(t, body)["documents"].([]any)); n != 2 {
			t.Errorf("the list holds %d documents, want 2", n)
		}
	})
}

// TestAnotherOrgSeesNothingOfTheSendersDocuments pins tenant isolation on the sender's
// routes: the same admin role in another org lists nothing and finds nothing of the
// first org's — each route a 404, never a 403 that would confirm the id exists.
func TestAnotherOrgSeesNothingOfTheSendersDocuments(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		docID, _ := draft(t, app, "acme", "Private", "PARALLEL")
		rid, _ := recipient(t, app, "acme", docID, "alice@example.test", "Alice")
		place(t, app, "acme", docID, rid, "TEXT", 50)

		globex := role{name: "an admin of another org", org: "globex", orgAdmin: true}
		if code, body := send(t, app, globex, http.MethodGet, "/v1/esign/documents", nil); code != http.StatusOK || string(body) != `{"documents":[]}` {
			t.Errorf("another org's list: %d %s", code, body)
		}
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/v1/esign/documents/" + docID, nil},
			{http.MethodGet, "/v1/esign/documents/" + docID + "/download", nil},
			{http.MethodGet, "/v1/esign/documents/" + docID + "/audit", nil},
			{http.MethodPost, "/v1/esign/documents/" + docID + "/recipients", map[string]any{"email": "x@example.test"}},
			{http.MethodPost, "/v1/esign/documents/" + docID + "/fields", map[string]any{"recipientId": rid, "type": "TEXT"}},
			{http.MethodPost, "/v1/esign/documents/" + docID + "/send", map[string]any{}},
			{http.MethodPost, "/v1/esign/documents/" + docID + "/void", map[string]any{}},
		} {
			if code, body := send(t, app, globex, c.method, c.path, c.body); code != http.StatusNotFound {
				t.Errorf("%s %s from another org: %d %s, want 404", c.method, c.path, code, body)
			}
		}
		// And nothing it tried changed the document.
		if _, body := send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents/"+docID, nil); decode(t, body)["status"] != "DRAFT" {
			t.Errorf("a foreign call changed the document: %s", body)
		}
	})
}

// TestAnUploadThatIsNotAPDFIsRefused pins what a create accepts. Anything the seal
// could not stamp is refused at the upload, with the sender's own envelope, instead
// of being stored, sent to signers, and failing when the last one completes.
func TestAnUploadThatIsNotAPDFIsRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		_, pdf := draft(t, app, "acme", "Control", "PARALLEL")
		enc := base64.StdEncoding.EncodeToString

		for name, c := range map[string]struct{ title, pdf, want string }{
			"plain text":                {"T", enc([]byte("hello, this is a text file")), "not a readable PDF"},
			"HTML":                      {"T", enc([]byte("<html><body>%PDF-</body></html>")), "not a readable PDF"},
			"a header and nothing else": {"T", enc([]byte("%PDF-1.7\n")), "not a readable PDF"},
			"a header over garbage":     {"T", enc(append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte{0xde, 0xad}, 200)...)), "not a readable PDF"},
			"a PDF cut in half":         {"T", enc(pdf[:len(pdf)/2]), "not a readable PDF"},
			"a PNG":                     {"T", enc(pngOf(t, 4, 4)), "not a readable PDF"},
			"not base64":                {"T", "!!! not base64 !!!", "invalid pdfBase64"},
			"empty":                     {"T", "", "pdfBase64 required"},
			"no title":                  {"", enc(pdf), "title required"},
		} {
			code, body := send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents", map[string]any{"title": c.title, "pdfBase64": c.pdf})
			if code != http.StatusBadRequest || !strings.HasPrefix(string(body), `{"error":"`) || !strings.Contains(string(body), c.want) {
				t.Errorf("%s: %d %s, want a 400 {\"error\":\"…%s…\"}", name, code, body, c.want)
			}
		}
		// Refused uploads left nothing behind.
		if _, body := send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents", nil); len(decode(t, body)["documents"].([]any)) != 1 {
			t.Errorf("a refused upload created a document: %s", body)
		}
		// And a data: URL of a real PDF is still welcome.
		if code, body := send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents",
			map[string]any{"title": "T", "pdfBase64": "data:application/pdf;base64," + enc(pdf)}); code != http.StatusCreated {
			t.Errorf("a data URL PDF: %d %s", code, body)
		}
	})
}

// TestABodyOverTheCapIsRefusedAs413 drives the op itself with a body measured over
// maxBody. The request never gets this far through the router — the deployment's own
// ceiling is lower (TestTheBodyCapIsTheEdgesRatherThanEsigns) — so this is what the
// route answers if that ceiling is ever raised: the refusal comes after the tenant
// is known and before the body is read.
func TestABodyOverTheCapIsRefusedAs413(t *testing.T) {
	mountApp(t)
	var in esignUploadIn
	if err := in.UnmarshalJSON(bytes.Repeat([]byte{' '}, maxBody+1)); err != nil {
		t.Fatalf("an oversize body is not a parse error, it is the op's 413: %v", err)
	}
	if !in.Oversize() {
		t.Fatal("a body past maxBody is not measured as oversize")
	}
	_, err := ops{s: mounted}.doCreateDocument(context.Background(), "acme", &in)
	he, ok := err.(*zip.HTTPError)
	if !ok || he.Status != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize create = %v, want 413", err)
	}
}
