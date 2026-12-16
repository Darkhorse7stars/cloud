package esign

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitorus/pdfsign/verify"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"hanzo.ai/cloud/internal/sqltest"
)

// shown matches one string a page content stream sets: (text) Tj.
var shown = regexp.MustCompile(`\(((?:\\.|[^\\)])*)\) Tj`)

// unescape undoes the three escapes a PDF literal string needs.
var unescape = strings.NewReplacer(`\(`, "(", `\)`, ")", `\\`, `\`)

// pageText is the text a page shows, one line per line the certificate set. It is
// read out of the page's own content stream, so it is what a reader's eye gets and
// not something the test reconstructs.
func pageText(t *testing.T, b []byte, page int) string {
	t.Helper()
	dir := t.TempDir()
	if err := api.ExtractContent(bytes.NewReader(b), dir, "page", []string{strconv.Itoa(page)}, model.NewDefaultConfiguration()); err != nil {
		t.Fatalf("extract page %d: %v", page, err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("extract page %d wrote %d files (err %v)", page, len(files), err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, m := range shown.FindAllSubmatch(raw, -1) {
		lines = append(lines, unescape.Replace(string(m[1])))
	}
	return strings.Join(lines, "\n")
}

// verifies reports whether the PDF carries a PKCS#7 signature whose digest matches
// the bytes it covers. The deployment's certificate is self-signed in a test, so the
// chain is not asked to reach a root: what is proven here is the digest and the
// signature over it, which is what makes a changed byte detectable.
func verifies(b []byte) (bool, error) {
	opts := verify.DefaultVerifyOptions()
	opts.AllowUntrustedRoots = true
	opts.RequiredEKUs = nil
	res, err := verify.VerifyWithOptions(bytes.NewReader(b), int64(len(b)), opts)
	if err != nil {
		return false, err
	}
	if len(res.Signers) == 0 {
		return false, nil
	}
	for _, s := range res.Signers {
		if !s.ValidSignature {
			return false, nil
		}
	}
	return true, nil
}

// TestTheSealedPDFCarriesACertificateOfCompletion is the owner's flow end to end:
// send, two signers sign, the last one completes, and what comes back is one PDF
// that is the document, the values, a final page certifying how it was signed, and a
// signature over all of it.
func TestTheSealedPDFCarriesACertificateOfCompletion(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"

		orig, err := os.ReadFile("testdata/example.pdf")
		if err != nil {
			t.Fatal(err)
		}
		conf := model.NewDefaultConfiguration()
		origPages, err := api.PageCount(bytes.NewReader(orig), conf)
		if err != nil {
			t.Fatal(err)
		}

		code, body := do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
			"title": "Master Services Agreement", "pdfBase64": base64.StdEncoding.EncodeToString(orig),
		})
		if code != http.StatusCreated {
			t.Fatalf("create: %d %s", code, body)
		}
		docID := decode(t, body)["id"].(string)

		addSigner := func(email, name string) (id, token string) {
			t.Helper()
			code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org,
				map[string]any{"email": email, "name": name, "role": "SIGNER"})
			if code != http.StatusCreated {
				t.Fatalf("add %s: %d %s", email, code, body)
			}
			m := decode(t, body)
			return m["id"].(string), m["token"].(string)
		}
		addField := func(rec, kind string, y int) string {
			t.Helper()
			code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org,
				map[string]any{"recipientId": rec, "type": kind, "page": 1, "positionX": 10, "positionY": y, "width": 30, "height": 6})
			if code != http.StatusCreated {
				t.Fatalf("add field: %d %s", code, body)
			}
			return decode(t, body)["id"].(string)
		}
		aliceID, aliceTok := addSigner("alice@acme.test", "Alice Approver")
		bobID, bobTok := addSigner("bob@acme.test", "Bob Signer")
		aliceField := addField(aliceID, "TEXT", 50)
		bobField := addField(bobID, "SIGNATURE", 70)

		if code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, map[string]any{}); code != http.StatusOK {
			t.Fatalf("send: %d %s", code, body)
		}

		sign := func(token, field, ip string, value map[string]any) map[string]any {
			t.Helper()
			from := map[string]string{"X-Forwarded-For": ip}
			base := "/v1/esign/o/" + org + "/sign/" + token
			if code, body := doWith(t, app, http.MethodGet, base, "", from, nil); code != http.StatusOK {
				t.Fatalf("view: %d %s", code, body)
			}
			if code, body := doWith(t, app, http.MethodPost, base+"/fields/"+field, "", from, value); code != http.StatusOK {
				t.Fatalf("fill: %d %s", code, body)
			}
			code, body := doWith(t, app, http.MethodPost, base+"/complete", "", from, map[string]any{})
			if code != http.StatusOK {
				t.Fatalf("complete: %d %s", code, body)
			}
			return decode(t, body)
		}
		if got := sign(aliceTok, aliceField, "203.0.113.7", map[string]any{"value": "Section 4.2 agreed"}); got["sealed"] != false {
			t.Fatalf("the first signer must not seal: %v", got)
		}
		if got := sign(bobTok, bobField, "198.51.100.23", map[string]any{"value": "Bob Signer"}); got["sealed"] != true {
			t.Fatalf("the last signer must seal: %v", got)
		}

		code, body = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/download", org, nil)
		if code != http.StatusOK {
			t.Fatalf("download: %d %s", code, body)
		}
		sealed, err := base64.StdEncoding.DecodeString(decode(t, body)["pdfBase64"].(string))
		if err != nil {
			t.Fatal(err)
		}

		// A valid PDF with exactly one more page than was uploaded.
		if err := api.Validate(bytes.NewReader(sealed), conf); err != nil {
			t.Fatalf("pdfcpu does not validate the sealed PDF: %v", err)
		}
		pages, err := api.PageCount(bytes.NewReader(sealed), conf)
		if err != nil || pages != origPages+1 {
			t.Fatalf("sealed PDF has %d pages (err %v), want the original's %d plus the certificate", pages, err, origPages)
		}

		// The last page is the certificate and says what it must.
		cert := pageText(t, sealed, pages)
		for _, want := range []string{
			"Certificate of Completion",
			"Master Services Agreement",
			docID,
			digest(orig), // the SHA-256 of the PDF exactly as uploaded
			"Ada Admin <ada@acme.test>",
			"Alice Approver <alice@acme.test>",
			"Bob Signer <bob@acme.test>",
			"SIGNED at ",
			"from 203.0.113.7", // where Alice signed from
			"from 198.51.100.23",
			"Sealed ",
			"UTC",
		} {
			if !strings.Contains(cert, want) {
				t.Errorf("the certificate does not say %q:\n%s", want, cert)
			}
		}
		// The certificate is not on the pages the document came with.
		if strings.Contains(pageText(t, sealed, 1), "Certificate of Completion") {
			t.Errorf("the certificate leaked onto the document's own page")
		}

		// Every step of the trail, in order, is on the certificate and on the audit
		// endpoint, with a timestamp and an actor.
		code, body = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID+"/audit", org, nil)
		if code != http.StatusOK {
			t.Fatalf("audit: %d %s", code, body)
		}
		wantTrail := []string{
			"DOCUMENT_CREATED",
			"RECIPIENT_CREATED", "RECIPIENT_CREATED",
			"FIELD_CREATED", "FIELD_CREATED",
			"DOCUMENT_SENT",
			"DOCUMENT_OPENED", "DOCUMENT_FIELD_INSERTED", "DOCUMENT_RECIPIENT_COMPLETED",
			"DOCUMENT_OPENED", "DOCUMENT_FIELD_INSERTED", "DOCUMENT_RECIPIENT_COMPLETED",
			"DOCUMENT_COMPLETED",
			"DOCUMENT_SEALED",
		}
		var (
			trail []map[string]any
			last  float64
		)
		for _, raw := range decode(t, body)["entries"].([]any) {
			trail = append(trail, raw.(map[string]any))
		}
		if len(trail) != len(wantTrail) {
			t.Fatalf("audit trail has %d entries, want %d: %s", len(trail), len(wantTrail), body)
		}
		for i, ev := range trail {
			if ev["type"] != wantTrail[i] {
				t.Errorf("entry %d is %v, want %s", i, ev["type"], wantTrail[i])
			}
			at, _ := ev["createdAt"].(float64)
			if at <= 0 || at < last {
				t.Errorf("entry %d (%v) has timestamp %v after %v", i, ev["type"], ev["createdAt"], last)
			}
			last = at
			who, _ := ev["name"].(string)
			mail, _ := ev["email"].(string)
			switch ev["type"] {
			case "DOCUMENT_CREATED", "RECIPIENT_CREATED", "FIELD_CREATED", "DOCUMENT_SENT":
				if who != "Ada Admin" || mail != "ada@acme.test" {
					t.Errorf("%v was recorded for %q <%s>, want the sender", ev["type"], who, mail)
				}
			case "DOCUMENT_OPENED", "DOCUMENT_FIELD_INSERTED", "DOCUMENT_RECIPIENT_COMPLETED":
				if !strings.HasSuffix(mail, "@acme.test") || who == "" || ev["ipAddress"] == nil {
					t.Errorf("%v was recorded for %q <%s> from %v, want the signer and an address", ev["type"], who, mail, ev["ipAddress"])
				}
			case "DOCUMENT_SEALED":
				if who != "Hanzo Sign" {
					t.Errorf("the seal was recorded for %q, want the sealing authority", who)
				}
			}
		}
		// The certificate prints the trail up to completion — the seal is the file
		// it is inside — and states the seal itself.
		for _, typ := range wantTrail[:len(wantTrail)-1] {
			if !strings.Contains(cert, typ) {
				t.Errorf("the certificate's trail lacks %s", typ)
			}
		}
		if strings.Contains(cert, "DOCUMENT_SEALED") {
			t.Errorf("the certificate lists a seal event that happens after it was written")
		}
		sealedAt := time.UnixMilli(int64(last)).UTC().Format("2006-01-02 15:04:05") + " UTC"
		if !strings.Contains(cert, fmt.Sprintf("%-14s%s", "Sealed", sealedAt)) {
			t.Errorf("the certificate does not state the seal time %s:\n%s", sealedAt, cert)
		}
		// The seal event records the digest of the file that was sealed.
		sum, _ := trail[len(trail)-1]["data"].(map[string]any)["sha256"].(string)
		if sum != digest(sealed) {
			t.Errorf("the seal event records %q, the sealed file is %s", sum, digest(sealed))
		}

		// The one signature covers the whole file, certificate page included.
		if ok, err := verifies(sealed); err != nil || !ok {
			t.Fatalf("the sealed PDF does not verify: ok=%v err=%v", ok, err)
		}

		// Changing one byte of what it covers breaks it. The byte is read out of the
		// signature's own ByteRange so the test cannot flip something unsigned, and is
		// taken from inside a stream so the file still parses and the failure is the
		// digest's.
		m := regexp.MustCompile(`/ByteRange\s*\[\s*(\d+)\s+(\d+)\s+(\d+)\s+(\d+)\s*\]`).FindSubmatch(sealed)
		if m == nil {
			t.Fatalf("no /ByteRange in the sealed PDF")
		}
		signedTo, _ := strconv.Atoi(string(m[2]))
		at := bytes.Index(sealed[:signedTo], []byte("stream"))
		if at < 0 {
			t.Fatalf("no stream inside the signed range")
		}
		at += len("stream") + 16
		tampered := bytes.Clone(sealed)
		tampered[at] ^= 0x01
		if bytes.Equal(tampered, sealed) {
			t.Fatal("test did not change a byte")
		}
		if ok, err := verifies(tampered); err != nil || ok {
			t.Fatalf("a changed byte at %d must parse and fail the signature: ok=%v err=%v", at, ok, err)
		}
		// And the same flip in the certificate's own page, to show the page is inside
		// the signed range and not appended after it.
		certAt := bytes.LastIndex(sealed[:signedTo], []byte("stream")) + len("stream") + 16
		tampered = bytes.Clone(sealed)
		tampered[certAt] ^= 0x01
		if ok, err := verifies(tampered); err != nil || ok {
			t.Fatalf("a changed byte in the certificate page at %d must parse and fail the signature: ok=%v err=%v", certAt, ok, err)
		}
	})
}

// TestACertificateTooLongForOnePageContinues pins that a long trail is never cut
// off: it runs onto further pages, each after the one before, none dropped.
func TestACertificateTooLongForOnePageContinues(t *testing.T) {
	orig, err := os.ReadFile("testdata/example.pdf")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c := certificate{Title: "T", DocumentID: "d", Org: "o", Sender: "s", SHA256: digest(orig), SealedAt: now, Issuer: "i"}
	const events = 90
	for i := range events {
		c.Events = append(c.Events, certEvent{At: now, Type: "DOCUMENT_OPENED", Actor: "n" + strconv.Itoa(i) + " <n@example.test>"})
	}
	out, err := c.appendTo(orig)
	if err != nil {
		t.Fatal(err)
	}
	conf := model.NewDefaultConfiguration()
	if err := api.Validate(bytes.NewReader(out), conf); err != nil {
		t.Fatalf("validate: %v", err)
	}
	pages, _ := api.PageCount(bytes.NewReader(out), conf)
	if pages < 3 {
		t.Fatalf("%d events fit on %d pages in all, want the certificate to continue", events, pages)
	}
	var seen int
	for p := 2; p <= pages; p++ {
		seen += strings.Count(pageText(t, out, p), "DOCUMENT_OPENED")
	}
	if seen != events {
		t.Errorf("%d of %d events reached the pages", seen, events)
	}
}

// TestWhatTheCertificateCannotSetIsMarked pins how a caller's text is made safe for
// a PDF font that has only Latin-1: a line break never splits a row, and a glyph the
// font lacks becomes a question mark instead of breaking the page.
func TestWhatTheCertificateCannotSetIsMarked(t *testing.T) {
	if got := ascii("Jos\u00e9\nLee\t\u65e5"); got != "Jos\u00e9 Lee ?" {
		t.Errorf("ascii = %q", got)
	}
	long := strings.Repeat("x", 25)
	got := wrap("ab "+long+" cd", 10)
	want := []string{"ab", "xxxxxxxxxx", "xxxxxxxxxx", "xxxxx cd"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("wrap = %q, want %q", got, want)
	}
	if got := wrap("", 10); len(got) != 1 || got[0] != "" {
		t.Errorf("wrap of nothing = %q", got)
	}
}
