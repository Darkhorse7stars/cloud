package dataroom

// viewer_test.go proves what a browser page needs from a share link: the public
// face says enough to draw a gate and nothing more, and a PDF viewer can list a
// room, read each document in ranges, save it when the link allows, and report the
// pages it showed.

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestThePublicFaceOfALinkIsWhatAGateNeeds pins the key set of what GET
// /view/{linkId} answers to anyone holding the id: exactly what a page needs to
// draw a gate, and none of what stands behind it.
func TestThePublicFaceOfALinkIsWhatAGateNeeds(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		const org = "acme"
		r := newRoom(t, app, org, "Deck", "Memo")
		gated := newLink(t, app, org, r.id, map[string]any{
			"name": "Investors", "password": "a-long-shared-phrase", "allowDownload": true, "enableWatermark": true,
			"allowList": []string{"secret-investor@fund.example"}, "denyList": []string{"banned@rival.example"},
		})
		code, raw := req(t, app, http.MethodGet, "/v1/dataroom/view/"+gated, "", "", nil)
		if code != http.StatusOK {
			t.Fatalf("the face: %d %s", code, raw)
		}
		var face map[string]any
		mustJSON(t, raw, &face)
		link := face["link"].(map[string]any)

		// What a gate is drawn from.
		for _, want := range []string{"id", "name", "hasPassword", "emailProtected", "expired", "allowDownload", "enableWatermark", "linkType"} {
			if _, ok := link[want]; !ok {
				t.Errorf("the face lacks %q, which a page draws the gate from: %v", want, keysOf(link))
			}
		}
		if link["hasPassword"] != true || link["emailProtected"] != true || link["expired"] != false || link["name"] != "Investors" {
			t.Errorf("the gate facts are wrong: %v", link)
		}
		room, _ := link["dataroom"].(map[string]any)
		if room["name"] != "Room of acme" {
			t.Errorf("the room's name is not on the face: %v", link["dataroom"])
		}

		// Nothing else: exact key sets, so a field added later fails here.
		allowed := map[string]bool{"id": true, "name": true, "hasPassword": true, "emailProtected": true, "expired": true,
			"allowDownload": true, "enableWatermark": true, "linkType": true, "dataroom": true, "document": true}
		for k := range link {
			if !allowed[k] {
				t.Errorf("the face carries %q, which a gate does not need", k)
			}
		}
		for k := range room {
			if k != "id" && k != "name" && k != "pId" && k != "description" {
				t.Errorf("the room on the face carries %q", k)
			}
		}
		// A gated link shows no document, folder, key, hash or list at all.
		for _, leak := range []string{"$2a$", "$2b$", "dataroom/", "fileKey", "secret-investor", "banned@rival", "allowList", "denyList",
			"Deck.pdf", "Memo.pdf", r.docs[0], r.docs[1], "documents", "folders", "createdAt", "updatedAt"} {
			if strings.Contains(string(raw), leak) {
				t.Errorf("the face of a gated link leaks %q: %s", leak, raw)
			}
		}

		// A single-document link names its document and page count, and no key.
		code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/links", org, map[string]any{"documentId": r.docs[1], "password": "another-long-phrase"})
		if code != http.StatusOK {
			t.Fatalf("document link: %d %v", code, m)
		}
		docLink := str(m, "link", "id")
		_, raw = req(t, app, http.MethodGet, "/v1/dataroom/view/"+docLink, "", "", nil)
		mustJSON(t, raw, &face)
		doc, _ := face["link"].(map[string]any)["document"].(map[string]any)
		if len(doc) != 3 || doc["name"] != "Memo.pdf" || doc["numPages"] != float64(2) || doc["id"] != r.docs[1] {
			t.Errorf("a document link's face: %v", doc)
		}
		if strings.Contains(string(raw), "dataroom/") || strings.Contains(string(raw), "$2") {
			t.Errorf("a document link's face leaks storage or a hash: %s", raw)
		}

		// A link with no gate at all lists its documents: it is open, so this is what
		// authenticating would answer anyway.
		open := newLink(t, app, org, r.id, map[string]any{"emailProtected": false})
		_, raw = req(t, app, http.MethodGet, "/v1/dataroom/view/"+open, "", "", nil)
		mustJSON(t, raw, &face)
		if docs, _ := face["link"].(map[string]any)["dataroom"].(map[string]any)["documents"].([]any); len(docs) != 2 {
			t.Errorf("an open link lists %d documents, want 2", len(docs))
		}
		if strings.Contains(string(raw), "dataroom/") {
			t.Errorf("an open link's face leaks a storage key: %s", raw)
		}
		// Even an expired open link shows no documents.
		expire(t, org, open)
		_, raw = req(t, app, http.MethodGet, "/v1/dataroom/view/"+open, "", "", nil)
		mustJSON(t, raw, &face)
		if _, listed := face["link"].(map[string]any)["dataroom"].(map[string]any)["documents"]; listed || face["link"].(map[string]any)["expired"] != true {
			t.Errorf("an expired link lists documents or does not say it expired: %s", raw)
		}
	})
}

// TestAPDFViewerCanReadARoomFromALink is the page a browser draws: authenticate,
// list the documents (with their page counts and sizes), read each one — whole, and
// in ranges the way a PDF viewer fetches — save it where the link allows, and report
// the pages it showed.
func TestAPDFViewerCanReadARoomFromALink(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := mountFlowApp(t)
		const org = "acme"
		r := newRoom(t, app, org, "Deck", "Memo")
		linkID := newLink(t, app, org, r.id, map[string]any{"emailProtected": false, "allowDownload": true})

		code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/authenticate", "", map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("authenticate: %d %v", code, m)
		}
		viewID := str(m, "viewId")
		docs, _ := m["documents"].([]any)
		if len(docs) != 2 {
			t.Fatalf("the viewer lists %d documents, want 2: %v", len(docs), m)
		}
		for i, raw := range docs {
			d := raw.(map[string]any)
			// What a viewer needs to draw its list: name, page count, size, type.
			if d["id"] != r.docs[i] || d["name"] != []string{"Deck.pdf", "Memo.pdf"}[i] || d["numPages"] != float64(i+1) ||
				d["fileSize"] != float64(len(r.pdfs[i])) || d["contentType"] != "application/pdf" {
				t.Errorf("document %d in the viewer's list: %v", i, d)
			}
		}

		pdf := r.pdfs[0]
		path := "/v1/dataroom/view/" + linkID + "/document/" + r.docs[0] + "/file?viewId=" + viewID
		code, h, body := getWith(t, app, path, "", nil)
		if code != http.StatusOK || string(body) != string(pdf) {
			t.Fatalf("the whole file: %d (%d bytes)", code, len(body))
		}
		if h.Get("Content-Type") != "application/pdf" || h.Get("Accept-Ranges") != "bytes" || h.Get("Content-Disposition") != "" {
			t.Errorf("the whole file's headers: type=%q ranges=%q disposition=%q", h.Get("Content-Type"), h.Get("Accept-Ranges"), h.Get("Content-Disposition"))
		}

		n := len(pdf)
		for _, tc := range []struct {
			header string
			from   int
			to     int // exclusive
		}{
			{"bytes=0-9", 0, 10},
			{"bytes=5-", 5, n},
			{"bytes=-16", n - 16, n},
			{"bytes=10-99999", 10, n},
			{fmt.Sprintf("bytes=%d-%d", n-1, n-1), n - 1, n},
			{"bytes=-99999", 0, n},
		} {
			code, h, body := getWith(t, app, path, "", map[string]string{"Range": tc.header})
			if code != http.StatusPartialContent || string(body) != string(pdf[tc.from:tc.to]) {
				t.Errorf("Range %q: %d, %d bytes, want 206 with bytes [%d,%d)", tc.header, code, len(body), tc.from, tc.to)
			}
			if want := fmt.Sprintf("bytes %d-%d/%d", tc.from, tc.to-1, n); h.Get("Content-Range") != want {
				t.Errorf("Range %q: Content-Range = %q, want %q", tc.header, h.Get("Content-Range"), want)
			}
			if h.Get("Content-Type") != "application/pdf" {
				t.Errorf("Range %q: served as %q", tc.header, h.Get("Content-Type"))
			}
		}
		// Past the end is the one refusal; everything a server may ignore is ignored.
		code, h, _ = getWith(t, app, path, "", map[string]string{"Range": fmt.Sprintf("bytes=%d-", n)})
		if code != http.StatusRequestedRangeNotSatisfiable || h.Get("Content-Range") != fmt.Sprintf("bytes */%d", n) {
			t.Errorf("a range past the end: %d Content-Range=%q, want 416 bytes */%d", code, h.Get("Content-Range"), n)
		}
		for _, hdr := range []map[string]string{
			{"Range": "bytes=0-4,10-14"}, {"Range": "pages=1-2"}, {"Range": "bytes=9-3"}, {"Range": "bytes=abc"},
			{"Range": "bytes=0-9", "If-Range": `"etag"`},
		} {
			if code, _, body := getWith(t, app, path, "", hdr); code != http.StatusOK || string(body) != string(pdf) {
				t.Errorf("%v: %d (%d bytes), want the whole file", hdr, code, len(body))
			}
		}

		// Saving it: an attachment named for the document, and its real type.
		code, h, body = getWith(t, app, path+"&download=1", "", nil)
		if code != http.StatusOK || string(body) != string(pdf) || h.Get("Content-Type") != "application/pdf" ||
			h.Get("Content-Disposition") != "attachment; filename=Deck.pdf" {
			t.Errorf("a download: %d type=%q disposition=%q", code, h.Get("Content-Type"), h.Get("Content-Disposition"))
		}

		// The pages it showed.
		for _, page := range []int{1, 2, 2} {
			if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/pageview", "",
				map[string]any{"viewId": viewID, "documentId": r.docs[0], "pageNumber": page, "duration": 1500}); code != http.StatusOK || str(m, "id") == "" {
				t.Fatalf("page %d: %d %v", page, code, m)
			}
		}
		for _, bad := range []map[string]any{
			{"viewId": viewID}, {"pageNumber": 1}, {"viewId": viewID, "pageNumber": 0}, {"viewId": viewID, "pageNumber": -3},
		} {
			if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/pageview", "", bad); code != http.StatusBadRequest {
				t.Errorf("page view %v answered %d, want 400", bad, code)
			}
		}
		code, stats := jsonReq(t, app, http.MethodGet, "/v1/dataroom/analytics/link/"+linkID, org, nil)
		if code != http.StatusOK || stats["totalViews"] != float64(1) || stats["totalPageViews"] != float64(3) {
			t.Errorf("the owner's analytics: %d %v, want 1 view and 3 page views", code, stats)
		}

		// The link's time passing closes the session it opened.
		expire(t, org, linkID)
		if code, _, _ := getWith(t, app, path, "", nil); code != http.StatusForbidden {
			t.Errorf("an open session read a file after its link expired: %d, want 403", code)
		}
		if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/pageview", "",
			map[string]any{"viewId": viewID, "pageNumber": 1}); code != http.StatusForbidden {
			t.Errorf("an open session reported a page after its link expired: %d, want 403", code)
		}
	})
}

// TestByteRangesAreRead pins the Range reader on its own, edge by edge.
func TestByteRangesAreRead(t *testing.T) {
	const tag = `"abc"`
	for _, tc := range []struct {
		header, ifRange     string
		size, from, to      int
		ranged, satisfiable bool
	}{
		{"", "", 100, 0, 100, false, true},
		{"bytes=0-0", "", 100, 0, 1, true, true},
		{"bytes=99-99", "", 100, 99, 100, true, true},
		{"bytes=100-", "", 100, 0, 0, true, false},
		{"bytes=-0", "", 100, 0, 0, true, false},
		{"bytes=0-9", "", 0, 0, 0, true, false},
		{"bytes=-5", "", 0, 0, 0, true, false},
		{"bytes=2-1", "", 100, 0, 100, false, true},
		{"bytes=1-2,5-6", "", 100, 0, 100, false, true},
		{" bytes=3-4 ", "", 100, 3, 5, true, true},
		// If-Range: the range holds only for the copy the client already has.
		{"bytes=0-9", tag, 100, 0, 10, true, true},
		{"bytes=0-9", `"other"`, 100, 0, 100, false, true},
		{"bytes=0-9", "W/" + tag, 100, 0, 100, false, true},
		{"bytes=0-9", "Wed, 21 Oct 2015 07:28:00 GMT", 100, 0, 100, false, true},
	} {
		from, to, ranged, ok := byteRange(tc.header, tc.ifRange, tag, tc.size)
		if from != tc.from || to != tc.to || ranged != tc.ranged || ok != tc.satisfiable {
			t.Errorf("byteRange(%q, %q, %d) = [%d,%d) ranged=%v ok=%v, want [%d,%d) ranged=%v ok=%v",
				tc.header, tc.ifRange, tc.size, from, to, ranged, ok, tc.from, tc.to, tc.ranged, tc.satisfiable)
		}
	}
}
