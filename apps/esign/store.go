package esign

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/geo"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

var validFieldTypes = map[string]bool{
	"SIGNATURE":      true,
	"FREE_SIGNATURE": true,
	"INITIALS":       true,
	"NAME":           true,
	"EMAIL":          true,
	"DATE":           true,
	"TEXT":           true,
	"NUMBER":         true,
	"RADIO":          true,
	"CHECKBOX":       true,
	"DROPDOWN":       true,
}

var validRoles = map[string]bool{
	"SIGNER":    true,
	"CC":        true,
	"VIEWER":    true,
	"APPROVER":  true,
	"ASSISTANT": true,
}

func isSigningRole(role string) bool {
	return role == "SIGNER" || role == "APPROVER"
}

func isSignatureField(fieldType string) bool {
	return fieldType == "SIGNATURE" || fieldType == "FREE_SIGNATURE"
}

// errResp constructs an application-level error carrying status and the
// {"error":"..."} JSON envelope expected by HTTP clients, MCP tools, and CLI.
func errResp(status int, msg string) error {
	b, _ := json.Marshal(struct {
		Error string `json:"error"`
	}{Error: msg})
	return &goja.BundleErr{Status: status, Body: b, Msg: msg}
}

// newID mints a collision-resistant 128-bit identifier using crypto/rand.
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("esign: crypto/rand unavailable: %w", err)
	}
	return "c" + hex.EncodeToString(b[:]), nil
}

// newToken mints a 192-bit URL-safe crypto-random signing capability token.
func newToken() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("esign: crypto/rand unavailable: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// ─────────────────────────────────────────────────────────────────────────────
// lenient input coercion helpers
// ─────────────────────────────────────────────────────────────────────────────

// scalarString coerces a JSON scalar token (string, number, bool) into a Go
// string, returning ("", false) when absent, null, or composite.
func scalarString(s goja.Scalar) (string, bool) {
	if s == "" {
		return "", false
	}
	raw := bytes.TrimSpace([]byte(s))
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		// Hand-built Go Scalar that was not JSON-quoted.
		return string(s), true
	}
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case bool:
		return strconv.FormatBool(x), true
	default:
		return "", false
	}
}

func scalarTrimString(s goja.Scalar) string {
	v, _ := scalarString(s)
	return strings.TrimSpace(v)
}

func scalarOptString(s goja.Scalar) *string {
	v, ok := scalarString(s)
	if !ok {
		return nil
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	return &v
}

// scalarOptFloat coerces a JSON number or numeric string into a finite float64,
// preserving fractional values without rounding.
func scalarOptFloat(s goja.Scalar) *float64 {
	if s == "" {
		return nil
	}
	raw := bytes.TrimSpace([]byte(s))
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		f, err := strconv.ParseFloat(strings.TrimSpace(string(s)), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return &f
	}
	var str string
	switch x := v.(type) {
	case json.Number:
		str = x.String()
	case string:
		str = strings.TrimSpace(x)
	default:
		return nil
	}
	if str == "" {
		return nil
	}
	f, err := strconv.ParseFloat(str, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return &f
}

func scalarFloat(s goja.Scalar, def float64) float64 {
	if f := scalarOptFloat(s); f != nil {
		return *f
	}
	return def
}

func scalarBool(s goja.Scalar) bool {
	if s == "" {
		return false
	}
	raw := bytes.TrimSpace([]byte(s))
	if bytes.Equal(raw, []byte("true")) {
		return true
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return strings.EqualFold(strings.TrimSpace(str), "true")
	}
	return false
}

// canonicalJSON compacts a JSON token and sorts object keys while preserving
// exact numeric representations.
func canonicalJSON(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// stripDataURL removes a leading `data:<mime>;base64,` prefix if present.
func stripDataURL(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "data:") {
		if idx := strings.Index(s, ","); idx >= 0 {
			return strings.TrimSpace(s[idx+1:])
		}
	}
	return s
}

// decodeBase64 decodes standard base64 (tolerating embedded CR/LF whitespace).
func decodeBase64(s string) ([]byte, error) {
	clean := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if clean == "" {
		return nil, errors.New("empty base64 payload")
	}
	if b, err := base64.StdEncoding.DecodeString(clean); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(clean)
}

// pdfFilename builds a safe download filename from a document title.
func pdfFilename(title string, sealed bool) string {
	stem := strings.TrimSpace(title)
	if strings.HasSuffix(strings.ToLower(stem), ".pdf") {
		stem = stem[:len(stem)-4]
	}
	var b strings.Builder
	lastUnder := false
	for _, r := range stem {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.'
		if ok {
			b.WriteRune(r)
			lastUnder = false
		} else if !lastUnder {
			b.WriteByte('_')
			lastUnder = true
		}
	}
	clean := strings.Trim(b.String(), "_.")
	if clean == "" {
		clean = "document"
	}
	if sealed {
		return clean + "_signed.pdf"
	}
	return clean + ".pdf"
}

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullableString(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullableInt64(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

func nullableFloat64(nf sql.NullFloat64) *float64 {
	if !nf.Valid {
		return nil
	}
	v := nf.Float64
	return &v
}

func nullableJSON(ns sql.NullString) json.RawMessage {
	if !ns.Valid || !json.Valid([]byte(ns.String)) {
		return nil
	}
	return json.RawMessage(ns.String)
}

// ─────────────────────────────────────────────────────────────────────────────
// tenant-scoped blob & transaction helpers
// ─────────────────────────────────────────────────────────────────────────────

func blobKey(org, rel string) string {
	return "esign/" + goja.TenantSegment(org) + "/" + rel
}

func (o ops) putBlob(ctx context.Context, org, rel string, raw []byte) error {
	return o.s.State.blobs.Put(ctx, blobKey(org, rel), raw)
}

func (o ops) getBlob(ctx context.Context, org, rel string) ([]byte, error) {
	return o.s.State.blobs.Get(ctx, blobKey(org, rel))
}

func (o ops) deleteBlob(ctx context.Context, org, rel string) {
	_ = o.s.State.blobs.Delete(ctx, blobKey(org, rel))
}

func (o ops) tx(ctx context.Context, org string, fn func(*sql.Tx) error) error {
	err := o.s.State.host.Tx(ctx, org, fn)
	if err == nil {
		return nil
	}
	var be *goja.BundleErr
	if errors.As(err, &be) {
		return be
	}
	var he *zip.HTTPError
	if errors.As(err, &he) {
		return he
	}
	o.s.Log.Error("esign store transaction failed", "err", err)
	return zip.Errorf(http.StatusInternalServerError, "esign operation failed")
}

// ─────────────────────────────────────────────────────────────────────────────
// SQL queries & domain helpers (shared SQLite / PostgreSQL dialect)
// ─────────────────────────────────────────────────────────────────────────────

type docRow struct {
	id             string
	title          string
	status         string
	externalID     sql.NullString
	source         string
	signingOrder   string
	subject        sql.NullString
	message        sql.NullString
	documentDataID string
	createdAt      int64
	updatedAt      int64
	completedAt    sql.NullInt64
}

type recipientRow struct {
	id              string
	documentID      string
	email           string
	name            string
	token           string
	role            string
	signingOrder    sql.NullFloat64
	readStatus      string
	signingStatus   string
	sendStatus      string
	signedAt        sql.NullInt64
	rejectionReason sql.NullString
}

type fieldRow struct {
	id          string
	documentID  string
	recipientID string
	fieldType   string
	page        float64
	positionX   float64
	positionY   float64
	width       float64
	height      float64
	customText  string
	inserted    int64
	fieldMeta   sql.NullString
}

// actor is whoever caused an audit entry: the name and email recorded for them, and
// the address and browser the request came from when it carries them.
type actor struct{ name, email, ip, agent string }

// at fills in where the request came from. The address is the one geo.IP derives
// under the platform's proxy-trust rules, never a header the caller wrote.
func (a actor) at(ctx context.Context) actor {
	if c, ok := cloud.Request(ctx); ok {
		a.ip = geo.IP(c)
		a.agent = c.Header("User-Agent")
		if len(a.agent) > 512 {
			a.agent = a.agent[:512]
		}
		a.agent = strings.ToValidUTF8(strings.ReplaceAll(a.agent, "\x00", ""), "")
	}
	return a
}

// sender is the authenticated caller making a sender-side change.
func sender(ctx context.Context) actor {
	who := zip.CallerOf(ctx)
	a := actor{name: who.Name, email: who.Email}
	if a.name == "" {
		a.name = who.User
	}
	return a.at(ctx)
}

// signing is the recipient a token identifies, at the address they came from.
func signing(ctx context.Context, rec *recipientRow) actor {
	return actor{name: rec.name, email: rec.email}.at(ctx)
}

func appendAudit(ctx context.Context, tx *sql.Tx, docID, eventType string, data any, who actor, now int64) error {
	id, err := newID()
	if err != nil {
		return err
	}
	var dataStr *string
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return err
		}
		s := string(b)
		dataStr = &s
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO audit_logs (id, document_id, type, data, name, email, ip_address, user_agent, created_at, seq)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, `+dialect.NextSeq("audit_logs")+`)`,
		id, docID, eventType, dataStr, optStr(who.name), optStr(who.email), optStr(who.ip), optStr(who.agent), now)
	return err
}

// loadAudit is a document's trail, oldest first, rows that tie on time in the order
// they were written.
func loadAudit(ctx context.Context, tx *sql.Tx, docID string) ([]esignEvent, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, type, data, name, email, ip_address, user_agent, created_at
		 FROM audit_logs
		 WHERE document_id = $1
		 ORDER BY created_at ASC, seq ASC`,
		docID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []esignEvent{}
	for rows.Next() {
		var (
			ev                           esignEvent
			data, name, email, ip, agent sql.NullString
		)
		if err := rows.Scan(&ev.ID, &ev.Type, &data, &name, &email, &ip, &agent, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Data = nullableJSON(data)
		ev.Name = nullableString(name)
		ev.Email = nullableString(email)
		ev.IPAddress = nullableString(ip)
		ev.UserAgent = nullableString(agent)
		out = append(out, ev)
	}
	return out, rows.Err()
}

func loadDocRow(ctx context.Context, tx *sql.Tx, docID string) (*docRow, error) {
	var d docRow
	err := tx.QueryRowContext(ctx,
		`SELECT id, title, status, external_id, source, signing_order, subject, message, document_data_id, created_at, updated_at, completed_at FROM documents WHERE id = $1`,
		docID,
	).Scan(&d.id, &d.title, &d.status, &d.externalID, &d.source, &d.signingOrder, &d.subject, &d.message, &d.documentDataID, &d.createdAt, &d.updatedAt, &d.completedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errResp(http.StatusNotFound, "document not found")
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func loadRecipients(ctx context.Context, tx *sql.Tx, docID string) ([]recipientRow, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, document_id, email, name, token, role, signing_order, read_status, signing_status, send_status, signed_at, rejection_reason
		 FROM recipients
		 WHERE document_id = $1
		 ORDER BY CASE WHEN signing_order IS NULL THEN 0 ELSE 1 END, signing_order ASC, seq ASC`,
		docID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]recipientRow, 0)
	for rows.Next() {
		var r recipientRow
		if err := rows.Scan(&r.id, &r.documentID, &r.email, &r.name, &r.token, &r.role, &r.signingOrder, &r.readStatus, &r.signingStatus, &r.sendStatus, &r.signedAt, &r.rejectionReason); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func loadRecipientByToken(ctx context.Context, tx *sql.Tx, token string) (*recipientRow, error) {
	var r recipientRow
	err := tx.QueryRowContext(ctx,
		`SELECT id, document_id, email, name, token, role, signing_order, read_status, signing_status, send_status, signed_at, rejection_reason
		 FROM recipients
		 WHERE token = $1`,
		token,
	).Scan(&r.id, &r.documentID, &r.email, &r.name, &r.token, &r.role, &r.signingOrder, &r.readStatus, &r.signingStatus, &r.sendStatus, &r.signedAt, &r.rejectionReason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errResp(http.StatusNotFound, "unknown signing token")
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func loadFields(ctx context.Context, tx *sql.Tx, docID string, recipientFilter string, includeRecipientID bool) ([]esignField, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if recipientFilter != "" {
		rows, err = tx.QueryContext(ctx,
			`SELECT id, recipient_id, type, page, position_x, position_y, width, height, custom_text, inserted, field_meta
			 FROM fields
			 WHERE document_id = $1 AND recipient_id = $2
			 ORDER BY page ASC, created_at ASC, id ASC`,
			docID, recipientFilter,
		)
	} else {
		rows, err = tx.QueryContext(ctx,
			`SELECT id, recipient_id, type, page, position_x, position_y, width, height, custom_text, inserted, field_meta
			 FROM fields
			 WHERE document_id = $1
			 ORDER BY page ASC, created_at ASC, id ASC`,
			docID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]esignField, 0)
	for rows.Next() {
		var (
			f         esignField
			recID     string
			inserted  int64
			fieldMeta sql.NullString
		)
		if err := rows.Scan(&f.ID, &recID, &f.Type, &f.Page, &f.PositionX, &f.PositionY, &f.Width, &f.Height, &f.CustomText, &inserted, &fieldMeta); err != nil {
			return nil, err
		}
		f.Inserted = inserted != 0
		f.FieldMeta = nullableJSON(fieldMeta)
		if includeRecipientID {
			f.RecipientID = recID
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// linker says where a recipient signs, for the reads that hand the sender their
// links back. nil, or a nil answer, is no link.
type linker func(recipientRow) (path, page *string)

// linkFor is the signing path and page of each signing recipient of a document in
// org — the same two addresses send answers, from the same rules.
func (o ops) linkFor(org string) linker {
	return func(r recipientRow) (path, page *string) {
		if !isSigningRole(r.role) {
			return nil, nil
		}
		p := signingPath(org, r.token)
		path = &p
		if u := o.s.State.signingURL(org, r.token); u != "" {
			page = &u
		}
		return path, page
	}
}

// signedCopyWindow is how long a signer may still fetch the sealed copy after the
// document completes. A signing link is for signing: it ends when its holder has signed
// or declined or the document has ended, and this is all that is left of it.
const signedCopyWindow = 24 * time.Hour

// linkEnded reports whether rec's signing link has done its work: its holder has signed
// or declined, or the document is sealed or declined. A voided document is its own answer.
func linkEnded(doc *docRow, rec *recipientRow) bool {
	return rec.signingStatus != "NOT_SIGNED" || doc.status == "COMPLETED" || doc.status == "REJECTED"
}

// signingPath is the API path a signer's page calls: org and token, nothing else.
func signingPath(org, token string) string { return "/v1/esign/o/" + org + "/sign/" + token }

func toEsignRecipients(rows []recipientRow, links linker) []esignRecipient {
	out := make([]esignRecipient, 0, len(rows))
	for _, r := range rows {
		var path, page *string
		if links != nil {
			path, page = links(r)
		}
		out = append(out, esignRecipient{
			Email:           r.email,
			ID:              r.id,
			Name:            r.name,
			ReadStatus:      r.readStatus,
			RejectionReason: nullableString(r.rejectionReason),
			Role:            r.role,
			SendStatus:      r.sendStatus,
			SignedAt:        nullableInt64(r.signedAt),
			SigningOrder:    nullableFloat64(r.signingOrder),
			SigningPath:     path,
			SigningStatus:   r.signingStatus,
			SigningURL:      page,
		})
	}
	return out
}

func hydrateDocument(ctx context.Context, tx *sql.Tx, d *docRow, links linker) (esignDocument, error) {
	recs, err := loadRecipients(ctx, tx, d.id)
	if err != nil {
		return esignDocument{}, err
	}
	fields, err := loadFields(ctx, tx, d.id, "", true)
	if err != nil {
		return esignDocument{}, err
	}
	return esignDocument{
		CompletedAt:  nullableInt64(d.completedAt),
		CreatedAt:    d.createdAt,
		ExternalID:   nullableString(d.externalID),
		Fields:       fields,
		ID:           d.id,
		Message:      nullableString(d.message),
		Recipients:   toEsignRecipients(recs, links),
		SigningOrder: d.signingOrder,
		Source:       d.source,
		Status:       d.status,
		Subject:      nullableString(d.subject),
		Title:        d.title,
		UpdatedAt:    d.updatedAt,
	}, nil
}

// checkSequentialTurn enforces SEQUENTIAL signing order: every earlier SIGNER
// or APPROVER (ordered by signing_order NULLS FIRST, then seq ASC) must be
// SIGNED before rec may sign or complete.
func checkSequentialTurn(ctx context.Context, tx *sql.Tx, doc *docRow, rec *recipientRow) error {
	if doc.signingOrder != "SEQUENTIAL" {
		return nil
	}
	recs, err := loadRecipients(ctx, tx, doc.id)
	if err != nil {
		return err
	}
	for _, r := range recs {
		if !isSigningRole(r.role) {
			continue
		}
		if r.id == rec.id {
			return nil
		}
		if r.signingStatus != "SIGNED" {
			return errResp(http.StatusForbidden, "waiting for earlier signer to complete")
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// domain operations
// ─────────────────────────────────────────────────────────────────────────────

// readablePDF reports whether b is a PDF the seal can work on: it opens with the PDF
// header and pdfcpu — the parser stamping and the certificate use — reads at least
// one page from it. An upload that fails here would otherwise be stored, sent to
// signers, and fail only when the last of them completes, with nobody able to fix it.
func readablePDF(b []byte) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	head := b
	if len(head) > 1024 {
		head = head[:1024]
	}
	if !bytes.Contains(head, []byte("%PDF-")) {
		return false
	}
	n, err := api.PageCount(bytes.NewReader(b), model.NewDefaultConfiguration())
	return err == nil && n > 0
}

func (o ops) doCreateDocument(ctx context.Context, org string, in *esignUploadIn) (*esignDocument, error) {
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	title := scalarTrimString(in.Title)
	if title == "" {
		return nil, errResp(http.StatusBadRequest, "title required")
	}
	pdfRawStr := stripDataURL(scalarTrimString(in.PdfBase64))
	if pdfRawStr == "" {
		return nil, errResp(http.StatusBadRequest, "pdfBase64 required")
	}
	pdfBytes, err := decodeBase64(pdfRawStr)
	if err != nil || len(pdfBytes) == 0 {
		return nil, errResp(http.StatusBadRequest, "invalid pdfBase64")
	}
	if !readablePDF(pdfBytes) {
		return nil, errResp(http.StatusBadRequest, "pdfBase64 is not a readable PDF")
	}

	signingOrder := strings.ToUpper(scalarTrimString(in.SigningOrder))
	if signingOrder != "SEQUENTIAL" {
		signingOrder = "PARALLEL"
	}
	externalID := scalarOptString(in.ExternalID)
	subject := scalarOptString(in.Subject)
	message := scalarOptString(in.Message)

	checks := []string{title, signingOrder}
	if externalID != nil {
		checks = append(checks, *externalID)
	}
	if subject != nil {
		checks = append(checks, *subject)
	}
	if message != nil {
		checks = append(checks, *message)
	}
	if err := dialect.Text(checks...); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}

	docID, err := newID()
	if err != nil {
		o.s.Log.Error("esign id generation failed", "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "esign operation failed")
	}
	docDataID, err := newID()
	if err != nil {
		o.s.Log.Error("esign id generation failed", "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "esign operation failed")
	}
	relKey := docDataID + "/original.pdf"
	if err := o.putBlob(ctx, org, relKey, pdfBytes); err != nil {
		o.s.Log.Error("esign blob write failed", "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to store document PDF")
	}

	now := time.Now().UnixMilli()
	err = o.tx(ctx, org, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO document_data (id, type, data, initial_data) VALUES ($1, 'BLOB_KEY', $2, $3)`,
			docDataID, relKey, relKey,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO documents (id, title, status, external_id, source, signing_order, subject, message, document_data_id, internal_version, created_at, updated_at, completed_at)
			 VALUES ($1, $2, 'DRAFT', $3, 'DOCUMENT', $4, $5, $6, $7, 2, $8, $9, NULL)`,
			docID, title, externalID, signingOrder, subject, message, docDataID, now, now,
		); err != nil {
			return err
		}
		return appendAudit(ctx, tx, docID, "DOCUMENT_CREATED", map[string]any{"title": title, "sha256": digest(pdfBytes)}, sender(ctx), now)
	})
	if err != nil {
		o.deleteBlob(ctx, org, relKey)
		return nil, err
	}

	return &esignDocument{
		CompletedAt:  nil,
		CreatedAt:    now,
		ExternalID:   externalID,
		Fields:       []esignField{},
		ID:           docID,
		Message:      message,
		Recipients:   []esignRecipient{},
		SigningOrder: signingOrder,
		Source:       "DOCUMENT",
		Status:       "DRAFT",
		Subject:      subject,
		Title:        title,
		UpdatedAt:    now,
	}, nil
}

func (o ops) doListDocuments(ctx context.Context, org string) (*esignDocuments, error) {
	out := &esignDocuments{Documents: []esignDocument{}}
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id, title, status, external_id, source, signing_order, subject, message, document_data_id, created_at, updated_at, completed_at
			 FROM documents
			 ORDER BY created_at DESC
			 LIMIT 200`,
		)
		if err != nil {
			return err
		}
		var docRows []docRow
		for rows.Next() {
			var d docRow
			if err := rows.Scan(&d.id, &d.title, &d.status, &d.externalID, &d.source, &d.signingOrder, &d.subject, &d.message, &d.documentDataID, &d.createdAt, &d.updatedAt, &d.completedAt); err != nil {
				_ = rows.Close()
				return err
			}
			docRows = append(docRows, d)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		for i := range docRows {
			doc, err := hydrateDocument(ctx, tx, &docRows[i], nil)
			if err != nil {
				return err
			}
			out.Documents = append(out.Documents, doc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (o ops) doGetDocument(ctx context.Context, org, docID string) (*esignDocument, error) {
	if err := dialect.Text(docID); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}
	var out esignDocument
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		d, err := loadDocRow(ctx, tx, docID)
		if err != nil {
			return err
		}
		// The links of a document out for signature are the sender's to read back, so a
		// page that reloads has them without re-sending. A support session reads the
		// document and not these: they are bearers, used by whoever holds them.
		var links linker
		if d.status == "PENDING" && principal.ActFrom(ctx).Sub == "" {
			links = o.linkFor(org)
		}
		out, err = hydrateDocument(ctx, tx, d, links)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (o ops) doAddRecipient(ctx context.Context, org string, in *esignRecipientIn) (*esignInvite, error) {
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	email := strings.ToLower(scalarTrimString(in.Email))
	if email == "" {
		return nil, errResp(http.StatusBadRequest, "email required")
	}
	if !strings.Contains(email, "@") {
		return nil, errResp(http.StatusBadRequest, "valid email required")
	}
	name := scalarTrimString(in.Name)
	role := strings.ToUpper(scalarTrimString(in.Role))
	if !validRoles[role] {
		role = "SIGNER"
	}
	signingOrder := scalarOptFloat(in.SigningOrder)

	if err := dialect.Text(in.ID, email, name, role); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}

	var out esignInvite
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		doc, err := loadDocRow(ctx, tx, in.ID)
		if err != nil {
			return err
		}
		if doc.status != "DRAFT" {
			return errResp(http.StatusConflict, "recipients can only be added while DRAFT")
		}
		recID, err := newID()
		if err != nil {
			return err
		}
		token, err := newToken()
		if err != nil {
			return err
		}
		sendStatus := "NOT_SENT"
		signingStatus := "NOT_SIGNED"
		if role == "CC" {
			sendStatus = "SENT"
			signingStatus = "SIGNED"
		}
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO recipients (id, document_id, email, name, token, role, signing_order, read_status, signing_status, send_status, signed_at, rejection_reason, created_at, seq)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'NOT_OPENED', $8, $9, NULL, NULL, $10, `+dialect.NextSeq("recipients")+`)`,
			recID, in.ID, email, name, token, role, signingOrder, signingStatus, sendStatus, now,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET updated_at = $1 WHERE id = $2`, now, in.ID); err != nil {
			return err
		}
		if err := appendAudit(ctx, tx, in.ID, "RECIPIENT_CREATED", map[string]any{
			"recipientEmail": email,
			"recipientId":    recID,
			"role":           role,
		}, sender(ctx), now); err != nil {
			return err
		}
		if err := o.s.State.index.put(token, org); err != nil {
			o.s.Log.Error("esign token index write failed", "err", err)
			return zip.Errorf(http.StatusInternalServerError, "token index write failed")
		}
		out = esignInvite{
			Email: email,
			ID:    recID,
			Name:  name,
			Role:  role,
			Token: token,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (o ops) doAddField(ctx context.Context, org string, in *esignFieldIn) (*esignPlacement, error) {
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	recipientID := scalarTrimString(in.RecipientID)
	if recipientID == "" {
		return nil, errResp(http.StatusBadRequest, "recipientId required")
	}
	fieldType := strings.ToUpper(scalarTrimString(in.Type))
	if !validFieldTypes[fieldType] {
		return nil, errResp(http.StatusBadRequest, "invalid field type")
	}
	page := scalarFloat(in.Page, 1)
	posX := scalarFloat(in.PositionX, 0)
	posY := scalarFloat(in.PositionY, 0)
	width := scalarFloat(in.Width, -1)
	height := scalarFloat(in.Height, -1)

	var fieldMeta *string
	if len(in.FieldMeta) > 0 {
		trimmed := bytes.TrimSpace(in.FieldMeta)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			canon, err := canonicalJSON(trimmed)
			if err != nil {
				return nil, errResp(http.StatusBadRequest, "invalid fieldMeta JSON")
			}
			if err := dialect.Text(canon); err != nil {
				return nil, errResp(http.StatusBadRequest, err.Error())
			}
			fieldMeta = &canon
		}
	}
	if err := dialect.Text(in.ID, recipientID, fieldType); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}

	var out esignPlacement
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		doc, err := loadDocRow(ctx, tx, in.ID)
		if err != nil {
			return err
		}
		if doc.status != "DRAFT" {
			return errResp(http.StatusConflict, "fields can only be added while DRAFT")
		}
		var foundRec string
		if err := tx.QueryRowContext(ctx,
			`SELECT id FROM recipients WHERE id = $1 AND document_id = $2`,
			recipientID, in.ID,
		).Scan(&foundRec); errors.Is(err, sql.ErrNoRows) {
			return errResp(http.StatusNotFound, "recipient not found on document")
		} else if err != nil {
			return err
		}
		fieldID, err := newID()
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO fields (id, document_id, recipient_id, type, page, position_x, position_y, width, height, custom_text, inserted, field_meta, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, '', 0, $10, $11)`,
			fieldID, in.ID, recipientID, fieldType, page, posX, posY, width, height, fieldMeta, now,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET updated_at = $1 WHERE id = $2`, now, in.ID); err != nil {
			return err
		}
		if err := appendAudit(ctx, tx, in.ID, "FIELD_CREATED", map[string]any{
			"fieldId":     fieldID,
			"recipientId": recipientID,
			"type":        fieldType,
		}, sender(ctx), now); err != nil {
			return err
		}
		out = esignPlacement{
			ID:          fieldID,
			Page:        page,
			RecipientID: recipientID,
			Type:        fieldType,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (o ops) doDeleteField(ctx context.Context, org string, in *esignFieldRef) (*esignRemoval, error) {
	if err := dialect.Text(in.ID, in.FieldID); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}
	var out esignRemoval
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		doc, err := loadDocRow(ctx, tx, in.ID)
		if err != nil {
			return err
		}
		// A draft's fields have no values yet: nothing is signed against them until
		// the document is sent, and after that the layout is fixed.
		if doc.status != "DRAFT" {
			return errResp(http.StatusConflict, "fields can only be removed while DRAFT")
		}
		var recipientID, fieldType string
		err = tx.QueryRowContext(ctx,
			`SELECT recipient_id, type FROM fields WHERE id = $1 AND document_id = $2`,
			in.FieldID, in.ID,
		).Scan(&recipientID, &fieldType)
		if errors.Is(err, sql.ErrNoRows) {
			return errResp(http.StatusNotFound, "field not found")
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM fields WHERE id = $1 AND document_id = $2`, in.FieldID, in.ID); err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET updated_at = $1 WHERE id = $2`, now, in.ID); err != nil {
			return err
		}
		if err := appendAudit(ctx, tx, in.ID, "FIELD_DELETED", map[string]any{
			"fieldId":     in.FieldID,
			"recipientId": recipientID,
			"type":        fieldType,
		}, sender(ctx), now); err != nil {
			return err
		}
		out = esignRemoval{FieldID: in.FieldID, Removed: true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (o ops) doSendDocument(ctx context.Context, org string, in *esignSendIn) (*esignLinks, error) {
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	if err := dialect.Text(in.ID); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}

	var (
		out     esignLinks
		sent    *docRow
		signers []recipientRow // the signing recipients, in the order of out.Recipients
	)
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		doc, err := loadDocRow(ctx, tx, in.ID)
		if err != nil {
			return err
		}
		sent = doc
		if doc.status != "DRAFT" && doc.status != "PENDING" {
			return errResp(http.StatusConflict, "document cannot be sent in status "+doc.status)
		}
		recs, err := loadRecipients(ctx, tx, in.ID)
		if err != nil {
			return err
		}
		if len(recs) == 0 {
			return errResp(http.StatusBadRequest, "document has no recipients")
		}

		// Verify every signing recipient (SIGNER / APPROVER) has at least one field.
		counts := map[string]int{}
		rows, err := tx.QueryContext(ctx, `SELECT recipient_id, COUNT(*) FROM fields WHERE document_id = $1 GROUP BY recipient_id`, in.ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var rid string
			var cnt int
			if err := rows.Scan(&rid, &cnt); err != nil {
				_ = rows.Close()
				return err
			}
			counts[rid] = cnt
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		links := make([]esignLink, 0)
		for _, r := range recs {
			if !isSigningRole(r.role) {
				continue
			}
			if counts[r.id] == 0 {
				return errResp(http.StatusBadRequest, fmt.Sprintf("recipient %s has no fields", r.email))
			}
			links = append(links, esignLink{
				Email:       r.email,
				RecipientID: r.id,
				Role:        r.role,
				SigningPath: signingPath(org, r.token),
				Token:       r.token,
			})
			signers = append(signers, r)
		}

		now := time.Now().UnixMilli()
		if doc.status == "DRAFT" {
			if _, err := tx.ExecContext(ctx, `UPDATE documents SET status = 'PENDING', updated_at = $1 WHERE id = $2`, now, in.ID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE documents SET updated_at = $1 WHERE id = $2`, now, in.ID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE recipients SET send_status = 'SENT' WHERE document_id = $1 AND send_status != 'SENT'`, in.ID); err != nil {
			return err
		}
		if err := appendAudit(ctx, tx, in.ID, "DOCUMENT_SENT", map[string]any{
			"recipientCount": len(links),
		}, sender(ctx), now); err != nil {
			return err
		}

		// Re-index every signing token so send also heals an index that drifted.
		for _, l := range links {
			if err := o.s.State.index.put(l.Token, org); err != nil {
				o.s.Log.Error("esign token index write failed", "err", err)
				return zip.Errorf(http.StatusInternalServerError, "token index write failed")
			}
		}
		out = esignLinks{
			ID:         in.ID,
			Recipients: links,
			Status:     "PENDING",
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The send is committed. Delivery reports on each link and changes nothing.
	o.deliver(ctx, org, sent, signers, out.Recipients)
	return &out, nil
}

func (o ops) doVoidDocument(ctx context.Context, org string, in *esignVoidIn) (*esignDocument, error) {
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	reason := scalarOptString(in.Reason)
	checks := []string{in.ID}
	if reason != nil {
		checks = append(checks, *reason)
	}
	if err := dialect.Text(checks...); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}

	caller := zip.CallerOf(ctx)

	var out esignDocument
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		doc, err := loadDocRow(ctx, tx, in.ID)
		if err != nil {
			return err
		}
		if doc.status != "DRAFT" && doc.status != "PENDING" {
			return errResp(http.StatusConflict, "document cannot be voided in status "+doc.status)
		}
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx,
			`UPDATE documents SET status = 'VOIDED', updated_at = $1 WHERE id = $2`,
			now, doc.id,
		); err != nil {
			return err
		}
		prevStatus := doc.status
		doc.status = "VOIDED"
		doc.updatedAt = now

		auditData := map[string]any{
			"previousStatus": prevStatus,
		}
		if caller.User != "" {
			auditData["actor"] = caller.User
		}
		if caller.Email != "" {
			auditData["actorEmail"] = caller.Email
		}
		if reason != nil {
			auditData["reason"] = *reason
		}
		if err := appendAudit(ctx, tx, doc.id, "DOCUMENT_VOIDED", auditData, sender(ctx), now); err != nil {
			return err
		}
		out, err = hydrateDocument(ctx, tx, doc, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (o ops) doDownloadDocument(ctx context.Context, org, docID string) (*esignPDF, error) {
	if err := dialect.Text(docID); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}
	var (
		doc     *docRow
		dataKey string
	)
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		var err error
		doc, err = loadDocRow(ctx, tx, docID)
		if err != nil {
			return err
		}
		dataKey, err = currentKey(ctx, tx, doc)
		return err
	})
	if err != nil {
		return nil, err
	}
	return o.servePDF(ctx, org, doc, dataKey)
}

// doDownloadSigned is a signer's copy of the finished document: the sealed PDF, for
// any recipient the document has, and only once it is COMPLETED. Until then the
// document is still being signed and what is stored is the original upload, which a
// token has no use for; a voided document is gone, as it is on every other signer
// route.
func (o ops) doDownloadSigned(ctx context.Context, org, token string) (*esignPDF, error) {
	if err := dialect.Text(token); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}
	var (
		doc     *docRow
		dataKey string
	)
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		rec, err := loadRecipientByToken(ctx, tx, token)
		if err != nil {
			return err
		}
		doc, err = loadDocRow(ctx, tx, rec.documentID)
		if err != nil {
			return err
		}
		switch doc.status {
		case "COMPLETED":
			if !doc.completedAt.Valid || time.Now().UnixMilli() > doc.completedAt.Int64+signedCopyWindow.Milliseconds() {
				return errResp(http.StatusGone, "this signing link has ended")
			}
		case "VOIDED":
			return errResp(http.StatusGone, "document has been voided")
		case "REJECTED":
			return errResp(http.StatusGone, "this signing link has ended")
		default:
			return errResp(http.StatusConflict, "document is not completed")
		}
		dataKey, err = currentKey(ctx, tx, doc)
		return err
	})
	if err != nil {
		return nil, err
	}
	return o.servePDF(ctx, org, doc, dataKey)
}

// currentKey is the object-storage key of the document's current PDF: the sealed one
// once it is complete, the upload before.
func currentKey(ctx context.Context, tx *sql.Tx, doc *docRow) (string, error) {
	var key string
	err := tx.QueryRowContext(ctx, `SELECT data FROM document_data WHERE id = $1`, doc.documentDataID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errResp(http.StatusNotFound, "document data not found")
	}
	return key, err
}

// servePDF reads the PDF at key and answers it for doc.
func (o ops) servePDF(ctx context.Context, org string, doc *docRow, key string) (*esignPDF, error) {
	raw, err := o.getBlob(ctx, org, key)
	if err != nil {
		o.s.Log.Error("esign blob read failed", "doc", doc.id, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to load document PDF")
	}
	sealed := doc.status == "COMPLETED"
	return &esignPDF{
		Filename:  pdfFilename(doc.title, sealed),
		ID:        doc.id,
		PdfBase64: base64.StdEncoding.EncodeToString(raw),
		Sealed:    sealed,
		Status:    doc.status,
	}, nil
}

func (o ops) doAuditDocument(ctx context.Context, org, docID string) (*esignTrail, error) {
	if err := dialect.Text(docID); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}
	out := &esignTrail{DocumentID: docID, Entries: []esignEvent{}}
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		if _, err := loadDocRow(ctx, tx, docID); err != nil {
			return err
		}
		var err error
		out.Entries, err = loadAudit(ctx, tx, docID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (o ops) doViewSigning(ctx context.Context, org, token string) (*esignSession, error) {
	if err := dialect.Text(token); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}
	var (
		session esignSession
		dataKey string
	)
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		rec, err := loadRecipientByToken(ctx, tx, token)
		if err != nil {
			return err
		}
		doc, err := loadDocRow(ctx, tx, rec.documentID)
		if err != nil {
			return err
		}
		if doc.status == "VOIDED" {
			return errResp(http.StatusGone, "document has been voided")
		}
		if linkEnded(doc, rec) {
			return errResp(http.StatusGone, "this signing link has ended")
		}
		if rec.readStatus == "NOT_OPENED" {
			now := time.Now().UnixMilli()
			if _, err := tx.ExecContext(ctx, `UPDATE recipients SET read_status = 'OPENED' WHERE id = $1`, rec.id); err != nil {
				return err
			}
			rec.readStatus = "OPENED"
			if err := appendAudit(ctx, tx, doc.id, "DOCUMENT_OPENED", map[string]any{
				"recipientId": rec.id,
			}, signing(ctx, rec), now); err != nil {
				return err
			}
		}
		fields, err := loadFields(ctx, tx, doc.id, rec.id, false)
		if err != nil {
			return err
		}
		_ = tx.QueryRowContext(ctx, `SELECT data FROM document_data WHERE id = $1`, doc.documentDataID).Scan(&dataKey)
		session = esignSession{
			Document: esignState{
				ID:     doc.id,
				Status: doc.status,
				Title:  doc.title,
			},
			Fields: fields,
			Recipient: esignSigner{
				Email:         rec.email,
				ID:            rec.id,
				Name:          rec.name,
				Role:          rec.role,
				SigningStatus: rec.signingStatus,
			},
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if dataKey != "" {
		if raw, err := o.getBlob(ctx, org, dataKey); err == nil && len(raw) > 0 {
			b64 := base64.StdEncoding.EncodeToString(raw)
			session.PdfBase64 = &b64
		}
	}
	return &session, nil
}

// What a signature may be. A drawn one is a PNG or JPEG, because those are what the
// sealing step can set on a page; an image it cannot decode would fail the seal for
// the document's last signer and leave it unsignable, since a filled field is never
// reopened. The limits are far past a signature drawn on a canvas.
const (
	maxSignatureBytes = 2 << 20 // decoded
	maxSignatureSide  = 4096    // pixels, either way
	maxTyped          = 200     // characters of a typed signature
)

// checkSignatureImage refuses a signature image the seal could not set: base64 that
// is not base64, bytes that are not a PNG or JPEG, or one too large.
func checkSignatureImage(b64 string) error {
	raw, err := decodeBase64(b64)
	if err != nil {
		return errors.New("invalid base64 signature image")
	}
	if len(raw) > maxSignatureBytes {
		return fmt.Errorf("a signature image is at most %d MiB", maxSignatureBytes>>20)
	}
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (kind != "png" && kind != "jpeg") {
		return errors.New("a signature image must be a PNG or JPEG")
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxSignatureSide || cfg.Height > maxSignatureSide {
		return fmt.Errorf("a signature image is at most %d pixels on a side", maxSignatureSide)
	}
	return nil
}

func (o ops) doSignField(ctx context.Context, org string, in *esignValueIn) (*esignInsertion, error) {
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	valRaw, valPresent := scalarString(in.Value)
	isBase64 := scalarBool(in.IsBase64)
	if err := dialect.Text(in.Token, in.FieldID, valRaw); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}

	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		rec, err := loadRecipientByToken(ctx, tx, in.Token)
		if err != nil {
			return err
		}
		doc, err := loadDocRow(ctx, tx, rec.documentID)
		if err != nil {
			return err
		}
		if doc.status == "VOIDED" {
			return errResp(http.StatusGone, "document has been voided")
		}
		if doc.status != "PENDING" {
			return errResp(http.StatusConflict, "document is not pending signature")
		}
		if rec.signingStatus != "NOT_SIGNED" {
			return errResp(http.StatusConflict, "recipient has already completed or rejected signing")
		}
		if err := checkSequentialTurn(ctx, tx, doc, rec); err != nil {
			return err
		}

		var f fieldRow
		err = tx.QueryRowContext(ctx,
			`SELECT id, document_id, recipient_id, type, page, position_x, position_y, width, height, custom_text, inserted, field_meta
			 FROM fields
			 WHERE id = $1 AND document_id = $2`,
			in.FieldID, doc.id,
		).Scan(&f.id, &f.documentID, &f.recipientID, &f.fieldType, &f.page, &f.positionX, &f.positionY, &f.width, &f.height, &f.customText, &f.inserted, &f.fieldMeta)
		if errors.Is(err, sql.ErrNoRows) {
			return errResp(http.StatusNotFound, "field not found")
		}
		if err != nil {
			return err
		}
		if f.recipientID != rec.id {
			return errResp(http.StatusUnauthorized, "field does not belong to this recipient")
		}
		if f.inserted != 0 {
			return errResp(http.StatusConflict, "field already signed")
		}

		now := time.Now().UnixMilli()
		if isSignatureField(f.fieldType) {
			trimmed := strings.TrimSpace(valRaw)
			if !valPresent || trimmed == "" {
				return errResp(http.StatusBadRequest, "signature value required")
			}
			sigID, err := newID()
			if err != nil {
				return err
			}
			// A drawn signature is image bytes: said so by isBase64, or by being a
			// data: URL, which is what a canvas hands a page and is never a typed name.
			if isBase64 || strings.HasPrefix(strings.ToLower(trimmed), "data:image/") {
				imgB64 := stripDataURL(trimmed)
				if err := checkSignatureImage(imgB64); err != nil {
					return errResp(http.StatusBadRequest, err.Error())
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO signatures (id, field_id, recipient_id, image_base64, typed_signature, created_at)
					 VALUES ($1, $2, $3, $4, NULL, $5)`,
					sigID, f.id, rec.id, imgB64, now,
				); err != nil {
					return err
				}
			} else {
				if utf8.RuneCountInString(trimmed) > maxTyped {
					return errResp(http.StatusBadRequest, fmt.Sprintf("a typed signature is at most %d characters", maxTyped))
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO signatures (id, field_id, recipient_id, image_base64, typed_signature, created_at)
					 VALUES ($1, $2, $3, NULL, $4, $5)`,
					sigID, f.id, rec.id, trimmed, now,
				); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE fields SET inserted = 1 WHERE id = $1`, f.id); err != nil {
				return err
			}
		} else {
			val := strings.TrimSpace(valRaw)
			if !valPresent || val == "" {
				switch f.fieldType {
				case "DATE":
					val = time.Now().UTC().Format("2006-01-02")
				case "NAME":
					if rec.name != "" {
						val = rec.name
					} else {
						val = rec.email
					}
				case "EMAIL":
					val = rec.email
				default:
					return errResp(http.StatusBadRequest, "value required for "+f.fieldType+" field")
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE fields SET custom_text = $1, inserted = 1 WHERE id = $2`, val, f.id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET updated_at = $1 WHERE id = $2`, now, doc.id); err != nil {
			return err
		}
		return appendAudit(ctx, tx, doc.id, "DOCUMENT_FIELD_INSERTED", map[string]any{
			"fieldId":     f.id,
			"recipientId": rec.id,
			"type":        f.fieldType,
		}, signing(ctx, rec), now)
	})
	if err != nil {
		return nil, err
	}
	return &esignInsertion{FieldID: in.FieldID, Inserted: true}, nil
}

func (o ops) doCompleteSigning(ctx context.Context, org string, in *esignCompletionIn) (*esignCompletion, error) {
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	if err := dialect.Text(in.Token); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}

	var (
		out       esignCompletion
		sealedKey string
	)
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		rec, err := loadRecipientByToken(ctx, tx, in.Token)
		if err != nil {
			return err
		}
		doc, err := loadDocRow(ctx, tx, rec.documentID)
		if err != nil {
			return err
		}
		if doc.status == "VOIDED" {
			return errResp(http.StatusGone, "document has been voided")
		}
		if doc.status != "PENDING" {
			return errResp(http.StatusConflict, "document is not pending signature")
		}
		if rec.signingStatus != "NOT_SIGNED" {
			return errResp(http.StatusConflict, "recipient has already completed or rejected signing")
		}
		if err := checkSequentialTurn(ctx, tx, doc, rec); err != nil {
			return err
		}

		var remaining int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM fields WHERE document_id = $1 AND recipient_id = $2 AND inserted = 0`,
			doc.id, rec.id,
		).Scan(&remaining); err != nil {
			return err
		}
		if remaining > 0 {
			return errResp(http.StatusBadRequest, fmt.Sprintf("%d field(s) remaining before completion", remaining))
		}

		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx,
			`UPDATE recipients SET signing_status = 'SIGNED', signed_at = $1 WHERE id = $2`,
			now, rec.id,
		); err != nil {
			return err
		}
		if err := appendAudit(ctx, tx, doc.id, "DOCUMENT_RECIPIENT_COMPLETED", map[string]any{
			"recipientId": rec.id,
		}, signing(ctx, rec), now); err != nil {
			return err
		}

		var unsigned int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM recipients WHERE document_id = $1 AND role IN ('SIGNER', 'APPROVER') AND signing_status != 'SIGNED'`,
			doc.id,
		).Scan(&unsigned); err != nil {
			return err
		}

		if unsigned > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE documents SET updated_at = $1 WHERE id = $2`, now, doc.id); err != nil {
				return err
			}
			out = esignCompletion{
				DocumentStatus: "PENDING",
				RecipientID:    rec.id,
				Sealed:         false,
			}
			return nil
		}

		// All signing recipients have finished. The document is complete, and sealing
		// it is the rest of this transaction: stamp every inserted field onto the
		// original PDF, set the certificate of completion after its last page, and
		// apply the PKCS#7/x509 certification signature over the whole of it. The
		// sealed PDF is stored beside the untouched original.
		if err := appendAudit(ctx, tx, doc.id, "DOCUMENT_COMPLETED", map[string]any{
			"sealed": true,
		}, actor{}, now); err != nil {
			return err
		}

		var dataKey, initialKey string
		if err := tx.QueryRowContext(ctx,
			`SELECT data, initial_data FROM document_data WHERE id = $1`,
			doc.documentDataID,
		).Scan(&dataKey, &initialKey); err != nil {
			return err
		}
		srcKey := initialKey
		if srcKey == "" {
			srcKey = dataKey
		}
		origPDF, err := o.getBlob(ctx, org, srcKey)
		if err != nil {
			return fmt.Errorf("esign: load original PDF for sealing: %w", err)
		}

		specs, err := collectStampSpecs(ctx, tx, doc.id)
		if err != nil {
			return err
		}
		stamped, err := stampPDF(origPDF, specs)
		if err != nil {
			return fmt.Errorf("esign: stamp PDF: %w", err)
		}
		sg := o.s.State.signer
		cert, err := gather(ctx, tx, doc, org, origPDF, time.UnixMilli(now), sg.cert.Subject.CommonName)
		if err != nil {
			return fmt.Errorf("esign: certificate of completion: %w", err)
		}
		certified, err := cert.appendTo(stamped)
		if err != nil {
			return fmt.Errorf("esign: %w", err)
		}
		sealedPDF, err := sg.signPDF(certified, time.UnixMilli(now))
		if err != nil {
			return fmt.Errorf("esign: seal PDF: %w", err)
		}

		sealedKey = doc.documentDataID + "/sealed.pdf"
		if err := o.putBlob(ctx, org, sealedKey, sealedPDF); err != nil {
			return fmt.Errorf("esign: store sealed PDF: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE document_data SET data = $1 WHERE id = $2`, sealedKey, doc.documentDataID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE documents SET status = 'COMPLETED', completed_at = $1, updated_at = $2 WHERE id = $3`,
			now, now, doc.id,
		); err != nil {
			return err
		}
		// The seal is the last entry, so the certificate (which is inside the file
		// the seal covers) lists the trail up to completion and states the seal time
		// itself; the digest of what was sealed is recorded here, beside it.
		if err := appendAudit(ctx, tx, doc.id, "DOCUMENT_SEALED", map[string]any{
			"sha256": digest(sealedPDF),
		}, actor{name: sg.cert.Subject.CommonName}, now); err != nil {
			return err
		}
		out = esignCompletion{
			DocumentStatus: "COMPLETED",
			RecipientID:    rec.id,
			Sealed:         true,
		}
		return nil
	})
	if err != nil {
		if sealedKey != "" {
			o.deleteBlob(ctx, org, sealedKey)
		}
		return nil, err
	}
	return &out, nil
}

func collectStampSpecs(ctx context.Context, tx *sql.Tx, docID string) ([]stampSpec, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT f.type, f.page, f.position_x, f.position_y, f.width, f.height, f.custom_text, s.image_base64, s.typed_signature
		 FROM fields f
		 LEFT JOIN signatures s ON s.field_id = f.id
		 WHERE f.document_id = $1 AND f.inserted = 1
		 ORDER BY f.page ASC, f.created_at ASC, f.id ASC`,
		docID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var specs []stampSpec
	for rows.Next() {
		var (
			fType      string
			page       float64
			x, y, w, h float64
			customText string
			imgB64     sql.NullString
			typedSig   sql.NullString
		)
		if err := rows.Scan(&fType, &page, &x, &y, &w, &h, &customText, &imgB64, &typedSig); err != nil {
			return nil, err
		}
		p := int(math.Round(page))
		if p < 1 {
			continue
		}
		if isSignatureField(fType) {
			if imgB64.Valid && strings.TrimSpace(imgB64.String) != "" {
				specs = append(specs, stampSpec{
					Page:  p,
					Kind:  "image",
					X:     x,
					Y:     y,
					W:     w,
					H:     h,
					Image: imgB64.String,
				})
				continue
			}
			if typedSig.Valid && strings.TrimSpace(typedSig.String) != "" {
				specs = append(specs, stampSpec{
					Page: p,
					Kind: "text",
					X:    x,
					Y:    y,
					W:    w,
					H:    h,
					Text: typedSig.String,
				})
			}
			continue
		}
		if strings.TrimSpace(customText) != "" {
			specs = append(specs, stampSpec{
				Page: p,
				Kind: "text",
				X:    x,
				Y:    y,
				W:    w,
				H:    h,
				Text: customText,
			})
		}
	}
	return specs, rows.Err()
}

func (o ops) doRejectSigning(ctx context.Context, org string, in *esignRejectIn) (*esignRejection, error) {
	if in.Oversize() {
		return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	reason := scalarOptString(in.Reason)
	checks := []string{in.Token}
	if reason != nil {
		checks = append(checks, *reason)
	}
	if err := dialect.Text(checks...); err != nil {
		return nil, errResp(http.StatusBadRequest, err.Error())
	}

	var out esignRejection
	err := o.tx(ctx, org, func(tx *sql.Tx) error {
		rec, err := loadRecipientByToken(ctx, tx, in.Token)
		if err != nil {
			return err
		}
		doc, err := loadDocRow(ctx, tx, rec.documentID)
		if err != nil {
			return err
		}
		if doc.status == "VOIDED" {
			return errResp(http.StatusGone, "document has been voided")
		}
		if doc.status != "PENDING" {
			return errResp(http.StatusConflict, "document is not pending signature")
		}
		if rec.signingStatus != "NOT_SIGNED" {
			return errResp(http.StatusConflict, "recipient has already completed or rejected signing")
		}
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx,
			`UPDATE recipients SET signing_status = 'REJECTED', signed_at = $1, rejection_reason = $2 WHERE id = $3`,
			now, reason, rec.id,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE documents SET status = 'REJECTED', updated_at = $1 WHERE id = $2`,
			now, doc.id,
		); err != nil {
			return err
		}
		auditData := map[string]any{"recipientId": rec.id}
		if reason != nil {
			auditData["reason"] = *reason
		}
		if err := appendAudit(ctx, tx, doc.id, "DOCUMENT_RECIPIENT_REJECTED", auditData, signing(ctx, rec), now); err != nil {
			return err
		}
		out = esignRejection{
			RecipientID: rec.id,
			Status:      "REJECTED",
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
