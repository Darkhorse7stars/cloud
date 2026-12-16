package esign

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

// The certificate of completion is the page of evidence a document carries once it
// is sealed: what was signed, by whom, when, from where, and every step that led
// there. It is appended to the stamped PDF BEFORE the PKCS#7 signature is applied,
// so the one signature covers it along with the document it describes — a page
// swapped in afterwards, or an edited line on it, breaks the seal.
//
// It is set in Courier, whose glyphs are all one width, so columns line up by
// counting characters and a long value wraps at a known place rather than running
// off the page. A trail too long for one page continues on the next.

const (
	certMargin   = 36.0  // points, every side
	certPageH    = 841.9 // A4 portrait; the page is A4 whatever the document's own size
	certBodySize = 8.0
	certBodyLead = 11.0
	certWidth    = 106 // characters of Courier 8 across the content width
)

// certSigner is one party the document waited for, as the certificate lists them.
type certSigner struct {
	Name, Email, Role string
	Status            string
	At                *time.Time // when they signed or declined
	IP                string     // the address they signed from, when the trail recorded one
}

// certEvent is one entry of the audit trail as the certificate prints it.
type certEvent struct {
	At    time.Time
	Type  string
	Actor string
	IP    string
}

// certificate is everything printed on the page.
type certificate struct {
	Title      string
	DocumentID string
	Org        string
	Sender     string
	SHA256     string // lowercase hex digest of the PDF exactly as it was uploaded
	SealedAt   time.Time
	Issuer     string // the sealing certificate's subject
	Signers    []certSigner
	Events     []certEvent
}

// digest is the SHA-256 of b as lowercase hex.
func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// stamp renders t as the certificate prints every time: UTC, to the second.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") + " UTC" }

// party is a name and an email as one line: "Name <email>", or whichever of the two
// there is, or nothing.
func party(name, email string) string {
	switch {
	case name != "" && email != "":
		return name + " <" + email + ">"
	case name != "":
		return name
	default:
		return email
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// gather reads the certificate off the document's own rows, inside the sealing
// transaction: the signing parties as they stand, and the trail as it stands, which
// is everything up to and including completion. orig is the uploaded PDF, hashed
// here so the digest printed is of the bytes in storage and not of a number recorded
// earlier.
func gather(ctx context.Context, tx *sql.Tx, doc *docRow, org string, orig []byte, sealedAt time.Time, issuer string) (certificate, error) {
	recs, err := loadRecipients(ctx, tx, doc.id)
	if err != nil {
		return certificate{}, err
	}
	trail, err := loadAudit(ctx, tx, doc.id)
	if err != nil {
		return certificate{}, err
	}
	c := certificate{
		Title:      doc.title,
		DocumentID: doc.id,
		Org:        org,
		SHA256:     digest(orig),
		SealedAt:   sealedAt,
		Issuer:     issuer,
		Sender:     org,
	}
	// A signer's address is the one their completion was made from.
	from := map[string]string{}
	for _, ev := range trail {
		c.Events = append(c.Events, certEvent{
			At:    time.UnixMilli(ev.CreatedAt),
			Type:  ev.Type,
			Actor: party(deref(ev.Name), deref(ev.Email)),
			IP:    deref(ev.IPAddress),
		})
		switch ev.Type {
		case "DOCUMENT_CREATED":
			if who := party(deref(ev.Name), deref(ev.Email)); who != "" {
				c.Sender = who
			}
		case "DOCUMENT_RECIPIENT_COMPLETED":
			var d struct {
				RecipientID string `json:"recipientId"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && d.RecipientID != "" {
				from[d.RecipientID] = deref(ev.IPAddress)
			}
		}
	}
	for _, r := range recs {
		if !isSigningRole(r.role) {
			continue
		}
		s := certSigner{Name: r.name, Email: r.email, Role: r.role, Status: r.signingStatus, IP: from[r.id]}
		if r.signedAt.Valid {
			at := time.UnixMilli(r.signedAt.Int64)
			s.At = &at
		}
		c.Signers = append(c.Signers, s)
	}
	return c, nil
}

// certLine is one line of the page.
type certLine struct {
	text string
	bold bool    // Helvetica-Bold at size, instead of Courier at the body size
	size float64 // heading size when bold
	gap  float64 // extra space before the line
}

// ascii keeps what Courier can set from a caller's string: printable Latin-1. Anything
// else, and every line break, becomes a space or a question mark rather than a
// glyph the font does not have.
func ascii(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r >= 0x20 && r < 0x7f, r >= 0xa1 && r <= 0xff:
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}

// wrap breaks s into lines of at most width characters, at a space where it can
// and mid-word where it must (an address or a digest has no spaces to break at).
func wrap(s string, width int) []string {
	var (
		out  []string
		line string
	)
	for _, word := range strings.Fields(ascii(s)) {
		w := []rune(word)
		for len(w) > width {
			if line != "" {
				out, line = append(out, line), ""
			}
			out, w = append(out, string(w[:width])), w[width:]
		}
		switch {
		case line == "":
			line = string(w)
		case utf8.RuneCountInString(line)+1+len(w) <= width:
			line += " " + string(w)
		default:
			out, line = append(out, line), string(w)
		}
	}
	if line != "" || len(out) == 0 {
		out = append(out, line)
	}
	return out
}

// field is a labelled value, wrapped under its label.
func field(label, value string) []certLine {
	const col = 14 // the label column, so every value starts at the same place
	lines := wrap(value, certWidth-col)
	out := make([]certLine, len(lines))
	for i, l := range lines {
		lead := strings.Repeat(" ", col)
		if i == 0 {
			lead = fmt.Sprintf("%-*s", col, label)
		}
		out[i] = certLine{text: lead + l}
	}
	return out
}

// lines lays the whole certificate out as lines of text, top to bottom.
func (c certificate) lines() []certLine {
	out := []certLine{
		{text: "Certificate of Completion", bold: true, size: 18},
		{text: "Issued by " + ascii(c.Issuer), gap: 2},
		{text: "Document", bold: true, size: 11, gap: 14},
	}
	out = append(out, field("Title", c.Title)...)
	out = append(out, field("Document ID", c.DocumentID)...)
	out = append(out, field("Organization", c.Org)...)
	out = append(out, field("Sender", c.Sender)...)
	out = append(out, field("SHA-256", c.SHA256)...)
	out = append(out, certLine{text: fmt.Sprintf("%-14s%s", "", "of the PDF exactly as uploaded, before any field was filled")})
	out = append(out, field("Sealed", stamp(c.SealedAt))...)

	out = append(out, certLine{text: "Signers", bold: true, size: 11, gap: 14})
	for i, s := range c.Signers {
		who := s.Name
		if who == "" {
			who = s.Email
		} else {
			who += " <" + s.Email + ">"
		}
		out = append(out, field(fmt.Sprintf("%d. %s", i+1, strings.ToLower(s.Role)), who)...)
		status := s.Status
		if s.At != nil {
			status += " at " + stamp(*s.At)
		}
		if s.IP != "" {
			status += " from " + s.IP
		}
		out = append(out, field("", status)...)
	}

	out = append(out, certLine{text: "Audit trail", bold: true, size: 11, gap: 14})
	const timeCol, typeCol = 25, 30
	out = append(out, certLine{text: fmt.Sprintf("%-*s%-*s%s", timeCol, "When", typeCol, "Event", "By")})
	for _, e := range c.Events {
		by := e.Actor
		if e.IP != "" {
			if by != "" {
				by += " "
			}
			by += "(" + e.IP + ")"
		}
		if by == "" {
			by = "-"
		}
		rest := wrap(by, certWidth-timeCol-typeCol)
		for i, l := range rest {
			if i == 0 {
				out = append(out, certLine{text: fmt.Sprintf("%-*s%-*s%s", timeCol, stamp(e.At), typeCol, ascii(e.Type), l)})
				continue
			}
			out = append(out, certLine{text: strings.Repeat(" ", timeCol+typeCol) + l})
		}
	}

	out = append(out, certLine{
		text: "The digital signature of this document covers every page, this one included.",
		gap:  14,
	})
	return out
}

// pages breaks the lines onto pages and gives each line its distance from the top.
func (c certificate) pages() [][]certText {
	var (
		pages [][]certText
		cur   []certText
		y     = certMargin
	)
	for _, l := range c.lines() {
		lead := certBodyLead
		if l.bold {
			lead = l.size * 1.3
		}
		y += l.gap
		if y+lead > certPageH-certMargin && len(cur) > 0 {
			pages = append(pages, cur)
			cur, y = nil, certMargin
		}
		y += lead
		cur = append(cur, certText{Value: l.text, Pos: [2]float64{certMargin, y}, Font: certFont(l)})
	}
	return append(pages, cur)
}

// certText and certFont are the shapes pdfcpu's page description reads.
type certText struct {
	Value string     `json:"value"`
	Pos   [2]float64 `json:"pos"`
	Font  certFontT  `json:"font"`
}

type certFontT struct {
	Name string  `json:"name"`
	Size float64 `json:"size"`
	Col  string  `json:"col"`
}

func certFont(l certLine) certFontT {
	if l.bold {
		return certFontT{Name: "Helvetica-Bold", Size: l.size, Col: "#0A0A0A"}
	}
	return certFontT{Name: "Courier", Size: certBodySize, Col: "#0A0A0A"}
}

// appendTo returns in with the certificate set on the page or pages after its last.
func (c certificate) appendTo(in []byte) ([]byte, error) {
	conf := model.NewDefaultConfiguration()
	n, err := api.PageCount(bytes.NewReader(in), conf)
	if err != nil {
		return nil, fmt.Errorf("certificate: count pages: %w", err)
	}
	type content struct {
		Text []certText `json:"text"`
	}
	type page struct {
		Content content `json:"content"`
	}
	desc := struct {
		Paper  string          `json:"paper"`
		Origin string          `json:"origin"`
		Pages  map[string]page `json:"pages"`
	}{Paper: "A4P", Origin: "UpperLeft", Pages: map[string]page{}}
	for i, texts := range c.pages() {
		desc.Pages[strconv.Itoa(n+1+i)] = page{Content: content{Text: texts}}
	}
	raw, err := json.Marshal(desc)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := api.Create(bytes.NewReader(in), bytes.NewReader(raw), &out, conf); err != nil {
		return nil, fmt.Errorf("certificate: append page: %w", err)
	}
	return out.Bytes(), nil
}
