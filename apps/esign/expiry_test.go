package esign

import (
	"context"
	"database/sql"
	"encoding/base64"
	"net/http"
	"os"
	"testing"
	"time"
)

// pair is a PENDING document with two parallel signers: A has a TEXT field and B a
// SIGNATURE field. It answers the document and each signer's link.
type pair struct {
	doc, linkA, linkB, textField, sigField string
}

func twoSigners(t *testing.T, mount func(method, path, org string, body any) (int, []byte), org string) pair {
	t.Helper()
	pdf, err := os.ReadFile("testdata/example.pdf")
	if err != nil {
		t.Fatal(err)
	}
	code, body := mount(http.MethodPost, "/v1/esign/documents", org, map[string]any{"title": "Deal", "pdfBase64": base64.StdEncoding.EncodeToString(pdf)})
	if code != http.StatusCreated {
		t.Fatalf("create %d %s", code, body)
	}
	s := pair{doc: decode(t, body)["id"].(string)}
	add := func(email string) (id, token string) {
		code, body := mount(http.MethodPost, "/v1/esign/documents/"+s.doc+"/recipients", org, map[string]any{"email": email, "name": email, "role": "SIGNER"})
		if code != http.StatusCreated {
			t.Fatalf("recipient %d %s", code, body)
		}
		m := decode(t, body)
		return m["id"].(string), m["token"].(string)
	}
	idA, tokA := add("a@counterparty.test")
	idB, tokB := add("b@investor.test")
	for _, f := range []map[string]any{
		{"recipientId": idA, "type": "TEXT", "page": 1, "positionX": 10, "positionY": 20, "width": 30, "height": 8},
		{"recipientId": idB, "type": "SIGNATURE", "page": 1, "positionX": 10, "positionY": 70, "width": 30, "height": 8},
	} {
		if code, body := mount(http.MethodPost, "/v1/esign/documents/"+s.doc+"/fields", org, f); code != http.StatusCreated {
			t.Fatalf("field %d %s", code, body)
		}
	}
	_, body = mount(http.MethodGet, "/v1/esign/documents/"+s.doc, org, nil)
	for _, fi := range decode(t, body)["fields"].([]any) {
		fm := fi.(map[string]any)
		if fm["type"] == "TEXT" {
			s.textField = fm["id"].(string)
		} else {
			s.sigField = fm["id"].(string)
		}
	}
	if code, body := mount(http.MethodPost, "/v1/esign/documents/"+s.doc+"/send", org, map[string]any{}); code != http.StatusOK {
		t.Fatalf("send %d %s", code, body)
	}
	s.linkA, s.linkB = "/v1/esign/o/"+org+"/sign/"+tokA, "/v1/esign/o/"+org+"/sign/"+tokB
	return s
}

// A signing link is for signing. It ends when its holder has signed or declined, or the
// document has ended, and what is left of it is the signer's sealed copy for a day. It
// used to open the document, and later the sealed copy, for as long as anyone held it.
func TestASigningLinkEndsWithTheSigning(t *testing.T) {
	app, _ := mountApp(t)
	mk := func(method, path, org string, body any) (int, []byte) { return do(t, app, method, path, org, body) }
	const org = "acme"
	s := twoSigners(t, mk, org)
	anon := func(method, path string, body any) int {
		code, _ := do(t, app, method, path, "", body)
		return code
	}

	// Out for signature, the link opens the document.
	if code := anon(http.MethodGet, s.linkA, nil); code != 200 {
		t.Fatalf("a live link: %d", code)
	}
	anon(http.MethodPost, s.linkA+"/fields/"+s.textField, map[string]any{"value": "Acme Corp"})
	if code := anon(http.MethodPost, s.linkA+"/complete", map[string]any{}); code != 200 {
		t.Fatalf("A completes: %d", code)
	}
	// A has signed: the link has done its work, while the document waits for B.
	if code := anon(http.MethodGet, s.linkA, nil); code != http.StatusGone {
		t.Fatalf("a link whose holder has signed: %d, want 410", code)
	}
	if code := anon(http.MethodGet, s.linkB, nil); code != 200 {
		t.Fatalf("B's own link was ended by A: %d", code)
	}
	anon(http.MethodPost, s.linkB+"/fields/"+s.sigField, map[string]any{"value": "Bee Investor"})
	if code := anon(http.MethodPost, s.linkB+"/complete", map[string]any{}); code != 200 {
		t.Fatalf("B completes: %d", code)
	}

	// The document is sealed: no link opens it any more, and the sealed copy is there to be
	// kept for a day.
	for _, link := range []string{s.linkA, s.linkB} {
		if code := anon(http.MethodGet, link, nil); code != http.StatusGone {
			t.Fatalf("view of a sealed document through %s: %d, want 410", link, code)
		}
		if code := anon(http.MethodGet, link+"/download", nil); code != 200 {
			t.Fatalf("the sealed copy within its window: %d, want 200", code)
		}
	}
	err := mounted.State.host.Tx(context.Background(), org, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE documents SET completed_at = $1 WHERE id = $2`, time.Now().Add(-signedCopyWindow-time.Minute).UnixMilli(), s.doc)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{s.linkA, s.linkB} {
		if code := anon(http.MethodGet, link+"/download", nil); code != http.StatusGone {
			t.Fatalf("the sealed copy past its window through %s: %d, want 410", link, code)
		}
	}
}

// A declined document ends every link on it at once.
func TestARejectedDocumentEndsEveryLink(t *testing.T) {
	app, _ := mountApp(t)
	mk := func(method, path, org string, body any) (int, []byte) { return do(t, app, method, path, org, body) }
	s := twoSigners(t, mk, "acme")
	if code, _ := do(t, app, http.MethodPost, s.linkA+"/reject", "", map[string]any{"reason": "no"}); code != 200 {
		t.Fatalf("reject: %d", code)
	}
	for _, link := range []string{s.linkA, s.linkB} {
		for _, path := range []string{link, link + "/download"} {
			if code, _ := do(t, app, http.MethodGet, path, "", nil); code != http.StatusGone {
				t.Errorf("GET %s on a rejected document: %d, want 410", path, code)
			}
		}
	}
}
