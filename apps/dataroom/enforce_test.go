package dataroom

// enforce_test.go proves that a link's watermark and download flags are the server's to
// enforce: they decide what bytes leave, not what a page chooses to show.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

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

// forgetStamped empties the stamped-copy cache, as the passing of its keep time or the
// pressure of other readers would.
func forgetStamped(t *testing.T) {
	t.Helper()
	stamped.Lock()
	stamped.byKey, stamped.bytes = map[string]stampedCopy{}, 0
	stamped.Unlock()
}

// A reader's copy is the same bytes every time it is built, so a viewer's ranged reads slice
// one file even when the copy was rebuilt between two of them. pdfcpu writes the clock into a
// PDF's dates and file identifier; the stamped copy must not carry it.
func TestAStampedCopyIsTheSameBytesWhenRebuilt(t *testing.T) {
	app, _ := mountFlowApp(t)
	const org = "acme"
	r := newRoom(t, app, org, "Deck")
	words := stampWords("ceo@investor.example", "lnk", time.Now())

	first, err := stamp(r.pdfs[0], words)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // past the second pdfcpu dates to
	second, err := stamp(r.pdfs[0], words)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("the same reader's copy of the same document differs between two builds")
	}
	// pdfcpu writes its objects in map order, so one build in twenty-odd differing by order
	// alone is a flake a pair of builds would pass: build it many times.
	for range 40 {
		again, err := stamp(r.pdfs[0], words)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, again) {
			t.Fatal("the same reader's copy of the same document differs between builds")
		}
	}
	if !strings.Contains(stampText(t, first), "ceo@investor.example") {
		t.Fatal("the pinned copy no longer parses with its stamp")
	}
	// A reader that does not repair a damaged file needs the table to be true: every entry
	// names the object it says, and the file validates.
	if err := api.Validate(bytes.NewReader(first), model.NewDefaultConfiguration()); err != nil {
		t.Fatalf("the reordered copy does not validate: %v", err)
	}
	var xrefAt int
	at := bytes.LastIndex(first, []byte("startxref\n"))
	if _, err := fmt.Sscanf(string(first[at+len("startxref\n"):]), "%d", &xrefAt); err != nil {
		t.Fatalf("startxref: %v", err)
	}
	table := strings.Split(string(first[xrefAt:at]), "\n")
	named := 0
	for n, line := range table {
		f := strings.Fields(line)
		if len(f) != 3 || f[2] != "n" {
			continue
		}
		off, _ := strconv.Atoi(f[0])
		want := ""
		for back := n - 1; back >= 0; back-- { // the entry's number is its subsection start plus its place
			var start, count int
			if k, _ := fmt.Sscanf(table[back], "%d %d", &start, &count); k == 2 && len(strings.Fields(table[back])) == 2 {
				want = fmt.Sprintf("%d %d obj\n", start+n-back-1, 0)
				break
			}
		}
		if !bytes.HasPrefix(first[off:], []byte(want)) {
			t.Fatalf("xref entry %q does not point at %q", line, strings.TrimSpace(want))
		}
		named++
	}
	if named == 0 {
		t.Fatal("no in-use xref entries were read")
	}
	other, err := stamp(r.pdfs[0], stampWords("cfo@other.example", "lnk", time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first, other) {
		t.Fatal("two readers were served the same copy")
	}
}

// What a ranged read is told about the copy it slices: a strong validator of the exact bytes,
// kept through a rebuild, and an If-Range that names another copy gets the whole file.
func TestAWatermarkedRangeIsConditionalOnTheCopyItSlices(t *testing.T) {
	app, _ := mountFlowApp(t)
	const org = "acme"
	r := newRoom(t, app, org, "Deck")
	linkID := newLink(t, app, org, r.id, map[string]any{"allowDownload": false, "enableWatermark": true, "emailProtected": false})
	view := enter(t, app, linkID, map[string]any{"email": "ceo@investor.example"})
	file := "/v1/dataroom/view/" + linkID + "/document/" + r.docs[0] + "/file?viewId=" + view

	code, hdr, whole := getWith(t, app, file, "", nil)
	etag := hdr.Get("ETag")
	if code != http.StatusOK || etag == "" || strings.HasPrefix(etag, "W/") {
		t.Fatalf("read: %d ETag=%q, want a strong validator", code, etag)
	}

	forgetStamped(t)
	time.Sleep(1100 * time.Millisecond)
	code, hdr, rebuilt := getWith(t, app, file, "", map[string]string{"Range": "bytes=10-29", "If-Range": etag})
	if code != http.StatusPartialContent || !bytes.Equal(rebuilt, whole[10:30]) {
		t.Fatalf("a range of a rebuilt copy: %d, bytes equal=%v, want 206 of the same bytes", code, bytes.Equal(rebuilt, whole[10:30]))
	}
	if hdr.Get("ETag") != etag {
		t.Fatalf("a rebuilt copy changed its validator: %q then %q", etag, hdr.Get("ETag"))
	}
	code, _, all := getWith(t, app, file, "", map[string]string{"Range": "bytes=10-29", "If-Range": `"another-copy"`})
	if code != http.StatusOK || !bytes.Equal(all, whole) {
		t.Fatalf("an If-Range naming another copy: %d, %d bytes, want the whole file with 200", code, len(all))
	}
}

// The cache of stamped copies is bounded in bytes, and stampings queue behind a fixed number
// of turns rather than all running at once.
func TestStampedCopiesAreBoundedInBytesAndInTurns(t *testing.T) {
	forgetStamped(t)
	t.Cleanup(func() { forgetStamped(t) })
	big := func() []byte { return make([]byte, stampedBytes/3+1) }
	now := time.Now()
	for i, key := range []string{"a", "b", "c", "d"} {
		keep(key, stampedCopy{pdf: big(), at: now.Add(time.Duration(i) * time.Second)})
	}
	stamped.Lock()
	held, total := len(stamped.byKey), stamped.bytes
	_, oldestKept := stamped.byKey["a"]
	stamped.Unlock()
	if total > stampedBytes || held != 2 || oldestKept {
		t.Fatalf("cache holds %d copies, %d bytes of %d, oldest kept=%v; want the two newest within the budget", held, total, stampedBytes, oldestKept)
	}
	keep("huge", stampedCopy{pdf: make([]byte, stampedBytes+1), at: now})
	stamped.Lock()
	_, kept := stamped.byKey["huge"]
	stamped.Unlock()
	if kept {
		t.Fatal("a copy larger than the whole budget was kept")
	}

	// With every turn taken, a stamping waits, and the reader who gives up stops waiting.
	for range stampers {
		stampTurns <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := stampedCopyOf(ctx, []byte("%PDF-1.4 queued"), "queued")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a stamping with no turn free answered %v, want to wait until the reader gave up", err)
	}
	for range stampers {
		<-stampTurns
	}
}
