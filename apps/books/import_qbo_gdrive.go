package books

// import_qbo_gdrive.go — native QuickBooks Online (CSV/JSON) and Google Drive financial
// importers mounted on /v1/finance:
//
//	POST /v1/finance/import/quickbooks — ingest QuickBooks Online General Ledger,
//	                                     Trial Balance, or Journal CSV exports, or
//	                                     structured JSON journal entries, auto-mapping
//	                                     QuickBooks account names onto Hanzo's fixed
//	                                     GAAP chart of accounts (coa.go)
//	POST /v1/finance/import/gdrive     — pull CSV/OFX/Sheet financial exports from the
//	                                     caller's connected Google Drive via
//	                                     /v1/provider/google/drive/files and route each
//	                                     file idempotently into the QuickBooks or Bank
//	                                     importer
//
// Both routes are typed zip ops projecting cleanly to OpenAPI, CLI, and MCP, enforce
// tenant(ctx) first, check period locks (409 period_closed), post strictly balanced
// double-entry vouchers through store.post, and ship the ledger durably on write.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
	"unicode"

	"hanzo.ai/cloud/sdk/dialect"
	"zap-proto.io/zip"
)

const (
	qboSourceKind     = "qbo"
	maxDriveReadBytes = 4 << 20 // 4 MiB cap per provider response
)

// ── QuickBooks Wire Types ─────────────────────────────────────────────────────

// QuickBooksImportLine is one debit or credit line in a structured QuickBooks JSON journal entry.
type QuickBooksImportLine struct {
	// Account is an optional chart-of-accounts number (e.g. "1000" or "5300"). When omitted,
	// AccountName is auto-mapped onto the fixed Hanzo GAAP chart of accounts.
	Account string `json:"account,omitempty"`
	// AccountName is the QuickBooks account name (e.g. "Checking", "Software & SaaS", "SAFE")
	// auto-mapped to a Hanzo GAAP account number when Account is omitted.
	AccountName string `json:"accountName,omitempty"`
	// Debit is the line's debit amount in exact non-negative integer cents.
	Debit int64 `json:"debit,omitempty"`
	// Credit is the line's credit amount in exact non-negative integer cents.
	Credit int64 `json:"credit,omitempty"`
	// Party is an optional counterparty identifier for receivable or payable lines.
	Party string `json:"party,omitempty"`
}

// QuickBooksImportEntry is one structured QuickBooks journal entry in JSON import mode.
type QuickBooksImportEntry struct {
	// ID is the unique QuickBooks journal entry or transaction identifier used as the
	// idempotency key under sourceKind "qbo" (prefixed by sourcePrefix when set).
	ID string `json:"id"`
	// EffectiveAt is the posting timestamp in RFC3339, YYYY-MM-DD, or MM/DD/YYYY format.
	// Defaults to the current UTC timestamp when omitted.
	EffectiveAt string `json:"effectiveAt,omitempty"`
	// Memo is the human-readable journal description carried onto the voucher and GL legs.
	Memo string `json:"memo,omitempty"`
	// Lines are the balanced debit and credit legs of the journal entry (Σdebit == Σcredit > 0).
	Lines []QuickBooksImportLine `json:"lines"`
}

// QuickBooksImportRequest is the POST /v1/finance/import/quickbooks request payload.
type QuickBooksImportRequest struct {
	// Sandbox targets the org's sandbox ledger when true; false writes the live books.
	Sandbox bool `json:"sandbox,omitempty"`
	// Entity optionally targets an isolated legal entity ledger under the org (e.g.
	// "hanzo-industries", "hanzo-ai", "yadota", "7-stars-dev"). Empty writes the org's
	// default ledger.
	Entity string `json:"entity,omitempty"`
	// Format selects the input payload format: "csv" for a QuickBooks Online General Ledger,
	// Trial Balance, or Journal CSV export, or "json" for structured journal entries.
	Format string `json:"format"`
	// CSV is the raw UTF-8 QuickBooks CSV export text when format is "csv".
	CSV string `json:"csv,omitempty"`
	// Entries are the structured QuickBooks journal entries when format is "json".
	Entries []QuickBooksImportEntry `json:"entries,omitempty"`
	// SourcePrefix optionally prefixes every entry's idempotency key under sourceKind "qbo".
	SourcePrefix string `json:"sourcePrefix,omitempty"`
}

// QuickBooksImportResponse reports the posting tally and mapping warnings from a QuickBooks import.
type QuickBooksImportResponse struct {
	// Posted is the count of newly posted balanced journal vouchers written to the ledger.
	Posted int `json:"posted"`
	// Skipped is the count of entries already present under ("qbo", sourceId) and skipped idempotently.
	Skipped int `json:"skipped"`
	// TotalDebit is the sum of debits in exact integer cents across newly posted vouchers.
	TotalDebit int64 `json:"totalDebit"`
	// TotalCredit is the sum of credits in exact integer cents across newly posted vouchers.
	TotalCredit int64 `json:"totalCredit"`
	// Warnings lists non-fatal account fallback or single-sided offset notices emitted during mapping.
	Warnings []string `json:"warnings"`
}

// ── Google Drive Wire Types ───────────────────────────────────────────────────

// GoogleDriveImportRequest is the POST /v1/finance/import/gdrive request payload.
type GoogleDriveImportRequest struct {
	// Sandbox targets the org's sandbox ledger when true; false writes the live books.
	Sandbox bool `json:"sandbox,omitempty"`
	// FolderID restricts scanning to files directly inside the specified Google Drive folder ID.
	FolderID string `json:"folderId,omitempty"`
	// FileID imports one specific Google Drive file by ID instead of listing a folder.
	FileID string `json:"fileId,omitempty"`
	// Kind selects how fetched files are routed: "auto" (default, detects QuickBooks CSV vs
	// Bank CSV/OFX from headers and content), "quickbooks", or "bank".
	Kind string `json:"kind,omitempty"`
	// Query is an optional Google Drive search filter expression (e.g. "name contains '2026'").
	Query string `json:"query,omitempty"`
}

// GoogleDriveImportResponse reports the files scanned, imported, and ledger rows written from Drive.
type GoogleDriveImportResponse struct {
	// FilesScanned is the number of candidate financial files inspected in Google Drive.
	FilesScanned int `json:"filesScanned"`
	// FilesImported is the number of files successfully parsed and applied to the ledger.
	FilesImported int `json:"filesImported"`
	// VouchersPosted is the total count of newly posted GL vouchers across QuickBooks and Bank files.
	VouchersPosted int `json:"vouchersPosted"`
	// BankTxnsImported is the count of newly ingested (non-skipped) bank transactions from Bank files.
	BankTxnsImported int `json:"bankTxnsImported"`
	// Errors lists per-file fetch, parse, or import errors that did not abort the whole scan.
	Errors []string `json:"errors"`
}

// ── Typed Handlers ────────────────────────────────────────────────────────────

// ImportQuickBooks imports QuickBooks Online financial exports into the caller's own
// double-entry ledger. Supports both QuickBooks CSV exports (General Ledger, Trial
// Balance, or Journal CSV with Date, Account, Split/Name, Memo/Description, Debit,
// Credit, or Amount columns) and structured JSON journal entries. QuickBooks account
// names are auto-mapped onto Hanzo's fixed GAAP chart of accounts (falling back to 5900
// UncategorizedExpense for unknown accounts and 1000 Bank for single-sided CSV offsets),
// balanced multi-line entries are grouped by Date+Reference, period locks are enforced
// (409 `period_closed`), postings are idempotent on ("qbo", sourceId), and writes ship
// durably.
//
// Example: {"format": "json", "sourcePrefix": "qbo-2026", "entries": [{"id": "je-101", "effectiveAt": "2026-03-15", "memo": "GitHub annual plan", "lines": [{"accountName": "Software", "debit": 4900}, {"accountName": "Checking", "credit": 4900}]}]}
func (o booksOps) importQuickBooks(ctx context.Context, in *QuickBooksImportRequest) (*QuickBooksImportResponse, error) {
	org, err := tenant(ctx, "import QuickBooks data")
	if err != nil {
		return nil, err
	}
	sandbox := in.Sandbox || sandboxFrom(ctx)
	return o.s.State.runQuickBooksImport(ctx, org, sandbox, in)
}

// ImportGoogleDrive fetches QuickBooks CSV exports, Google Sheets (exported as CSV), and
// Bank CSV/OFX statements from the caller's connected Google Drive via
// `/v1/provider/google/drive/files` and `/v1/provider/google/drive/files/:id?includeContent=true`
// and routes each file idempotently into the QuickBooks or Bank importer. Returns 403
// (`google_not_connected`) with a connect hint (`POST /v1/provider/google/user/connect`)
// when the caller has not connected Google Drive.
//
// Example: {"folderId": "1AbCdEfGhIjKlMnOp", "kind": "auto"}
func (o booksOps) importGoogleDrive(ctx context.Context, in *GoogleDriveImportRequest) (*GoogleDriveImportResponse, error) {
	org, err := tenant(ctx, "import financial files from Google Drive")
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = "auto"
	}
	switch kind {
	case "auto", "quickbooks", "bank":
	default:
		return nil, zip.ErrBadRequest("kind must be one of auto, quickbooks, or bank")
	}

	sandbox := in.Sandbox || sandboxFrom(ctx)
	reader := o.s.State.driveClient()
	fwd := forwardFrom(ctx, org)
	callCtx := withCallerForward(ctx, fwd)

	fileID := strings.TrimSpace(in.FileID)
	folderID := strings.TrimSpace(in.FolderID)
	query := strings.TrimSpace(in.Query)

	var candidates []driveFileMeta
	if fileID != "" {
		candidates = []driveFileMeta{{ID: fileID}}
	} else {
		files, err := reader.ListFiles(callCtx, folderID, query)
		if err != nil {
			return nil, mapDriveError(err)
		}
		for _, f := range files {
			if isDriveFinancialCandidate(f, kind) {
				candidates = append(candidates, f)
			}
		}
	}

	resp := &GoogleDriveImportResponse{Errors: []string{}}
	for _, cand := range candidates {
		resp.FilesScanned++
		fd, err := reader.GetFile(callCtx, cand.ID)
		if err != nil {
			if errors.Is(err, errGoogleNotConnected) {
				return nil, googleNotConnectedError()
			}
			label := cmp.Or(cand.Name, cand.ID)
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s: fetch failed: %v", label, err))
			continue
		}
		if fd.Meta.ID == "" {
			fd.Meta.ID = cand.ID
		}
		if fd.Meta.Name == "" {
			fd.Meta.Name = cmp.Or(cand.Name, cand.ID)
		}
		if strings.TrimSpace(fd.Content) == "" {
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s: empty or non-text content", fd.Meta.Name))
			continue
		}

		target, format := detectDriveRoute(kind, fd.Meta.Name, fd.ContentMimeType, fd.Content)
		switch target {
		case "quickbooks":
			req := &QuickBooksImportRequest{
				Sandbox:      sandbox,
				Format:       format,
				SourcePrefix: "gdrive:" + fd.Meta.ID,
			}
			if format == "json" {
				if err := decodeDriveQBOJSON(fd.Content, req); err != nil {
					resp.Errors = append(resp.Errors, fmt.Sprintf("%s: %v", fd.Meta.Name, err))
					continue
				}
			} else {
				req.CSV = fd.Content
			}
			qboRes, err := o.s.State.runQuickBooksImport(ctx, org, sandbox, req)
			if err != nil {
				if isPeriodClosedErr(err) {
					return nil, err
				}
				resp.Errors = append(resp.Errors, fmt.Sprintf("%s: %v", fd.Meta.Name, err))
				continue
			}
			resp.FilesImported++
			resp.VouchersPosted += qboRes.Posted

		case "bank":
			txns, err := newImport().Parse([]byte(fd.Content))
			if err != nil {
				resp.Errors = append(resp.Errors, fmt.Sprintf("%s: bank parse failed: %v", fd.Meta.Name, err))
				continue
			}
			// Enforce period lock on bank transactions too when a closed period exists.
			st, err := o.s.State.storeFor(org, sandbox)
			if err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
			}
			for _, bt := range txns {
				if len(bt.PostedAt) >= 7 {
					if perr := st.checkPeriodOpen(ctx, bt.PostedAt[:7]); perr != nil {
						return nil, perr
					}
				}
			}
			tally, err := o.s.State.mapBank(ctx, org, sandbox, txns)
			if err != nil {
				resp.Errors = append(resp.Errors, fmt.Sprintf("%s: bank import failed: %v", fd.Meta.Name, err))
				continue
			}
			resp.FilesImported++
			resp.VouchersPosted += tally.Posted
			resp.BankTxnsImported += tally.Ingested - tally.Skipped
		}
	}
	return resp, nil
}

// ── QuickBooks Core Pipeline ──────────────────────────────────────────────────

type preparedQBOEntry struct {
	sourceID    string
	effectiveAt string
	memo        string
	legs        []Leg
	totalCents  int64
}

func (s *state) runQuickBooksImport(ctx context.Context, org string, sandbox bool, in *QuickBooksImportRequest) (*QuickBooksImportResponse, error) {
	format := strings.ToLower(strings.TrimSpace(in.Format))
	if format == "" {
		switch {
		case len(in.Entries) > 0 && strings.TrimSpace(in.CSV) == "":
			format = "json"
		case strings.TrimSpace(in.CSV) != "" && len(in.Entries) == 0:
			format = "csv"
		default:
			return nil, zip.ErrBadRequest(`format is required ("csv" or "json")`)
		}
	}

	prefix := strings.TrimSpace(in.SourcePrefix)
	if prefix != "" {
		if err := dialect.Text(prefix); err != nil {
			return nil, zip.ErrBadRequest("sourcePrefix contains invalid text")
		}
	}

	var (
		entries  []preparedQBOEntry
		warnings []string
		err      error
	)
	switch format {
	case "csv":
		if strings.TrimSpace(in.CSV) == "" {
			return nil, zip.ErrBadRequest("csv content is required when format is csv")
		}
		entries, warnings, err = parseQBOCSV([]byte(in.CSV), prefix)
		if err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
	case "json":
		if len(in.Entries) == 0 {
			return nil, zip.ErrBadRequest("entries array is required when format is json")
		}
		entries, warnings, err = prepareQBOJSON(in.Entries, prefix)
		if err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
	default:
		return nil, zip.ErrBadRequest(`format must be "csv" or "json"`)
	}

	entityID := strings.TrimSpace(in.Entity)
	if entityID != "" {
		var nerr error
		entityID, nerr = normalizeEntityID(entityID)
		if nerr != nil {
			return nil, zip.ErrBadRequest(nerr.Error())
		}
	}

	st, err := s.storeForEntity(org, entityID, sandbox)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
	}

	// Pre-flight period lock + text safety check over the entire batch before writing any
	// voucher, so a closed period fails closed atomically with 409 period_closed.
	for _, e := range entries {
		if err := st.checkPeriodOpen(ctx, e.effectiveAt[:7]); err != nil {
			return nil, err
		}
		if err := dialect.Text(e.sourceID, e.effectiveAt, e.memo); err != nil {
			return nil, zip.ErrBadRequest(fmt.Sprintf("entry %q contains invalid text", e.sourceID))
		}
	}

	if warnings == nil {
		warnings = []string{}
	}
	resp := &QuickBooksImportResponse{Warnings: warnings}
	for _, e := range entries {
		posted, err := st.post(ctx, Voucher{
			SourceKind:  qboSourceKind,
			SourceID:    e.sourceID,
			PostingAt:   e.effectiveAt,
			Description: e.memo,
			Legs:        e.legs,
		}, 0)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "books qbo post failed: %v", err)
		}
		if posted {
			resp.Posted++
			resp.TotalDebit += e.totalCents
			resp.TotalCredit += e.totalCents
		} else {
			resp.Skipped++
		}
	}
	if resp.Posted > 0 {
		if _, serr := s.shipLedgerEntity(org, entityID, sandbox); serr != nil {
			s.log.Warn("books durable sync degraded", "org", org, "entity", entityID, "sandbox", sandbox, "err", serr)
		}
	}
	return resp, nil
}

func applySourcePrefix(prefix, id string) string {
	id = strings.TrimSpace(id)
	if prefix == "" {
		return id
	}
	if strings.HasSuffix(prefix, ":") || strings.HasSuffix(prefix, "-") || strings.HasSuffix(prefix, "/") {
		return prefix + id
	}
	return prefix + ":" + id
}

func prepareQBOJSON(in []QuickBooksImportEntry, prefix string) ([]preparedQBOEntry, []string, error) {
	out := make([]preparedQBOEntry, 0, len(in))
	var warnings []string

	for idx, entry := range in {
		rawID := strings.TrimSpace(entry.ID)
		if rawID == "" {
			return nil, nil, fmt.Errorf("entry %d: id is required", idx+1)
		}
		effectiveAt, err := parseQBODateOrNow(entry.EffectiveAt)
		if err != nil {
			return nil, nil, fmt.Errorf("entry %q: %w", rawID, err)
		}
		if len(entry.Lines) < 2 {
			return nil, nil, fmt.Errorf("entry %q: requires at least 2 lines", rawID)
		}

		legs := make([]Leg, 0, len(entry.Lines))
		var totalDebit, totalCredit int64
		var parties []string
		for li, l := range entry.Lines {
			acct := strings.TrimSpace(l.Account)
			acctName := strings.TrimSpace(l.AccountName)
			switch {
			case acct != "":
				if _, ok := accountByNumber[acct]; !ok {
					return nil, nil, fmt.Errorf("entry %q line %d: unknown account %q", rawID, li+1, acct)
				}
			case acctName != "":
				mapped, exact := mapQBOAccount(acctName)
				acct = mapped
				if !exact {
					warnings = append(warnings, fmt.Sprintf("entry %q line %d: unmapped QuickBooks account %q -> %s (%s)", rawID, li+1, acctName, UncategorizedExpense, accountByNumber[UncategorizedExpense].Name))
				}
			default:
				return nil, nil, fmt.Errorf("entry %q line %d: account or accountName is required", rawID, li+1)
			}
			if l.Debit < 0 || l.Credit < 0 {
				return nil, nil, fmt.Errorf("entry %q line %d: debit and credit must be non-negative integer cents", rawID, li+1)
			}
			if (l.Debit == 0 && l.Credit == 0) || (l.Debit > 0 && l.Credit > 0) {
				return nil, nil, fmt.Errorf("entry %q line %d: set strictly one positive debit or credit", rawID, li+1)
			}
			party := strings.TrimSpace(l.Party)
			if party != "" {
				if err := dialect.Text(party); err != nil {
					return nil, nil, fmt.Errorf("entry %q line %d: invalid party text", rawID, li+1)
				}
				parties = append(parties, party)
			}
			totalDebit += l.Debit
			totalCredit += l.Credit
			legs = append(legs, Leg{Account: acct, Debit: l.Debit, Credit: l.Credit, Party: party})
		}
		if totalDebit <= 0 || totalDebit != totalCredit {
			return nil, nil, fmt.Errorf("entry %q: does not balance (debit=%d credit=%d)", rawID, totalDebit, totalCredit)
		}
		norm, err := processGLMap(legs, 0, RoundOff)
		if err != nil {
			return nil, nil, fmt.Errorf("entry %q: %w", rawID, err)
		}
		if len(norm) < 2 {
			return nil, nil, fmt.Errorf("entry %q: nets to fewer than 2 non-zero legs", rawID)
		}
		var normDebit int64
		for _, l := range norm {
			normDebit += l.Debit
		}
		memo := strings.TrimSpace(entry.Memo)
		if memo == "" && len(parties) > 0 {
			memo = "party: " + strings.Join(parties, ", ")
		}
		out = append(out, preparedQBOEntry{
			sourceID:    applySourcePrefix(prefix, rawID),
			effectiveAt: effectiveAt,
			memo:        memo,
			legs:        norm,
			totalCents:  normDebit,
		})
	}
	return out, warnings, nil
}

// ── QuickBooks CSV Parser ─────────────────────────────────────────────────────

type qboCSVCols struct {
	date    int
	ref     int
	txType  int
	account int
	split   int
	name    int
	memo    int
	debit   int
	credit  int
	amount  int
}

func findQBOHeader(records [][]string) (int, qboCSVCols) {
	for idx, row := range records {
		cols := qboCSVCols{
			date: -1, ref: -1, txType: -1, account: -1, split: -1,
			name: -1, memo: -1, debit: -1, credit: -1, amount: -1,
		}
		for i, cell := range row {
			c := strings.ToLower(strings.TrimSpace(cell))
			switch c {
			case "date", "transaction date", "trans date", "posting date":
				if cols.date < 0 {
					cols.date = i
				}
			case "num", "no.", "no", "ref", "reference", "transaction id", "entry id", "id", "journal no", "journal no.", "doc num":
				if cols.ref < 0 {
					cols.ref = i
				}
			case "transaction type", "type":
				if cols.txType < 0 {
					cols.txType = i
				}
			case "account", "account name", "distribution account", "full account name", "account full name":
				if cols.account < 0 {
					cols.account = i
				}
			case "split", "split account", "offset", "offset account", "contra account":
				if cols.split < 0 {
					cols.split = i
				}
			case "name", "vendor", "customer", "payee", "party":
				if cols.name < 0 {
					cols.name = i
				}
			case "memo/description", "memo", "description", "line description":
				if cols.memo < 0 {
					cols.memo = i
				}
			case "debit", "debits":
				if cols.debit < 0 {
					cols.debit = i
				}
			case "credit", "credits":
				if cols.credit < 0 {
					cols.credit = i
				}
			case "amount", "net":
				if cols.amount < 0 {
					cols.amount = i
				}
			}
		}
		hasMoney := cols.debit >= 0 || cols.credit >= 0 || cols.amount >= 0
		if hasMoney && (cols.account >= 0 || (cols.date >= 0 && cols.split >= 0)) {
			return idx, cols
		}
	}
	return -1, qboCSVCols{}
}

type qboCSVRow struct {
	rowNum      int
	effectiveAt string
	ref         string
	account     string
	split       string
	name        string
	memo        string
	debit       int64
	credit      int64
	amount      int64
	hasDC       bool
}

type qboCSVGroup struct {
	effectiveAt string
	ref         string
	rows        []qboCSVRow
	sumDebit    int64
	sumCredit   int64
}

func parseQBOCSV(data []byte, prefix string) ([]preparedQBOEntry, []string, error) {
	data = trimBOM(data)
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	records, err := r.ReadAll()
	if err != nil {
		return nil, nil, fmt.Errorf("qbo csv: malformed CSV: %w", err)
	}
	hi, cols := findQBOHeader(records)
	if hi < 0 {
		return nil, nil, fmt.Errorf("qbo csv: no QuickBooks Account/Debit/Credit/Amount header row found")
	}

	defaultDate := time.Now().UTC().Truncate(24 * time.Hour).Format(time.RFC3339)
	if d := extractPreambleDate(records[:hi]); d != "" {
		defaultDate = d
	}

	var (
		groups         []*qboCSVGroup
		byKey          = map[string]*qboCSVGroup{}
		activeGroup    *qboCSVGroup
		lastDate       string
		lastRef        string
		sectionAccount string
	)

	for i, row := range records[hi+1:] {
		rowNum := hi + 2 + i
		if isBlankCSVRow(row) {
			activeGroup = nil
			continue
		}
		if isSummaryCSVRow(row) {
			activeGroup = nil
			continue
		}

		dateRaw := csvAt(row, cols.date)
		refRaw := csvAt(row, cols.ref)
		acctRaw := csvAt(row, cols.account)
		splitRaw := csvAt(row, cols.split)
		nameRaw := csvAt(row, cols.name)
		memoRaw := csvAt(row, cols.memo)
		debitRaw := csvAt(row, cols.debit)
		creditRaw := csvAt(row, cols.credit)
		amtRaw := csvAt(row, cols.amount)

		// Detect QuickBooks General Ledger section header rows (account name in col 0 or
		// account column, with no date and no monetary amounts).
		if dateRaw == "" && debitRaw == "" && creditRaw == "" && amtRaw == "" {
			sec := cmp.Or(acctRaw, csvAt(row, 0))
			if sec != "" && !isSummaryLabel(sec) {
				sectionAccount = sec
				activeGroup = nil
			}
			continue
		}
		if acctRaw == "" && sectionAccount != "" {
			acctRaw = sectionAccount
		}

		debit, err := parseQBOCents(debitRaw)
		if err != nil {
			return nil, nil, fmt.Errorf("qbo csv row %d: bad debit %q: %w", rowNum, debitRaw, err)
		}
		credit, err := parseQBOCents(creditRaw)
		if err != nil {
			return nil, nil, fmt.Errorf("qbo csv row %d: bad credit %q: %w", rowNum, creditRaw, err)
		}
		amount, err := parseQBOCents(amtRaw)
		if err != nil {
			return nil, nil, fmt.Errorf("qbo csv row %d: bad amount %q: %w", rowNum, amtRaw, err)
		}
		if debit < 0 {
			credit += -debit
			debit = 0
		}
		if credit < 0 {
			debit += -credit
			credit = 0
		}
		hasDC := debit > 0 || credit > 0
		if !hasDC && amount == 0 {
			continue
		}

		var effectiveAt string
		switch {
		case dateRaw != "":
			effectiveAt, err = parseQBODate(dateRaw)
			if err != nil {
				return nil, nil, fmt.Errorf("qbo csv row %d: %w", rowNum, err)
			}
			lastDate = effectiveAt
			lastRef = refRaw
		case cols.date < 0:
			effectiveAt = defaultDate
		case lastDate != "":
			effectiveAt = lastDate
			if refRaw == "" {
				refRaw = lastRef
			}
		default:
			return nil, nil, fmt.Errorf("qbo csv row %d: missing date", rowNum)
		}

		qr := qboCSVRow{
			rowNum:      rowNum,
			effectiveAt: effectiveAt,
			ref:         refRaw,
			account:     acctRaw,
			split:       splitRaw,
			name:        nameRaw,
			memo:        memoRaw,
			debit:       debit,
			credit:      credit,
			amount:      amount,
			hasDC:       hasDC,
		}

		// Grouping rules:
		// 1. Trial Balance CSV (no Date column): one balanced group.
		// 2. Explicit Reference/Num: group by Date + Reference.
		// 3. Blank Date continuation row: join the active open group.
		// 4. Consecutive Debit/Credit rows on the same Date with no Ref while the active
		//    group is still unbalanced: join it so unnumbered multi-line journal entries
		//    pair naturally and close once balanced.
		// 5. Otherwise start a new group.
		switch {
		case cols.date < 0:
			g := byKey["trial-balance"]
			if g == nil {
				g = &qboCSVGroup{effectiveAt: effectiveAt, ref: "trial-balance"}
				byKey["trial-balance"] = g
				groups = append(groups, g)
			}
			appendQBORow(g, qr)
			activeGroup = g

		case refRaw != "":
			key := effectiveAt[:10] + "|" + refRaw
			g := byKey[key]
			if g == nil {
				g = &qboCSVGroup{effectiveAt: effectiveAt, ref: refRaw}
				byKey[key] = g
				groups = append(groups, g)
			}
			appendQBORow(g, qr)
			activeGroup = g

		case dateRaw == "" && activeGroup != nil:
			appendQBORow(activeGroup, qr)
			if hasDC && activeGroup.sumDebit > 0 && activeGroup.sumDebit == activeGroup.sumCredit {
				activeGroup = nil
			}

		case hasDC && activeGroup != nil && activeGroup.ref == "" &&
			activeGroup.effectiveAt[:10] == effectiveAt[:10] &&
			activeGroup.sumDebit != activeGroup.sumCredit:
			appendQBORow(activeGroup, qr)
			if activeGroup.sumDebit > 0 && activeGroup.sumDebit == activeGroup.sumCredit {
				activeGroup = nil
			}

		default:
			g := &qboCSVGroup{effectiveAt: effectiveAt}
			appendQBORow(g, qr)
			groups = append(groups, g)
			if hasDC {
				activeGroup = g
			} else {
				activeGroup = nil
			}
		}
	}

	if len(groups) == 0 {
		return nil, nil, fmt.Errorf("qbo csv: no importable rows found under header")
	}

	var (
		entries  []preparedQBOEntry
		warnings []string
		seenHash = map[string]int{}
	)

	for _, g := range groups {
		built, w, err := buildQBOGroupEntries(g, prefix, seenHash)
		if err != nil {
			return nil, nil, err
		}
		warnings = append(warnings, w...)
		entries = append(entries, built...)
	}
	if len(entries) == 0 {
		return nil, nil, fmt.Errorf("qbo csv: no non-zero entries produced")
	}
	return entries, warnings, nil
}

func appendQBORow(g *qboCSVGroup, qr qboCSVRow) {
	g.rows = append(g.rows, qr)
	g.sumDebit += qr.debit
	g.sumCredit += qr.credit
}

func buildQBOGroupEntries(g *qboCSVGroup, prefix string, seenHash map[string]int) ([]preparedQBOEntry, []string, error) {
	var warnings []string

	// Determine whether this group is Amount-only or carries explicit Debit/Credit values.
	allAmt := true
	var sumAmt int64
	var hasPosAmt, hasNegAmt bool
	for _, r := range g.rows {
		if r.hasDC {
			allAmt = false
		} else {
			sumAmt += r.amount
			if r.amount > 0 {
				hasPosAmt = true
			} else if r.amount < 0 {
				hasNegAmt = true
			}
		}
	}

	// Case A: Balanced signed-Amount multi-line journal group (same Date + explicit Ref,
	// Σamount == 0 across ≥2 rows with positive debits and negative credits).
	if allAmt && len(g.rows) >= 2 && g.ref != "" && sumAmt == 0 && hasPosAmt && hasNegAmt {
		legs := make([]Leg, 0, len(g.rows))
		for _, r := range g.rows {
			acct, exact := mapQBOAccount(r.account)
			if !exact {
				warnings = append(warnings, fmt.Sprintf("row %d: unmapped QuickBooks account %q -> %s", r.rowNum, r.account, acct))
			}
			party := strings.TrimSpace(r.name)
			if r.amount > 0 {
				legs = append(legs, Leg{Account: acct, Debit: r.amount, Party: party})
			} else {
				legs = append(legs, Leg{Account: acct, Credit: -r.amount, Party: party})
			}
		}
		e, err := finalizeQBOEntry(g.effectiveAt, g.ref, groupMemo(g.rows), legs, prefix, seenHash)
		if err != nil {
			return nil, nil, err
		}
		return []preparedQBOEntry{e}, warnings, nil
	}

	// Case B: Single-sided Amount row(s) — each row produces a balanced entry using Split
	// (when present and not "-Split-") or 1000 Bank offset.
	if allAmt {
		out := make([]preparedQBOEntry, 0, len(g.rows))
		for idx, r := range g.rows {
			acct, exact := mapQBOAccount(r.account)
			if !exact {
				warnings = append(warnings, fmt.Sprintf("row %d: unmapped QuickBooks account %q -> %s", r.rowNum, r.account, acct))
			}
			offset, offsetWarn := resolveOffsetAccount(acct, r.split, r.rowNum)
			if offsetWarn != "" {
				warnings = append(warnings, offsetWarn)
			}
			legs := singleSidedLegs(acct, offset, r.amount)
			ref := g.ref
			if ref != "" && len(g.rows) > 1 {
				ref = fmt.Sprintf("%s#%d", ref, idx+1)
			}
			e, err := finalizeQBOEntry(r.effectiveAt, ref, rowMemo(r), legs, prefix, seenHash)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, e)
		}
		return out, warnings, nil
	}

	// Case C: Explicit Debit/Credit rows (either balanced multi-line or single-sided needing offset).
	legs := make([]Leg, 0, len(g.rows)+1)
	var firstAcct, firstSplit string
	var firstRowNum int
	for _, r := range g.rows {
		acct, exact := mapQBOAccount(r.account)
		if !exact {
			warnings = append(warnings, fmt.Sprintf("row %d: unmapped QuickBooks account %q -> %s", r.rowNum, r.account, acct))
		}
		if firstAcct == "" {
			firstAcct = acct
			firstSplit = r.split
			firstRowNum = r.rowNum
		}
		party := strings.TrimSpace(r.name)
		if r.hasDC {
			if r.debit > 0 {
				legs = append(legs, Leg{Account: acct, Debit: r.debit, Party: party})
			}
			if r.credit > 0 {
				legs = append(legs, Leg{Account: acct, Credit: r.credit, Party: party})
			}
		} else if r.amount != 0 {
			if r.amount > 0 {
				legs = append(legs, Leg{Account: acct, Debit: r.amount, Party: party})
			} else {
				legs = append(legs, Leg{Account: acct, Credit: -r.amount, Party: party})
			}
		}
	}

	diff := debitCreditDiff(legs)
	if diff != 0 {
		// Single-sided or imbalanced CSV row/group: offset cleanly against Split or 1000 Bank.
		offset, offsetWarn := resolveOffsetAccount(firstAcct, firstSplit, firstRowNum)
		if offsetWarn != "" {
			warnings = append(warnings, offsetWarn)
		} else if firstSplit == "" || isSplitPlaceholder(firstSplit) {
			warnings = append(warnings, fmt.Sprintf("row %d: single-sided entry offset to %s (%s)", firstRowNum, offset, accountByNumber[offset].Name))
		}
		if diff > 0 {
			legs = append(legs, Leg{Account: offset, Credit: diff})
		} else {
			legs = append(legs, Leg{Account: offset, Debit: -diff})
		}
	}

	e, err := finalizeQBOEntry(g.effectiveAt, g.ref, groupMemo(g.rows), legs, prefix, seenHash)
	if err != nil {
		return nil, nil, err
	}
	return []preparedQBOEntry{e}, warnings, nil
}

func resolveOffsetAccount(primary, split string, rowNum int) (string, string) {
	s := strings.TrimSpace(split)
	if s != "" && !isSplitPlaceholder(s) {
		mapped, exact := mapQBOAccount(s)
		if mapped != primary {
			if !exact {
				return mapped, fmt.Sprintf("row %d: unmapped QuickBooks split %q -> %s", rowNum, s, mapped)
			}
			return mapped, ""
		}
	}
	if primary != Bank {
		return Bank, fmt.Sprintf("row %d: single-sided entry offset to %s (Bank)", rowNum, Bank)
	}
	return UncategorizedExpense, fmt.Sprintf("row %d: single-sided Bank entry offset to %s (Uncategorized expense)", rowNum, UncategorizedExpense)
}

func isSplitPlaceholder(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return low == "" || low == "-split-" || low == "split" || low == "- split -"
}

// singleSidedLegs builds a 2-leg balanced posting for a signed Amount on acct against offset
// using the account's natural GAAP normal balance side.
func singleSidedLegs(acct, offset string, signedAmount int64) []Leg {
	meta := accountByNumber[acct]
	// Assets and Expenses are debit-normal, EXCEPT contra-asset 1510 Accumulated Depreciation.
	creditNormal := meta.Type == Liability || meta.Type == Equity || meta.Type == Income || acct == AccumDepreciation
	if !creditNormal {
		if signedAmount > 0 {
			return []Leg{{Account: acct, Debit: signedAmount}, {Account: offset, Credit: signedAmount}}
		}
		return []Leg{{Account: offset, Debit: -signedAmount}, {Account: acct, Credit: -signedAmount}}
	}
	if signedAmount > 0 {
		return []Leg{{Account: offset, Debit: signedAmount}, {Account: acct, Credit: signedAmount}}
	}
	return []Leg{{Account: acct, Debit: -signedAmount}, {Account: offset, Credit: -signedAmount}}
}

func finalizeQBOEntry(effectiveAt, ref, memo string, legs []Leg, prefix string, seenHash map[string]int) (preparedQBOEntry, error) {
	norm, err := processGLMap(legs, 0, RoundOff)
	if err != nil {
		return preparedQBOEntry{}, err
	}
	if len(norm) < 2 {
		return preparedQBOEntry{}, fmt.Errorf("qbo csv: entry on %s nets to fewer than 2 legs", effectiveAt[:10])
	}
	var totalDebit int64
	for _, l := range norm {
		totalDebit += l.Debit
	}

	var baseID string
	if ref != "" {
		baseID = effectiveAt[:10] + ":" + ref
	} else {
		var sb strings.Builder
		sb.WriteString(effectiveAt[:10])
		sb.WriteByte('|')
		sb.WriteString(memo)
		for _, l := range norm {
			fmt.Fprintf(&sb, "|%s:%d:%d", l.Account, l.Debit, l.Credit)
		}
		sig := sb.String()
		occ := seenHash[sig]
		seenHash[sig] = occ + 1
		if occ > 0 {
			fmt.Fprintf(&sb, "|#%d", occ)
		}
		sum := sha256.Sum256([]byte(sb.String()))
		baseID = "csv:" + hex.EncodeToString(sum[:])[:20]
	}

	return preparedQBOEntry{
		sourceID:    applySourcePrefix(prefix, baseID),
		effectiveAt: effectiveAt,
		memo:        memo,
		legs:        norm,
		totalCents:  totalDebit,
	}, nil
}

func rowMemo(r qboCSVRow) string {
	switch {
	case r.memo != "" && r.name != "" && !strings.Contains(strings.ToLower(r.memo), strings.ToLower(r.name)):
		return r.name + " — " + r.memo
	case r.memo != "":
		return r.memo
	case r.name != "":
		return r.name
	case r.account != "":
		return r.account
	default:
		return "QuickBooks import"
	}
}

func groupMemo(rows []qboCSVRow) string {
	for _, r := range rows {
		if r.memo != "" {
			if r.name != "" && !strings.Contains(strings.ToLower(r.memo), strings.ToLower(r.name)) {
				return r.name + " — " + r.memo
			}
			return r.memo
		}
	}
	for _, r := range rows {
		if r.name != "" {
			return r.name
		}
	}
	if len(rows) > 0 && rows[0].ref != "" {
		return "QuickBooks entry " + rows[0].ref
	}
	return "QuickBooks import"
}

// ── QuickBooks Account Name → Fixed Hanzo GAAP Chart Auto-Mapper ──────────────

// mapQBOAccount maps a QuickBooks account number or name onto Hanzo's fixed GAAP chart of
// accounts (coa.go). Returns (accountNumber, exactMatch). Unknown accounts fall back to
// 5900 (UncategorizedExpense) with exactMatch=false so callers can emit a clear warning.
func mapQBOAccount(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return UncategorizedExpense, false
	}
	// 1. Direct CoA number match (e.g. "1000" or "5300 Software & SaaS").
	if _, ok := accountByNumber[s]; ok {
		return s, true
	}
	if len(s) >= 5 {
		sep := s[4]
		if sep == ' ' || sep == '-' || sep == ':' || sep == '.' || sep == '/' {
			if _, ok := accountByNumber[s[:4]]; ok {
				return s[:4], true
			}
		}
	}

	low := strings.ToLower(s)
	words := splitAlnumWords(low)

	switch {
	// Contra-asset before Depreciation expense.
	case containsAny(low, "accumulated depreciation", "accum depr", "accum. depr", "accumulated amortization"):
		return AccumDepreciation, true
	case containsAny(low, "depreciation", "amortization"):
		return DepreciationExpense, true

	// Financing liabilities: SAFE/Convertible before Notes Payable before AP.
	case words["safe"] || containsAny(low, "convertible note", "convertible debt", "simple agreement"):
		return SAFELiabilities, true
	case containsAny(low, "notes payable", "note payable", "promissory note", "loan payable", "line of credit", "debt payable", "term loan"):
		return NotesPayable, true

	// Specific liabilities before broader income/bank/expense words.
	case containsAny(low, "sales tax", "tax payable", "vat payable", "gst payable"):
		return SalesTaxPayable, true
	case containsAny(low, "deferred revenue", "unearned revenue", "customer wallet", "customer deposit", "prepaid credit"):
		return CustomerWallet, true
	case containsAny(low, "oss payout", "maintainer payout", "royalty payable"):
		return OSSPayout, true
	case containsAny(low, "accrued infra", "accrued cloud", "accrued gpu"):
		return AccruedInfra, true
	case containsAny(low, "accounts payable", "vendor payable", "bills payable", "credit card", "a/p") || words["ap"]:
		return VendorPayable, true

	// Assets (specific clearing/AR/prepaid/fixed assets before general Bank).
	case containsAny(low, "square clearing", "stripe clearing", "merchant clearing", "undeposited funds", "clearing") || words["square"]:
		return SquareClearing, true
	case containsAny(low, "accounts receivable", "a/r", "receivable") || words["ar"]:
		return AR, true
	case containsAny(low, "prepaid"):
		return PrepaidExpenses, true
	case containsAny(low, "fixed asset", "equipment", "property", "hardware", "computer", "furniture", "leasehold", "machinery"):
		return FixedAssets, true

	// Equity (APIC / Contribution before generic Equity).
	case containsAny(low, "paid-in capital", "paid in capital", "additional paid", "capital contribution", "contribution") || words["apic"]:
		return AdditionalPaidInCapital, true
	case containsAny(low, "round-off", "round off", "rounding"):
		return RoundOff, true
	case containsAny(low, "equity", "retained earnings", "common stock", "preferred stock", "owner draw", "owner's draw", "stockholder", "shareholder capital"):
		return OwnerEquity, true

	// Fees & Interest checked BEFORE Bank so "Bank Fees" / "Bank Charges" never hit 1000 Bank.
	case containsAny(low, "bank fee", "bank charge", "processor fee", "merchant fee", "wire fee", "stripe fee", "square fee", "interest expense", "interest") || words["fee"] || words["fees"]:
		return ProcessorFees, true

	// Cash / Bank.
	case containsAny(low, "checking", "savings", "bank", "cash", "mercury", "bofa", "chase", "wells fargo", "svb", "petty cash"):
		return Bank, true

	// Revenue (checked before Software/AI/Services so "AI Usage Revenue" / "Subscription Revenue" / "Consulting" map to Income).
	case containsAny(low, "usage revenue", "ai usage", "api revenue", "compute revenue", "token revenue", "metered revenue"):
		return UsageRevenue, true
	case containsAny(low, "recurring revenue", "subscription revenue", "saas revenue") || words["mrr"] || words["arr"]:
		return MRR, true
	case containsAny(low, "cost of goods", "cost of sales") || words["cogs"]:
		return CloudCOGS, true
	case containsAny(low, "consulting expense", "consulting cost"):
		return ServicesExpense, true
	case containsAny(low, "consulting", "sales", "revenue", "income", "product revenue", "service income", "services income"):
		return ProductRevenue, true

	// Expenses.
	case containsAny(low, "promo", "promotional credit", "promotional"):
		return PromoCredit, true
	case containsAny(low, "payroll", "compensation", "salary", "salaries", "wages", "benefits", "gusto", "rippling", "adp", "officer comp"):
		return PayrollExpense, true
	case containsAny(low, "contractor", "subcontractor", "professional service", "legal", "accounting", "audit", "cpa", "advisory", "outside service"):
		return ServicesExpense, true
	case containsAny(low, "cloud", "gpu", "datacenter", "data center", "hosting", "compute", "server", "infrastructure", "openai", "anthropic") || words["aws"] || words["gcp"] || words["azure"] || words["ai"]:
		return CloudCOGS, true
	case containsAny(low, "software", "saas", "dues & subscriptions", "subscriptions", "license", "github", "figma", "slack", "notion", "linear"):
		return SoftwareExpense, true
	case containsAny(low, "travel", "airfare", "flight", "hotel", "lodging", "transport", "uber", "lyft", "mileage", "parking"):
		return TravelExpense, true
	case containsAny(low, "meals", "meal", "entertainment", "dining", "restaurant", "catering", "coffee"):
		return MealsExpense, true
	case containsAny(low, "marketing", "advertising", "sponsorship", "conference", "events", "promotion") || words["ads"] || words["pr"]:
		return MarketingExpense, true
	case containsAny(low, "office", "supplies", "utilities", "utility", "lease", "insurance", "postage", "shipping", "telephone", "internet") || words["rent"]:
		return OfficeExpense, true

	default:
		return UncategorizedExpense, false
	}
}

func splitAlnumWords(s string) map[string]bool {
	out := map[string]bool{}
	var start = -1
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			out[s[start:i]] = true
			start = -1
		}
	}
	if start >= 0 {
		out[s[start:]] = true
	}
	return out
}

// ── Money / Date / CSV Helpers ────────────────────────────────────────────────

func parseQBOCents(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "-" || s == "—" || s == "–" {
		return 0, nil
	}
	neg := false
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		neg = true
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	s = strings.TrimSpace(strings.TrimPrefix(s, "$"))
	if strings.HasPrefix(s, "-") {
		neg = !neg
		s = strings.TrimSpace(strings.TrimPrefix(s, "-"))
		s = strings.TrimSpace(strings.TrimPrefix(s, "$"))
	}
	cents, err := parseCents(s)
	if err != nil {
		return 0, err
	}
	if neg {
		cents = -cents
	}
	return cents, nil
}

func parseQBODateOrNow(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return time.Now().UTC().Format(time.RFC3339), nil
	}
	return parseQBODate(raw)
}

func parseQBODate(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty date")
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	for _, layout := range []string{
		"2006-01-02",
		"01/02/2006",
		"1/2/2006",
		"2006/01/02",
		"01-02-2006",
		"1-2-2006",
		"Jan 2, 2006",
		"January 2, 2006",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339), nil
		}
	}
	return "", fmt.Errorf("unrecognized date %q", raw)
}

func extractPreambleDate(preamble [][]string) string {
	for _, row := range preamble {
		for _, cell := range row {
			s := strings.TrimSpace(cell)
			if s == "" {
				continue
			}
			for _, prefix := range []string{"as of ", "through ", "ending "} {
				low := strings.ToLower(s)
				if idx := strings.Index(low, prefix); idx >= 0 {
					cand := strings.TrimSpace(s[idx+len(prefix):])
					if d, err := parseQBODate(cand); err == nil {
						return d
					}
				}
			}
			if d, err := parseQBODate(s); err == nil {
				return d
			}
		}
	}
	return ""
}

func isBlankCSVRow(row []string) bool {
	for _, c := range row {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

func isSummaryCSVRow(row []string) bool {
	seen := 0
	for _, c := range row {
		t := strings.TrimSpace(c)
		if t == "" {
			continue
		}
		if isSummaryLabel(t) {
			return true
		}
		seen++
		if seen >= 2 {
			break
		}
	}
	return false
}

func isSummaryLabel(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return low == "total" ||
		strings.HasPrefix(low, "total ") ||
		strings.HasPrefix(low, "total:") ||
		strings.HasPrefix(low, "subtotal") ||
		strings.HasPrefix(low, "beginning balance") ||
		strings.HasPrefix(low, "accrual basis") ||
		strings.HasPrefix(low, "cash basis")
}

// ── Google Drive Reader & File Routing ────────────────────────────────────────

type driveFileMeta struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
}

type driveFileData struct {
	Meta            driveFileMeta
	Content         string
	ContentMimeType string
}

// driveReader abstracts Google Drive listing and content download so production calls
// /v1/provider/google/drive/files with the caller's auth/org context while tests can
// inject a fake or an httptest provider server.
type driveReader interface {
	ListFiles(ctx context.Context, folderID, query string) ([]driveFileMeta, error)
	GetFile(ctx context.Context, fileID string) (driveFileData, error)
}

var errGoogleNotConnected = errors.New("google drive is not connected")

type callerForwardKey struct{}

func withCallerForward(ctx context.Context, f callerForward) context.Context {
	return context.WithValue(ctx, callerForwardKey{}, f)
}

func callerForwardOf(ctx context.Context) callerForward {
	if f, ok := ctx.Value(callerForwardKey{}).(callerForward); ok {
		return f
	}
	return callerForward{}
}

func (s *state) driveClient() driveReader {
	if s != nil && s.drive != nil {
		return s.drive
	}
	return newProviderDriveReader("", nil)
}

type providerDriveReader struct {
	baseURL string
	client  *http.Client
}

func newProviderDriveReader(baseURL string, client *http.Client) *providerDriveReader {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &providerDriveReader{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		client:  client,
	}
}

func (r *providerDriveReader) resolveBaseURL(fwd callerForward) string {
	if r.baseURL != "" {
		return r.baseURL
	}
	for _, env := range []string{"CLOUD_INTERNAL_URL", "CLOUD_API_URL", "CLOUD_BASE_URL"} {
		if v := strings.TrimRight(strings.TrimSpace(os.Getenv(env)), "/"); v != "" {
			return v
		}
	}
	if fwd.baseURL != "" {
		return strings.TrimRight(fwd.baseURL, "/")
	}
	if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
		return "http://127.0.0.1:" + port
	}
	return "http://127.0.0.1:8000"
}

func (r *providerDriveReader) doGet(ctx context.Context, relPath string) ([]byte, error) {
	fwd := callerForwardOf(ctx)
	endpoint := r.resolveBaseURL(fwd) + relPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("drive request build: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if fwd.auth != "" {
		req.Header.Set("Authorization", fwd.auth)
	}
	if fwd.org != "" {
		req.Header.Set("X-Org-Id", fwd.org)
	}
	if fwd.user != "" {
		req.Header.Set("X-User-Id", fwd.user)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("provider google drive unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDriveReadBytes))
	if err != nil {
		return nil, fmt.Errorf("provider google drive read: %w", err)
	}

	if resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: %s", errGoogleNotConnected, strings.TrimSpace(string(raw)))
	}
	if resp.StatusCode == http.StatusUnauthorized {
		low := strings.ToLower(string(raw))
		if strings.Contains(low, "google") || strings.Contains(low, "connect") || strings.Contains(low, "expired") {
			return nil, fmt.Errorf("%w: %s", errGoogleNotConnected, strings.TrimSpace(string(raw)))
		}
		return nil, zip.ErrUnauthorized("google drive authentication failed")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("provider google drive HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func (r *providerDriveReader) ListFiles(ctx context.Context, folderID, query string) ([]driveFileMeta, error) {
	params := url.Values{
		"pageSize":            {"100"},
		"includeSharedDrives": {"true"},
	}
	if folderID != "" {
		params.Set("folderId", folderID)
	}
	if query != "" {
		params.Set("q", query)
	}
	raw, err := r.doGet(ctx, "/v1/provider/google/drive/files?"+params.Encode())
	if err != nil {
		return nil, err
	}
	var out struct {
		Files []driveFileMeta `json:"files"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode drive file list: %w", err)
	}
	return out.Files, nil
}

func (r *providerDriveReader) GetFile(ctx context.Context, fileID string) (driveFileData, error) {
	raw, err := r.doGet(ctx, "/v1/provider/google/drive/files/"+url.PathEscape(fileID)+"?includeContent=true")
	if err != nil {
		return driveFileData{}, err
	}
	var out struct {
		File            driveFileMeta `json:"file"`
		Content         string        `json:"content"`
		ContentMimeType string        `json:"contentMimeType"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return driveFileData{}, fmt.Errorf("decode drive file %s: %w", fileID, err)
	}
	return driveFileData{
		Meta:            out.File,
		Content:         out.Content,
		ContentMimeType: out.ContentMimeType,
	}, nil
}

func googleNotConnectedError() *zip.HTTPError {
	e := zip.ErrForbidden("Google Drive is not connected; connect Google via POST /v1/provider/google/user/connect")
	e.Code = "google_not_connected"
	return e.With(map[string]any{"connectEndpoint": "POST /v1/provider/google/user/connect"})
}

func mapDriveError(err error) error {
	if errors.Is(err, errGoogleNotConnected) {
		return googleNotConnectedError()
	}
	if ze, ok := errors.AsType[*zip.HTTPError](err); ok {
		return ze
	}
	return zip.Errorf(http.StatusBadGateway, "google drive read failed: %v", err)
}

func isPeriodClosedErr(err error) bool {
	ze, ok := errors.AsType[*zip.HTTPError](err)
	return ok && ze.Code == "period_closed"
}

func isDriveFinancialCandidate(f driveFileMeta, kind string) bool {
	if strings.EqualFold(f.MimeType, "application/vnd.google-apps.folder") {
		return false
	}
	ext := strings.ToLower(path.Ext(strings.TrimSpace(f.Name)))
	mime := strings.ToLower(strings.TrimSpace(f.MimeType))
	switch ext {
	case ".csv", ".ofx", ".qfx", ".qbo":
		return true
	case ".json":
		return kind == "quickbooks" || kind == "auto"
	}
	switch mime {
	case "text/csv", "application/csv", "application/vnd.ms-excel",
		"application/vnd.google-apps.spreadsheet",
		"application/x-ofx", "application/ofx", "application/vnd.intu.qbo",
		"text/plain", "application/xml", "text/xml":
		return true
	case "application/json":
		return kind == "quickbooks" || kind == "auto"
	}
	return false
}

func detectDriveRoute(requestedKind, name, contentMime, content string) (target string, format string) {
	trimmed := strings.TrimSpace(content)
	if requestedKind == "quickbooks" {
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return "quickbooks", "json"
		}
		return "quickbooks", "csv"
	}
	if requestedKind == "bank" {
		return "bank", "raw"
	}

	// Auto-detect from content first, then filename.
	if looksOFX([]byte(content)) {
		return "bank", "raw"
	}
	ext := strings.ToLower(path.Ext(strings.TrimSpace(name)))
	if ext == ".ofx" || ext == ".qfx" {
		return "bank", "raw"
	}
	if (ext == ".json" || strings.Contains(strings.ToLower(contentMime), "json")) &&
		(strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) {
		return "quickbooks", "json"
	}

	// Inspect CSV headers: a QuickBooks CSV has an Account (or Split) column alongside
	// Debit/Credit/Amount; a Bank CSV has Date + Amount without Account/Debit/Credit.
	r := csv.NewReader(bytes.NewReader(trimBOM([]byte(content))))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	if recs, err := r.ReadAll(); err == nil {
		if hi, _ := findQBOHeader(recs); hi >= 0 {
			return "quickbooks", "csv"
		}
		if hi, _ := findCSVHeader(recs); hi >= 0 {
			return "bank", "raw"
		}
	}

	lowName := strings.ToLower(name)
	if containsAny(lowName, "quickbooks", "qbo", "journal", "trial", "ledger", "gl") {
		return "quickbooks", "csv"
	}
	return "bank", "raw"
}

func decodeDriveQBOJSON(content string, req *QuickBooksImportRequest) error {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "[") {
		var entries []QuickBooksImportEntry
		if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
			return fmt.Errorf("invalid QuickBooks JSON array: %w", err)
		}
		req.Entries = entries
		return nil
	}
	var env struct {
		Entries []QuickBooksImportEntry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return fmt.Errorf("invalid QuickBooks JSON object: %w", err)
	}
	req.Entries = env.Entries
	return nil
}
