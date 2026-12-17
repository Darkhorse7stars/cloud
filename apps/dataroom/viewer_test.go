package dataroom

// viewer_test.go proves what a PDF viewer needs from a share link: it can list a
// room, read each document in ranges, save it when the link allows, and report the
// pages it showed.

import (
	"fmt"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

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
			{"viewId": viewID}, {"pageNumber": 1},
		} {
			if code, _ := jsonReq(t, app, http.MethodPost, "/v1/dataroom/view/"+linkID+"/pageview", "", bad); code != http.StatusBadRequest {
				t.Errorf("page view %v answered %d, want 400", bad, code)
			}
		}
		code, stats := jsonReq(t, app, http.MethodGet, "/v1/dataroom/analytics/link/"+linkID, org, nil)
		if code != http.StatusOK || stats["totalViews"] != float64(1) || stats["totalPageViews"] != float64(3) {
			t.Errorf("the owner's analytics: %d %v, want 1 view and 3 page views", code, stats)
		}
	})
}

// TestByteRangesAreRead pins the Range reader on its own, edge by edge.
func TestByteRangesAreRead(t *testing.T) {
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
		{"bytes=0-9", "W/\"x\"", 100, 0, 100, false, true},
		{" bytes=3-4 ", "", 100, 3, 5, true, true},
	} {
		from, to, ranged, ok := byteRange(tc.header, tc.ifRange, tc.size)
		if from != tc.from || to != tc.to || ranged != tc.ranged || ok != tc.satisfiable {
			t.Errorf("byteRange(%q, %q, %d) = [%d,%d) ranged=%v ok=%v, want [%d,%d) ranged=%v ok=%v",
				tc.header, tc.ifRange, tc.size, from, to, ranged, ok, tc.from, tc.to, tc.ranged, tc.satisfiable)
		}
	}
}
