package books

// scan.go — the SCANNER: turn an uploaded receipt/invoice into a balanced expense voucher
// under human review. The flow is deliberately split so the AI never writes the ledger:
//
//	POST /v1/finance/scan       upload bytes → text → the AI EXTRACTS structured fields →
//	                          resolve the vendor's category (vendors/rules) → return a
//	                          DRAFT with a PROPOSED balanced voucher. NOTHING is posted.
//	POST /v1/finance/scan/book  the reviewed (possibly edited) voucher → Post() once,
//	                          idempotent by (scan, file-hash). This is the ONLY write.
//
// THE AI PROPOSES, A HUMAN (OR A CONFIDENT RULE) CONFIRMS, POST() WRITES. The model only
// ever produces a JSON extraction of what the document says; the balanced voucher is built
// deterministically in Go (Dr category expense + Dr sales-tax / Cr vendor payable), and it
// reaches the immutable ledger only through the same post() choke point every other source
// uses — merge → toggle → the Σdebit==Σcredit invariant → idempotent by source id. So a
// mis-read scan can propose a wrong DRAFT, but it can never silently move money.
//
// MONEY is exact int64 cents end to end (the AI returns integer cents; a fractional-cent
// value never enters the ledger). Every read/write is scoped to the caller's OWN org.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/account"
	"hanzo.ai/cloud/money"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/infer"
	"hanzo.ai/cloud/sdk/meter"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// scanSourceKind is the voucher source_kind for a booked scan — the idempotency namespace
// (paired with the file hash as source_id) and the "source" a transactions row reports.
const scanSourceKind = "scan"

// maxScanUpload bounds a single receipt/invoice upload; a receipt is small, and the PDF
// path already caps pages/lines, so this only guards the plain-text branch.
const maxScanUpload = 8 << 20

// scannerRoutes registers the scanner + inbox + vendors/rules + transactions surface on the
// books app (called from routes()). The group is rebuilt here, from a literal prefix,
// because that is what makes each typed op's path resolvable from this file — cmd/zipdoc
// files a doc comment by the prefix it can READ in the file, and a router arriving as a
// parameter has none, so passing routes() its group would drop every leaf below out of the
// document and the MCP tool list.
//
// It therefore installs noStore ITSELF. The middleware does not arrive with the prefix:
// zip scopes a Use to the group INSTANCE it was installed on, so a second
// app.Group("/v1/finance") is a second router with its own empty stack — which is exactly
// what went wrong, and why every route in this file answered money WITHOUT
// Cache-Control: no-store while the ops in books.go carried it. One noStore, named once
// and applied to each router that serves money. Pinned by
// TestReadsAnswerTheirFrozenEnvelope.
func scannerRoutes(app cloud.Router, s *cloud.Service[*state]) {
	g := app.Group("/v1/finance")
	g.Use(noStore())
	o := booksOps{s: s}
	g.Get("/inbox", o.listInbox)
	g.Get("/vendors", o.listVendors)
	g.Get("/rules", o.listRules)
	g.Get("/transactions", o.listTransactions)
	// The three JSON writes. Each one's body IS its In; the ?sandbox selector stays on
	// the URL (query, typed.go) rather than moving into the body a typed POST's In is
	// documented as, so typing described these routes without moving them.
	g.Post("/scan/book", o.bookScan)
	g.Post("/vendors", o.upsertVendor)
	g.Post("/rules", o.upsertRule)

	// UNTYPED, for a stated reason. scan and the inbox upload take RAW document bytes
	// (a PDF, an image, plain text) as their body: zip's typed decoder unmarshals the
	// body as JSON, so a PDF upload would answer 400 instead of scanning — there is no
	// JSON In that names a file. They still DECLARE what they take and answer, in the
	// init below.
	g.Raw(http.MethodPost, "/scan", cloud.Handle(s, scanHandler))
	g.Raw(http.MethodPost, "/inbox", cloud.Handle(s, inboxUploadHandler))
}

// "Cannot be a typed op" is not "must be undocumented". Both routes above published
// nothing at all — no request, no response — which a consumer of the document cannot
// distinguish from a route that takes no body and returns none. openapi.Register is
// the client for exactly that: the request is [openapi.Binary] (a receipt, byte for
// byte, under the caller's own content type — see scanText, which accepts a PDF or
// plain UTF-8), and the response is the very value each handler marshals on success:
// ScanDraft for the scan, InboxItem for the upload. Pure DESCRIPTION — no route,
// status, field or byte moves. What they still lack, and only a typed op can give
// them, is prose, an MCP tool and a CLI command.
//
// init, not scannerRoutes: Register panics on a duplicate declaration, and
// scannerRoutes runs once per Mount.
func init() {
	spec.Register("/v1/finance/scan", "POST", spec.Binary{}, ScanDraft{})
	spec.Describe("/v1/finance/scan", http.MethodPost,
		"Scan a receipt or invoice into a proposed voucher",
		"Takes a receipt or invoice as RAW BYTES — a PDF, an image or plain text, uploaded "+
			"under its own content type, not wrapped in JSON — extracts what the document "+
			"says, resolves the vendor's expense category, and answers a DRAFT carrying a "+
			"balanced voucher proposed for it.\n\n"+
			"NOTHING IS POSTED. That split is the whole design: the model only ever produces a "+
			"structured reading of the document, the voucher is assembled deterministically in "+
			"Go from that reading, and the ledger is written only by the separate book call a "+
			"human confirms. So a misread scan can propose a wrong draft; it cannot move "+
			"money. Amounts are exact integer cents end to end — the extraction returns cents, "+
			"never a decimal — so no rounding enters the ledger.\n\n"+
			"The draft's id is the FILE HASH, and that is what makes booking idempotent: "+
			"re-scanning the same bytes addresses the same draft rather than queuing a second "+
			"one. A row is written to the org's document inbox as a side effect, moving it "+
			"from unsorted to draft. Scoped to the caller's own org from the validated "+
			"principal and refused without one; `sandbox=true` targets the sandbox ledger, and "+
			"`filename` is recorded for the inbox. An empty or oversized upload is a 400, and "+
			"a deployment with no scanner model answers 501.")
	spec.Register("/v1/finance/inbox", "POST", spec.Binary{}, InboxItem{})
	spec.Describe("/v1/finance/inbox", http.MethodPost,
		"Queue a document for later scanning",
		"Takes a document as RAW BYTES and queues it in the caller org's inbox as "+
			"`unsorted`, answering the queued item. It is the drop box: get the paperwork in "+
			"now, read it later.\n\n"+
			"It EXTRACTS NOTHING and calls no model — that is what separates it from the "+
			"scan. Nothing is proposed and nothing is posted; the item simply waits to be "+
			"scanned, and a booked document leaves the queue.\n\n"+
			"IDEMPOTENT BY CONTENT: the item's id is the file hash, so re-uploading the same "+
			"bytes answers the existing item rather than adding a duplicate row — and it is "+
			"the same id a scan of those bytes uses, which is how the two routes address one "+
			"document. Scoped to the caller's own org from the validated principal and refused "+
			"without one; `sandbox=true` targets the sandbox ledger, and `filename` is "+
			"recorded for display. An empty or oversized upload is a 400.")
}

// LineItem is one line of a scanned document — a description and its amount in exact cents.
type LineItem struct {
	// Description is the line as it appears on the document.
	Description string `json:"description"`
	// AmountCents is that line's amount in whole cents. The scanner is instructed to
	// return integer cents rather than a decimal, so no float rounding can enter the
	// ledger through here.
	AmountCents int64 `json:"amountCents"`
}

// Extracted is the structured shape the AI extracts from a receipt/invoice. Amounts are
// exact int64 cents (the AI is instructed to return integer cents, never a decimal), so no
// float rounding can enter downstream. Category is the AI's proposed slug — a HINT that
// vendor/rule resolution overrides when it knows better.
type Extracted struct {
	// Merchant is the supplier as printed on the document.
	Merchant string `json:"merchant"`
	// IssuedAt is the document's OWN date as YYYY-MM-DD — when the bill was issued,
	// which is not when it was uploaded or when it will post.
	IssuedAt string `json:"issuedAt"`
	// TotalCents is the document total in whole cents, tax INCLUDED.
	TotalCents int64 `json:"totalCents"`
	// TaxCents is how much of that total is tax, in cents. It is part of totalCents,
	// not additional to it.
	TaxCents int64 `json:"taxCents"`
	// Currency is the ISO code the document is denominated in.
	Currency string `json:"currency"`
	// Category is the expense bucket the SCANNER guessed, as a slug — a hint only.
	// Vendor rules override it whenever they know better, so this is the model's
	// reading and not the account the entry will land on.
	Category string `json:"category"`
	// LineItems are the individual lines read off the document, where it had any.
	// They need not sum to totalCents: a document may carry lines the scanner could
	// not read, and the total is taken from the total.
	LineItems []LineItem `json:"lineItems,omitempty"`
	// Note is anything else worth carrying from the document that has no field of
	// its own.
	Note string `json:"note,omitempty"`
}

// ScanDraft is the POST /v1/finance/scan response: the extracted fields plus a PROPOSED
// balanced voucher that has NOT been posted. Confidence is "auto" when a vendor/rule
// resolved the category, else "low" — in which case Questions carries a clarifying prompt
// and the frontend should confirm the category (and can persist a rule) before booking.
type ScanDraft struct {
	// ScanID is the CONTENT HASH of the scanned bytes — the same id the document
	// carries in the inbox, and the key that makes booking it idempotent: scanning
	// the same file twice cannot book it twice.
	ScanID string `json:"scanId"`
	// Extracted is what the scanner read off the document, before any of our rules
	// were applied to it.
	Extracted Extracted `json:"extracted"`
	// Vendor is the supplier after resolution — the known counterparty the merchant
	// text was matched to, where one matched.
	Vendor string `json:"vendor"`
	// Category is the RESOLVED chart-of-accounts expense number this would post to,
	// after vendor rules had their say over the scanner's guess.
	Category string `json:"category"`
	// Confidence is `auto` when a vendor rule settled the category and `low` when
	// only the model's guess is behind it — in which case a person should confirm
	// before this is booked, and questions below says what to ask.
	Confidence string `json:"confidence"`
	// Voucher is the balanced double entry this document WOULD post. It is a
	// proposal: nothing has been written to the ledger, and booking is a separate,
	// explicit step.
	Voucher Voucher `json:"voucher"`
	// Balanced is whether that proposed voucher's debits equal its credits. It is
	// computed rather than assumed, so a caller can refuse to book an entry that
	// would not balance.
	Balanced bool `json:"balanced"`
	// Questions carries what to confirm before booking, when confidence is low.
	// Empty means the draft can be booked as it stands.
	Questions []Question `json:"questions,omitempty"`
}

// scanHandler answers POST /v1/finance/scan: it reads the uploaded bytes, extracts text (PDF
// or plain), asks the AI for a structured extraction, resolves the vendor's category, and
// returns a DRAFT with a proposed balanced voucher. It writes the inbox row (unsorted →
// draft) but posts NOTHING — booking is the explicit second step.
func scanHandler(s *cloud.Service[*state], c *zip.Ctx) error {
	org, ok := principal.Org(c)
	if !ok {
		return zip.ErrUnauthorized("sign in to scan a receipt")
	}
	if s.State.ai == nil {
		return zip.Errorf(http.StatusNotImplemented, "scanner AI not available")
	}
	body := c.Body()
	if len(body) == 0 {
		return zip.ErrBadRequest("empty upload")
	}
	if len(body) > maxScanUpload {
		return zip.ErrBadRequest("upload too large")
	}
	text, err := scanText(body)
	if err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	st, err := s.State.storeFor(org, sandboxQuery(c))
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "books open failed")
	}
	ex, err := scanExtract(c.Context(), s.State.ai, s.State.model, org, meter.Payer(c), text)
	if err != nil {
		return zip.Errorf(http.StatusBadGateway, "scan extraction failed: %s", err.Error())
	}
	scanID := scanIDOf(body)
	draft, err := st.buildDraft(c.Context(), ex, scanID)
	if err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	if err := st.upsertInboxDraft(c.Context(), scanID, strings.TrimSpace(c.Query("filename")), draft); err != nil {
		return zip.Errorf(http.StatusInternalServerError, "inbox write failed")
	}
	return booksJSON(c, draft)
}

// BookRequest is the POST /v1/finance/scan/book body: the reviewed voucher (the frontend may
// have edited any field) plus the ScanID that keys idempotency. SourceKind/SourceID are
// FORCED server-side to (scan, ScanID) so a client can never post a scan under another
// source's key or double-book by editing the id.
type BookRequest struct {
	// ScanID is the scanned document's file hash, as GET /v1/finance/inbox and the scan
	// draft report it. It is the idempotency key: re-booking the same scan writes nothing.
	ScanID string `json:"scanId"`
	// Voucher is the reviewed voucher to post. Its source is FORCED to (scan, scanId)
	// server-side, so it can never be booked under another source's key.
	Voucher Voucher `json:"voucher"`
	// Override books this bill even when one of the SAME economic identity
	// (vendor, total, issue date) already posted — the explicit human confirmation that a
	// same-looking bill is a genuine second spend, not the same receipt re-scanned.
	Override bool `json:"override,omitempty"`
}

// BookResponse reports the outcome of a scan book: posted=false means the same scan already
// booked (idempotent no-op), never a second voucher.
type BookResponse struct {
	// ScanID echoes the scan that was booked.
	ScanID string `json:"scanId"`
	// Posted is true when this call wrote the voucher, false when the same scan had
	// already booked and nothing was written.
	Posted bool `json:"posted"`
}

// BookScan posts a reviewed scanned bill to the ledger. It is the scanner's ONLY write:
// the voucher goes through the same post() choke point every other source uses, so it is
// checked to balance (Σdebit == Σcredit) and is idempotent by (scan, scanId) — re-booking
// the same scan answers posted=false and writes nothing. A bill whose economic identity
// (vendor, total, issue date) already posted under a DIFFERENT scan is refused 409 unless
// override is set, which is what stops the same receipt re-scanned into a new file hash
// from double-booking. An unbalanced voucher is refused 400.
//
// Example: {"scanId": "a5f3c1", "voucher": {"description": "GitHub", "legs": [{"account": "5300", "debit": 1234}, {"account": "2001", "credit": 1234}]}}
func (o booksOps) bookScan(ctx context.Context, in *BookRequest) (*BookResponse, error) {
	// Tenant first, the order this route has always refused in: an anonymous caller is
	// 401 whatever it sends.
	org, err := tenant(ctx, "book a scan")
	if err != nil {
		return nil, err
	}
	scanID := strings.TrimSpace(in.ScanID)
	if scanID == "" {
		return nil, zip.ErrBadRequest("scanId is required")
	}
	if len(in.Voucher.Legs) == 0 {
		return nil, zip.ErrBadRequest("voucher has no legs")
	}
	sandbox := sandboxFrom(ctx)
	st, err := o.s.State.storeFor(org, sandbox)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
	}
	v := in.Voucher
	v.SourceKind, v.SourceID = scanSourceKind, scanID // FORCE the idempotency key
	if v.PostingAt == "" {
		v.PostingAt = time.Now().UTC().Format(time.RFC3339)
	}
	if v.Description == "" {
		v.Description = "Scanned bill " + scanID
	}
	// Economic-identity dedup: the file-hash scanID makes an exact re-upload idempotent, but the
	// SAME real-world bill re-scanned (different DPI, edited whitespace, changed PDF metadata)
	// yields a NEW hash — which would double-book. Block a bill whose (vendor, total, issue date)
	// already posted under a DIFFERENT scan unless the human explicitly overrides.
	id := voucherIdentity(v)
	if !in.Override {
		if prior, dup, err := st.scanIdentityBooked(ctx, id, scanID); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "dedup check failed")
		} else if dup {
			return nil, zip.ErrConflict(fmt.Sprintf(
				"a bill from %s for %s dated %s already booked (scan %s) — set override to book a duplicate",
				id.Vendor, money.Cents(id.Total), id.Issued, prior))
		}
	}
	posted, err := st.post(ctx, v, RoundOffAllowance)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error()) // an unbalanced reviewed voucher is a client error
	}
	if posted {
		if err := st.recordScanIdentity(ctx, id, scanID, v.PostingAt); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "identity record failed")
		}
	}
	if err := st.markInboxBooked(ctx, scanID); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "inbox update failed")
	}
	o.s.State.syncDurable(org, sandbox, boolToInt(posted))
	return &BookResponse{ScanID: scanID, Posted: posted}, nil
}

// scanText extracts the document's text: a PDF is rendered via pdfLines (pure Go, the same
// extractor bank statements use); anything else is treated as plain UTF-8 text.
func scanText(body []byte) (string, error) {
	if looksPDF(body) {
		lines, err := pdfLines(body)
		if err != nil {
			return "", err
		}
		return strings.Join(lines, "\n"), nil
	}
	t := strings.TrimSpace(string(body))
	if t == "" {
		return "", fmt.Errorf("no extractable text")
	}
	return t, nil
}

// scanIDOf is the deterministic idempotency key for a scanned document: the sha256 of the
// uploaded bytes. The same file re-uploaded yields the same id, so scan/book is idempotent
// and the inbox de-duplicates on it.
func scanIDOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// scanPrompt instructs the model to return ONLY strict JSON — the exact Extracted shape,
// amounts as integer CENTS (never decimals), so the parse is exact and no prose leaks in.
func scanPrompt(text string) string {
	if len(text) > 12000 {
		text = text[:12000]
	}
	return `You are a precise bookkeeping extractor. Read the receipt/invoice text below and return ONLY a single JSON object, no prose, no markdown fences, with EXACTLY these fields:
{"merchant": string, "issuedAt": "YYYY-MM-DD", "totalCents": integer, "taxCents": integer, "currency": string, "category": one of ["software","cloud","office","travel","meals","marketing","services","fees"], "lineItems": [{"description": string, "amountCents": integer}], "note": string}
Rules: all amounts are INTEGER CENTS (e.g. $12.34 => 1234), never decimals. taxCents is the sales tax portion of totalCents (0 if none). Pick the single best category. If a field is unknown use "" or 0.

RECEIPT TEXT:
` + text
}

// scanExtract runs ONE grounded completion that extracts the document's fields, billed to
// the caller's own account and scoped to the caller's own org, then parses the model's JSON
// robustly. The model only ever extracts — it proposes numbers a human reviews and post()
// enforces; it never writes the ledger.
func scanExtract(ctx context.Context, ai infer.Client, model, org string, payer account.Account, text string) (Extracted, error) {
	res, err := ai.ChatCompletion(ctx, &infer.ChatRequest{
		Model:  model,
		Prompt: scanPrompt(text),
		Org:    org,
		Payer:  payer,
	})
	if err != nil {
		return Extracted{}, err
	}
	if res == nil || strings.TrimSpace(res.Content) == "" {
		return Extracted{}, fmt.Errorf("empty extraction")
	}
	return parseExtraction(res.Content)
}

// parseExtraction robustly pulls the JSON object out of the model's text — tolerating
// markdown fences or stray prose around it — and unmarshals + validates it. It extracts the
// span from the first '{' to the last '}', the object the prompt asked for.
func parseExtraction(raw string) (Extracted, error) {
	start := strings.IndexByte(raw, '{')
	end := strings.LastIndexByte(raw, '}')
	if start < 0 || end <= start {
		return Extracted{}, fmt.Errorf("no JSON object in extraction")
	}
	var ex Extracted
	if err := json.Unmarshal([]byte(raw[start:end+1]), &ex); err != nil {
		return Extracted{}, fmt.Errorf("extraction JSON: %w", err)
	}
	ex.Merchant = strings.TrimSpace(ex.Merchant)
	ex.Currency = strings.ToLower(strings.TrimSpace(ex.Currency))
	if ex.Currency == "" {
		ex.Currency = "usd"
	}
	if err := validateExtracted(ex); err != nil {
		return Extracted{}, err
	}
	return ex, nil
}

// validateExtracted enforces the money invariants a booked bill depends on: a positive
// total, a non-negative tax that does not exceed the total, and no negative line item.
func validateExtracted(ex Extracted) error {
	if ex.Merchant == "" {
		return fmt.Errorf("extraction missing merchant")
	}
	if ex.TotalCents <= 0 {
		return fmt.Errorf("extraction has non-positive total")
	}
	if ex.TaxCents < 0 || ex.TaxCents > ex.TotalCents {
		return fmt.Errorf("extraction tax out of range")
	}
	for _, li := range ex.LineItems {
		if li.AmountCents < 0 {
			return fmt.Errorf("extraction has negative line item")
		}
	}
	return nil
}

// buildDraft turns an extraction into a PROPOSED balanced voucher under review. It resolves
// the vendor's category (vendors/rules); a known vendor yields confidence "auto", an unknown
// one falls back to the AI's proposed category at confidence "low" with a clarifying
// question so a human confirms and can persist a rule. The voucher is:
//
//	Dr <category expense>  (total − tax)
//	Dr Sales-tax payable   (tax)
//	Cr Vendor payable      (total)
//
// which balances by construction (net + tax == total). It is NOT posted here.
func (st *store) buildDraft(ctx context.Context, ex Extracted, scanID string) (ScanDraft, error) {
	postingAt, err := scanPostingAt(ex.IssuedAt)
	if err != nil {
		return ScanDraft{}, err
	}
	vendor, account, confidence, err := st.classifyMerchant(ctx, ex.Merchant)
	if err != nil {
		return ScanDraft{}, err
	}
	if confidence != "auto" {
		account = categoryAccount(ex.Category) // AI hint, default 5900 Uncategorized
		vendor = ex.Merchant
		confidence = "low"
	}

	net := ex.TotalCents - ex.TaxCents
	legs := make([]Leg, 0, 3)
	if net != 0 {
		legs = append(legs, Leg{Account: account, Debit: net})
	}
	if ex.TaxCents != 0 {
		legs = append(legs, Leg{Account: SalesTaxPayable, Debit: ex.TaxCents})
	}
	legs = append(legs, Leg{Account: VendorPayable, Credit: ex.TotalCents})

	v := Voucher{
		SourceKind:  scanSourceKind,
		SourceID:    scanID,
		PostingAt:   postingAt,
		Description: vendor,
		Legs:        legs,
	}
	// Prove it balances now (the same check post() will enforce) so the draft reports it.
	_, balErr := processGLMap(v.Legs, RoundOffAllowance, RoundOff)

	draft := ScanDraft{
		ScanID:     scanID,
		Extracted:  ex,
		Vendor:     vendor,
		Category:   account,
		Confidence: confidence,
		Voucher:    v,
		Balanced:   balErr == nil,
	}
	if confidence == "low" {
		draft.Questions = []Question{{
			ID:       scanID,
			Kind:     "scan-category",
			Text:     "Which category is this " + vendor + " bill? Set a vendor or rule so future bills self-classify.",
			Amount:   money.Cents(ex.TotalCents).String(),
			Account:  account,
			PostedAt: postingAt,
		}}
	}
	return draft, nil
}

// scanIdentity is the ECONOMIC identity of a booked bill — its vendor, exact total in cents,
// and issue date. It is the natural key that catches the SAME real-world receipt re-scanned
// into a new file hash (a byte-level difference the sha256 scanID does not see), so the same
// spend cannot double-book on a re-print / re-scan.
type scanIdentity struct {
	Vendor string
	Total  int64
	Issued string
}

// voucherIdentity derives a reviewed voucher's economic identity from what is actually posted
// (not the draft): the vendor is its description, the total is the VendorPayable credit (the
// bill total; falling back to Σdebit if a reviewer restructured the legs), and the issue date
// is the date portion of the posting time. Deriving it from the voucher means the guard tracks
// the real booking even after a human edits it.
func voucherIdentity(v Voucher) scanIdentity {
	var total int64
	for _, l := range v.Legs {
		if l.Account == VendorPayable {
			total += l.Credit
		}
	}
	if total == 0 {
		for _, l := range v.Legs {
			total += l.Debit
		}
	}
	issued := v.PostingAt
	if len(issued) >= 10 {
		issued = issued[:10] // YYYY-MM-DD prefix of the RFC3339 posting time
	}
	return scanIdentity{Vendor: normVendor(v.Description), Total: total, Issued: issued}
}

// normVendor canonicalizes a vendor string for identity comparison: lowercased, trimmed, and
// internal whitespace collapsed, so "GitHub", "github", and "  GitHub " share one identity.
func normVendor(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// scanIdentityBooked reports whether a bill of this economic identity has already posted under
// a DIFFERENT scan (exceptScanID excludes the same scan re-booking itself, which post() already
// makes idempotent). It is the read half of the economic-dedup guard.
func (s *store) scanIdentityBooked(ctx context.Context, id scanIdentity, exceptScanID string) (string, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT scan_id FROM scan_identity
		 WHERE vendor = $1 AND total_cents = $2 AND issued_at = $3 AND scan_id <> $4`,
		id.Vendor, id.Total, id.Issued, exceptScanID)
	var sid string
	switch err := row.Scan(&sid); err {
	case nil:
		return sid, true, nil
	case sql.ErrNoRows:
		return "", false, nil
	default:
		return "", false, fmt.Errorf("books scanIdentityBooked: %w", err)
	}
}

// recordScanIdentity records a booked bill's economic identity, idempotent on the natural key —
// an override that books a second voucher of the same identity does NOT overwrite the first, so
// the guard keeps firing for later non-override bookings.
func (s *store) recordScanIdentity(ctx context.Context, id scanIdentity, scanID, bookedAt string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO scan_identity (vendor, total_cents, issued_at, scan_id, booked_at)
		 VALUES ($1,$2,$3,$4,$5)
		 ON CONFLICT(vendor, total_cents, issued_at) DO NOTHING`,
		id.Vendor, id.Total, id.Issued, scanID, bookedAt)
	if err != nil {
		return fmt.Errorf("books recordScanIdentity: %w", err)
	}
	return nil
}

// scanPostingAt converts a YYYY-MM-DD issue date into an RFC3339 UTC midnight posting time
// (ledger-comparable). An empty/invalid date falls back to today — a scan is still bookable;
// the reviewer can correct the date before booking.
func scanPostingAt(issued string) (string, error) {
	issued = strings.TrimSpace(issued)
	if issued == "" {
		return time.Now().UTC().Format(time.RFC3339), nil
	}
	t, err := time.Parse("2006-01-02", issued)
	if err != nil {
		return time.Now().UTC().Format(time.RFC3339), nil
	}
	return t.UTC().Format(time.RFC3339), nil
}
