package dataroom

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// A link that says watermark does not ask the page to draw one: the server stamps the PDF
// with whoever is reading it before a byte leaves, so what is saved names its reader. The
// stamp is deterministic for a reader and a document, so a viewer's ranged reads all slice
// one copy, and a copy is kept briefly rather than rebuilt for each chunk.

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

// stamp returns pdf with words laid across every page. A PDF pdfcpu cannot read is an error,
// never the unstamped bytes.
func stamp(pdf []byte, words string) ([]byte, error) {
	wm, err := api.TextWatermark(words, "font:Helvetica, points:16, scale:1 abs, rot:45, op:0.3, fillc:.4 .4 .4, pos:c", true, false, types.POINTS)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := api.AddWatermarks(bytes.NewReader(pdf), &out, nil, wm, model.NewDefaultConfiguration()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// stamped keeps the last few copies for a few minutes.
var stamped = struct {
	sync.Mutex
	byKey map[string]stampedCopy
}{byKey: map[string]stampedCopy{}}

type stampedCopy struct {
	pdf []byte
	at  time.Time
}

const (
	stampedKeep = 5 * time.Minute
	stampedMax  = 32
)

// stampedCopyOf is pdf stamped with words, from the cache when the same reader asked for the
// same bytes a moment ago.
func stampedCopyOf(pdf []byte, words string) ([]byte, error) {
	sum := sha256.Sum256(pdf)
	key := hex.EncodeToString(sum[:]) + "|" + words
	now := time.Now()
	stamped.Lock()
	if c, ok := stamped.byKey[key]; ok && now.Sub(c.at) < stampedKeep {
		stamped.Unlock()
		return c.pdf, nil
	}
	stamped.Unlock()

	out, err := stamp(pdf, words)
	if err != nil {
		return nil, err
	}
	stamped.Lock()
	defer stamped.Unlock()
	for k, c := range stamped.byKey {
		if now.Sub(c.at) >= stampedKeep {
			delete(stamped.byKey, k)
		}
	}
	if len(stamped.byKey) >= stampedMax {
		for k := range stamped.byKey { // arbitrary eviction is enough for a copy that is cheap to rebuild
			delete(stamped.byKey, k)
			break
		}
	}
	stamped.byKey[key] = stampedCopy{pdf: out, at: now}
	return out, nil
}
