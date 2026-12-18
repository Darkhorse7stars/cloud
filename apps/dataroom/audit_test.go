package dataroom

// audit_test.go proves the trail: every owner action and every visitor act or
// refusal is recorded with who and when, the admin reads it newest first a page at
// a time, and no one else can.

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

// trailOf reads the whole trail of org (one page of the maximum) and answers it
// oldest first, which is the order things happened in.
func trailOf(t *testing.T, read func(query string) (int, map[string]any)) []map[string]any {
	t.Helper()
	code, page := read("?limit=200")
	if code != http.StatusOK {
		t.Fatalf("read the trail: %d %v", code, page)
	}
	events, _ := page["events"].([]any)
	out := make([]map[string]any, 0, len(events))
	for i := len(events) - 1; i >= 0; i-- {
		out = append(out, events[i].(map[string]any))
	}
	return out
}

// line renders an event as "action outcome actor" for comparing sequences.
func line(e map[string]any) string {
	return fmt.Sprintf("%v %v %v", e["action"], e["outcome"], e["actor"])
}

// TestTheTrailRecordsWhoDidWhatAndWhatWasRefused walks a room's whole life and
// reads back exactly what happened, in order, with the reason for every refusal.
func TestTheTrailRecordsWhoDidWhatAndWhatWasRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		const org = "acme"
		read := func(q string) (int, map[string]any) {
			return jsonReq(t, app, http.MethodGet, "/v1/dataroom/audit"+q, org, nil)
		}

		// The owner builds a room and a gated link.
		r := newRoom(t, app, org, "Deck")
		linkID := newLink(t, app, org, r.id, map[string]any{
			"allowList": []string{"@acme.com"}, "denyList": []string{"banned@acme.com"}, "password": "a-long-shared-phrase",
		})

		// Visitors try it: four refusals, then an admission.
		auth := func(body map[string]any) int {
			code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "", body)
			return code
		}
		for _, tc := range []struct {
			body map[string]any
			want int
		}{
			{map[string]any{}, 401},
			{map[string]any{"email": "banned@acme.com", "password": "a-long-shared-phrase"}, 403},
			{map[string]any{"email": "mallory@elsewhere.example", "password": "a-long-shared-phrase"}, 403},
			{map[string]any{"email": "lp@acme.com", "password": "this-is-not-it"}, 401},
		} {
			if code := auth(tc.body); code != tc.want {
				t.Fatalf("authenticate %v answered %d, want %d", tc.body, code, tc.want)
			}
		}
		viewID := enter(t, app, linkID, map[string]any{"email": "lp@acme.com", "password": "a-long-shared-phrase"})

		// The admitted visitor opens a file the way a PDF viewer does — a range from the
		// start, then a later one — reports a page, asks to save a link that does not
		// allow it, and a stranger asks for the bytes with no session.
		file := "/v1/dataroom/view/" + linkID + "/document/" + r.docs[0] + "/file"
		for _, tc := range []struct {
			path string
			hdr  map[string]string
			want int
		}{
			{file + "?viewId=" + viewID, map[string]string{"Range": "bytes=0-9"}, 206},
			{file + "?viewId=" + viewID, map[string]string{"Range": "bytes=20-"}, 206},
			{file + "?viewId=" + viewID + "&download=1", nil, 403},
			{file, nil, 403},
		} {
			if code, _, _ := getWith(t, app, tc.path, "", tc.hdr); code != tc.want {
				t.Fatalf("GET %s %v answered %d, want %d", tc.path, tc.hdr, code, tc.want)
			}
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/pageview", "",
			map[string]any{"viewId": viewID, "documentId": r.docs[0], "pageNumber": 1, "duration": 900}); code != 200 {
			t.Fatalf("page view: %d", code)
		}

		// The owner retires the link; the next visitor is turned away and recorded.
		if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links/"+linkID+"/archive", org, nil); code != 200 {
			t.Fatalf("archive: %d %v", code, m)
		}
		if code := auth(map[string]any{"email": "lp@acme.com"}); code != 404 {
			t.Fatalf("authenticate on the archived link: %d", code)
		}
		// A refused owner request leaves no record of a change that did not happen.
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", org, map[string]any{"dataroomId": r.id, "allowList": "oops"}); code != 400 {
			t.Fatalf("a bad link: %d", code)
		}

		// The second range is the same read as the first and leaves no row of its own.
		want := []string{
			"dataroom.create ok u_acme",
			"document.create ok u_acme",
			"dataroom.add ok u_acme",
			"link.create ok u_acme",
			"view.authenticate denied anonymous",
			"view.authenticate denied banned@acme.com",
			"view.authenticate denied mallory@elsewhere.example",
			"view.authenticate denied lp@acme.com",
			"view.authenticate ok lp@acme.com",
			"view.file ok lp@acme.com",
			"view.file denied lp@acme.com",
			"view.file denied anonymous",
			"view.page ok lp@acme.com",
			"link.archive ok u_acme",
			"view.authenticate denied lp@acme.com",
		}
		events := trailOf(t, read)
		var got []string
		for _, e := range events {
			got = append(got, line(e))
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("the trail is not what happened.\n got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}

		// Why each refusal happened, and what each read covered; never the password.
		detail := map[string]string{}
		for i, e := range events {
			detail[fmt.Sprintf("%d", i)] = fmt.Sprint(e["detail"])
		}
		for i, want := range map[int]string{
			4: "address missing", 5: "address on the deny list", 6: "address not on the allow list", 7: "wrong password",
			9: "view", 10: "download not permitted", 11: "no session", 12: "page 1", 14: "link archived",
		} {
			if detail[fmt.Sprintf("%d", i)] != want {
				t.Errorf("event %d (%s) says %q, want %q", i, line(events[i]), detail[fmt.Sprintf("%d", i)], want)
			}
		}
		for _, e := range events {
			if strings.Contains(fmt.Sprint(e), "this-is-not-it") || strings.Contains(fmt.Sprint(e), "a-long-shared-phrase") {
				t.Errorf("a password reached the trail: %v", e)
			}
		}
		// Who, when, what it was about, and where it went through.
		var last float64
		for i, e := range events {
			at, _ := e["at"].(float64)
			if at == 0 || at < last || e["actor"] == "" || e["id"] == "" || (e["kind"] != "owner" && e["kind"] != "visitor") {
				t.Errorf("event %d lacks a time, an actor, an id or a kind, or is out of order: %v", i, e)
			}
			last = at
		}
		if events[0]["kind"] != "owner" || events[8]["kind"] != "visitor" || events[3]["subject"] != linkID || events[8]["link"] != linkID || events[8]["subject"] != viewID {
			t.Errorf("kind, subject or link is wrong: %v / %v", events[3], events[8])
		}
		if events[9]["subject"] != r.docs[0] || events[12]["subject"] != r.docs[0] {
			t.Errorf("a read does not name its document: %v %v", events[9], events[12])
		}

		// Newest first, a page at a time, no row twice or missed.
		code, page := read("?limit=4")
		first, _ := page["events"].([]any)
		if code != 200 || len(first) != 4 || first[0].(map[string]any)["id"] != events[len(events)-1]["id"] || page["next"] != first[3].(map[string]any)["id"] {
			t.Fatalf("the first page: %d %v", code, page)
		}
		var paged []string
		for q := "?limit=4"; ; {
			code, page = read(q)
			if code != 200 {
				t.Fatalf("page %s: %d", q, code)
			}
			for _, e := range page["events"].([]any) {
				paged = append([]string{line(e.(map[string]any))}, paged...)
			}
			next, _ := page["next"].(string)
			if next == "" {
				break
			}
			q = "?limit=4&cursor=" + url.QueryEscape(next)
		}
		if strings.Join(paged, "\n") != strings.Join(got, "\n") {
			t.Errorf("paging four at a time did not walk the same trail:\n%s", strings.Join(paged, "\n"))
		}
		// One link's story.
		_, page = read("?link=" + linkID + "&limit=200")
		for _, e := range page["events"].([]any) {
			if e.(map[string]any)["link"] != linkID {
				t.Errorf("a link filter returned %v", e)
			}
		}
		if n := len(page["events"].([]any)); n != 12 {
			t.Errorf("the link's own trail has %d events, want 12", n)
		}
		if code, _ := read("?limit=-1"); code != http.StatusBadRequest {
			t.Errorf("a negative limit answered %d, want 400", code)
		}

		// Another org reads its own trail, which holds none of this.
		code, other := jsonReq(t, app, http.MethodGet, "/v1/dataroom/audit", "globex", nil)
		if ev, _ := other["events"].([]any); code != 200 || len(ev) != 0 {
			t.Errorf("globex reads acme's trail: %d %v", code, other)
		}
	})
}

// TestOnlyAnAdminReadsTheTrail: no principal is 401, a member is 403, and the
// admin of the org and a SuperAdmin acting in it read it.
func TestOnlyAnAdminReadsTheTrail(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		newRoom(t, app, "acme", "Deck")
		for _, tc := range []struct {
			r    role
			want int
		}{{anonymous, 401}, {member, 403}, {orgAdmin, 200}, {superUser, 200}} {
			if code, b := send(t, app, tc.r, http.MethodGet, "/v1/dataroom/audit", "", nil); code != tc.want {
				t.Errorf("%s read the trail: %d %.100s, want %d", tc.r.name, code, b, tc.want)
			}
		}
		// Nothing writes to it from outside.
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if code, _ := send(t, app, orgAdmin, m, "/v1/dataroom/audit", "application/json", []byte(`{}`)); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
				t.Errorf("%s /audit answered %d, want it not to exist", m, code)
			}
		}
	})
}

// TestAnActionDoesNotCommitWithoutItsRecord: the row is written in the transaction
// that makes the change, so if the trail cannot take it the change does not happen.
func TestAnActionDoesNotCommitWithoutItsRecord(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		const org = "acme"
		newRoom(t, app, org)
		if err := mounted.State.host.Tx(context.Background(), org, func(tx *sql.Tx) error {
			_, e := tx.Exec(`DROP TABLE audit`)
			return e
		}); err != nil {
			t.Fatal(err)
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms", org, map[string]any{"name": "Unrecorded"}); code != http.StatusInternalServerError {
			t.Errorf("a room whose record cannot be written answered %d, want 500", code)
		}
		code, m := jsonReq(t, app, http.MethodGet, "/v1/dataroom/datarooms", org, nil)
		if rooms, _ := m["datarooms"].([]any); code != 200 || len(rooms) != 1 {
			t.Errorf("a room was made without its record: %v", m)
		}
	})
}

// TestTrustAndDriveActionsAreInTheTrail covers the owner actions that do not go
// through a room route: the trust centre's decisions and a Drive link and sync.
func TestTrustAndDriveActionsAreInTheTrail(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountTrust(t)
		publishCenter(t, app, "acme", "acme", "")
		doc := upload(t, app, "acme", "report.pdf", "application/pdf", []byte("%PDF-1.7 the auditor's report"))
		_, item := hitJSON(t, app, admin("acme"), http.MethodPost, "/v1/dataroom/trust/artifacts", map[string]any{
			"kind": "report", "name": "Examination report", "attester": "auditor", "document": doc,
		})
		_, asked := hitJSON(t, app, caller{}, http.MethodPost, "/v1/dataroom/trust/center/acme/requests",
			map[string]any{"email": "dana@globex.test", "item": item["id"]})
		_, refusedAsk := hitJSON(t, app, caller{}, http.MethodPost, "/v1/dataroom/trust/center/acme/requests",
			map[string]any{"email": "eve@rival.test"})
		if code, b := hit(t, app, admin("acme"), http.MethodPost, "/v1/dataroom/trust/requests/"+fmt.Sprint(asked["id"])+"/grant", map[string]any{}); code != 200 {
			t.Fatalf("grant: %d %s", code, b)
		}
		if code, b := hit(t, app, admin("acme"), http.MethodPost, "/v1/dataroom/trust/requests/"+fmt.Sprint(refusedAsk["id"])+"/refuse", map[string]any{"note": "no"}); code != 200 {
			t.Fatalf("refuse: %d %s", code, b)
		}
		if code, b := hit(t, app, admin("acme"), http.MethodPatch, "/v1/dataroom/trust/artifacts/"+fmt.Sprint(item["id"]), map[string]any{"retired": true}); code != 200 {
			t.Fatalf("amend: %d %s", code, b)
		}

		events := trailOf(t, func(q string) (int, map[string]any) {
			return hitJSON(t, app, admin("acme"), http.MethodGet, "/v1/dataroom/audit"+q, nil)
		})
		var got []string
		for _, e := range events {
			got = append(got, line(e))
		}
		have := "\n" + strings.Join(got, "\n") + "\n"
		for _, want := range []string{
			"trust.center ok u_acme", "document.create ok u_acme", "trust.publish ok u_acme",
			"trust.ask ok dana@globex.test", "trust.ask ok eve@rival.test",
			"trust.grant ok u_acme", "trust.refuse ok u_acme", "trust.amend ok u_acme",
		} {
			if !strings.Contains(have, "\n"+want+"\n") {
				t.Errorf("the trail lacks %q:\n%s", want, have)
			}
		}
		for _, e := range events {
			if e["action"] == "trust.ask" && e["kind"] != "visitor" {
				t.Errorf("an outsider's ask is not a visitor event: %v", e)
			}
			if e["action"] == "trust.grant" && (e["subject"] != asked["id"] || e["detail"] != "dana@globex.test" || e["link"] == "") {
				t.Errorf("a grant does not name its request, party and link: %v", e)
			}
		}
	})

	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		fake := newFakeGoogleDriveAPI()
		app, _ := mountDriveApp(t, fake)
		const org = "acme"
		r := newRoom(t, app, org, "Deck")
		if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+r.id+"/drive/link", org, map[string]any{}); code != 200 {
			t.Fatalf("drive link: %d %v", code, m)
		}
		if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+r.id+"/drive/sync", org, map[string]any{}); code != 200 {
			t.Fatalf("drive sync: %d %v", code, m)
		}
		events := trailOf(t, func(q string) (int, map[string]any) {
			return jsonReq(t, app, http.MethodGet, "/v1/dataroom/audit"+q, org, nil)
		})
		var got []string
		for _, e := range events {
			got = append(got, line(e))
		}
		have := "\n" + strings.Join(got, "\n") + "\n"
		for _, want := range []string{"drive.link ok u_acme", "drive.sync ok u_acme"} {
			if !strings.Contains(have, "\n"+want+"\n") {
				t.Errorf("the trail lacks %q:\n%s", want, have)
			}
		}
	})
}

// A read is recorded when it first serves a byte of the document in a session, whatever
// range it asked for. The row used to be written only for a read that started at byte 0,
// so a visitor who asked for bytes=1- got the whole file and left nothing; the ranges that
// follow the first are the same read, and a new session is a new read.
func TestAReadIsRecordedAtItsFirstByteWhateverTheRange(t *testing.T) {
	app, _ := mountFlowApp(t)
	const org = "acme"
	r := newRoom(t, app, org, "Deck")
	linkID := newLink(t, app, org, r.id, map[string]any{"emailProtected": false})
	file := "/v1/dataroom/view/" + linkID + "/document/" + r.docs[0] + "/file"
	reads := func() int {
		n := 0
		for _, e := range trailOf(t, func(q string) (int, map[string]any) {
			return jsonReq(t, app, http.MethodGet, "/v1/dataroom/audit"+q, org, nil)
		}) {
			if e["action"] == "view.file" && e["outcome"] == "ok" {
				n++
			}
		}
		return n
	}
	get := func(viewID, rng string) {
		t.Helper()
		var hdr map[string]string
		if rng != "" {
			hdr = map[string]string{"Range": rng}
		}
		if code, _, _ := getWith(t, app, file+"?viewId="+viewID, "", hdr); code != 200 && code != 206 {
			t.Fatalf("GET %q: %d", rng, code)
		}
	}

	first := enter(t, app, linkID, map[string]any{"email": "ceo@investor.example"})
	get(first, "bytes=1-")
	if n := reads(); n != 1 {
		t.Fatalf("a read that began after byte 0 left %d rows, want 1", n)
	}
	for _, rng := range []string{"bytes=0-4", "bytes=9-", ""} {
		get(first, rng)
	}
	if n := reads(); n != 1 {
		t.Fatalf("the rest of the same session's reads left %d rows, want still 1", n)
	}
	get(enter(t, app, linkID, map[string]any{"email": "ceo@investor.example"}), "bytes=7-")
	if n := reads(); n != 2 {
		t.Fatalf("a second session's read left %d rows in all, want 2", n)
	}
}

// Saving a copy is a different act from looking at one. A session that viewed the file and
// then downloaded it leaves a row for each, because the trail answers "who took a copy",
// and a repeat of either is the same read.
func TestAViewThenADownloadLeavesARowForEach(t *testing.T) {
	app, _ := mountFlowApp(t)
	const org = "acme"
	r := newRoom(t, app, org, "Deck")
	linkID := newLink(t, app, org, r.id, map[string]any{"emailProtected": false, "allowDownload": true})
	file := "/v1/dataroom/view/" + linkID + "/document/" + r.docs[0] + "/file"
	reads := func() []string {
		var details []string
		for _, e := range trailOf(t, func(q string) (int, map[string]any) {
			return jsonReq(t, app, http.MethodGet, "/v1/dataroom/audit"+q, org, nil)
		}) {
			if e["action"] == "view.file" && e["outcome"] == "ok" {
				details = append(details, fmt.Sprint(e["detail"]))
			}
		}
		return details
	}
	get := func(url string) {
		t.Helper()
		if code, _, _ := getWith(t, app, url, "", nil); code != 200 && code != 206 {
			t.Fatalf("GET %q: %d", url, code)
		}
	}

	session := enter(t, app, linkID, map[string]any{"email": "ceo@investor.example"})
	get(file + "?viewId=" + session)
	get(file + "?viewId=" + session + "&download=1")
	get(file + "?viewId=" + session + "&download=1")
	get(file + "?viewId=" + session)
	if got := strings.Join(reads(), ","); got != "view,download" {
		t.Fatalf("a view then a download left %q, want one row each: view,download", got)
	}
}
