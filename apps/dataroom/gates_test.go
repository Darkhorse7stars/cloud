package dataroom

// gates_test.go drives a share link's access controls through the real router, in
// the order the route documents them: an archived link is closed, an expired one
// refuses, an address is required, the deny list answers before the allow list,
// the allow list narrows, and the password decides last. It then holds the
// edges: bytes only under a viewing session, the download flag, and another org's
// ids.

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func bytesEqual(a, b []byte) bool { return bytes.Equal(a, b) }

// TestLinkGatesRunInTheDocumentedOrder takes one link that carries every gate and
// shows each refusal is the one the route promises, by choosing requests that fail
// several gates at once and reading which one answered.
func TestLinkGatesRunInTheDocumentedOrder(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		const org = "acme"
		r := newRoom(t, app, org, "Deck")
		linkID := newLink(t, app, org, r.id, map[string]any{
			"name":           "Everything",
			"emailProtected": true,
			"allowList":      []string{"@acme.com", "ada@partner.example"},
			"denyList":       []string{"banned@acme.com", "evil.example"},
			"password":       "a-long-shared-phrase",
		})
		authenticate := func(body map[string]any) (int, string) {
			code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "", body)
			if code == http.StatusOK {
				return code, str(m, "viewId")
			}
			return code, str(m, "error")
		}

		for _, tc := range []struct {
			what string
			body map[string]any
			want int
		}{
			{"no address and no password: the address is asked for first", map[string]any{}, http.StatusUnauthorized},
			{"no address, right password", map[string]any{"password": "a-long-shared-phrase"}, http.StatusUnauthorized},
			{"denied address, right password: deny answers before the password", map[string]any{"email": "banned@acme.com", "password": "a-long-shared-phrase"}, http.StatusForbidden},
			{"denied address, wrong password: still deny, not the password", map[string]any{"email": "banned@acme.com", "password": "nope"}, http.StatusForbidden},
			{"denied by domain, though the allow list would admit it", map[string]any{"email": "x@evil.example", "password": "a-long-shared-phrase"}, http.StatusForbidden},
			{"address the allow list does not name", map[string]any{"email": "mallory@elsewhere.example", "password": "a-long-shared-phrase"}, http.StatusForbidden},
			{"allowed address, wrong password", map[string]any{"email": "lp@acme.com", "password": "nope"}, http.StatusUnauthorized},
			{"allowed address, no password", map[string]any{"email": "lp@acme.com"}, http.StatusUnauthorized},
			{"a second @ does not borrow the domain", map[string]any{"email": "x@evil.example@acme.com", "password": "a-long-shared-phrase"}, http.StatusBadRequest},
			{"not an address at all", map[string]any{"email": "lp", "password": "a-long-shared-phrase"}, http.StatusBadRequest},
		} {
			if code, why := authenticate(tc.body); code != tc.want {
				t.Errorf("%s: answered %d (%s), want %d", tc.what, code, why, tc.want)
			}
		}
		// Admission: the right address and the right password, in any case.
		for _, email := range []string{"lp@acme.com", "  LP@Acme.COM ", "ada@partner.example"} {
			if code, view := authenticate(map[string]any{"email": email, "password": "a-long-shared-phrase"}); code != http.StatusOK || view == "" {
				t.Errorf("%q with the right password answered %d, want a viewing session", email, code)
			}
		}

		// Expired comes before every other gate: an admitted address with the right
		// password is refused 403 on a link whose time has passed.
		expire(t, org, linkID)
		code, m := jsonReq(t, app, http.MethodGet, "/v1/dataroom/view/"+linkID, "", nil)
		if code != http.StatusOK || m["link"].(map[string]any)["expired"] != true {
			t.Errorf("an expired link's face: %d %v, want 200 reporting expired", code, m)
		}
		if code, why := authenticate(map[string]any{"email": "lp@acme.com", "password": "a-long-shared-phrase"}); code != http.StatusForbidden || !strings.Contains(why, "expired") {
			t.Errorf("an expired link let an admitted visitor in: %d %s", code, why)
		}
		if code, _ := authenticate(map[string]any{}); code != http.StatusForbidden {
			t.Errorf("an expired link answered the missing address (%d) before its own expiry, want 403", code)
		}
	})
}

// TestTheListsAreTheEmailGate: a link that names addresses asks for one, however
// its flag was set, and a list that is not a list is refused instead of dropped.
func TestTheListsAreTheEmailGate(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		const org = "acme"
		r := newRoom(t, app, org, "Deck")

		// emailProtected false with a list: the gate stays on and the answer says so.
		code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", org, map[string]any{
			"dataroomId": r.id, "emailProtected": false, "allowList": []string{"@acme.com"},
		})
		if code != http.StatusOK || m["link"].(map[string]any)["emailProtected"] != true {
			t.Fatalf("a link that lists addresses reported no email gate: %d %v", code, m)
		}
		listed := str(m, "link", "id")
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+listed+"/authenticate", "", map[string]any{}); code != http.StatusUnauthorized {
			t.Errorf("a link with an allow list let a visitor in with no address: %d", code)
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+listed+"/authenticate", "", map[string]any{"email": "x@other.example"}); code != http.StatusForbidden {
			t.Errorf("a link with an allow list admitted an address it does not list: %d", code)
		}

		// A row stored with the flag off and a list still enforces the list.
		open := newLink(t, app, org, r.id, map[string]any{"emailProtected": false})
		if err := setLists(org, open, `["banned@acme.com"]`); err != nil {
			t.Fatal(err)
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+open+"/authenticate", "", map[string]any{"email": "banned@acme.com"}); code != http.StatusForbidden {
			t.Errorf("a stored deny list under a cleared flag admitted the denied address: %d", code)
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+open+"/authenticate", "", map[string]any{}); code != http.StatusUnauthorized {
			t.Errorf("a stored deny list under a cleared flag asked for no address: %d", code)
		}

		// A list that is not an array of strings is a refusal, and no link is made:
		// dropping it would have admitted everyone.
		for _, bad := range []map[string]any{
			{"allowList": "ada@acme.com"},
			{"allowList": []any{1, 2}},
			{"denyList": map[string]any{"a": 1}},
			{"allowList": []any{[]any{"nested@acme.com"}}},
		} {
			body := map[string]any{"dataroomId": r.id}
			for k, v := range bad {
				body[k] = v
			}
			if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", org, body); code != http.StatusBadRequest || !strings.Contains(str(m, "error"), "array of strings") {
				t.Errorf("%v answered %d %v, want 400 naming the array of strings", bad, code, m)
			}
		}
		code, m = jsonReq(t, app, http.MethodGet, "/v1/dataroom/links", org, nil)
		if links, _ := m["links"].([]any); code != http.StatusOK || len(links) != 2 {
			t.Errorf("a refused link was made anyway: %v", m)
		}
	})
}

// TestAnArchivedLinkIsClosedAndStaysInTheRecord archives a link that has a viewing
// session and shows the link stops opening, stops listing, stops serving its open
// session, and still counts in the analytics.
func TestAnArchivedLinkIsClosedAndStaysInTheRecord(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		const org = "acme"
		r := newRoom(t, app, org, "Deck")
		linkID := newLink(t, app, org, r.id, map[string]any{"emailProtected": false, "name": "Investors"})
		keep := newLink(t, app, org, r.id, map[string]any{"emailProtected": false, "name": "Keeper"})
		viewID := enter(t, app, linkID, map[string]any{})
		file := "/v1/dataroom/view/" + linkID + "/document/" + r.docs[0] + "/file?viewId=" + viewID
		if code, _ := req(t, app, http.MethodGet, file, "", "", nil); code != http.StatusOK {
			t.Fatalf("the open session cannot read before the archive: %d", code)
		}

		// A member may not archive; nobody unauthenticated may; the admin may.
		if code, _ := send(t, app, member, http.MethodPost, "/v1/dataroom/links/"+linkID+"/archive", "", nil); code != http.StatusForbidden {
			t.Errorf("a member archived a link: %d, want 403", code)
		}
		if code, _ := send(t, app, anonymous, http.MethodPost, "/v1/dataroom/links/"+linkID+"/archive", "", nil); code != http.StatusUnauthorized {
			t.Errorf("an anonymous caller archived a link: %d, want 401", code)
		}
		if code, _ := req(t, app, http.MethodGet, "/v1/dataroom/view/"+linkID, "", "", nil); code != http.StatusOK {
			t.Fatalf("a refused archive closed the link anyway: %d", code)
		}
		code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links/"+linkID+"/archive", org, nil)
		if code != http.StatusOK || m["link"].(map[string]any)["isArchived"] != true || str(m, "link", "id") != linkID {
			t.Fatalf("archive: %d %v", code, m)
		}
		// Archiving twice is the same answer.
		if code, m = jsonReq(t, app, http.MethodPost, "/v1/dataroom/links/"+linkID+"/archive", org, nil); code != http.StatusOK || m["link"].(map[string]any)["isArchived"] != true {
			t.Errorf("archiving an archived link: %d %v, want 200", code, m)
		}

		// Closed to a visitor at every door, the open session included.
		if code, _ := req(t, app, http.MethodGet, "/v1/dataroom/view/"+linkID, "", "", nil); code != http.StatusNotFound {
			t.Errorf("the archived link's face answered %d, want 404", code)
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "", map[string]any{}); code != http.StatusNotFound {
			t.Errorf("authenticating on an archived link answered %d, want 404", code)
		}
		if code, _ := req(t, app, http.MethodGet, file, "", "", nil); code != http.StatusNotFound {
			t.Errorf("an open session read an archived link's file: %d, want 404", code)
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/pageview", "", map[string]any{"viewId": viewID, "pageNumber": 1}); code != http.StatusNotFound {
			t.Errorf("an open session reported a page on an archived link: %d, want 404", code)
		}

		// Gone from the live list, still read by the analytics, and its sibling is untouched.
		code, m = jsonReq(t, app, http.MethodGet, "/v1/dataroom/links", org, nil)
		links, _ := m["links"].([]any)
		if code != http.StatusOK || len(links) != 1 || str(links[0].(map[string]any), "id") != keep {
			t.Errorf("the live links after the archive: %d %v, want only %s", code, m, keep)
		}
		if code, m = jsonReq(t, app, http.MethodGet, "/v1/dataroom/analytics/link/"+linkID, org, nil); code != http.StatusOK || m["totalViews"] != float64(1) {
			t.Errorf("an archived link's views stopped counting: %d %v", code, m)
		}
		if code, _ := req(t, app, http.MethodGet, "/v1/dataroom/view/"+keep, "", "", nil); code != http.StatusOK {
			t.Errorf("archiving one link closed its sibling: %d", code)
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links/nope/archive", org, nil); code != http.StatusNotFound {
			t.Errorf("archiving an unknown link answered %d, want 404", code)
		}
	})
}

// TestBytesAreServedOnlyUnderAViewingSession and the download flag: no session, a
// made-up session and another link's session are each 403, a session reads, and
// ?download=1 is refused unless the link allows it.
func TestBytesAreServedOnlyUnderAViewingSession(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		const org = "acme"
		r := newRoom(t, app, org, "Deck")
		viewOnly := newLink(t, app, org, r.id, map[string]any{"emailProtected": false})
		saveable := newLink(t, app, org, r.id, map[string]any{"emailProtected": false, "allowDownload": true})
		other := newLink(t, app, org, r.id, map[string]any{"emailProtected": false})
		doc := r.docs[0]
		fileOf := func(link, query string) string {
			return "/v1/dataroom/view/" + link + "/document/" + doc + "/file" + query
		}

		session := enter(t, app, viewOnly, map[string]any{})
		strangers := enter(t, app, other, map[string]any{})
		for what, path := range map[string]string{
			"no session":                  fileOf(viewOnly, ""),
			"a made-up session":           fileOf(viewOnly, "?viewId=vw_made_up"),
			"a session of another link":   fileOf(viewOnly, "?viewId="+strangers),
			"the right session, wrong id": "/v1/dataroom/view/" + viewOnly + "/document/doc_unrelated/file?viewId=" + session,
		} {
			want := http.StatusForbidden
			if strings.Contains(what, "wrong id") {
				want = http.StatusNotFound
			}
			if code, body := req(t, app, http.MethodGet, path, "", "", nil); code != want || bytesEqual(body, r.pdfs[0]) {
				t.Errorf("%s: answered %d, want %d and no bytes", what, code, want)
			}
		}
		if code, body := req(t, app, http.MethodGet, fileOf(viewOnly, "?viewId="+session), "", "", nil); code != http.StatusOK || !bytesEqual(body, r.pdfs[0]) {
			t.Errorf("a session could not read: %d", code)
		}

		// The download flag: off refuses the DOWNLOAD intent (and says so in the data
		// room's envelope), on admits it. Plain viewing is not a download.
		code, body := req(t, app, http.MethodGet, fileOf(viewOnly, "?viewId="+session+"&download=1"), "", "", nil)
		if code != http.StatusForbidden || !strings.Contains(string(body), `"error"`) {
			t.Errorf("download=1 on a view-only link answered %d %s, want 403", code, body)
		}
		if code, _ := req(t, app, http.MethodGet, fileOf(viewOnly, "?viewId="+session+"&download=true"), "", "", nil); code != http.StatusForbidden {
			t.Errorf("download=true on a view-only link answered %d, want 403", code)
		}
		saveSession := enter(t, app, saveable, map[string]any{})
		code, h, body2 := getWith(t, app, fileOf(saveable, "?viewId="+saveSession+"&download=1"), "", nil)
		if code != http.StatusOK || !bytesEqual(body2, r.pdfs[0]) {
			t.Fatalf("download=1 on a saveable link answered %d", code)
		}
		if cd := h.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") || !strings.Contains(cd, "Deck.pdf") {
			t.Errorf("a download names no file: Content-Disposition = %q, want an attachment named Deck.pdf", cd)
		}
		if ct := h.Get("Content-Type"); ct != "application/pdf" {
			t.Errorf("a download of a PDF is served as %q", ct)
		}
	})
}

// TestAnotherOrgsIdsAreNotFound holds the tenant wall from every side the data
// room has: an org's own routes, the cross-tenant link index a visitor enters by,
// and a visitor's session.
func TestAnotherOrgsIdsAreNotFound(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		const a, b = "acme", "globex"
		ra := newRoom(t, app, a, "Deck")
		rb := newRoom(t, app, b, "Memo")
		linkA := newLink(t, app, a, ra.id, map[string]any{"emailProtected": false, "allowDownload": true})
		linkB := newLink(t, app, b, rb.id, map[string]any{"emailProtected": false})
		sessionA := enter(t, app, linkA, map[string]any{})
		sessionB := enter(t, app, linkB, map[string]any{})

		// B's admin, addressing A's ids on every admin route.
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/v1/dataroom/documents/" + ra.docs[0]},
			{http.MethodGet, "/v1/dataroom/documents/" + ra.docs[0] + "/file"},
			{http.MethodGet, "/v1/dataroom/datarooms/" + ra.id},
			{http.MethodGet, "/v1/dataroom/analytics/link/" + linkA},
			{http.MethodGet, "/v1/dataroom/analytics/dataroom/" + ra.id},
			{http.MethodPost, "/v1/dataroom/links/" + linkA + "/archive"},
		} {
			var body any
			if tc.method == http.MethodPost {
				body = map[string]any{}
			}
			if code, m := jsonReq(t, app, tc.method, tc.path, b, body); code != http.StatusNotFound {
				t.Errorf("globex %s %s: %d %v, want 404", tc.method, tc.path, code, m)
			}
		}
		if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", b, map[string]any{"dataroomId": ra.id}); code != http.StatusNotFound {
			t.Errorf("globex linked acme's room: %d %v, want 404", code, m)
		}
		if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", b, map[string]any{"documentId": ra.docs[0]}); code != http.StatusNotFound {
			t.Errorf("globex linked acme's document: %d %v, want 404", code, m)
		}
		if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+rb.id+"/documents", b, map[string]any{"documentId": ra.docs[0]}); code != http.StatusNotFound {
			t.Errorf("globex put acme's document in its room: %d %v, want 404", code, m)
		}
		// A's link survived B's attempt to archive it.
		if code, _ := req(t, app, http.MethodGet, "/v1/dataroom/view/"+linkA, "", "", nil); code != http.StatusOK {
			t.Errorf("acme's link was archived by globex: %d", code)
		}

		// The visitor's side: a link id resolves to ITS org and no other.
		for what, path := range map[string]string{
			"acme's document through globex's link": "/v1/dataroom/view/" + linkB + "/document/" + ra.docs[0] + "/file?viewId=" + sessionB,
			"globex's session on acme's link":       "/v1/dataroom/view/" + linkA + "/document/" + ra.docs[0] + "/file?viewId=" + sessionB,
			"acme's session on globex's link":       "/v1/dataroom/view/" + linkB + "/document/" + rb.docs[0] + "/file?viewId=" + sessionA,
			"a link id nobody ever made":            "/v1/dataroom/view/lnk_nobody/document/" + ra.docs[0] + "/file?viewId=" + sessionA,
			"globex's document through acme's link": "/v1/dataroom/view/" + linkA + "/document/" + rb.docs[0] + "/file?viewId=" + sessionA,
		} {
			code, body := req(t, app, http.MethodGet, path, "", "", nil)
			if code != http.StatusNotFound && code != http.StatusForbidden {
				t.Errorf("%s answered %d, want 404 or 403", what, code)
			}
			if bytesEqual(body, ra.pdfs[0]) || bytesEqual(body, rb.pdfs[0]) {
				t.Errorf("%s returned a document's bytes", what)
			}
		}
		if code, _ := req(t, app, http.MethodGet, "/v1/dataroom/view/lnk_nobody", "", "", nil); code != http.StatusNotFound {
			t.Errorf("an unknown link's face answered %d, want 404", code)
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkB+"/pageview", "", map[string]any{"viewId": sessionA, "pageNumber": 1}); code != http.StatusNotFound {
			t.Errorf("acme's session reported a page on globex's link: %d, want 404", code)
		}
		// Each side still reads its own.
		if code, body := req(t, app, http.MethodGet, "/v1/dataroom/view/"+linkA+"/document/"+ra.docs[0]+"/file?viewId="+sessionA, "", "", nil); code != http.StatusOK || !bytesEqual(body, ra.pdfs[0]) {
			t.Errorf("acme cannot read its own file: %d", code)
		}
	})
}
