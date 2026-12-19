package dataroom

// enforce_test.go proves that a link's watermark and download flags are the server's to
// enforce: they decide what bytes leave, not what a page chooses to show.

import (
	"bytes"
	"context"
	"database/sql"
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

	first, err := stamp(context.Background(), r.pdfs[0], words)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // past the second pdfcpu dates to
	second, err := stamp(context.Background(), r.pdfs[0], words)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("the same reader's copy of the same document differs between two builds")
	}
	// pdfcpu writes its objects in map order, so one build in twenty-odd differing by order
	// alone is a flake a pair of builds would pass: build it many times.
	for range 40 {
		again, err := stamp(context.Background(), r.pdfs[0], words)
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
	other, err := stamp(context.Background(), r.pdfs[0], stampWords("cfo@other.example", "lnk", time.Now()))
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

// A file pdfcpu panics on is a refusal for its reader, not the end of the process: the panic
// came out of a goroutine of the stamping, where nothing could catch it.
func malformedPDFs() [][]byte {
	return [][]byte{
		[]byte("%PDF-1.7\n1 0 obj\n<< >>\nendobj\n"),
		[]byte("%PDF-1.7\n"),
		[]byte("%PDF-"),
		[]byte(""),
		[]byte("%PDF-1.4\n1 0 obj\n<</Type/Catalog/Pages 2 0 R>>\nendobj\ntrailer\n<</Root 1 0 R>>\nstartxref\n9999999\n%%EOF"),
	}
}

func TestAMalformedPDFIsAnErrorNotACrash(t *testing.T) {
	for i, pdf := range malformedPDFs() {
		if out, err := stamp(context.Background(), pdf, "who  2026-01-01  lnk"); err == nil || out != nil {
			t.Errorf("malformed PDF %d stamped: %d bytes, %v; want an error and no bytes", i, len(out), err)
		}
		// Through the flight a request waits on, where a panic is nobody's to recover.
		if _, err := stampedCopyOf(context.Background(), pdf, "who  2026-01-01  lnk"); err == nil {
			t.Errorf("malformed PDF %d served a copy through the flight", i)
		}
	}
}

// FuzzStamp: whatever bytes are stored as a PDF, the stamp answers with a copy or an error.
func FuzzStamp(f *testing.F) {
	for _, pdf := range malformedPDFs() {
		f.Add(pdf)
	}
	f.Add(buildMinimalValidPDF("Seed"))
	f.Add(buildMinimalValidPDF("Seed")[:80])
	f.Fuzz(func(t *testing.T, pdf []byte) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if out, err := stamp(ctx, pdf, "who  2026-01-01  lnk"); err == nil && len(out) == 0 {
			t.Fatal("a stamp with no error and no bytes")
		}
	})
}

// A stamping nobody waits for stops: queued behind full turns it is cancelled when its
// only reader gives up, and does not run when a turn frees. One already running stops at
// its next step once its context ends.
func TestAStampingNobodyWaitsForStops(t *testing.T) {
	forgetStamped(t)
	t.Cleanup(func() { forgetStamped(t) })
	pdf := buildMinimalValidPDF("Queued")

	if _, err := stamp(func() context.Context { c, cancel := context.WithCancel(context.Background()); cancel(); return c }(), pdf, "w"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a stamping whose context has ended answered %v, want it cancelled", err)
	}

	for range stampers {
		stampTurns <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := stampedCopyOf(ctx, pdf, "abandoned"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a queued stamping answered %v, want to wait until the reader gave up", err)
	}
	// The flight leaves the table because it was cancelled, with every turn still taken.
	deadline := time.Now().Add(2 * time.Second)
	for {
		stampFlights.Lock()
		n := len(stampFlights.byKey)
		stampFlights.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d abandoned stampings are still queued for a turn", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for range stampers {
		<-stampTurns
	}
	time.Sleep(200 * time.Millisecond)
	stamped.Lock()
	n := len(stamped.byKey)
	stamped.Unlock()
	if n != 0 {
		t.Fatalf("an abandoned stamping ran when a turn freed: %d copies filed", n)
	}
}

// A reader's stamp names the day their session opened, so a read after midnight is the same
// copy as one before it.
func TestTheStampNamesTheDayTheSessionOpened(t *testing.T) {
	app, _ := mountFlowApp(t)
	const org = "acme"
	r := newRoom(t, app, org, "Deck")
	linkID := newLink(t, app, org, r.id, map[string]any{"allowDownload": false, "enableWatermark": true, "emailProtected": false})
	view := enter(t, app, linkID, map[string]any{"email": "ceo@investor.example"})
	if err := mounted.State.host.Tx(context.Background(), org, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE view SET viewed_at = $1 WHERE id = $2`, time.Date(2020, 1, 2, 23, 59, 0, 0, time.UTC).UnixMilli(), view)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	_, _, got := getWith(t, app, "/v1/dataroom/view/"+linkID+"/document/"+r.docs[0]+"/file?viewId="+view, "", nil)
	text := stampText(t, got)
	if !strings.Contains(text, "ceo@investor.example  2020-01-02  ") || strings.Contains(text, time.Now().UTC().Format("2006-01-02")) {
		t.Fatalf("the stamp does not carry the day the session opened: %q", text)
	}
}

// Two readers whose addresses differ only outside ASCII are two readers: the stamp writes a
// character it cannot draw as its code point, never as a question mark they would share.
func TestStampWordsKeepNonASCIIReadersDistinct(t *testing.T) {
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	seen := map[string]string{}
	for _, reader := range []string{"é@x.example", "è@x.example", "?@x.example", "{U+00E9}@x.example", "{@x.example", `\u00e9@x.example`, "日本@x.example", "a\n@x.example", ""} {
		w := stampWords(reader, "lnk", at)
		if prev, dup := seen[w]; dup {
			t.Errorf("readers %q and %q are stamped alike: %q", prev, reader, w)
		}
		seen[w] = reader
		for _, c := range w {
			if c < 0x20 || c >= 0x7f {
				t.Errorf("stamp words for %q are not printable ASCII: %q", reader, w)
				break
			}
		}
	}
	if got := stampWords("é@x.example", "lnk", at); !strings.HasPrefix(got, "{U+00E9}@x.example  2026-01-02") {
		t.Errorf("an accent is written as %q, want its code point", got)
	}
	if _, err := stamp(context.Background(), buildMinimalValidPDF("Deck"), stampWords("é@x.example", "lnk", at)); err != nil {
		t.Errorf("a copy for a non-ASCII reader cannot be stamped: %v", err)
	}
}

// The trail says a read was served only when bytes were. A link that refuses the file after
// the engine admitted the read (a watermark on a file that cannot carry one, a PDF that
// cannot be stamped, a range past the end) used to leave a row saying it was served.
func TestARefusedReadLeavesNoServedRow(t *testing.T) {
	app, _ := mountFlowApp(t)
	const org = "acme"
	r := newRoom(t, app, org, "Deck")
	addDoc := func(name, contentType string, data []byte) string {
		t.Helper()
		code, raw := req(t, app, http.MethodPost, "/v1/dataroom/documents?name="+name, org, contentType, data)
		if code != http.StatusOK {
			t.Fatalf("upload %s: %d %s", name, code, raw)
		}
		var up map[string]any
		mustJSON(t, raw, &up)
		id := str(up, "document", "id")
		if code, m := jsonReq(t, app, http.MethodPost, "/v1/dataroom/datarooms/"+r.id+"/documents", org, map[string]any{"documentId": id}); code != http.StatusOK {
			t.Fatalf("attach %s: %d %v", name, code, m)
		}
		return id
	}
	sheet := addDoc("model.xlsx", "application/octet-stream", []byte("PK\x03\x04 not a document the browser renders"))
	broken := addDoc("broken.pdf", "application/pdf", []byte("%PDF-1.7\n1 0 obj\n<< >>\nendobj\n"))

	linkID := newLink(t, app, org, r.id, map[string]any{"allowDownload": true, "enableWatermark": true, "emailProtected": false})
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
	view := enter(t, app, linkID, map[string]any{"email": "ceo@investor.example"})
	file := func(doc string) string {
		return "/v1/dataroom/view/" + linkID + "/document/" + doc + "/file?viewId=" + view
	}

	if code, _, body := getWith(t, app, file(sheet)+"&download=1", "", nil); code != http.StatusForbidden {
		t.Fatalf("a download-only file on a watermarked link: %d %s, want 403", code, body)
	}
	if code, _, body := getWith(t, app, file(broken), "", nil); code != http.StatusBadGateway {
		t.Fatalf("a PDF that cannot be stamped: %d %s, want 502", code, body)
	}
	if code, _, _ := getWith(t, app, file(r.docs[0]), "", map[string]string{"Range": "bytes=99999999-"}); code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("a range past the end: %d, want 416", code)
	}
	if n := reads(); n != 0 {
		t.Fatalf("%d reads were recorded as served, and none were", n)
	}
	if code, _, _ := getWith(t, app, file(r.docs[0]), "", nil); code != http.StatusOK {
		t.Fatalf("the readable PDF: %d, want 200", code)
	}
	if n := reads(); n != 1 {
		t.Fatalf("a served read left %d rows, want 1", n)
	}
}
