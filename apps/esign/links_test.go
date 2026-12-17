package esign

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// recipientsOf indexes a document read's recipients by email.
func recipientsOf(t *testing.T, body []byte) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, r := range decode(t, body)["recipients"].([]any) {
		m := r.(map[string]any)
		out[m["email"].(string)] = m
	}
	return out
}

// TestTheSenderReadsTheLinksBackWhileTheDocumentIsPending pins the read a console
// makes after a reload: while the document is out for signature, reading it answers
// each signer's link, the same two addresses send answered, and nothing else does.
func TestTheSenderReadsTheLinksBackWhileTheDocumentIsPending(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		box := &outbox{}
		app := mountWith(t, t.TempDir(), newMemVFS(), box.mail)
		const org = "acme"
		docID, ps := stage(t, app, org, "Master Services Agreement", "PARALLEL", alice, bob, carol)
		path := "/v1/esign/documents/" + docID

		// A draft has no links: nobody has been sent anything.
		code, body := send(t, app, orgAdmin, http.MethodGet, path, nil)
		if code != http.StatusOK {
			t.Fatalf("draft read: %d %s", code, body)
		}
		for email, r := range recipientsOf(t, body) {
			if r["signingPath"] != nil || r["signingUrl"] != nil {
				t.Errorf("a draft shows %s a link: %v", email, r)
			}
		}

		// Sent: the read answers exactly what send answered.
		code, body = send(t, app, orgAdmin, http.MethodPost, path+"/send", map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("send: %d %s", code, body)
		}
		sent := links(t, body)
		mailed := len(box.sent)
		beforeTrail := trail(t, app, org, docID)

		for range 2 {
			code, body = send(t, app, orgAdmin, http.MethodGet, path, nil)
			if code != http.StatusOK {
				t.Fatalf("pending read: %d %s", code, body)
			}
			got := recipientsOf(t, body)
			for _, p := range ps[:2] {
				want := "https://platform.hanzo.ai/sign?o=acme&t=" + p.token
				r := got[p.email]
				if r["signingPath"] != "/v1/esign/o/acme/sign/"+p.token || r["signingUrl"] != want {
					t.Errorf("%s reads back %v, want path and url for %s", p.email, r, p.token)
				}
				if r["signingPath"] != sent[p.email]["signingPath"] || r["signingUrl"] != sent[p.email]["signingUrl"] {
					t.Errorf("%s: the read and the send disagree: %v vs %v", p.email, r, sent[p.email])
				}
				if _, leaked := r["token"]; leaked {
					t.Errorf("a read names the bare token as a field: %v", r)
				}
			}
			// A copy recipient is never asked to sign and has no link.
			if r := got[carol.email]; r["signingPath"] != nil || r["signingUrl"] != nil {
				t.Errorf("a CC has a link: %v", r)
			}
		}
		// Reading mails nobody and writes nothing to the trail.
		if len(box.sent) != mailed {
			t.Errorf("a read mailed %d invitations", len(box.sent)-mailed)
		}
		if after := trail(t, app, org, docID); len(after) != len(beforeTrail) {
			t.Errorf("a read changed the trail: %v -> %v", beforeTrail, after)
		} else {
			for typ, n := range beforeTrail {
				if after[typ] != n {
					t.Errorf("a read changed the trail: %s %d -> %d", typ, n, after[typ])
				}
			}
		}

		// The listing never carries them.
		_, body = send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents", nil)
		for _, d := range decode(t, body)["documents"].([]any) {
			for _, r := range d.(map[string]any)["recipients"].([]any) {
				if m := r.(map[string]any); m["signingPath"] != nil || m["signingUrl"] != nil {
					t.Errorf("the listing carries a link: %v", m)
				}
			}
		}

		// A support session reads the document, not the bearers in it.
		code, body = doWith(t, app, http.MethodGet, path, org, map[string]string{"X-Acted-By": "u-operator"}, nil)
		if code != http.StatusOK || decode(t, body)["status"] != "PENDING" {
			t.Fatalf("support read: %d %s", code, body)
		}
		for email, r := range recipientsOf(t, body) {
			if r["signingPath"] != nil || r["signingUrl"] != nil {
				t.Errorf("a support session was handed %s's link: %v", email, r)
			}
		}

		// Still pending after one signer finishes: both signers' links remain.
		base := "/v1/esign/o/" + org + "/sign/" + ps[0].token
		if code, body := do(t, app, http.MethodPost, base+"/fields/"+ps[0].field, "", map[string]any{"value": "x"}); code != http.StatusOK {
			t.Fatalf("fill: %d %s", code, body)
		}
		if code, body := do(t, app, http.MethodPost, base+"/complete", "", map[string]any{}); code != http.StatusOK {
			t.Fatalf("complete: %d %s", code, body)
		}
		_, body = send(t, app, orgAdmin, http.MethodGet, path, nil)
		if r := recipientsOf(t, body)[bob.email]; r["signingPath"] == nil || r["signingUrl"] == nil {
			t.Errorf("bob's link vanished while the document is still pending: %v", r)
		}

		// Who may read it: not a member, not another org's admin (a 404, never a
		// confirmation the id exists), not a stranger.
		if code, body := send(t, app, member, http.MethodGet, path, nil); code != http.StatusForbidden {
			t.Errorf("a member read the links: %d %s", code, body)
		}
		globex := role{name: "an admin of another org", org: "globex", orgAdmin: true}
		if code, body := send(t, app, globex, http.MethodGet, path, nil); code != http.StatusNotFound || strings.Contains(string(body), ps[0].token) {
			t.Errorf("another org's admin: %d %s, want 404", code, body)
		}
		if code, _ := send(t, app, anonymous, http.MethodGet, path, nil); code != http.StatusUnauthorized {
			t.Errorf("an anonymous read: %d, want 401", code)
		}
	})
}

// TestNoOtherStatusHandsOutLinks pins that the links are for a document out for
// signature and for nothing else: once it is completed, rejected or voided they are
// gone from the read, because the tokens no longer open anything.
func TestNoOtherStatusHandsOutLinks(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"
		bare := func(docID string) {
			t.Helper()
			_, body := send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents/"+docID, nil)
			for email, r := range recipientsOf(t, body) {
				if r["signingPath"] != nil || r["signingUrl"] != nil {
					t.Errorf("%s on a %v document: %v", email, decode(t, body)["status"], r)
				}
			}
		}

		// Completed.
		done, ps := stage(t, app, org, "Done", "PARALLEL", alice)
		sendDoc(t, app, org, done)
		base := "/v1/esign/o/" + org + "/sign/" + ps[0].token
		do(t, app, http.MethodPost, base+"/fields/"+ps[0].field, "", map[string]any{"value": "x"})
		if code, body := do(t, app, http.MethodPost, base+"/complete", "", map[string]any{}); code != http.StatusOK {
			t.Fatalf("complete: %d %s", code, body)
		}
		bare(done)

		// Rejected.
		rej, ps := stage(t, app, org, "Rejected", "PARALLEL", alice, bob)
		sendDoc(t, app, org, rej)
		if code, body := do(t, app, http.MethodPost, "/v1/esign/o/"+org+"/sign/"+ps[0].token+"/reject", "", map[string]any{"reason": "no"}); code != http.StatusOK {
			t.Fatalf("reject: %d %s", code, body)
		}
		bare(rej)

		// Voided.
		void, _ := stage(t, app, org, "Voided", "PARALLEL", alice)
		sendDoc(t, app, org, void)
		if code, body := send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents/"+void+"/void", map[string]any{}); code != http.StatusOK {
			t.Fatalf("void: %d %s", code, body)
		}
		bare(void)
	})
}

// TestAPendingReadWithNoSigningPageStillAnswersThePath pins the same fallback send
// has: a brand with no console and no override has no page, so the page address is
// null while the API path, which needs no page, is still answered.
func TestAPendingReadWithNoSigningPageStillAnswersThePath(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "pars")
	app, _ := mountApp(t)
	docID, ps := stage(t, app, "acme", "NDA", "PARALLEL", alice)
	sendDoc(t, app, "acme", docID)
	_, body := send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents/"+docID, nil)
	if r := recipientsOf(t, body)[alice.email]; r["signingPath"] != "/v1/esign/o/acme/sign/"+ps[0].token || r["signingUrl"] != nil {
		t.Errorf("read with no signing page = %v", r)
	}
}

// TestAFieldComesOffADraftAndOnlyADraft pins field removal: a draft's layout can be
// corrected, nothing can be removed once the document is out, and the removal is the
// sender's own recorded act under the same gates as every other sender write.
func TestAFieldComesOffADraftAndOnlyADraft(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountApp(t)
		const org = "acme"
		docID, _ := draft(t, app, org, "NDA", "PARALLEL")
		aliceID, _ := recipient(t, app, org, docID, "alice@example.test", "Alice")
		keep := place(t, app, org, docID, aliceID, "SIGNATURE", 50)
		drop := place(t, app, org, docID, aliceID, "TEXT", 60)
		path := "/v1/esign/documents/" + docID + "/fields/"

		// The gates, before anything is removed: a member, a stranger, a page on
		// another site carrying the admin's cookie, and another org's admin.
		globex := role{name: "an admin of another org", org: "globex", orgAdmin: true}
		if code, body := send(t, app, member, http.MethodDelete, path+drop, nil); code != http.StatusForbidden {
			t.Errorf("a member removed a field: %d %s", code, body)
		}
		if code, body := send(t, app, anonymous, http.MethodDelete, path+drop, nil); code != http.StatusUnauthorized {
			t.Errorf("a stranger removed a field: %d %s", code, body)
		}
		if code, body := send(t, app, forged, http.MethodDelete, path+drop, nil); code != http.StatusForbidden || !strings.Contains(string(body), cloud.Unasked) {
			t.Errorf("a forged cross-site delete: %d %s, want the anti-forgery 403", code, body)
		}
		if code, body := send(t, app, globex, http.MethodDelete, path+drop, nil); code != http.StatusNotFound {
			t.Errorf("another org's admin: %d %s, want 404", code, body)
		}
		if n := len(decode(t, mustRead(t, app, docID))["fields"].([]any)); n != 2 {
			t.Fatalf("a refused delete removed a field: %d left", n)
		}

		// Removed: the field is gone from the document and the act is on the trail.
		code, body := send(t, app, orgAdmin, http.MethodDelete, path+drop, nil)
		if code != http.StatusOK || decode(t, body)["fieldId"] != drop || decode(t, body)["removed"] != true {
			t.Fatalf("delete: %d %s", code, body)
		}
		fields := decode(t, mustRead(t, app, docID))["fields"].([]any)
		if len(fields) != 1 || fields[0].(map[string]any)["id"] != keep {
			t.Errorf("fields after delete = %v, want only %s", fields, keep)
		}
		_, body = send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents/"+docID+"/audit", nil)
		var found bool
		for _, e := range decode(t, body)["entries"].([]any) {
			m := e.(map[string]any)
			if m["type"] == "FIELD_DELETED" {
				found = true
				if m["name"] != "u_acme" || !strings.Contains(fmt.Sprint(m["data"]), drop) {
					t.Errorf("FIELD_DELETED entry = %v", m)
				}
			}
		}
		if !found {
			t.Errorf("no FIELD_DELETED on the trail: %s", body)
		}

		// Gone is gone: again is a 404, and so is a field of no document.
		if code, body := send(t, app, orgAdmin, http.MethodDelete, path+drop, nil); code != http.StatusNotFound {
			t.Errorf("delete again: %d %s, want 404", code, body)
		}
		if code, body := send(t, app, orgAdmin, http.MethodDelete, "/v1/esign/documents/nope/fields/"+keep, nil); code != http.StatusNotFound {
			t.Errorf("delete on an unknown document: %d %s, want 404", code, body)
		}

		// Removing a signer's last field leaves them unsignable, which send says.
		if code, _ := send(t, app, orgAdmin, http.MethodDelete, path+keep, nil); code != http.StatusOK {
			t.Fatalf("delete the last field: %d", code)
		}
		if code, body := send(t, app, orgAdmin, http.MethodPost, "/v1/esign/documents/"+docID+"/send", map[string]any{}); code != http.StatusBadRequest || !strings.Contains(string(body), "has no fields") {
			t.Errorf("send with no fields left: %d %s", code, body)
		}

		// Once sent the layout is fixed.
		sentDoc, ps := stage(t, app, org, "SOW", "PARALLEL", alice)
		sendDoc(t, app, org, sentDoc)
		if code, body := send(t, app, orgAdmin, http.MethodDelete, "/v1/esign/documents/"+sentDoc+"/fields/"+ps[0].field, nil); code != http.StatusConflict ||
			string(body) != `{"error":"fields can only be removed while DRAFT"}` {
			t.Errorf("delete after send: %d %s, want 409", code, body)
		}
		if n := len(decode(t, mustRead(t, app, sentDoc))["fields"].([]any)); n != 1 {
			t.Errorf("the sent document lost a field: %d left", n)
		}
	})
}

func mustRead(t *testing.T, app *zip.App, docID string) []byte {
	t.Helper()
	code, body := send(t, app, orgAdmin, http.MethodGet, "/v1/esign/documents/"+docID, nil)
	if code != http.StatusOK {
		t.Fatalf("read %s: %d %s", docID, code, body)
	}
	return body
}
