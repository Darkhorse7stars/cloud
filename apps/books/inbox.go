package books

// inbox.go — the per-org INBOX: a queue of uploaded-but-unbooked documents and the fixed
// expense-category vocabulary the scanner maps into. A document's lifecycle is
// unsorted → draft → booked:
//
//	unsorted  POST /v1/finance/inbox stored the raw bytes (hash + filename), nothing extracted
//	draft     POST /v1/finance/scan  extracted its fields; the extracted summary is attached
//	booked    POST /v1/finance/scan/book posted a reviewed voucher for it
//
// The queue de-duplicates on the file hash (UNIQUE), so re-uploading the same document is an
// idempotent no-op — one row per document. GET /v1/finance/inbox lists the open work
// (unsorted + draft) with each item's extracted summary and confidence.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk/dialect"
)

// inbox item statuses — the document lifecycle.
const (
	inboxUnsorted = "unsorted" // uploaded, not yet extracted
	inboxDraft    = "draft"    // extracted into a reviewable draft
	inboxBooked   = "booked"   // a reviewed voucher was posted
)

// expenseCategory maps a human category slug to its COA expense account. It is the fixed
// vocabulary the scanner and the vendor/rule tables share, so a category is always a real
// account, never free text.
type expenseCategory struct {
	Slug    string `json:"slug"`
	Account string `json:"account"`
	Label   string `json:"label"`
}

// expenseCategories is the closed set of scanner categories. Order is presentation order.
var expenseCategories = []expenseCategory{
	{"software", SoftwareExpense, "Software & SaaS"},
	{"cloud", CloudCOGS, "Cloud / GPU"},
	{"office", OfficeExpense, "Office & supplies"},
	{"travel", TravelExpense, "Travel & transport"},
	{"meals", MealsExpense, "Meals & entertainment"},
	{"marketing", MarketingExpense, "Marketing & advertising"},
	{"services", ServicesExpense, "Professional services"},
	{"fees", ProcessorFees, "Processor fees"},
}

// categoryAccount resolves a category identifier — either a slug ("software") or an account
// number already ("5300") — to its COA expense account, defaulting to 5900 Uncategorized for
// anything unrecognized (never a guessed real category).
func categoryAccount(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" {
		return UncategorizedExpense
	}
	for _, c := range expenseCategories {
		if id == c.Slug || id == c.Account {
			return c.Account
		}
	}
	// An account number that is a seeded expense is accepted as-is (a rule may target a
	// COGS/fee account directly); anything else falls to Uncategorized.
	if a, ok := accountByNumber[id]; ok && a.Type == Expense {
		return id
	}
	return UncategorizedExpense
}

// InboxItem is one queued document as GET /v1/finance/inbox surfaces it: its hash id,
// filename, status, and — once scanned — the extracted summary and its confidence.
type InboxItem struct {
	// ID is the CONTENT HASH of the uploaded bytes, which is what makes the queue
	// idempotent: re-uploading the same document returns this item rather than
	// adding a second one. It is also the id the scan of this document carries.
	ID string `json:"id"`
	// Filename is the name the document was uploaded under, for a person to
	// recognise it by. It is not part of the item's identity.
	Filename string `json:"filename,omitempty"`
	// Status is where the document is in the queue — unsorted until the scanner has
	// read it, and thereafter whether it is waiting on a person or has been booked.
	Status string `json:"status"`
	// CreatedAt is when the document was uploaded.
	CreatedAt string `json:"createdAt"`
	// Extracted is what the scanner read off the document. Absent until it has been
	// scanned, so its absence is "not read yet", never "nothing on it".
	Extracted *Extracted `json:"extracted,omitempty"`
	// Vendor is the supplier the scanner identified, surfaced beside the item so a
	// queue renders without opening each document.
	Vendor string `json:"vendor,omitempty"`
	// Category is the expense account the scanner proposed, as a chart number — a
	// PROPOSAL, not a posting: nothing is booked until it is accepted.
	Category string `json:"category,omitempty"`
	// Confidence is how sure the scanner is of that reading, and is the signal for
	// whether a person needs to check it before it is booked.
	Confidence string `json:"confidence,omitempty"`
}

// inboxSummary is the JSON blob persisted in books_inbox.extracted: enough of a scan draft
// to render the queue without re-scanning.
type inboxSummary struct {
	Extracted  Extracted `json:"extracted"`
	Vendor     string    `json:"vendor"`
	Category   string    `json:"category"`
	Confidence string    `json:"confidence"`
}

// inboxUploadHandler answers POST /v1/finance/inbox: it stores the uploaded bytes' hash +
// filename as an 'unsorted' item, idempotently by hash (a re-upload of the same file returns
// the existing item, never a duplicate row).
func inboxUploadHandler(s *cloud.Service[*state], c *zip.Ctx) error {
	org, ok := principal.Org(c)
	if !ok {
		return zip.ErrUnauthorized("sign in to upload a document")
	}
	body := c.Body()
	if len(body) == 0 {
		return zip.ErrBadRequest("empty upload")
	}
	if len(body) > maxScanUpload {
		return zip.ErrBadRequest("upload too large")
	}
	st, err := s.State.storeFor(org, sandboxQuery(c))
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "books open failed")
	}
	id := scanIDOf(body)
	if err := st.insertInboxUnsorted(c.Context(), id, strings.TrimSpace(c.Query("filename"))); err != nil {
		return zip.Errorf(http.StatusInternalServerError, "inbox write failed")
	}
	item, err := st.inboxItem(c.Context(), id)
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "inbox read failed")
	}
	return booksJSON(c, item)
}

// inboxOut is the open document queue.
type inboxOut struct {
	// Items is every document still unsorted or in draft, newest first.
	Items []InboxItem `json:"items"`
}

// ListInbox returns the org's open document queue — everything uploaded but not yet
// booked, newest first, each with its extracted summary and the confidence the scanner
// resolved its category at. A booked document drops out of the queue.
//
// Example: {"sandbox": "false"}
func (o booksOps) listInbox(ctx context.Context, in *ledgerIn) (*inboxOut, error) {
	st, err := o.ledgerEntity(ctx, in.Sandbox, in.Entity, "view the inbox")
	if err != nil {
		return nil, err
	}
	items, err := st.listInboxOpen(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "inbox read failed")
	}
	return &inboxOut{Items: items}, nil
}

// ── store methods ──

// insertInboxUnsorted records a newly uploaded document as 'unsorted', idempotent by hash.
func (s *store) insertInboxUnsorted(ctx context.Context, hash, filename string) error {
	if err := dialect.Text(hash, filename); err != nil {
		return fmt.Errorf("books insertInboxUnsorted: %w", err)
	}
	r := s.fields.Row("books_inbox", hash)
	sealed := r.Seal("filename", filename)
	if err := r.Err(); err != nil {
		return fmt.Errorf("books insertInboxUnsorted: %w", err)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO books_inbox (filename, hash, status, extracted, created_at)
		 VALUES ($1,$2,$3,'',$4)
		 ON CONFLICT(hash) DO NOTHING`,
		sealed, hash, inboxUnsorted, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("books insertInboxUnsorted: %w", err)
	}
	return nil
}

// upsertInboxDraft records (or advances to) a 'draft' item carrying the scan's extracted
// summary. If the document was never uploaded to the inbox first, this creates the row; if
// it was 'unsorted', it moves it to 'draft'. A booked item is left untouched.
func (s *store) upsertInboxDraft(ctx context.Context, hash, filename string, draft ScanDraft) error {
	blob, err := json.Marshal(inboxSummary{
		Extracted:  draft.Extracted,
		Vendor:     draft.Vendor,
		Category:   draft.Category,
		Confidence: draft.Confidence,
	})
	if err != nil {
		return fmt.Errorf("books upsertInboxDraft marshal: %w", err)
	}
	if err := dialect.Text(hash, filename, string(blob)); err != nil {
		return fmt.Errorf("books upsertInboxDraft: %w", err)
	}
	r := s.fields.Row("books_inbox", hash)
	sealedName, sealedBlob := r.Seal("filename", filename), r.Seal("extracted", string(blob))
	if err := r.Err(); err != nil {
		return fmt.Errorf("books upsertInboxDraft: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO books_inbox (filename, hash, status, extracted, created_at)
		 VALUES ($1,$2,$3,$4,$5)
		 ON CONFLICT(hash) DO UPDATE SET
		   extracted = excluded.extracted,
		   filename  = CASE WHEN books_inbox.filename = '' THEN excluded.filename ELSE books_inbox.filename END,
		   status    = CASE WHEN books_inbox.status = $6 THEN books_inbox.status ELSE $7 END`,
		sealedName, hash, inboxDraft, sealedBlob, time.Now().UTC().Format(time.RFC3339),
		inboxBooked, inboxDraft)
	if err != nil {
		return fmt.Errorf("books upsertInboxDraft: %w", err)
	}
	return nil
}

// markInboxBooked moves an item to 'booked' after its voucher posts. It is a no-op when no
// inbox row exists (a scan booked without ever touching the inbox is still valid).
func (s *store) markInboxBooked(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE books_inbox SET status = $1 WHERE hash = $2`, inboxBooked, hash)
	if err != nil {
		return fmt.Errorf("books markInboxBooked: %w", err)
	}
	return nil
}

// inboxItem reads one item by its hash id.
func (s *store) inboxItem(ctx context.Context, hash string) (InboxItem, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT hash, filename, status, extracted, created_at FROM books_inbox WHERE hash = $1`, hash)
	return s.scanInboxRow(row.Scan)
}

// listInboxOpen returns the open queue (unsorted + draft), newest first.
func (s *store) listInboxOpen(ctx context.Context) ([]InboxItem, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT hash, filename, status, extracted, created_at
		 FROM books_inbox WHERE status IN ($1, $2) ORDER BY id DESC`, inboxUnsorted, inboxDraft)
	if err != nil {
		return nil, fmt.Errorf("books listInboxOpen: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []InboxItem{}
	for rows.Next() {
		item, err := s.scanInboxRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// scanInboxRow decodes one books_inbox row (via a Scan func so it serves both QueryRow and
// Rows), unpacking the extracted summary when present.
func (s *store) scanInboxRow(scan func(...any) error) (InboxItem, error) {
	var it InboxItem
	var extracted string
	if err := scan(&it.ID, &it.Filename, &it.Status, &extracted, &it.CreatedAt); err != nil {
		return InboxItem{}, err
	}
	r := s.fields.Row("books_inbox", it.ID)
	it.Filename, extracted = r.Open("filename", it.Filename), r.Open("extracted", extracted)
	if err := r.Err(); err != nil {
		return InboxItem{}, err
	}
	if strings.TrimSpace(extracted) != "" {
		var sum inboxSummary
		if err := json.Unmarshal([]byte(extracted), &sum); err == nil {
			ex := sum.Extracted
			it.Extracted = &ex
			it.Vendor = sum.Vendor
			it.Category = sum.Category
			it.Confidence = sum.Confidence
		}
	}
	return it, nil
}
