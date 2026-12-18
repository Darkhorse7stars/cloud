package dataroom

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	"golang.org/x/sync/singleflight"
)

// A link that says watermark does not ask the page to draw one: the server stamps the PDF
// with whoever is reading it before a byte leaves, so what is saved names its reader. The
// stamp is deterministic for a reader and a document, byte for byte, so a viewer's ranged
// reads all slice one copy even when the copy is rebuilt between two of them, and a copy is
// kept briefly rather than rebuilt for each chunk.

// stampWords is what a reader's copy says: who, when, and which link. It is one line of
// printable ASCII, since the stamp uses a core font.
func stampWords(reader, linkID string, at time.Time) string {
	clean := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			if r >= 0x20 && r < 0x7f {
				b.WriteRune(r)
			} else {
				b.WriteByte('?')
			}
		}
		return b.String()
	}
	if reader == "" {
		reader = "anonymous"
	}
	return fmt.Sprintf("%s  %s  %s", clean(reader), at.UTC().Format("2006-01-02"), clean(linkID))
}

// stamp returns pdf with words laid across every page, the same bytes every time for the same
// pdf and words. A PDF pdfcpu cannot read is an error, never the unstamped bytes.
func stamp(pdf []byte, words string) ([]byte, error) {
	wm, err := api.TextWatermark(words, "font:Helvetica, points:16, scale:1 abs, rot:45, op:0.3, fillc:.4 .4 .4, pos:c", true, false, types.POINTS)
	if err != nil {
		return nil, err
	}
	// Object and xref streams are written in the clear so what pdfcpu leaves to chance can be
	// made the same every time: the clock in the information dates and the file identifier,
	// and the order it writes its objects in, which follows a map.
	conf := model.NewDefaultConfiguration()
	conf.WriteObjectStream, conf.WriteXRefStream = false, false
	var out bytes.Buffer
	if err := api.AddWatermarks(bytes.NewReader(pdf), &out, nil, wm, conf); err != nil {
		return nil, err
	}
	canonical, err := inObjectOrder(out.Bytes())
	if err != nil {
		return nil, err
	}
	return pin(canonical)
}

// inObjectOrder rewrites a PDF with a classic cross-reference table so its objects follow
// one another by number. pdfcpu writes them in the order it reaches them, which depends on
// map iteration, so two builds of one copy hold the same objects at different offsets. Each
// object is moved whole, its text untouched; only the table and the offset that names it are
// made again. Anything this does not recognize is an error, never a copy left in chance order.
func inObjectOrder(pdf []byte) ([]byte, error) {
	bad := errors.New("watermark: the stamped PDF is not laid out as the writer is configured to")
	const tail = "startxref\n"
	i := bytes.LastIndex(pdf, []byte(tail))
	if i < 0 {
		return nil, bad
	}
	var xrefAt int
	if _, err := fmt.Sscanf(string(pdf[i+len(tail):]), "%d\n%%%%EOF", &xrefAt); err != nil || xrefAt <= 0 || xrefAt >= i {
		return nil, bad
	}
	table := pdf[xrefAt:i]
	trailerAt := bytes.Index(table, []byte("trailer\n"))
	if !bytes.HasPrefix(table, []byte("xref\n")) || trailerAt < 0 {
		return nil, bad
	}
	trailer := table[trailerAt:]
	lines := strings.Split(strings.TrimSuffix(string(table[len("xref\n"):trailerAt]), "\n"), "\n")

	type entry struct {
		num, gen int
		field    string // an in-use entry's offset, or a free entry's next free number
		used     bool
		at       int
	}
	var entries []entry
	for n := 0; n < len(lines); {
		var first, count int
		if _, err := fmt.Sscanf(lines[n], "%d %d", &first, &count); err != nil || count < 0 || n+1+count > len(lines) {
			return nil, bad
		}
		for k := 0; k < count; k++ {
			f := strings.Fields(lines[n+1+k])
			if len(f) != 3 || (f[2] != "n" && f[2] != "f") {
				return nil, bad
			}
			e := entry{num: first + k, field: f[0], used: f[2] == "n"}
			var err error
			if e.gen, err = strconv.Atoi(f[1]); err != nil {
				return nil, bad
			}
			if e.used {
				if e.at, err = strconv.Atoi(f[0]); err != nil || e.at <= 0 || e.at >= xrefAt {
					return nil, bad
				}
			}
			entries = append(entries, e)
		}
		n += 1 + count
	}

	// An object runs from its offset to the next object's, or to the table.
	ends := make([]int, 0, len(entries)+1)
	for _, e := range entries {
		if e.used {
			ends = append(ends, e.at)
		}
	}
	ends = append(ends, xrefAt)
	slices.Sort(ends)
	body := func(e entry) ([]byte, error) {
		j, found := slices.BinarySearch(ends, e.at)
		if !found || j+1 >= len(ends) || ends[j+1] == e.at {
			return nil, bad
		}
		return pdf[e.at:ends[j+1]], nil
	}
	slices.SortFunc(entries, func(a, b entry) int { return a.num - b.num })
	firstObject := ends[0]
	if firstObject <= 0 {
		return nil, bad
	}

	var out bytes.Buffer
	out.Write(pdf[:firstObject]) // the header and its binary-marker comment
	offsets := map[int]int{}
	for _, e := range entries {
		if !e.used {
			continue
		}
		b, err := body(e)
		if err != nil {
			return nil, err
		}
		offsets[e.num] = out.Len()
		out.Write(b)
	}
	newTable := out.Len()
	out.WriteString("xref\n")
	for k := 0; k < len(entries); {
		j := k
		for j+1 < len(entries) && entries[j+1].num == entries[j].num+1 {
			j++
		}
		fmt.Fprintf(&out, "%d %d\n", entries[k].num, j-k+1)
		for _, e := range entries[k : j+1] {
			if e.used {
				fmt.Fprintf(&out, "%010d %05d n \n", offsets[e.num], e.gen)
			} else {
				fmt.Fprintf(&out, "%s %05d f \n", e.field, e.gen)
			}
		}
		k = j + 1
	}
	out.Write(trailer)
	fmt.Fprintf(&out, "startxref\n%d\n%%%%EOF\n", newTable)
	return out.Bytes(), nil
}

var (
	infoDate = regexp.MustCompile(`/(?:CreationDate|ModDate)\s*\(D:[^)]*\)`)
	fileID   = regexp.MustCompile(`/ID\s*\[\s*<([0-9A-Fa-f]+)>\s*<([0-9A-Fa-f]+)>\s*\]`)
)

// pinned is the date every stamped copy carries. It is the length of pdfcpu's own, so
// replacing one with the other moves no offset the cross-reference table holds.
const pinned = "D:20000101000000+00'00'"

// pin replaces what pdfcpu reads off the clock: the creation and modification dates, and the
// file identifier it hashes the time into. The identifier becomes a digest of the copy itself,
// so two different copies still differ and one copy is always the same. A date or identifier
// of a shape it cannot replace in place is an error, since a copy that cannot be pinned could
// differ from itself between two reads of it.
func pin(pdf []byte) ([]byte, error) {
	resized := false
	out := infoDate.ReplaceAllFunc(pdf, func(m []byte) []byte {
		i := bytes.IndexByte(m, '(')
		if len(m)-i-2 != len(pinned) {
			resized = true
			return m
		}
		return append(m[:i+1:i+1], pinned+")"...)
	})
	if resized {
		return nil, errors.New("watermark: a document date is not the length pdfcpu writes")
	}
	at := fileID.FindSubmatchIndex(out)
	if at == nil {
		return out, nil
	}
	first, second := out[at[2]:at[3]], out[at[4]:at[5]]
	same := bytes.EqualFold(first, second)
	// The digest is taken with the identifier blanked, so it does not depend on itself.
	blank := bytes.Clone(out)
	for _, r := range [][]byte{blank[at[2]:at[3]], blank[at[4]:at[5]]} {
		for i := range r {
			r[i] = '0'
		}
	}
	sum := sha256.Sum256(blank)
	id := []byte(hex.EncodeToString(sum[:]))
	if len(second) > len(id) {
		return nil, errors.New("watermark: the file identifier is longer than a digest")
	}
	copy(second, id[:len(second)])
	if same { // pdfcpu made both; a source's own first half is its identity and stays
		copy(first, id[:len(first)])
	}
	return out, nil
}

// stampedCopy is a stamped PDF with the validator it is served under.
type stampedCopy struct {
	pdf  []byte
	etag string // strong: the digest of the exact bytes served
	at   time.Time
}

// stamped keeps recent copies, bounded in count and in bytes, for a few minutes. A copy that
// leaves the cache costs the time to build it again and nothing else, since it is rebuilt to
// the same bytes.
var stamped = struct {
	sync.Mutex
	byKey map[string]stampedCopy
	bytes int
}{byKey: map[string]stampedCopy{}}

const (
	stampedKeep  = 5 * time.Minute
	stampedMax   = 256
	stampedBytes = 128 << 20
	stampers     = 4 // stampings at once; the rest wait for a turn
)

var (
	stampTurns  = make(chan struct{}, stampers)
	stampFlight singleflight.Group
)

// stampedCopyOf is pdf stamped with words, from the cache when the same reader asked for the
// same bytes a moment ago. Readers asking for one copy at once share one stamping, and
// stampings run [stampers] at a time, so a burst of different documents queues instead of
// holding every core and every copy in memory at once. A caller that gives up stops waiting.
func stampedCopyOf(ctx context.Context, pdf []byte, words string) (stampedCopy, error) {
	sum := sha256.Sum256(pdf)
	key := hex.EncodeToString(sum[:]) + "|" + words
	now := time.Now()
	stamped.Lock()
	c, ok := stamped.byKey[key]
	stamped.Unlock()
	if ok && now.Sub(c.at) < stampedKeep {
		return c, nil
	}

	done := stampFlight.DoChan(key, func() (any, error) {
		stampTurns <- struct{}{}
		defer func() { <-stampTurns }()
		out, err := stamp(pdf, words)
		if err != nil {
			return nil, err
		}
		tag := sha256.Sum256(out)
		c := stampedCopy{pdf: out, etag: `"` + hex.EncodeToString(tag[:16]) + `"`, at: time.Now()}
		keep(key, c)
		return c, nil
	})
	select {
	case r := <-done:
		if r.Err != nil {
			return stampedCopy{}, r.Err
		}
		return r.Val.(stampedCopy), nil
	case <-ctx.Done():
		return stampedCopy{}, ctx.Err()
	}
}

// keep files c under key, making room first: what has expired goes, then the oldest, until
// the count and the bytes fit. A copy larger than the whole budget is not kept.
func keep(key string, c stampedCopy) {
	if len(c.pdf) > stampedBytes {
		return
	}
	stamped.Lock()
	defer stamped.Unlock()
	drop := func(k string) {
		stamped.bytes -= len(stamped.byKey[k].pdf)
		delete(stamped.byKey, k)
	}
	for k, o := range stamped.byKey {
		if c.at.Sub(o.at) >= stampedKeep {
			drop(k)
		}
	}
	if _, ok := stamped.byKey[key]; ok {
		drop(key)
	}
	for len(stamped.byKey) >= stampedMax || stamped.bytes+len(c.pdf) > stampedBytes {
		oldest, found := "", false
		for k, o := range stamped.byKey {
			if !found || o.at.Before(stamped.byKey[oldest].at) {
				oldest, found = k, true
			}
		}
		if !found {
			break
		}
		drop(oldest)
	}
	stamped.byKey[key] = c
	stamped.bytes += len(c.pdf)
}
