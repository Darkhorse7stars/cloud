package esign

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	"hanzo.ai/cloud/internal/sqltest"
	"zap-proto.io/zip"
)

// This file is the whole public path a signer's browser walks, over the real routes
// with no account: open the link, fill the fields, finish, keep the signed copy —
// and everything that must be refused along the way.

// place adds one field of kind for a recipient of a draft and returns its id.
func place(t *testing.T, app *zip.App, org, docID, recipient, kind string, y int) string {
	t.Helper()
	code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org, map[string]any{
		"recipientId": recipient, "type": kind, "page": 1, "positionX": 10, "positionY": y, "width": 30, "height": 5,
	})
	if code != http.StatusCreated {
		t.Fatalf("place %s: %d %s", kind, code, body)
	}
	return decode(t, body)["id"].(string)
}

// recipient adds a signer to a draft and returns its id and token.
func recipient(t *testing.T, app *zip.App, org, docID, email, name string) (id, token string) {
	t.Helper()
	code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org,
		map[string]any{"email": email, "name": name, "role": "SIGNER"})
	if code != http.StatusCreated {
		t.Fatalf("add %s: %d %s", email, code, body)
	}
	m := decode(t, body)
	return m["id"].(string), m["token"].(string)
}

// draft uploads the example PDF as a draft and returns its id and the PDF bytes.
func draft(t *testing.T, app *zip.App, org, title, order string) (string, []byte) {
	t.Helper()
	pdf, err := os.ReadFile("testdata/example.pdf")
	if err != nil {
		t.Fatal(err)
	}
	code, body := do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
		"title": title, "pdfBase64": base64.StdEncoding.EncodeToString(pdf), "signingOrder": order,
	})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	return decode(t, body)["id"].(string), pdf
}

func sendDoc(t *testing.T, app *zip.App, org, docID string) {
	t.Helper()
	if code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, map[string]any{}); code != http.StatusOK {
		t.Fatalf("send: %d %s", code, body)
	}
}

// view is the signer's GET, from the address a browser at ip would come from.
func view(t *testing.T, app *zip.App, org, token, ip string) map[string]any {
	t.Helper()
	code, body := doWith(t, app, http.MethodGet, "/v1/esign/o/"+org+"/sign/"+token, "", map[string]string{"X-Forwarded-For": ip}, nil)
	if code != http.StatusOK {
		t.Fatalf("view: %d %s", code, body)
	}
	return decode(t, body)
}

// trail counts the audit entries of each type.
func trail(t *testing.T, app *zip.App, org, docID string) map[string]int {
	t.Helper()
	code, body := do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/audit", org, nil)
	if code != http.StatusOK {
		t.Fatalf("audit: %d %s", code, body)
	}
	counts := map[string]int{}
	for _, e := range decode(t, body)["entries"].([]any) {
		counts[e.(map[string]any)["type"].(string)]++
	}
	return counts
}

// TestABrowserSignsFromTheLinkToTheSignedCopy walks two signers through everything
// a signing page does, and then keeps the copy.
func TestABrowserSignsFromTheLinkToTheSignedCopy(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"
		docID, orig := draft(t, app, org, "Master Services Agreement", "PARALLEL")
		aliceID, aliceTok := recipient(t, app, org, docID, "alice@example.test", "Alice Approver")
		bobID, bobTok := recipient(t, app, org, docID, "bob@example.test", "Bob Signer")
		aliceSig := place(t, app, org, docID, aliceID, "SIGNATURE", 60)
		aliceName := place(t, app, org, docID, aliceID, "NAME", 66)
		aliceMail := place(t, app, org, docID, aliceID, "EMAIL", 72)
		aliceDate := place(t, app, org, docID, aliceID, "DATE", 78)
		aliceText := place(t, app, org, docID, aliceID, "TEXT", 84)
		bobSig := place(t, app, org, docID, bobID, "SIGNATURE", 90)
		sendDoc(t, app, org, docID)

		// Open the link. The page gets the document, who the link says they are, the
		// PDF to show, and ONLY their own fields.
		first := view(t, app, org, aliceTok, "203.0.113.7")
		if d := first["document"].(map[string]any); d["status"] != "PENDING" || d["title"] != "Master Services Agreement" {
			t.Errorf("document = %v", d)
		}
		if r := first["recipient"].(map[string]any); r["email"] != "alice@example.test" || r["signingStatus"] != "NOT_SIGNED" || r["id"] != aliceID {
			t.Errorf("recipient = %v", r)
		}
		shown, err := base64.StdEncoding.DecodeString(first["pdfBase64"].(string))
		if err != nil || !bytes.Equal(shown, orig) {
			t.Errorf("the page is not shown the uploaded PDF (err %v)", err)
		}
		fields := first["fields"].([]any)
		if len(fields) != 5 {
			t.Fatalf("alice sees %d fields, want her 5: %v", len(fields), fields)
		}
		for _, f := range fields {
			if f.(map[string]any)["id"] == bobSig {
				t.Errorf("alice is shown bob's field")
			}
			if _, leaked := f.(map[string]any)["recipientId"]; leaked {
				t.Errorf("a signer's own view names recipients: %v", f)
			}
		}
		// Opening is recorded once, whatever the page reloads.
		view(t, app, org, aliceTok, "203.0.113.7")
		if n := trail(t, app, org, docID)["DOCUMENT_OPENED"]; n != 1 {
			t.Errorf("two views recorded %d opens, want 1", n)
		}

		// Finishing with fields left is refused, and says how many.
		base := "/v1/esign/o/" + org + "/sign/" + aliceTok
		code, body := do(t, app, http.MethodPost, base+"/complete", "", map[string]any{})
		if code != http.StatusBadRequest || !strings.Contains(string(body), "5 field(s) remaining") {
			t.Errorf("complete with nothing filled: %d %s", code, body)
		}

		// Fill: a typed signature, NAME and EMAIL and DATE falling back to what the
		// link knows and today, and free text.
		before := time.Now().UTC().Format("2006-01-02")
		for _, f := range []struct {
			id    string
			value map[string]any
		}{
			{aliceSig, map[string]any{"value": "Alice Approver", "isBase64": false}},
			{aliceName, map[string]any{}},
			{aliceMail, map[string]any{}},
			{aliceDate, map[string]any{}},
			{aliceText, map[string]any{"value": "PO-1234"}},
		} {
			if code, body := do(t, app, http.MethodPost, base+"/fields/"+f.id, "", f.value); code != http.StatusOK || decode(t, body)["inserted"] != true {
				t.Fatalf("fill %s: %d %s", f.id, code, body)
			}
		}
		after := time.Now().UTC().Format("2006-01-02")
		got := map[string]string{}
		for _, f := range view(t, app, org, aliceTok, "203.0.113.7")["fields"].([]any) {
			m := f.(map[string]any)
			if m["inserted"] != true {
				t.Errorf("field %v not marked inserted after fill", m["id"])
			}
			got[m["type"].(string)], _ = m["customText"].(string)
		}
		if got["NAME"] != "Alice Approver" || got["EMAIL"] != "alice@example.test" || got["TEXT"] != "PO-1234" {
			t.Errorf("filled values = %v", got)
		}
		if got["DATE"] != before && got["DATE"] != after {
			t.Errorf("DATE = %q, want today (%s)", got["DATE"], after)
		}

		// Alice finishes; the document is still waiting on Bob, and nobody can have the
		// signed copy yet.
		code, body = do(t, app, http.MethodPost, base+"/complete", "", map[string]any{})
		if code != http.StatusOK || decode(t, body)["documentStatus"] != "PENDING" || decode(t, body)["sealed"] != false {
			t.Fatalf("alice completes: %d %s", code, body)
		}
		code, body = do(t, app, http.MethodGet, base+"/download", "", nil)
		if code != http.StatusConflict || !strings.Contains(string(body), "not completed") {
			t.Errorf("a copy before completion: %d %s", code, body)
		}

		// Bob draws his signature in a canvas: a PNG data URL, which a page sends as the
		// value of a signature field. Finishing seals the document.
		bobBase := "/v1/esign/o/" + org + "/sign/" + bobTok
		view(t, app, org, bobTok, "198.51.100.23")
		if code, body := do(t, app, http.MethodPost, bobBase+"/fields/"+bobSig, "", map[string]any{
			"value": "data:image/png;base64," + signaturePNG(t), "isBase64": true,
		}); code != http.StatusOK {
			t.Fatalf("bob draws: %d %s", code, body)
		}
		code, body = do(t, app, http.MethodPost, bobBase+"/complete", "", map[string]any{})
		if code != http.StatusOK || decode(t, body)["documentStatus"] != "COMPLETED" || decode(t, body)["sealed"] != true {
			t.Fatalf("bob completes: %d %s", code, body)
		}

		// Each signer keeps the sealed copy — the same bytes the sender downloads —
		// which verifies, carries what they typed on its page, and ends with the
		// certificate.
		code, body = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/download", org, nil)
		if code != http.StatusOK {
			t.Fatalf("sender download: %d %s", code, body)
		}
		want := decode(t, body)["pdfBase64"].(string)
		for name, tok := range map[string]string{"alice": aliceTok, "bob": bobTok} {
			code, body := do(t, app, http.MethodGet, "/v1/esign/o/"+org+"/sign/"+tok+"/download", "", nil)
			if code != http.StatusOK {
				t.Fatalf("%s download: %d %s", name, code, body)
			}
			dl := decode(t, body)
			if dl["sealed"] != true || dl["status"] != "COMPLETED" || dl["filename"] != "Master_Services_Agreement_signed.pdf" || dl["id"] != docID {
				t.Errorf("%s download = %v", name, dl)
			}
			if dl["pdfBase64"] != want {
				t.Errorf("%s was given something other than the sealed PDF the sender has", name)
			}
		}
		sealed, _ := base64.StdEncoding.DecodeString(want)
		if ok, err := verifies(sealed); err != nil || !ok {
			t.Errorf("the copy does not verify: ok=%v err=%v", ok, err)
		}
		for _, typed := range []string{"PO-1234", "Alice Approver"} {
			if !stamped(t, sealed, typed) {
				t.Errorf("what alice typed (%q) is not stamped onto the PDF", typed)
			}
		}
		if stamped(t, sealed, "PO-9999") || stamped(t, orig, "PO-1234") {
			t.Errorf("the stamp check finds text that was never set")
		}

		// After completion the link has done its work: it no longer opens the document
		// (the sealed copy above is what is left of it), and every write is refused.
		if code, body := do(t, app, http.MethodGet, base, "", nil); code != http.StatusGone {
			t.Errorf("link after completion: %d %s, want 410", code, body)
		}
		for name, c := range map[string]struct {
			path string
			body map[string]any
		}{
			"fill again":     {base + "/fields/" + aliceText, map[string]any{"value": "changed"}},
			"complete again": {base + "/complete", map[string]any{}},
			"reject":         {base + "/reject", map[string]any{"reason": "changed my mind"}},
			"bob's field":    {bobBase + "/fields/" + bobSig, map[string]any{"value": "x"}},
		} {
			if code, body := do(t, app, http.MethodPost, c.path, "", c.body); code != http.StatusConflict {
				t.Errorf("%s after completion: %d %s, want 409", name, code, body)
			}
		}
	})
}

// TestTheSignerRoutesAnswerAnUnknownCallerOneWay pins that a stranger learns nothing:
// an invented token, a real token under the wrong org, and a real token of another
// tenant under its own org's name are the same 404 on every signer route, byte for
// byte, so nothing says "no such link" apart from "not yours".
func TestTheSignerRoutesAnswerAnUnknownCallerOneWay(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		docID, _ := draft(t, app, "acme", "NDA", "PARALLEL")
		rid, tok := recipient(t, app, "acme", docID, "alice@example.test", "Alice")
		fid := place(t, app, "acme", docID, rid, "TEXT", 50)
		sendDoc(t, app, "acme", docID)
		// A second tenant with a document of its own, and a link of its own.
		otherDoc, _ := draft(t, app, "globex", "Lease", "PARALLEL")
		orid, otherTok := recipient(t, app, "globex", otherDoc, "eve@example.test", "Eve")
		place(t, app, "globex", otherDoc, orid, "TEXT", 50)
		sendDoc(t, app, "globex", otherDoc)

		invented := strings.Repeat("a", 48)
		routes := func(org, token string) []struct {
			method, path string
			body         any
		} {
			base := "/v1/esign/o/" + org + "/sign/" + token
			return []struct {
				method, path string
				body         any
			}{
				{http.MethodGet, base, nil},
				{http.MethodPost, base + "/fields/" + fid, map[string]any{"value": "x"}},
				{http.MethodPost, base + "/complete", map[string]any{}},
				{http.MethodPost, base + "/reject", map[string]any{}},
				{http.MethodGet, base + "/download", nil},
			}
		}
		// What every one of these must answer, per route.
		for i, want := range routes("acme", invented) {
			wantCode, wantBody := do(t, app, want.method, want.path, "", want.body)
			if wantCode != http.StatusNotFound {
				t.Fatalf("%s %s with an invented token: %d %s, want 404", want.method, want.path, wantCode, wantBody)
			}
			for name, c := range map[string][]struct {
				method, path string
				body         any
			}{
				"real token, wrong org":    routes("globex", tok),
				"other tenant's own token": routes("acme", otherTok),
			} {
				code, body := do(t, app, c[i].method, c[i].path, "", c[i].body)
				if code != wantCode || !bytes.Equal(body, wantBody) {
					t.Errorf("%s: %s %s = %d %s, want exactly the invented token's %d %s", name, c[i].method, c[i].path, code, body, wantCode, wantBody)
				}
			}
		}
	})
}

// TestADocumentThatIsNotLiveRefusesTheSigner pins what a link does once the document
// is voided or a signer has declined: nothing but refuse, on every write and on the
// copy.
func TestADocumentThatIsNotLiveRefusesTheSigner(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"

		// Voided.
		docID, _ := draft(t, app, org, "NDA", "PARALLEL")
		rid, tok := recipient(t, app, org, docID, "alice@example.test", "Alice")
		fid := place(t, app, org, docID, rid, "TEXT", 50)
		sendDoc(t, app, org, docID)
		if code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/void", org, map[string]any{"reason": "superseded"}); code != http.StatusOK {
			t.Fatalf("void: %d %s", code, body)
		}
		base := "/v1/esign/o/" + org + "/sign/" + tok
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, base, nil},
			{http.MethodPost, base + "/fields/" + fid, map[string]any{"value": "x"}},
			{http.MethodPost, base + "/complete", map[string]any{}},
			{http.MethodPost, base + "/reject", map[string]any{}},
			{http.MethodGet, base + "/download", nil},
		} {
			if code, body := do(t, app, c.method, c.path, "", c.body); code != http.StatusGone || !strings.Contains(string(body), "voided") {
				t.Errorf("%s %s on a voided document: %d %s, want 410", c.method, c.path, code, body)
			}
		}

		// Declined: one signer rejecting ends it for everyone, and the other signer's
		// link then refuses writes and the copy.
		docID, _ = draft(t, app, org, "SOW", "PARALLEL")
		aliceID, aliceTok := recipient(t, app, org, docID, "alice@example.test", "Alice")
		bobID, bobTok := recipient(t, app, org, docID, "bob@example.test", "Bob")
		place(t, app, org, docID, aliceID, "TEXT", 50)
		bobField := place(t, app, org, docID, bobID, "TEXT", 60)
		sendDoc(t, app, org, docID)
		code, body := doWith(t, app, http.MethodPost, "/v1/esign/o/"+org+"/sign/"+aliceTok+"/reject", "",
			map[string]string{"X-Forwarded-For": "203.0.113.9"}, map[string]any{"reason": "wrong price"})
		if code != http.StatusOK || decode(t, body)["status"] != "REJECTED" {
			t.Fatalf("reject: %d %s", code, body)
		}
		bobBase := "/v1/esign/o/" + org + "/sign/" + bobTok
		// A declined document has ended every link on it: bob's page, his copy and his
		// writes are refused.
		for name, c := range map[string]struct {
			method, path string
			body         any
			want         int
		}{
			"view":     {http.MethodGet, bobBase, nil, http.StatusGone},
			"fill":     {http.MethodPost, bobBase + "/fields/" + bobField, map[string]any{"value": "x"}, http.StatusConflict},
			"complete": {http.MethodPost, bobBase + "/complete", map[string]any{}, http.StatusConflict},
			"download": {http.MethodGet, bobBase + "/download", nil, http.StatusGone},
		} {
			if code, body := do(t, app, c.method, c.path, "", c.body); code != c.want {
				t.Errorf("%s on a rejected document: %d %s, want %d", name, code, body, c.want)
			}
		}
		// The refusal is on the trail with its reason, who made it and from where.
		_, body = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/audit", org, nil)
		var found bool
		for _, e := range decode(t, body)["entries"].([]any) {
			m := e.(map[string]any)
			if m["type"] != "DOCUMENT_RECIPIENT_REJECTED" {
				continue
			}
			found = true
			if m["email"] != "alice@example.test" || m["ipAddress"] != "203.0.113.9" || !strings.Contains(fmt.Sprint(m["data"]), "wrong price") {
				t.Errorf("rejection entry = %v", m)
			}
		}
		if !found {
			t.Errorf("no rejection on the trail: %s", body)
		}
	})
}

// TestSequentialSignersWaitTheirTurnInTheBrowser pins the order a SEQUENTIAL
// document enforces: the second signer's page opens, and writes are refused until the
// first has signed. Declining is not signing and is allowed out of turn.
func TestSequentialSignersWaitTheirTurnInTheBrowser(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"
		docID, _ := draft(t, app, org, "NDA", "SEQUENTIAL")
		aliceID, aliceTok := recipient(t, app, org, docID, "alice@example.test", "Alice")
		bobID, bobTok := recipient(t, app, org, docID, "bob@example.test", "Bob")
		aliceField := place(t, app, org, docID, aliceID, "TEXT", 50)
		bobField := place(t, app, org, docID, bobID, "TEXT", 60)
		sendDoc(t, app, org, docID)
		aliceBase, bobBase := "/v1/esign/o/"+org+"/sign/"+aliceTok, "/v1/esign/o/"+org+"/sign/"+bobTok

		view(t, app, org, bobTok, "198.51.100.1") // the page opens
		if code, body := do(t, app, http.MethodPost, bobBase+"/fields/"+bobField, "", map[string]any{"value": "early"}); code != http.StatusForbidden {
			t.Errorf("bob fills before alice: %d %s, want 403", code, body)
		}
		if code, body := do(t, app, http.MethodPost, bobBase+"/complete", "", map[string]any{}); code != http.StatusForbidden {
			t.Errorf("bob completes before alice: %d %s, want 403", code, body)
		}

		if code, body := do(t, app, http.MethodPost, aliceBase+"/fields/"+aliceField, "", map[string]any{"value": "first"}); code != http.StatusOK {
			t.Fatalf("alice fills: %d %s", code, body)
		}
		if code, body := do(t, app, http.MethodPost, aliceBase+"/complete", "", map[string]any{}); code != http.StatusOK {
			t.Fatalf("alice completes: %d %s", code, body)
		}

		if code, body := do(t, app, http.MethodPost, bobBase+"/fields/"+bobField, "", map[string]any{"value": "second"}); code != http.StatusOK {
			t.Fatalf("bob fills on his turn: %d %s", code, body)
		}
		code, body := do(t, app, http.MethodPost, bobBase+"/complete", "", map[string]any{})
		if code != http.StatusOK || decode(t, body)["sealed"] != true {
			t.Fatalf("bob completes on his turn: %d %s", code, body)
		}

		// Out of turn, a signer may still decline.
		docID, _ = draft(t, app, org, "SOW", "SEQUENTIAL")
		a2ID, _ := recipient(t, app, org, docID, "alice@example.test", "Alice")
		b2ID, b2 := recipient(t, app, org, docID, "bob@example.test", "Bob")
		place(t, app, org, docID, a2ID, "TEXT", 50)
		place(t, app, org, docID, b2ID, "TEXT", 60)
		sendDoc(t, app, org, docID)
		if code, body := do(t, app, http.MethodPost, "/v1/esign/o/"+org+"/sign/"+b2+"/reject", "", map[string]any{"reason": "not me"}); code != http.StatusOK {
			t.Errorf("bob declines out of turn: %d %s, want 200", code, body)
		}
	})
}

// TestASignatureTheSealCannotSetIsRefusedAtTheField pins the defect that made a
// signer able to wedge a document: any base64 was accepted as a drawn signature, the
// seal then failed to set it, and a filled field is never reopened, so the document
// could not complete for anyone. The check is at the field now, where the signer can
// fix it, and a refusal leaves the field fillable.
func TestASignatureTheSealCannotSetIsRefusedAtTheField(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"
		docID, _ := draft(t, app, org, "NDA", "PARALLEL")
		rid, tok := recipient(t, app, org, docID, "alice@example.test", "Alice")
		sig := place(t, app, org, docID, rid, "SIGNATURE", 50)
		sendDoc(t, app, org, docID)
		base := "/v1/esign/o/" + org + "/sign/" + tok

		gif := base64.StdEncoding.EncodeToString([]byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"))
		wide := base64.StdEncoding.EncodeToString(pngOf(t, 5000, 1))
		huge := base64.StdEncoding.EncodeToString(append(pngOf(t, 8, 8), bytes.Repeat([]byte{0}, maxSignatureBytes)...))
		for name, c := range map[string]struct {
			value string
			b64   bool
		}{
			"base64 of something that is not an image": {base64.StdEncoding.EncodeToString([]byte("not an image")), true},
			"not base64 at all":                        {"!!! not base64 !!!", true},
			"a data URL of something that is not one":  {"data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("nope")), false},
			"a GIF":                               {gif, true},
			"5000 pixels wide":                    {wide, true},
			"over 2 MiB":                          {huge, true},
			"a typed signature of 201 characters": {strings.Repeat("x", 201), false},
		} {
			code, body := do(t, app, http.MethodPost, base+"/fields/"+sig, "", map[string]any{"value": c.value, "isBase64": c.b64})
			if code != http.StatusBadRequest || !strings.HasPrefix(string(body), `{"error":`) {
				t.Errorf("%s: %d %s, want a 400 in esign's envelope", name, code, body)
			}
		}

		// None of that touched the field. A data URL with the flag left off is an image,
		// not a name typed as a very long string, and the document seals.
		if code, body := do(t, app, http.MethodPost, base+"/fields/"+sig, "", map[string]any{"value": "data:image/png;base64," + signaturePNG(t)}); code != http.StatusOK {
			t.Fatalf("a data URL: %d %s", code, body)
		}
		var typed, drawn sql.NullString
		err := mounted.State.host.Tx(t.Context(), org, func(tx *sql.Tx) error {
			return tx.QueryRowContext(t.Context(), `SELECT typed_signature, image_base64 FROM signatures WHERE field_id = $1`, sig).Scan(&typed, &drawn)
		})
		if err != nil || typed.Valid || !drawn.Valid || drawn.String != signaturePNG(t) {
			t.Errorf("stored signature = typed %v, drawn %v (err %v), want the PNG and no typed name", typed, drawn.Valid, err)
		}
		code, body := do(t, app, http.MethodPost, base+"/complete", "", map[string]any{})
		if code != http.StatusOK || decode(t, body)["sealed"] != true {
			t.Fatalf("complete: %d %s", code, body)
		}
	})
}

// pngOf is a w by h opaque PNG.
func pngOf(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// stamped reports whether text is set somewhere in the PDF's decoded streams: a
// stamped value is a form XObject the page draws, not text in the page's own content,
// so a page's content stream alone would not show it.
func stamped(t *testing.T, b []byte, text string) bool {
	t.Helper()
	ctx, err := api.ReadValidateAndOptimize(bytes.NewReader(b), model.NewDefaultConfiguration())
	if err != nil {
		t.Fatalf("read pdf: %v", err)
	}
	for _, e := range ctx.Table {
		if sd, ok := e.Object.(types.StreamDict); ok && sd.Decode() == nil && bytes.Contains(sd.Content, []byte(text)) {
			return true
		}
	}
	return false
}
