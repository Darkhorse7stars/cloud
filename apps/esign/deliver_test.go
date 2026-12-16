package esign

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// outbox is a mailer that records what it was asked to send and fails the addresses
// it is told to, standing in for the notify plane.
type outbox struct {
	mu   sync.Mutex
	sent []invite
	fail map[string]error // address -> the error its mail fails with
	// during, when set, runs inside every mail: where a test looks at the store
	// while a mail is in flight.
	during func(org string)
}

func (b *outbox) mail(_ context.Context, org string, in invite) error {
	if b.during != nil {
		b.during(org)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, in)
	return b.fail[in.To]
}

func (b *outbox) to() (got []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, in := range b.sent {
		got = append(got, in.To)
	}
	return got
}

// person is someone a staged document is for.
type person struct{ email, name, role string }

// signatory is a staged recipient: who they are, the token that is their credential, and
// the one field they must fill.
type signatory struct {
	id, token, field string
	person
}

// stage uploads the example PDF as a draft in org, adds each person (a TEXT field
// for each signer), and returns the document and its parties. Admin calls are made
// as the org's admin.
func stage(t *testing.T, app *zip.App, org, title string, order string, who ...person) (string, []signatory) {
	t.Helper()
	pdf, err := os.ReadFile("testdata/example.pdf")
	if err != nil {
		t.Fatal(err)
	}
	code, body := do(t, app, http.MethodPost, "/v1/esign/documents", org, map[string]any{
		"title": title, "pdfBase64": base64.StdEncoding.EncodeToString(pdf), "signingOrder": order,
		"message": "Terms as discussed.\n\nThanks - Ada",
	})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	docID := decode(t, body)["id"].(string)
	var out []signatory
	for i, p := range who {
		code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/recipients", org,
			map[string]any{"email": p.email, "name": p.name, "role": p.role, "signingOrder": i + 1})
		if code != http.StatusCreated {
			t.Fatalf("add %s: %d %s", p.email, code, body)
		}
		m := decode(t, body)
		pt := signatory{id: m["id"].(string), token: m["token"].(string), person: p}
		if p.role == "SIGNER" || p.role == "" {
			code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/fields", org,
				map[string]any{"recipientId": pt.id, "type": "TEXT", "page": 1, "positionX": 10, "positionY": 10 + 10*i, "width": 30, "height": 6})
			if code != http.StatusCreated {
				t.Fatalf("field for %s: %d %s", p.email, code, body)
			}
			pt.field = decode(t, body)["id"].(string)
		}
		out = append(out, pt)
	}
	return docID, out
}

// links indexes a send answer's recipients by email.
func links(t *testing.T, body []byte) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, raw := range decode(t, body)["recipients"].([]any) {
		l := raw.(map[string]any)
		out[l["email"].(string)] = l
	}
	return out
}

var (
	alice = person{"alice@example.test", "Alice Approver", "SIGNER"}
	bob   = person{"bob@example.test", "Bob Signer", "SIGNER"}
	carol = person{"carol@example.test", "Carol Copy", "CC"}
)

// TestSendMailsEachSignerTheirLink pins what delivery is: each signing recipient is
// mailed a link to the signing page — the platform's, with the org and their token —
// by the sender's name, with the sender's own subject and message; a CC is mailed
// nothing because they are never asked to sign; and the answer says what happened
// to each.
func TestSendMailsEachSignerTheirLink(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		box := &outbox{}
		app := mountWith(t, t.TempDir(), newMemVFS(), box.mail)
		const org = "acme"
		docID, ps := stage(t, app, org, "Master Services Agreement", "PARALLEL", alice, bob, carol)

		// While a mail is in flight the document is already PENDING and the store is
		// free: delivery happens after the send is committed, never inside it.
		var statuses []string
		box.during = func(org string) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var status string
			err := mounted.State.host.Tx(ctx, org, func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `SELECT status FROM documents WHERE id = $1`, docID).Scan(&status)
			})
			if err != nil {
				status = "unreadable: " + err.Error()
			}
			statuses = append(statuses, status)
		}

		code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("send: %d %s", code, body)
		}
		if len(statuses) != 2 {
			t.Fatalf("looked at the store during %d mails, want 2", len(statuses))
		}
		for _, s := range statuses {
			if s != "PENDING" {
				t.Errorf("a mail went out while the document read %q, want it committed as PENDING first", s)
			}
		}

		if got := strings.Join(box.to(), ","); got != "alice@example.test,bob@example.test" {
			t.Fatalf("mailed %q, want the two signers and not the CC", got)
		}
		got := links(t, body)
		if len(got) != 2 {
			t.Fatalf("answer carries %d links, want 2: %s", len(got), body)
		}
		for i, p := range ps[:2] {
			want := "https://platform.hanzo.ai/sign?o=acme&t=" + p.token
			in := box.sent[i]
			if in.To != p.email || in.Name != p.name || in.Link != want {
				t.Errorf("invitation %d = %+v, want to %s with link %s", i, in, p.email, want)
			}
			if in.Sender != "Ada Admin" || in.Title != "Master Services Agreement" || !strings.Contains(in.Message, "Terms as discussed.") {
				t.Errorf("invitation %d does not carry the sender, title and message: %+v", i, in)
			}
			l := got[p.email]
			if l["delivered"] != true || l["error"] != nil || l["signingUrl"] != want || l["token"] != p.token {
				t.Errorf("link for %s = %v, want delivered with url %s", p.email, l, want)
			}
			if l["signingPath"] != "/v1/esign/o/acme/sign/"+p.token {
				t.Errorf("the API path is %v", l["signingPath"])
			}
		}
	})
}

// TestAFailedMailIsReportedAndNeverUndoesTheSend pins the contract of best effort:
// the document is out, every link is in the answer, and the recipient whose mail
// failed says so, with the reason, while the rest are delivered.
func TestAFailedMailIsReportedAndNeverUndoesTheSend(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		box := &outbox{fail: map[string]error{
			bob.email:    errors.New("notify: no email provider configured for org \"acme\""),
			"dan@x.test": cloud.ErrNoPeer,
		}}
		app := mountWith(t, t.TempDir(), newMemVFS(), box.mail)
		const org = "acme"
		dan := person{"dan@x.test", "Dan", "SIGNER"}
		docID, ps := stage(t, app, org, "NDA", "PARALLEL", alice, bob, dan)

		code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("a failed mail must not fail the send: %d %s", code, body)
		}
		got := links(t, body)
		if len(got) != 3 {
			t.Fatalf("every link must be in the answer, got %d: %s", len(got), body)
		}
		if got[alice.email]["delivered"] != true || got[alice.email]["error"] != nil {
			t.Errorf("alice's mail went: %v", got[alice.email])
		}
		if got[bob.email]["delivered"] != false || !strings.Contains(got[bob.email]["error"].(string), "no email provider configured") {
			t.Errorf("bob's failure is not reported with its reason: %v", got[bob.email])
		}
		if got[dan.email]["delivered"] != false || got[dan.email]["error"] != "this deployment sends no mail" {
			t.Errorf("a deployment with no notify is not reported as such: %v", got[dan.email])
		}
		for _, p := range ps {
			if got[p.email]["token"] != p.token || got[p.email]["signingUrl"] == nil {
				t.Errorf("the link for %s was withheld: %v", p.email, got[p.email])
			}
		}

		// Nothing rolled back: the document is pending and every token opens.
		code, body = do(t, app, http.MethodGet, "/v1/esign/documents/"+docID, org, nil)
		if code != http.StatusOK || decode(t, body)["status"] != "PENDING" {
			t.Fatalf("document after a failed mail: %d %s", code, body)
		}
		for _, p := range ps {
			if code, body := do(t, app, http.MethodGet, "/v1/esign/o/"+org+"/sign/"+p.token, "", nil); code != http.StatusOK {
				t.Errorf("%s's token after a failed mail: %d %s", p.email, code, body)
			}
		}

		// A re-send mails again whoever has not signed, and skips whoever has.
		box.mu.Lock()
		box.sent, box.fail = nil, nil
		box.mu.Unlock()
		base := "/v1/esign/o/" + org + "/sign/" + ps[0].token
		if code, body := do(t, app, http.MethodPost, base+"/fields/"+ps[0].field, "", map[string]any{"value": "ok"}); code != http.StatusOK {
			t.Fatalf("alice fills: %d %s", code, body)
		}
		if code, body := do(t, app, http.MethodPost, base+"/complete", "", map[string]any{}); code != http.StatusOK {
			t.Fatalf("alice completes: %d %s", code, body)
		}
		code, body = do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", org, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("re-send: %d %s", code, body)
		}
		if got := strings.Join(box.to(), ","); got != "bob@example.test,dan@x.test" {
			t.Errorf("a re-send mailed %q, want only those who have not signed", got)
		}
		again := links(t, body)
		if again[alice.email]["delivered"] != false || again[alice.email]["error"] != "already signed" {
			t.Errorf("a signer who signed is reported as %v", again[alice.email])
		}
		if again[bob.email]["delivered"] != true {
			t.Errorf("bob's reminder: %v", again[bob.email])
		}
	})
}

// TestTheSigningPageIsTheDeploymentsOwn pins where a link points: the brand's
// console by default, an override from CLOUD_SIGN_URL when one is set, and nowhere
// — no link, no mail, a stated reason — for a brand that runs no console. A bad
// override is refused at boot rather than mailed.
func TestTheSigningPageIsTheDeploymentsOwn(t *testing.T) {
	send := func(t *testing.T, box *outbox) (map[string]any, []byte) {
		t.Helper()
		app := mountWith(t, t.TempDir(), newMemVFS(), box.mail)
		docID, ps := stage(t, app, "acme", "NDA", "PARALLEL", alice)
		code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", "acme", map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("send: %d %s", code, body)
		}
		l := links(t, body)[alice.email]
		if l["token"] != ps[0].token {
			t.Fatalf("link %v is not alice's", l)
		}
		return l, body
	}

	t.Run("another brand's console", func(t *testing.T) {
		t.Setenv("CLOUD_BRAND", "lux")
		box := &outbox{}
		l, _ := send(t, box)
		if want := "https://console.lux.cloud/sign?o=acme&t=" + l["token"].(string); l["signingUrl"] != want || box.sent[0].Link != want {
			t.Errorf("lux link = %v / %s, want %s", l["signingUrl"], box.sent[0].Link, want)
		}
	})
	t.Run("an override", func(t *testing.T) {
		t.Setenv("CLOUD_SIGN_URL", "https://sign.example.test/s/")
		box := &outbox{}
		l, _ := send(t, box)
		if want := "https://sign.example.test/s/?o=acme&t=" + l["token"].(string); l["signingUrl"] != want || box.sent[0].Link != want {
			t.Errorf("override link = %v / %s, want %s", l["signingUrl"], box.sent[0].Link, want)
		}
	})
	t.Run("no console and no override", func(t *testing.T) {
		t.Setenv("CLOUD_BRAND", "pars")
		box := &outbox{}
		l, body := send(t, box)
		if len(box.sent) != 0 {
			t.Errorf("mailed with no signing page to link to: %+v", box.sent)
		}
		if l["delivered"] != false || l["signingUrl"] != nil || !strings.Contains(l["error"].(string), "CLOUD_SIGN_URL") {
			t.Errorf("link with no signing page = %v (%s)", l, body)
		}
		if l["token"] == "" || l["signingPath"] == "" {
			t.Errorf("the link was withheld with the page: %v", l)
		}
	})
	t.Run("a bad override", func(t *testing.T) {
		for _, bad := range []string{"platform.hanzo.ai/sign", "javascript:alert(1)", "ftp://x.test/sign"} {
			t.Setenv("CLOUD_SIGN_URL", bad)
			_ = Shutdown(nil)
			app := zip.New(zip.Config{Logger: luxlog.New("test")})
			t.Setenv("CLOUD_DATA_DIR", t.TempDir())
			if err := useWith(app, cloud.Deps{MasterKey: testMaster}, newMemVFS(), (&outbox{}).mail); err == nil {
				t.Errorf("CLOUD_SIGN_URL=%q was accepted", bad)
			}
		}
	})
}

// TestNoMailerIsNoMailNotACrash pins a deployment wired to send nothing: the send
// works, the links come back, and each says there was no mail.
func TestNoMailerIsNoMailNotACrash(t *testing.T) {
	_ = Shutdown(nil)
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := useWith(app, cloud.Deps{MasterKey: testMaster}, newMemVFS(), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Shutdown(nil) })
	docID, _ := stage(t, app, "acme", "NDA", "PARALLEL", alice)
	code, body := do(t, app, http.MethodPost, "/v1/esign/documents/"+docID+"/send", "acme", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("send: %d %s", code, body)
	}
	if l := links(t, body)[alice.email]; l["delivered"] != false || l["error"] != "this deployment sends no mail" || l["token"] == "" {
		t.Errorf("link = %v", l)
	}
}

// TestTheLetterIsNeverMarkup pins that nothing a person typed — a signer's name, a
// document's title, the sender's note — can become HTML in the invitation, and that
// no title or name can carry a line break into the subject.
func TestTheLetterIsNeverMarkup(t *testing.T) {
	in := invite{
		To: "a@example.test", Name: `Eve <img src=x onerror=alert(1)>`,
		Sender: "Ada", Title: "Lease\r\nBcc: x@evil.test <b>", Message: "Hi <script>alert(1)</script>\n\nSecond & last",
		Link: `https://platform.hanzo.ai/sign?o=acme&t=abc"><script>`,
	}
	subject, body, text := in.letter()
	if strings.ContainsAny(subject, "\r\n") {
		t.Errorf("subject carries a line break: %q", subject)
	}
	if subject != "Please sign: Lease Bcc: x@evil.test <b>" {
		t.Errorf("subject = %q", subject)
	}
	for _, bad := range []string{"<script>", "<img", "<b>", `"><script>`} {
		if strings.Contains(body, bad) {
			t.Errorf("the HTML body carries %q:\n%s", bad, body)
		}
	}
	for _, want := range []string{"&lt;script&gt;", "Second &amp; last", `href="https://platform.hanzo.ai/sign?o=acme&amp;t=abc&#34;&gt;&lt;script&gt;"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the HTML body lacks %q:\n%s", want, body)
		}
	}
	if !strings.Contains(text, "Review and sign: "+in.Link) || !strings.Contains(text, "Second & last") {
		t.Errorf("the text twin lacks the link or the message:\n%s", text)
	}
	own := invite{To: "a@b.c", Title: "T", Subject: "Your NDA\nis ready", Link: "https://x.test/sign"}
	if s, _, _ := own.letter(); s != "Your NDA is ready" {
		t.Errorf("the sender's own subject = %q", s)
	}
}
