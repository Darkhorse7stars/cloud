package dataroom

// enforce_test.go proves that a link's watermark and download flags are the server's to
// enforce: they decide what bytes leave, not what a page chooses to show.

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// stampText is every decoded stream of pdf joined: the stamp lives in a form the page draws,
// so the text of a page alone does not show it.
func stampText(t *testing.T, pdf []byte) string {
	t.Helper()
	ctx, err := api.ReadContext(bytes.NewReader(pdf), model.NewDefaultConfiguration())
	if err != nil {
		t.Fatalf("a served PDF does not parse: %v", err)
	}
	var all strings.Builder
	for _, e := range ctx.XRefTable.Table {
		if e == nil {
			continue
		}
		if sd, ok := e.Object.(types.StreamDict); ok && sd.Decode() == nil {
			all.Write(sd.Content)
		}
	}
	return all.String()
}

// A link with the watermark on serves a PDF stamped with whoever reads it, to every read
// of it, ranges included: the stored bytes never leave. It used to be a flag a page read.
func TestAWatermarkedLinkNeverServesTheStoredBytes(t *testing.T) {
	app, _ := mountFlowApp(t)
	const org = "acme"
	r := newRoom(t, app, org, "Deck")
	linkID := newLink(t, app, org, r.id, map[string]any{"allowDownload": false, "enableWatermark": true, "emailProtected": false})
	view := enter(t, app, linkID, map[string]any{"email": "ceo@investor.example"})
	file := "/v1/dataroom/view/" + linkID + "/document/" + r.docs[0] + "/file?viewId=" + view

	code, hdr, whole := getWith(t, app, file, "", nil)
	if code != http.StatusOK || hdr.Get("Content-Type") != "application/pdf" {
		t.Fatalf("read: %d %q", code, hdr.Get("Content-Type"))
	}
	if bytes.Equal(whole, r.pdfs[0]) {
		t.Fatal("the stored bytes were served on a watermarked link")
	}
	if text := stampText(t, whole); !strings.Contains(text, "ceo@investor.example") {
		t.Fatalf("the served page does not name its reader: %q", text)
	}
	// A range is a slice of the SAME stamped copy, never of the stored one.
	code, _, tail := getWith(t, app, file, "", map[string]string{"Range": "bytes=1-"})
	if code != http.StatusPartialContent || !bytes.Equal(tail, whole[1:]) {
		t.Fatalf("range bytes=1- = %d, %d bytes; want the stamped copy past its first byte (%d)", code, len(tail), len(whole)-1)
	}
	// Another reader is stamped as themselves.
	other := enter(t, app, linkID, map[string]any{"email": "cfo@other.example"})
	_, _, theirs := getWith(t, app, "/v1/dataroom/view/"+linkID+"/document/"+r.docs[0]+"/file?viewId="+other, "", nil)
	if text := stampText(t, theirs); !strings.Contains(text, "cfo@other.example") || strings.Contains(text, "ceo@investor.example") {
		t.Fatalf("a second reader's copy: %q", text)
	}
}

// Without the flag the stored bytes are served as they were stored.
func TestAnUnwatermarkedLinkServesTheStoredBytes(t *testing.T) {
	app, _ := mountFlowApp(t)
	const org = "acme"
	r := newRoom(t, app, org, "Deck")
	linkID := newLink(t, app, org, r.id, map[string]any{"allowDownload": true, "enableWatermark": false, "emailProtected": false})
	view := enter(t, app, linkID, map[string]any{"email": "ceo@investor.example"})
	_, _, got := getWith(t, app, "/v1/dataroom/view/"+linkID+"/document/"+r.docs[0]+"/file?viewId="+view, "", nil)
	if !bytes.Equal(got, r.pdfs[0]) {
		t.Fatal("the stored bytes were changed on a link with no watermark")
	}
}

// A file the server can only deliver as an attachment is a download, so a link that does not
// allow downloads does not serve it; one that does, does. Past the flag a page reads, the
// bytes of such a file used to leave on a plain GET.
func TestADownloadOnlyFileIsRefusedWhereDownloadsAreNot(t *testing.T) {
	app, _ := mountFlowApp(t)
	const org = "acme"
	r := newRoom(t, app, org, "Deck")
	code, raw := req(t, app, http.MethodPost, "/v1/dataroom/documents?name=model.xlsx", org, "application/octet-stream", []byte("PK\x03\x04 not a document the browser renders"))
	if code != http.StatusOK {
		t.Fatalf("upload: %d %s", code, raw)
	}
	var up map[string]any
	mustJSON(t, raw, &up)
	docID := str(up, "document", "id")
	if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+r.id+"/documents", org, map[string]any{"documentId": docID}); code != http.StatusOK {
		t.Fatalf("attach: %d %v", code, m)
	}

	closed := newLink(t, app, org, r.id, map[string]any{"allowDownload": false, "emailProtected": false})
	open := newLink(t, app, org, r.id, map[string]any{"allowDownload": true, "emailProtected": false})
	path := func(link, view string) string {
		return "/v1/dataroom/view/" + link + "/document/" + docID + "/file?viewId=" + view
	}
	if code, _, body := getWith(t, app, path(closed, enter(t, app, closed, map[string]any{})), "", nil); code != http.StatusForbidden {
		t.Fatalf("a download-only file on a link that forbids downloads: %d %s, want 403", code, body)
	}
	if code, hdr, _ := getWith(t, app, path(open, enter(t, app, open, map[string]any{})), "", nil); code != http.StatusOK || !strings.HasPrefix(hdr.Get("Content-Disposition"), "attachment") {
		t.Fatalf("the same file where downloads are allowed: %d %q, want 200 as an attachment", code, hdr.Get("Content-Disposition"))
	}
}
