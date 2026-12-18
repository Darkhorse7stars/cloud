package books

// agentic.go — the Digits.com-class AI Bookkeeper & Republic Reg CF Diligence engine,
// mounted natively on /v1/finance:
//
//	POST /v1/finance/entries         — balanced manual & AI/MCP journal entry (enforces
//	                                   Σdebit == Σcredit > 0, valid COA, period lock)
//	GET  /v1/finance/schedules       — list automated accrual / prepaid / depreciation
//	                                   / deferred-revenue schedules
//	POST /v1/finance/schedules       — create an automated monthly schedule
//	POST /v1/finance/schedules/run   — idempotently post monthly entries for a YYYY-MM
//	GET  /v1/finance/close           — live Agentic Month-End Close Readiness Checklist
//	POST /v1/finance/close           — run due schedules, verify invariants, lock period,
//	                                   and emit a SHA-256 Close Certificate
//	GET  /v1/finance/diligence       — atomic Republic Reg CF Diligence Package with
//	                                   registers, audit digest, and cross-service tie-outs
//
// Every route is a typed zip op so OpenAPI, CLI (`hanzo finance ...`), and MCP tools
// project automatically from the single registration and doc comments below.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"zap-proto.io/zip"
)

const (
	manualSourceKind   = "manual"
	scheduleSourceKind = "schedule"
	maxScheduleMonths  = 600
)

// ScheduleKind classifies an automated recurring monthly schedule.
type ScheduleKind string

const (
	// SchedulePrepaid amortizes a prepaid asset (1300) into an expense account over time.
	SchedulePrepaid ScheduleKind = "prepaid"
	// ScheduleDepreciation posts monthly depreciation expense (5860) to accumulated depreciation (1510).
	ScheduleDepreciation ScheduleKind = "depreciation"
	// ScheduleAccrual accrues a monthly expense against a liability account.
	ScheduleAccrual ScheduleKind = "accrual"
	// ScheduleDeferredRevenue recognizes deferred revenue (2000) into an income account over time.
	ScheduleDeferredRevenue ScheduleKind = "deferred_revenue"
)

func validScheduleKind(k ScheduleKind) bool {
	switch k {
	case SchedulePrepaid, ScheduleDepreciation, ScheduleAccrual, ScheduleDeferredRevenue:
		return true
	default:
		return false
	}
}

// agenticRoutes registers the AI bookkeeper, schedule automation, month-end close, and
// Reg CF diligence ops on /v1/finance. The group is declared here with a literal prefix
// so cmd/zipdoc lifts every handler's prose and installs noStore on this router instance.
func agenticRoutes(app cloud.Router, s *cloud.Service[*state]) {
	g := app.Group("/v1/finance")
	g.Use(noStore())
	o := booksOps{s: s}
	g.Post("/entries", o.postEntry)
	g.Get("/schedules", o.listSchedules)
	g.Post("/schedules", o.createSchedule)
	g.Post("/schedules/run", o.runSchedules)
	g.Get("/close", o.closeReadiness)
	g.Post("/close", o.closePeriod)
	g.Get("/diligence", o.diligencePackage)
}

// ── 1. Manual & AI/MCP Balanced Journal Entry ─────────────────────────────────

// ManualEntryLine is one debit or credit line of a manual journal entry.
type ManualEntryLine struct {
	// Account is the chart-of-accounts number this line posts to, e.g. "1000" or "2500".
	// Must exist in the org's fixed chart of accounts.
	Account string `json:"account"`
	// Debit is the line's debit amount in exact non-negative integer cents. Set either
	// debit or credit on a line, never both.
	Debit int64 `json:"debit,omitempty"`
	// Credit is the line's credit amount in exact non-negative integer cents. Set either
	// credit or debit on a line, never both.
	Credit int64 `json:"credit,omitempty"`
	// Party is an optional counterparty identifier for receivable/payable lines.
	Party string `json:"party,omitempty"`
}

// ManualEntryRequest is the POST /v1/finance/entries request payload.
type ManualEntryRequest struct {
	// Sandbox targets the org's sandbox ledger when true; false writes the live books.
	Sandbox bool `json:"sandbox,omitempty"`
	// Entity optionally targets an isolated legal entity ledger under the org (e.g.
	// "hanzo-industries", "hanzo-ai", "yadota", "7-stars-dev"). Empty writes the org's
	// default ledger.
	Entity string `json:"entity,omitempty"`
	// EffectiveAt is the accounting timestamp in RFC3339 (or YYYY-MM-DD, normalized to
	// midnight UTC). Defaults to the current UTC timestamp when omitted. Refused 409 if
	// it falls on or before a locked closed period.
	EffectiveAt string `json:"effectiveAt,omitempty"`
	// SourceID is the caller-supplied idempotency key within the "manual" source
	// namespace. Re-posting the same sourceId is a safe idempotent no-op.
	SourceID string `json:"sourceId"`
	// Memo is the human-readable journal description carried onto the voucher and every
	// GL leg (sealed at rest).
	Memo string `json:"memo,omitempty"`
	// Lines are the debit and credit legs of the entry. Requires at least two lines,
	// valid chart-of-accounts numbers, non-negative integer cents, and Σdebit == Σcredit > 0.
	Lines []ManualEntryLine `json:"lines"`
}

// ManualEntryResponse reports the result of posting a manual journal entry.
type ManualEntryResponse struct {
	// SourceKind is always "manual" for entries posted through this endpoint.
	SourceKind string `json:"sourceKind"`
	// SourceID echoes the idempotency key of the journal entry.
	SourceID string `json:"sourceId"`
	// EffectiveAt is the normalized RFC3339 posting timestamp recorded on the ledger.
	EffectiveAt string `json:"effectiveAt"`
	// Posted is true when this call wrote a new voucher, or false when an entry with
	// the same ("manual", sourceId) already existed (idempotent skip).
	Posted bool `json:"posted"`
	// TotalCents is the balanced debit/credit total of the entry in exact integer cents.
	TotalCents int64 `json:"totalCents"`
	// LineCount is the number of normalized GL legs in the entry.
	LineCount int `json:"lineCount"`
}

// PostEntry posts a strictly balanced manual or AI/MCP double-entry journal voucher to
// the caller's own ledger. It enforces at least two legs, valid chart-of-accounts numbers,
// non-negative integer cents, exact Σdebit == Σcredit > 0 (zero round-off plug), and
// refuses 409 (`period_closed`) when effectiveAt falls on or before a locked closed
// period. Idempotent on ("manual", sourceId) and ships the ledger durably on write.
//
// Example: {"sourceId": "je-safe-001", "effectiveAt": "2026-03-15T00:00:00Z", "memo": "SAFE financing proceeds", "lines": [{"account": "1000", "debit": 25000000}, {"account": "2500", "credit": 25000000}]}
func (o booksOps) postEntry(ctx context.Context, in *ManualEntryRequest) (*ManualEntryResponse, error) {
	org, err := tenant(ctx, "post a journal entry")
	if err != nil {
		return nil, err
	}
	sourceID := strings.TrimSpace(in.SourceID)
	if sourceID == "" {
		return nil, zip.ErrBadRequest("sourceId is required")
	}
	effectiveAt, err := normalizeEffectiveAt(in.EffectiveAt)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if len(in.Lines) < 2 {
		return nil, zip.ErrBadRequest("journal entry requires at least 2 lines")
	}

	legs := make([]Leg, 0, len(in.Lines))
	var totalDebit, totalCredit int64
	var parties []string
	for i, l := range in.Lines {
		acct := strings.TrimSpace(l.Account)
		if _, ok := accountByNumber[acct]; !ok {
			return nil, zip.ErrBadRequest(fmt.Sprintf("line %d: unknown account %q", i+1, acct))
		}
		if l.Debit < 0 || l.Credit < 0 {
			return nil, zip.ErrBadRequest(fmt.Sprintf("line %d: debit and credit must be non-negative integer cents", i+1))
		}
		if (l.Debit == 0 && l.Credit == 0) || (l.Debit > 0 && l.Credit > 0) {
			return nil, zip.ErrBadRequest(fmt.Sprintf("line %d: set strictly one positive debit or credit", i+1))
		}
		party := strings.TrimSpace(l.Party)
		if party != "" {
			if err := dialect.Text(party); err != nil {
				return nil, zip.ErrBadRequest(fmt.Sprintf("line %d: invalid party text", i+1))
			}
			parties = append(parties, party)
		}
		totalDebit += l.Debit
		totalCredit += l.Credit
		legs = append(legs, Leg{Account: acct, Debit: l.Debit, Credit: l.Credit, Party: party})
	}
	if totalDebit <= 0 || totalDebit != totalCredit {
		return nil, zip.ErrBadRequest(fmt.Sprintf("journal entry does not balance: debit=%d credit=%d", totalDebit, totalCredit))
	}
	norm, err := processGLMap(legs, 0, RoundOff)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if len(norm) < 2 {
		return nil, zip.ErrBadRequest("journal entry nets to fewer than 2 non-zero legs")
	}

	entityID := strings.TrimSpace(in.Entity)
	if entityID != "" {
		var nerr error
		entityID, nerr = normalizeEntityID(entityID)
		if nerr != nil {
			return nil, zip.ErrBadRequest(nerr.Error())
		}
	}

	sandbox := in.Sandbox || sandboxFrom(ctx)
	st, err := o.s.State.storeForEntity(org, entityID, sandbox)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
	}

	// Refuse postings into or before any locked closed period.
	if err := st.checkPeriodOpen(ctx, effectiveAt[:7]); err != nil {
		return nil, err
	}

	memo := strings.TrimSpace(in.Memo)
	if memo == "" && len(parties) > 0 {
		memo = "party: " + strings.Join(parties, ", ")
	}
	if err := dialect.Text(sourceID, effectiveAt, memo); err != nil {
		return nil, zip.ErrBadRequest("entry contains invalid text")
	}

	posted, err := st.post(ctx, Voucher{
		SourceKind:  manualSourceKind,
		SourceID:    sourceID,
		PostingAt:   effectiveAt,
		Description: memo,
		Legs:        norm,
	}, 0)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books entry post failed")
	}
	if posted {
		if _, serr := o.s.State.shipLedgerEntity(org, entityID, sandbox); serr != nil {
			o.s.State.log.Warn("books durable sync degraded", "org", org, "entity", entityID, "sandbox", sandbox, "err", serr)
		}
	}
	return &ManualEntryResponse{
		SourceKind:  manualSourceKind,
		SourceID:    sourceID,
		EffectiveAt: effectiveAt,
		Posted:      posted,
		TotalCents:  totalDebit,
		LineCount:   len(norm),
	}, nil
}

// ── 2. Automated Accrual / Prepaid / Depreciation / Deferred-Revenue Schedules ─

// Schedule is a persisted recurring monthly amortization, depreciation, accrual, or
// deferred-revenue recognition schedule.
type Schedule struct {
	// ID is the unique identifier for this schedule, used to construct idempotent
	// voucher sourceIds ("<id>:<YYYY-MM>").
	ID string `json:"id"`
	// Name is the human-readable description of the schedule (e.g. "Annual D&O Insurance").
	Name string `json:"name"`
	// Kind classifies the schedule: "prepaid", "depreciation", "accrual", or "deferred_revenue".
	Kind ScheduleKind `json:"kind"`
	// DebitAccount is the chart-of-accounts number debited each month.
	DebitAccount string `json:"debitAccount"`
	// CreditAccount is the chart-of-accounts number credited each month.
	CreditAccount string `json:"creditAccount"`
	// TotalCents is the total amount to amortize or accrue across the full schedule in cents.
	TotalCents int64 `json:"totalCents"`
	// MonthlyCents is the standard monthly posting amount in cents (any integer-division
	// remainder is absorbed cleanly in the final month so the sum equals totalCents exactly).
	MonthlyCents int64 `json:"monthlyCents"`
	// StartMonth is the first accounting month covered by the schedule, in YYYY-MM format.
	StartMonth string `json:"startMonth"`
	// Months is the total number of consecutive months the schedule runs for.
	Months int `json:"months"`
	// PostedMonths is the count of monthly vouchers already posted for this schedule.
	PostedMonths int `json:"postedMonths"`
	// Active is true while the schedule has remaining unposted months.
	Active bool `json:"active"`
	// CreatedAt is the RFC3339 UTC timestamp when the schedule was created.
	CreatedAt string `json:"createdAt"`
}

// ScheduleListResponse is the GET /v1/finance/schedules response envelope.
type ScheduleListResponse struct {
	// Schedules lists every amortization, depreciation, accrual, and deferred-revenue
	// schedule persisted in the org's ledger, ordered by start month and id.
	Schedules []Schedule `json:"schedules"`
}

// CreateScheduleRequest is the POST /v1/finance/schedules request body.
type CreateScheduleRequest struct {
	// Sandbox creates the schedule in the org's sandbox ledger when true.
	Sandbox bool `json:"sandbox,omitempty"`
	// ID is an optional caller-chosen schedule identifier; generated automatically when empty.
	ID string `json:"id,omitempty"`
	// Name is the human-readable label for the schedule.
	Name string `json:"name"`
	// Kind is one of "prepaid", "depreciation", "accrual", or "deferred_revenue".
	Kind ScheduleKind `json:"kind"`
	// DebitAccount is the chart-of-accounts number debited on each monthly run.
	DebitAccount string `json:"debitAccount"`
	// CreditAccount is the chart-of-accounts number credited on each monthly run.
	CreditAccount string `json:"creditAccount"`
	// TotalCents is the total amount over the life of the schedule in cents. When omitted,
	// derived as monthlyCents * months.
	TotalCents int64 `json:"totalCents,omitempty"`
	// MonthlyCents is the recurring monthly posting amount in cents. When omitted, derived
	// as totalCents / months with any remainder settled in the final month.
	MonthlyCents int64 `json:"monthlyCents,omitempty"`
	// StartMonth is the first YYYY-MM month covered by this schedule.
	StartMonth string `json:"startMonth"`
	// Months is the number of months the schedule runs (1 to 600).
	Months int `json:"months"`
}

// RunSchedulesRequest is the POST /v1/finance/schedules/run request body.
type RunSchedulesRequest struct {
	// Sandbox runs schedules on the org's sandbox ledger when true.
	Sandbox bool `json:"sandbox,omitempty"`
	// Month is the accounting period (YYYY-MM) to post due schedule entries for.
	Month string `json:"month"`
}

// ScheduleRunEntry describes one schedule evaluated during a monthly schedule run.
type ScheduleRunEntry struct {
	// ScheduleID is the id of the schedule that was evaluated.
	ScheduleID string `json:"scheduleId"`
	// Name is the schedule's human-readable name.
	Name string `json:"name"`
	// SourceID is the idempotent voucher key ("<scheduleId>:<YYYY-MM>") posted under sourceKind "schedule".
	SourceID string `json:"sourceId"`
	// AmountCents is the exact cents posted (or already posted) for this month.
	AmountCents int64 `json:"amountCents"`
	// Posted is true when this run created a new GL voucher, false when already posted.
	Posted bool `json:"posted"`
}

// RunSchedulesResponse summarizes a monthly automated schedule run.
type RunSchedulesResponse struct {
	// Month is the YYYY-MM accounting month that was run.
	Month string `json:"month"`
	// Posted is the count of newly posted monthly schedule vouchers.
	Posted int `json:"posted"`
	// Skipped is the count of covering schedules already posted for this month.
	Skipped int `json:"skipped"`
	// TotalCents is the sum of newly posted voucher amounts in cents.
	TotalCents int64 `json:"totalCents"`
	// Entries lists each active schedule covering the month and whether it posted or skipped.
	Entries []ScheduleRunEntry `json:"entries"`
}

// ListSchedules returns all automated accrual, prepaid amortization, depreciation, and
// deferred-revenue schedules persisted for the caller's org.
//
// Example: {"sandbox": "false"}
func (o booksOps) listSchedules(ctx context.Context, in *ledgerIn) (*ScheduleListResponse, error) {
	st, err := o.ledgerEntity(ctx, in.Sandbox, in.Entity, "view schedules")
	if err != nil {
		return nil, err
	}
	items, err := st.listSchedules(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books schedules read failed")
	}
	return &ScheduleListResponse{Schedules: items}, nil
}

// CreateSchedule creates a recurring monthly prepaid amortization, depreciation, accrual,
// or deferred-revenue recognition schedule in the caller's own ledger. Running schedules
// for a month posts balanced double-entry vouchers idempotently under sourceKind "schedule".
//
// Example: {"name": "Annual D&O Insurance", "kind": "prepaid", "debitAccount": "5800", "creditAccount": "1300", "totalCents": 1200000, "startMonth": "2026-01", "months": 12}
func (o booksOps) createSchedule(ctx context.Context, in *CreateScheduleRequest) (*Schedule, error) {
	org, err := tenant(ctx, "create a schedule")
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	if !validScheduleKind(in.Kind) {
		return nil, zip.ErrBadRequest("kind must be one of prepaid, depreciation, accrual, deferred_revenue")
	}
	debitAcct := strings.TrimSpace(in.DebitAccount)
	creditAcct := strings.TrimSpace(in.CreditAccount)
	if _, ok := accountByNumber[debitAcct]; !ok {
		return nil, zip.ErrBadRequest(fmt.Sprintf("unknown debitAccount %q", debitAcct))
	}
	if _, ok := accountByNumber[creditAcct]; !ok {
		return nil, zip.ErrBadRequest(fmt.Sprintf("unknown creditAccount %q", creditAcct))
	}
	if debitAcct == creditAcct {
		return nil, zip.ErrBadRequest("debitAccount and creditAccount must differ")
	}
	startMonth := strings.TrimSpace(in.StartMonth)
	if _, err := parseYearMonth(startMonth); err != nil {
		return nil, zip.ErrBadRequest("startMonth must be YYYY-MM")
	}
	if in.Months < 1 || in.Months > maxScheduleMonths {
		return nil, zip.ErrBadRequest(fmt.Sprintf("months must be between 1 and %d", maxScheduleMonths))
	}
	if in.TotalCents < 0 || in.MonthlyCents < 0 {
		return nil, zip.ErrBadRequest("totalCents and monthlyCents must be non-negative")
	}
	totalCents, monthlyCents := in.TotalCents, in.MonthlyCents
	switch {
	case totalCents == 0 && monthlyCents == 0:
		return nil, zip.ErrBadRequest("totalCents or monthlyCents must be positive")
	case monthlyCents == 0:
		monthlyCents = totalCents / int64(in.Months)
		if monthlyCents <= 0 {
			return nil, zip.ErrBadRequest("totalCents must be at least months cents")
		}
	case totalCents == 0:
		totalCents = monthlyCents * int64(in.Months)
	default:
		if monthlyCents*int64(in.Months-1) >= totalCents {
			return nil, zip.ErrBadRequest("totalCents must exceed monthlyCents * (months - 1)")
		}
	}

	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = "sched_" + randomHex(8)
	}
	if err := dialect.Text(id, name, string(in.Kind), debitAcct, creditAcct, startMonth); err != nil {
		return nil, zip.ErrBadRequest("schedule contains invalid text")
	}

	sandbox := in.Sandbox || sandboxFrom(ctx)
	st, err := o.s.State.storeFor(org, sandbox)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
	}

	sched := Schedule{
		ID:            id,
		Name:          name,
		Kind:          in.Kind,
		DebitAccount:  debitAcct,
		CreditAccount: creditAcct,
		TotalCents:    totalCents,
		MonthlyCents:  monthlyCents,
		StartMonth:    startMonth,
		Months:        in.Months,
		PostedMonths:  0,
		Active:        true,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	created, err := st.insertSchedule(ctx, sched)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books schedule create failed")
	}
	if !created {
		e := zip.ErrConflict(fmt.Sprintf("schedule %q already exists", id))
		e.Code = "schedule_exists"
		return nil, e
	}
	if _, serr := o.s.State.shipLedger(org, sandbox); serr != nil {
		o.s.State.log.Warn("books durable sync degraded", "org", org, "sandbox", sandbox, "err", serr)
	}
	return &sched, nil
}

// RunSchedules evaluates every active schedule covering the requested YYYY-MM month and
// posts balanced monthly journal entries idempotently under sourceKind "schedule" and
// sourceId "<scheduleId>:<month>". Refuses 409 (`period_closed`) if the target month falls
// on or before a locked closed period.
//
// Example: {"month": "2026-03"}
func (o booksOps) runSchedules(ctx context.Context, in *RunSchedulesRequest) (*RunSchedulesResponse, error) {
	org, err := tenant(ctx, "run schedules")
	if err != nil {
		return nil, err
	}
	month := strings.TrimSpace(in.Month)
	if _, err := parseYearMonth(month); err != nil {
		return nil, zip.ErrBadRequest("month must be YYYY-MM")
	}
	sandbox := in.Sandbox || sandboxFrom(ctx)
	st, err := o.s.State.storeFor(org, sandbox)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
	}
	if err := st.checkPeriodOpen(ctx, month); err != nil {
		return nil, err
	}
	resp, err := st.runSchedulesForMonth(ctx, month)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books schedule run failed")
	}
	if resp.Posted > 0 {
		if _, serr := o.s.State.shipLedger(org, sandbox); serr != nil {
			o.s.State.log.Warn("books durable sync degraded", "org", org, "sandbox", sandbox, "err", serr)
		}
	}
	return &resp, nil
}

// ── 3. Agentic Month-End Close & Period-Lock Certificates ─────────────────────

// CloseCertificate is the immutable period-lock record persisted in closed_period once a
// month-end close succeeds, carrying a SHA-256 hash over P&L, Balance Sheet, and Trial Balance.
type CloseCertificate struct {
	// Period is the closed accounting month in YYYY-MM format.
	Period string `json:"period"`
	// ClosedAt is the RFC3339 UTC timestamp when the period was locked.
	ClosedAt string `json:"closedAt"`
	// ClosedBy identifies the validated user or org actor who executed the close.
	ClosedBy string `json:"closedBy"`
	// TrialBalanced proves TotalDebit == TotalCredit on the Trial Balance at close.
	TrialBalanced bool `json:"trialBalanced"`
	// EquationBalanced proves Assets == Liabilities + Equity on the Balance Sheet at close.
	EquationBalanced bool `json:"equationBalanced"`
	// UncategorizedCount is the count of unresolved 5900 uncategorized postings at close.
	UncategorizedCount int64 `json:"uncategorizedCount"`
	// UnreconciledCount is the count of unmatched bank inflows at close.
	UnreconciledCount int64 `json:"unreconciledCount"`
	// OpenInboxCount is the count of unsorted or draft inbox documents at close.
	OpenInboxCount int64 `json:"openInboxCount"`
	// CertificateHash is the deterministic SHA-256 hex digest over the period's Trial
	// Balance, P&L, and Balance Sheet.
	CertificateHash string `json:"certificateHash"`
}

// CloseReadinessIn is the GET /v1/finance/close query input.
type CloseReadinessIn struct {
	// Sandbox reads the org's SANDBOX ledger when it is exactly "true".
	Sandbox string `json:"sandbox"`
	// Period is the YYYY-MM accounting month to inspect. Defaults to the current UTC month.
	Period string `json:"period"`
}

// CloseReadiness is the live Agentic Month-End Close Readiness Checklist returned by
// GET /v1/finance/close.
type CloseReadiness struct {
	// Period is the YYYY-MM accounting month being evaluated.
	Period string `json:"period"`
	// From is the exclusive RFC3339 start of the period window.
	From string `json:"from"`
	// To is the inclusive RFC3339 end of the period window.
	To string `json:"to"`
	// TrialBalanced is true when Trial Balance TotalDebit == TotalCredit.
	TrialBalanced bool `json:"trialBalanced"`
	// EquationBalanced is true when Balance Sheet Assets == Liabilities + Equity.
	EquationBalanced bool `json:"equationBalanced"`
	// UncategorizedCount is the number of unresolved 5900 uncategorized expense postings
	// (zero once 5900 nets to zero).
	UncategorizedCount int64 `json:"uncategorizedCount"`
	// UncategorizedCents is the net debit balance remaining in account 5900 as of period end.
	UncategorizedCents int64 `json:"uncategorizedCents"`
	// UnreconciledCount is the number of unmatched bank transactions up to period end.
	UnreconciledCount int64 `json:"unreconciledCount"`
	// OpenInboxCount is the number of unsorted or draft documents still in the inbox.
	OpenInboxCount int64 `json:"openInboxCount"`
	// AnomalyCount is the number of active ledger anomalies flagged by the detector.
	AnomalyCount int `json:"anomalyCount"`
	// Anomalies lists the clarifying questions flagged over ledger entries up to period end.
	Anomalies []Question `json:"anomalies"`
	// SchedulesDue is the number of active schedules covering this period that have not
	// yet posted a voucher for this month.
	SchedulesDue int `json:"schedulesDue"`
	// Locked is true when this period (or a subsequent period) has already been closed.
	Locked bool `json:"locked"`
	// LockedThrough is the latest closed YYYY-MM period, empty when no period is closed.
	LockedThrough string `json:"lockedThrough,omitempty"`
	// Certificate holds the persisted SHA-256 close certificate if this exact period is closed.
	Certificate *CloseCertificate `json:"certificate,omitempty"`
	// ClosedPeriods lists all locked periods for the org, newest first.
	ClosedPeriods []CloseCertificate `json:"closedPeriods"`
	// Blockers lists every unresolved close check preventing a clean strict close.
	Blockers []string `json:"blockers"`
	// Ready is true when the ledger balances and zero close blockers remain.
	Ready bool `json:"ready"`
}

// ClosePeriodRequest is the POST /v1/finance/close request body.
type ClosePeriodRequest struct {
	// Sandbox closes the period on the org's sandbox ledger when true.
	Sandbox bool `json:"sandbox,omitempty"`
	// Period is the YYYY-MM accounting month to verify and lock.
	Period string `json:"period"`
	// RunSchedules automatically runs all due active schedules for Period before checking
	// close invariants and locking the period.
	RunSchedules bool `json:"runSchedules,omitempty"`
	// Strict refuses the close (409 close_blocked) when any non-balance blocker remains
	// (uncategorized 5900 balance, unreconciled bank txns, open inbox docs, unposted
	// schedules, or anomalies). Balance invariants always fail closed regardless of strict.
	Strict bool `json:"strict,omitempty"`
}

// ClosePeriodResponse is returned by POST /v1/finance/close after locking the period.
type ClosePeriodResponse struct {
	// Certificate is the persisted SHA-256 close certificate locking the period.
	Certificate CloseCertificate `json:"certificate"`
	// SchedulesPosted is the count of due schedule entries automatically posted when
	// runSchedules was requested.
	SchedulesPosted int `json:"schedulesPosted"`
	// TrialBalance is the verified Trial Balance hashed into the certificate.
	TrialBalance TrialBalance `json:"trialBalance"`
	// PnL is the verified accrual Profit & Loss hashed into the certificate.
	PnL PnL `json:"pnl"`
	// BalanceSheet is the verified Balance Sheet hashed into the certificate.
	BalanceSheet BalanceSheet `json:"balanceSheet"`
	// Blockers lists any non-fatal warnings present when closed with strict=false.
	Blockers []string `json:"blockers"`
}

// CloseReadiness computes the live Agentic Month-End Close Readiness Checklist for a
// YYYY-MM period: Trial Balance proof, Balance Sheet equation proof, 5900 Uncategorized
// balance and count, unreconciled bank transactions, open inbox documents, ledger
// anomalies, due active schedules, and current period-lock status.
//
// Example: {"period": "2026-03"}
func (o booksOps) closeReadiness(ctx context.Context, in *CloseReadinessIn) (*CloseReadiness, error) {
	st, err := o.ledger(ctx, in.Sandbox, "view close readiness")
	if err != nil {
		return nil, err
	}
	period := strings.TrimSpace(in.Period)
	if period == "" {
		period = time.Now().UTC().Format("2006-01")
	} else if _, err := parseYearMonth(period); err != nil {
		return nil, zip.ErrBadRequest("period must be YYYY-MM")
	}
	readiness, _, _, _, err := st.computeCloseReadiness(ctx, period)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books close readiness failed")
	}
	return &readiness, nil
}

// ClosePeriod executes the Agentic Month-End Close for a YYYY-MM period: optionally runs
// all due active schedules (`runSchedules: true`), verifies the Trial Balance and
// Balance Sheet accounting equation (always failing closed 409 if unbalanced, or 409
// `close_blocked` when `strict: true` and open blockers remain), locks the period in
// closed_period, ships the ledger, and returns the deterministic SHA-256 Close Certificate.
//
// Example: {"period": "2026-03", "runSchedules": true, "strict": true}
func (o booksOps) closePeriod(ctx context.Context, in *ClosePeriodRequest) (*ClosePeriodResponse, error) {
	org, err := tenant(ctx, "close an accounting period")
	if err != nil {
		return nil, err
	}
	period := strings.TrimSpace(in.Period)
	if _, err := parseYearMonth(period); err != nil {
		return nil, zip.ErrBadRequest("period must be YYYY-MM")
	}
	sandbox := in.Sandbox || sandboxFrom(ctx)
	st, err := o.s.State.storeFor(org, sandbox)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
	}

	if existing, ok, err := st.getClosedPeriod(ctx, period); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books close check failed")
	} else if ok {
		e := zip.ErrConflict(fmt.Sprintf("period %s is already closed (certificate %s)", period, existing.CertificateHash))
		e.Code = "period_already_closed"
		return nil, e.With(map[string]any{"period": period, "certificateHash": existing.CertificateHash})
	}
	if err := st.checkPeriodOpen(ctx, period); err != nil {
		return nil, err
	}

	schedulesPosted := 0
	if in.RunSchedules {
		runResp, err := st.runSchedulesForMonth(ctx, period)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "books schedule run during close failed")
		}
		schedulesPosted = runResp.Posted
	}

	readiness, tb, pnl, bs, err := st.computeCloseReadiness(ctx, period)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books close verification failed")
	}
	if !readiness.TrialBalanced || !readiness.EquationBalanced {
		e := zip.ErrConflict("cannot close period: ledger failed balance verification")
		e.Code = "ledger_unbalanced"
		return nil, e.With(map[string]any{
			"period":           period,
			"trialBalanced":    readiness.TrialBalanced,
			"equationBalanced": readiness.EquationBalanced,
		})
	}
	if in.Strict && len(readiness.Blockers) > 0 {
		e := zip.ErrConflict("cannot close period under strict mode: open close blockers remain")
		e.Code = "close_blocked"
		return nil, e.With(map[string]any{
			"period":   period,
			"blockers": readiness.Blockers,
		})
	}

	cert := CloseCertificate{
		Period:             period,
		ClosedAt:           time.Now().UTC().Format(time.RFC3339),
		ClosedBy:           actorOf(ctx, org),
		TrialBalanced:      readiness.TrialBalanced,
		EquationBalanced:   readiness.EquationBalanced,
		UncategorizedCount: readiness.UncategorizedCount,
		UnreconciledCount:  readiness.UnreconciledCount,
		OpenInboxCount:     readiness.OpenInboxCount,
		CertificateHash:    closeCertificateHash(period, tb, pnl, bs),
	}
	inserted, err := st.insertClosedPeriod(ctx, cert)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books close persist failed")
	}
	if !inserted {
		e := zip.ErrConflict(fmt.Sprintf("period %s is already closed", period))
		e.Code = "period_already_closed"
		return nil, e
	}
	if _, serr := o.s.State.shipLedger(org, sandbox); serr != nil {
		o.s.State.log.Warn("books durable sync degraded", "org", org, "sandbox", sandbox, "err", serr)
	}
	return &ClosePeriodResponse{
		Certificate:     cert,
		SchedulesPosted: schedulesPosted,
		TrialBalance:    tb,
		PnL:             pnl,
		BalanceSheet:    bs,
		Blockers:        readiness.Blockers,
	}, nil
}

// ── 4. Republic Reg CF Diligence Package ──────────────────────────────────────

// DiligenceIn is the GET /v1/finance/diligence query input.
type DiligenceIn struct {
	// Sandbox reads the org's SANDBOX ledger when it is exactly "true".
	Sandbox string `json:"sandbox"`
	// From is the optional RFC3339 exclusive start of the reporting window.
	From string `json:"from"`
	// To is the optional RFC3339 inclusive end of the reporting window and balance sheet date.
	To string `json:"to"`
	// Period is the optional YYYY-MM month to compute close readiness for (inferred from
	// To, latest closed period, or current UTC month when absent).
	Period string `json:"period"`
}

// CloseStatusSummary bundles the latest close certificate, full closed-period history,
// and live readiness checklist inside the diligence package.
type CloseStatusSummary struct {
	// LatestCertificate is the most recently locked period certificate, if any period is closed.
	LatestCertificate *CloseCertificate `json:"latestCertificate,omitempty"`
	// ClosedPeriods lists all locked period certificates for this org, newest first.
	ClosedPeriods []CloseCertificate `json:"closedPeriods"`
	// Readiness is the live Agentic Close Readiness Checklist for the diligence target period.
	Readiness CloseReadiness `json:"readiness"`
}

// DiligenceCrossCheck ties specific ledger accounts to a sibling Hanzo Cloud service
// (captable, dataroom, esign) for Form C / Republic Reg CF verification.
type DiligenceCrossCheck struct {
	// Domain names the sibling Hanzo Cloud subsystem ("captable", "dataroom", or "esign").
	Domain string `json:"domain"`
	// Title names the diligence tie-out check.
	Title string `json:"title"`
	// LedgerAccounts lists the chart-of-accounts numbers tied out by this check.
	LedgerAccounts []string `json:"ledgerAccounts"`
	// LedgerAmountCents is the aggregated natural-sign balance across those ledger accounts in cents.
	LedgerAmountCents int64 `json:"ledgerAmountCents"`
	// Endpoints lists the sibling Hanzo Cloud API endpoints that provide the matching evidence.
	Endpoints []string `json:"endpoints"`
	// Guidance explains how an AI bookkeeper, founder, or CPA verifies the tie-out.
	Guidance string `json:"guidance"`
}

// DiligencePackage is the atomic Republic Reg CF financial diligence bundle returned by
// GET /v1/finance/diligence.
type DiligencePackage struct {
	// Org is the validated organisation slug whose books were packaged.
	Org string `json:"org"`
	// From is the exclusive RFC3339 start of the reporting window, absent for all time.
	From string `json:"from,omitempty"`
	// To is the inclusive RFC3339 end of the reporting window, absent for up to now.
	To string `json:"to,omitempty"`
	// GeneratedAt is the RFC3339 UTC timestamp when this package was assembled.
	GeneratedAt string `json:"generatedAt"`
	// PackageHash is the deterministic SHA-256 hex digest over the financial statements,
	// metrics, GL audit digest, and latest close certificate in this package.
	PackageHash string `json:"packageHash"`
	// TrialBalance is the complete Trial Balance with its TotalDebit == TotalCredit proof.
	TrialBalance TrialBalance `json:"trialBalance"`
	// PnL is the accrual Profit & Loss statement over (from, to].
	PnL PnL `json:"pnl"`
	// BalanceSheet is the point-in-time Balance Sheet as of To with Assets == Liabilities + Equity.
	BalanceSheet BalanceSheet `json:"balanceSheet"`
	// Metrics is the deterministic SaaS metrics snapshot (MRR, ARR, burn, runway, cash, deferred revenue).
	Metrics MetricsResponse `json:"metrics"`
	// AssetRegister lists every asset account line (including contra-asset 1510 accumulated depreciation).
	AssetRegister []BalanceLine `json:"assetRegister"`
	// LiabilityRegister lists every liability account line (including 2000 deferred revenue, 2400 notes, 2500 SAFEs).
	LiabilityRegister []BalanceLine `json:"liabilityRegister"`
	// EquityRegister lists every equity line (including 3000 equity, 3100 APIC, and derived retained earnings).
	EquityRegister []BalanceLine `json:"equityRegister"`
	// CloseStatus summarizes the org's locked close certificates and live close readiness checklist.
	CloseStatus CloseStatusSummary `json:"closeStatus"`
	// GLCount is the total number of immutable GL Entry rows in the audit trail up to To.
	GLCount int64 `json:"glCount"`
	// GLHash is the SHA-256 hex digest over every GL Entry row ordered by id ascending.
	GLHash string `json:"glHash"`
	// CrossChecks provides structured reconciliation guidance and API endpoints tying
	// the ledger to /v1/captable, /v1/dataroom, and /v1/esign.
	CrossChecks []DiligenceCrossCheck `json:"crossChecks"`
}

// DiligencePackage assembles a single atomic Republic Reg CF financial diligence bundle
// over the caller's own ledger: Trial Balance, accrual P&L, Balance Sheet, deterministic
// SaaS metrics, Asset/Liability/Equity registers, Month-End Close status & certificate,
// full GL audit-trail count and SHA-256 digest, a deterministic packageHash, and
// structured cross-checks tying ledger balances to /v1/captable, /v1/dataroom, and /v1/esign.
//
// Example: {"from": "2026-01-01T00:00:00Z", "to": "2026-03-31T23:59:59Z"}
func (o booksOps) diligencePackage(ctx context.Context, in *DiligenceIn) (*DiligencePackage, error) {
	org, err := tenant(ctx, "export diligence package")
	if err != nil {
		return nil, err
	}
	period := strings.TrimSpace(in.Period)
	if period != "" {
		if _, err := parseYearMonth(period); err != nil {
			return nil, zip.ErrBadRequest("period must be YYYY-MM")
		}
	}
	st, err := o.s.State.storeFor(org, sandboxOf(in.Sandbox))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
	}
	pkg, err := st.buildDiligencePackage(ctx, org, in.From, in.To, period)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books diligence failed")
	}
	return &pkg, nil
}

// ── Store & Domain Helpers ────────────────────────────────────────────────────

func (s *store) insertSchedule(ctx context.Context, sc Schedule) (bool, error) {
	active := int64(0)
	if sc.Active {
		active = 1
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO schedule (id, name, kind, debit_account, credit_account, total_cents, monthly_cents, start_month, months, posted_months, active, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		 ON CONFLICT(id) DO NOTHING`,
		sc.ID, sc.Name, string(sc.Kind), sc.DebitAccount, sc.CreditAccount,
		sc.TotalCents, sc.MonthlyCents, sc.StartMonth, sc.Months, sc.PostedMonths, active, sc.CreatedAt)
	if err != nil {
		return false, fmt.Errorf("books insertSchedule: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("books insertSchedule rowsAffected: %w", err)
	}
	return n > 0, nil
}

func (s *store) listSchedules(ctx context.Context) ([]Schedule, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, kind, debit_account, credit_account, total_cents, monthly_cents, start_month, months, posted_months, active, created_at
		 FROM schedule ORDER BY start_month ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("books listSchedules: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Schedule{}
	for rows.Next() {
		var sc Schedule
		var kind string
		var active int64
		if err := rows.Scan(&sc.ID, &sc.Name, &kind, &sc.DebitAccount, &sc.CreditAccount,
			&sc.TotalCents, &sc.MonthlyCents, &sc.StartMonth, &sc.Months, &sc.PostedMonths, &active, &sc.CreatedAt); err != nil {
			return nil, err
		}
		sc.Kind = ScheduleKind(kind)
		sc.Active = active != 0
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *store) countSchedulePosted(ctx context.Context, schedID string) (int, error) {
	lo := schedID + ":"
	hi := schedID + ";" // ASCII ';' == ':' + 1 — exact prefix range without LIKE escaping
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM voucher WHERE source_kind = $1 AND source_id >= $2 AND source_id < $3`,
		scheduleSourceKind, lo, hi).Scan(&n); err != nil {
		return 0, fmt.Errorf("books countSchedulePosted: %w", err)
	}
	return n, nil
}

func (s *store) scheduleVoucherExists(ctx context.Context, sourceID string) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM voucher WHERE source_kind = $1 AND source_id = $2`,
		scheduleSourceKind, sourceID).Scan(&n); err != nil {
		return false, fmt.Errorf("books scheduleVoucherExists: %w", err)
	}
	return n > 0, nil
}

func (s *store) updateScheduleProgress(ctx context.Context, schedID string, postedMonths int, active bool) error {
	a := int64(0)
	if active {
		a = 1
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE schedule SET posted_months = $1, active = $2 WHERE id = $3`,
		postedMonths, a, schedID)
	if err != nil {
		return fmt.Errorf("books updateScheduleProgress: %w", err)
	}
	return nil
}

func (s *store) runSchedulesForMonth(ctx context.Context, month string) (RunSchedulesResponse, error) {
	schedules, err := s.listSchedules(ctx)
	if err != nil {
		return RunSchedulesResponse{}, err
	}
	postingAt, err := monthEndRFC3339(month)
	if err != nil {
		return RunSchedulesResponse{}, err
	}
	resp := RunSchedulesResponse{
		Month:   month,
		Entries: []ScheduleRunEntry{},
	}
	for _, sc := range schedules {
		if !sc.Active {
			continue
		}
		offset, err := monthDiff(sc.StartMonth, month)
		if err != nil || offset < 0 || offset >= sc.Months {
			continue
		}
		amt := scheduleAmountForMonth(sc, offset)
		sourceID := sc.ID + ":" + month
		memo := fmt.Sprintf("%s (%s %s, month %d/%d)", sc.Name, sc.Kind, month, offset+1, sc.Months)
		posted, err := s.post(ctx, Voucher{
			SourceKind:  scheduleSourceKind,
			SourceID:    sourceID,
			PostingAt:   postingAt,
			Description: memo,
			Legs: []Leg{
				{Account: sc.DebitAccount, Debit: amt},
				{Account: sc.CreditAccount, Credit: amt},
			},
		}, 0)
		if err != nil {
			return RunSchedulesResponse{}, err
		}
		if posted {
			resp.Posted++
			resp.TotalCents += amt
			cnt, err := s.countSchedulePosted(ctx, sc.ID)
			if err != nil {
				return RunSchedulesResponse{}, err
			}
			if err := s.updateScheduleProgress(ctx, sc.ID, cnt, cnt < sc.Months); err != nil {
				return RunSchedulesResponse{}, err
			}
		} else {
			resp.Skipped++
		}
		resp.Entries = append(resp.Entries, ScheduleRunEntry{
			ScheduleID:  sc.ID,
			Name:        sc.Name,
			SourceID:    sourceID,
			AmountCents: amt,
			Posted:      posted,
		})
	}
	return resp, nil
}

func (s *store) maxClosedPeriod(ctx context.Context) (string, error) {
	var p sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(period) FROM closed_period`).Scan(&p); err != nil {
		return "", fmt.Errorf("books maxClosedPeriod: %w", err)
	}
	return p.String, nil
}

func (s *store) checkPeriodOpen(ctx context.Context, period string) error {
	maxClosed, err := s.maxClosedPeriod(ctx)
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "books period lock check failed")
	}
	if maxClosed != "" && period <= maxClosed {
		e := zip.ErrConflict(fmt.Sprintf("period %s is closed (locked through %s)", period, maxClosed))
		e.Code = "period_closed"
		return e.With(map[string]any{"period": period, "lockedThrough": maxClosed})
	}
	return nil
}

func (s *store) insertClosedPeriod(ctx context.Context, c CloseCertificate) (bool, error) {
	tb, eq := int64(0), int64(0)
	if c.TrialBalanced {
		tb = 1
	}
	if c.EquationBalanced {
		eq = 1
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO closed_period (period, closed_at, closed_by, trial_balanced, equation_balanced, uncategorized_count, unreconciled_count, open_inbox_count, certificate_hash)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		 ON CONFLICT(period) DO NOTHING`,
		c.Period, c.ClosedAt, c.ClosedBy, tb, eq,
		c.UncategorizedCount, c.UnreconciledCount, c.OpenInboxCount, c.CertificateHash)
	if err != nil {
		return false, fmt.Errorf("books insertClosedPeriod: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("books insertClosedPeriod rowsAffected: %w", err)
	}
	return n > 0, nil
}

func (s *store) getClosedPeriod(ctx context.Context, period string) (CloseCertificate, bool, error) {
	var c CloseCertificate
	var tb, eq int64
	err := s.db.QueryRowContext(ctx,
		`SELECT period, closed_at, closed_by, trial_balanced, equation_balanced, uncategorized_count, unreconciled_count, open_inbox_count, certificate_hash
		 FROM closed_period WHERE period = $1`, period).
		Scan(&c.Period, &c.ClosedAt, &c.ClosedBy, &tb, &eq, &c.UncategorizedCount, &c.UnreconciledCount, &c.OpenInboxCount, &c.CertificateHash)
	if errors.Is(err, sql.ErrNoRows) {
		return CloseCertificate{}, false, nil
	}
	if err != nil {
		return CloseCertificate{}, false, fmt.Errorf("books getClosedPeriod: %w", err)
	}
	c.TrialBalanced = tb != 0
	c.EquationBalanced = eq != 0
	return c, true, nil
}

func (s *store) listClosedPeriods(ctx context.Context) ([]CloseCertificate, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT period, closed_at, closed_by, trial_balanced, equation_balanced, uncategorized_count, unreconciled_count, open_inbox_count, certificate_hash
		 FROM closed_period ORDER BY period DESC`)
	if err != nil {
		return nil, fmt.Errorf("books listClosedPeriods: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []CloseCertificate{}
	for rows.Next() {
		var c CloseCertificate
		var tb, eq int64
		if err := rows.Scan(&c.Period, &c.ClosedAt, &c.ClosedBy, &tb, &eq,
			&c.UncategorizedCount, &c.UnreconciledCount, &c.OpenInboxCount, &c.CertificateHash); err != nil {
			return nil, err
		}
		c.TrialBalanced = tb != 0
		c.EquationBalanced = eq != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *store) uncategorizedStats(ctx context.Context, asOf string) (count, netCents int64, err error) {
	var debitRows int64
	if asOf != "" {
		err = s.db.QueryRowContext(ctx,
			`SELECT CAST(COALESCE(SUM(CASE WHEN debit > 0 THEN 1 ELSE 0 END), 0) AS BIGINT),
			        CAST(COALESCE(SUM(debit - credit), 0) AS BIGINT)
			 FROM gl_entry WHERE account = $1 AND posting_at <= $2`,
			UncategorizedExpense, asOf).Scan(&debitRows, &netCents)
	} else {
		err = s.db.QueryRowContext(ctx,
			`SELECT CAST(COALESCE(SUM(CASE WHEN debit > 0 THEN 1 ELSE 0 END), 0) AS BIGINT),
			        CAST(COALESCE(SUM(debit - credit), 0) AS BIGINT)
			 FROM gl_entry WHERE account = $1`,
			UncategorizedExpense).Scan(&debitRows, &netCents)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("books uncategorizedStats: %w", err)
	}
	if netCents == 0 {
		return 0, 0, nil
	}
	if debitRows == 0 {
		debitRows = 1
	}
	return debitRows, netCents, nil
}

func (s *store) unreconciledCount(ctx context.Context, asOf string) (int64, error) {
	var n int64
	var err error
	if asOf != "" {
		err = s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM bank_txn WHERE status = $1 AND posted_at <= $2`,
			statusUnmatched, asOf).Scan(&n)
	} else {
		err = s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM bank_txn WHERE status = $1`, statusUnmatched).Scan(&n)
	}
	if err != nil {
		return 0, fmt.Errorf("books unreconciledCount: %w", err)
	}
	return n, nil
}

func (s *store) openInboxCount(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM books_inbox WHERE status IN ($1, $2)`,
		inboxUnsorted, inboxDraft).Scan(&n); err != nil {
		return 0, fmt.Errorf("books openInboxCount: %w", err)
	}
	return n, nil
}

func (s *store) listGLUpTo(ctx context.Context, asOf string, limit int) ([]GLRow, error) {
	if limit <= 0 || limit > 5000 {
		limit = scanRows
	}
	var rows *sql.Rows
	var err error
	if asOf != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, posting_at, account, debit, credit, against, source_kind, source_id, remarks
			 FROM gl_entry WHERE posting_at <= $1 ORDER BY id DESC LIMIT $2`, asOf, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, posting_at, account, debit, credit, against, source_kind, source_id, remarks
			 FROM gl_entry ORDER BY id DESC LIMIT $1`, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("books listGLUpTo: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []GLRow{}
	for rows.Next() {
		var r GLRow
		if err := rows.Scan(&r.ID, &r.PostingAt, &r.Account, &r.Debit, &r.Credit, &r.Against, &r.SourceKind, &r.SourceID, &r.Remarks); err != nil {
			return nil, err
		}
		leg := s.fields.Row("gl_entry", r.SourceKind, r.SourceID, r.Account)
		r.Remarks = leg.Open("remarks", r.Remarks)
		if err := leg.Err(); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *store) countSchedulesDue(ctx context.Context, period string) (int, error) {
	schedules, err := s.listSchedules(ctx)
	if err != nil {
		return 0, err
	}
	due := 0
	for _, sc := range schedules {
		if !sc.Active {
			continue
		}
		offset, err := monthDiff(sc.StartMonth, period)
		if err != nil || offset < 0 || offset >= sc.Months {
			continue
		}
		exists, err := s.scheduleVoucherExists(ctx, sc.ID+":"+period)
		if err != nil {
			return 0, err
		}
		if !exists {
			due++
		}
	}
	return due, nil
}

func (s *store) computeCloseReadiness(ctx context.Context, period string) (CloseReadiness, TrialBalance, PnL, BalanceSheet, error) {
	from, err := prevMonthEndRFC3339(period)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	to, err := monthEndRFC3339(period)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	tb, err := trialBalance(ctx, s, from, to)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	pnl, err := profitAndLoss(ctx, s, from, to)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	bs, err := balanceSheet(ctx, s, to)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	uncatCount, uncatCents, err := s.uncategorizedStats(ctx, to)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	unrecCount, err := s.unreconciledCount(ctx, to)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	inboxCount, err := s.openInboxCount(ctx)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	glRows, err := s.listGLUpTo(ctx, to, scanRows)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	anomalies := detectQuestions(glRows)
	due, err := s.countSchedulesDue(ctx, period)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	closedPeriods, err := s.listClosedPeriods(ctx)
	if err != nil {
		return CloseReadiness{}, TrialBalance{}, PnL{}, BalanceSheet{}, err
	}
	var cert *CloseCertificate
	lockedThrough := ""
	if len(closedPeriods) > 0 {
		lockedThrough = closedPeriods[0].Period
		for i := range closedPeriods {
			if closedPeriods[i].Period == period {
				c := closedPeriods[i]
				cert = &c
				break
			}
		}
	}
	locked := lockedThrough != "" && period <= lockedThrough

	blockers := []string{}
	if !tb.Balanced {
		blockers = append(blockers, fmt.Sprintf("trial balance out of balance (debit=%d credit=%d)", tb.TotalDebit, tb.TotalCredit))
	}
	if !bs.Balanced {
		blockers = append(blockers, fmt.Sprintf("balance sheet equation does not balance (assets=%d liabilities=%d equity=%d)", bs.TotalAssets, bs.TotalLiabilities, bs.TotalEquity))
	}
	if uncatCount > 0 {
		blockers = append(blockers, fmt.Sprintf("account 5900 uncategorized expense has %s across %d posting(s)", formatUSD(uncatCents), uncatCount))
	}
	if unrecCount > 0 {
		blockers = append(blockers, fmt.Sprintf("%d unreconciled bank transaction(s) awaiting review", unrecCount))
	}
	if inboxCount > 0 {
		blockers = append(blockers, fmt.Sprintf("%d open inbox document(s) not yet booked", inboxCount))
	}
	if due > 0 {
		blockers = append(blockers, fmt.Sprintf("%d active schedule(s) due for %s", due, period))
	}
	if len(anomalies) > 0 {
		blockers = append(blockers, fmt.Sprintf("%d ledger anomal(ies) flagged for review", len(anomalies)))
	}

	readiness := CloseReadiness{
		Period:             period,
		From:               from,
		To:                 to,
		TrialBalanced:      tb.Balanced,
		EquationBalanced:   bs.Balanced,
		UncategorizedCount: uncatCount,
		UncategorizedCents: uncatCents,
		UnreconciledCount:  unrecCount,
		OpenInboxCount:     inboxCount,
		AnomalyCount:       len(anomalies),
		Anomalies:          anomalies,
		SchedulesDue:       due,
		Locked:             locked,
		LockedThrough:      lockedThrough,
		Certificate:        cert,
		ClosedPeriods:      closedPeriods,
		Blockers:           blockers,
		Ready:              tb.Balanced && bs.Balanced && len(blockers) == 0,
	}
	return readiness, tb, pnl, bs, nil
}

func (s *store) glAuditDigest(ctx context.Context, asOf string) (count int64, hash string, err error) {
	var rows *sql.Rows
	if asOf != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, posting_at, account, debit, credit, source_kind, source_id
			 FROM gl_entry WHERE posting_at <= $1 ORDER BY id ASC`, asOf)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, posting_at, account, debit, credit, source_kind, source_id
			 FROM gl_entry ORDER BY id ASC`)
	}
	if err != nil {
		return 0, "", fmt.Errorf("books glAuditDigest: %w", err)
	}
	defer func() { _ = rows.Close() }()
	h := sha256.New()
	for rows.Next() {
		var id, debit, credit int64
		var postingAt, account, sourceKind, sourceID string
		if err := rows.Scan(&id, &postingAt, &account, &debit, &credit, &sourceKind, &sourceID); err != nil {
			return 0, "", err
		}
		count++
		_, _ = fmt.Fprintf(h, "%d|%s|%s|%d|%d|%s|%s\n", id, postingAt, account, debit, credit, sourceKind, sourceID)
	}
	if err := rows.Err(); err != nil {
		return 0, "", err
	}
	return count, hex.EncodeToString(h.Sum(nil)), nil
}

func (s *store) buildDiligencePackage(ctx context.Context, org, from, to, period string) (DiligencePackage, error) {
	tb, err := trialBalance(ctx, s, from, to)
	if err != nil {
		return DiligencePackage{}, err
	}
	pnl, err := profitAndLoss(ctx, s, from, to)
	if err != nil {
		return DiligencePackage{}, err
	}
	bs, err := balanceSheet(ctx, s, to)
	if err != nil {
		return DiligencePackage{}, err
	}
	m, err := computeMetrics(ctx, s, from, to)
	if err != nil {
		return DiligencePackage{}, err
	}
	metricsResp := metricsResponseOf(m)

	glCount, glHash, err := s.glAuditDigest(ctx, to)
	if err != nil {
		return DiligencePackage{}, err
	}

	closedPeriods, err := s.listClosedPeriods(ctx)
	if err != nil {
		return DiligencePackage{}, err
	}
	var latestCert *CloseCertificate
	if len(closedPeriods) > 0 {
		c := closedPeriods[0]
		latestCert = &c
	}

	targetPeriod := period
	if targetPeriod == "" {
		if t, err := time.Parse(time.RFC3339, to); err == nil {
			targetPeriod = t.UTC().Format("2006-01")
		} else if latestCert != nil {
			targetPeriod = latestCert.Period
		} else {
			targetPeriod = time.Now().UTC().Format("2006-01")
		}
	}
	readiness, _, _, _, err := s.computeCloseReadiness(ctx, targetPeriod)
	if err != nil {
		return DiligencePackage{}, err
	}

	assetReg := append([]BalanceLine{}, bs.Assets...)
	liabReg := append([]BalanceLine{}, bs.Liabilities...)
	eqReg := append([]BalanceLine{}, bs.Equity...)

	balByAcct := map[string]int64{}
	for _, l := range bs.Assets {
		if l.Account != "" {
			balByAcct[l.Account] = l.Amount
		}
	}
	for _, l := range bs.Liabilities {
		if l.Account != "" {
			balByAcct[l.Account] = l.Amount
		}
	}
	for _, l := range bs.Equity {
		if l.Account != "" {
			balByAcct[l.Account] = l.Amount
		}
	}

	crossChecks := []DiligenceCrossCheck{
		{
			Domain:            "captable",
			Title:             "SAFE & Convertible Note Tie-Out",
			LedgerAccounts:    []string{SAFELiabilities, NotesPayable},
			LedgerAmountCents: balByAcct[SAFELiabilities] + balByAcct[NotesPayable],
			Endpoints:         []string{"GET /v1/captable/safes", "GET /v1/captable/convertibles", "GET /v1/captable/summary"},
			Guidance:          "Reconcile active SAFE principal and convertible note principal + accrued interest in /v1/captable/safes and /v1/captable/convertibles to ledger accounts 2500 (SAFE / convertible notes) and 2400 (Notes payable).",
		},
		{
			Domain:            "captable",
			Title:             "Equity & Additional Paid-In Capital Tie-Out",
			LedgerAccounts:    []string{OwnerEquity, AdditionalPaidInCapital},
			LedgerAmountCents: balByAcct[OwnerEquity] + balByAcct[AdditionalPaidInCapital],
			Endpoints:         []string{"GET /v1/captable/shares", "GET /v1/captable/classes", "GET /v1/captable/rounds", "GET /v1/captable/investments"},
			Guidance:          "Verify issued share consideration and closed round proceeds in /v1/captable/rounds and /v1/captable/investments match ledger accounts 3000 (Equity) and 3100 (Additional paid-in capital).",
		},
		{
			Domain:            "dataroom",
			Title:             "Reg CF Form C Financial Evidence & Close Certificate",
			LedgerAccounts:    []string{Bank, PrepaidExpenses, FixedAssets, AccumDepreciation, CustomerWallet},
			LedgerAmountCents: bs.TotalAssets,
			Endpoints:         []string{"GET /v1/dataroom/datarooms", "GET /v1/dataroom/documents", "POST /v1/dataroom/trust/artifacts"},
			Guidance:          "Archive the locked period close certificate hash, GAAP statements, bank statements, and CPA review/audit letter in /v1/dataroom/documents and publish diligence artifacts via /v1/dataroom/trust/artifacts.",
		},
		{
			Domain:            "esign",
			Title:             "Executed Financing Instruments & Board Consents",
			LedgerAccounts:    []string{SAFELiabilities, NotesPayable, OwnerEquity, AdditionalPaidInCapital},
			LedgerAmountCents: balByAcct[SAFELiabilities] + balByAcct[NotesPayable] + balByAcct[OwnerEquity] + balByAcct[AdditionalPaidInCapital],
			Endpoints:         []string{"GET /v1/esign/documents", "GET /v1/esign/documents/:id/audit"},
			Guidance:          "Confirm every SAFE, promissory note, stock purchase agreement, and board consent authorizing the Republic Reg CF offering has a fully executed audit trail in /v1/esign/documents.",
		},
	}

	pkg := DiligencePackage{
		Org:               org,
		From:              from,
		To:                to,
		GeneratedAt:       time.Now().UTC().Format(time.RFC3339),
		TrialBalance:      tb,
		PnL:               pnl,
		BalanceSheet:      bs,
		Metrics:           metricsResp,
		AssetRegister:     assetReg,
		LiabilityRegister: liabReg,
		EquityRegister:    eqReg,
		CloseStatus: CloseStatusSummary{
			LatestCertificate: latestCert,
			ClosedPeriods:     closedPeriods,
			Readiness:         readiness,
		},
		GLCount:     glCount,
		GLHash:      glHash,
		CrossChecks: crossChecks,
	}
	pkg.PackageHash = diligencePackageHash(pkg)
	return pkg, nil
}

// ── Pure Deterministic Helpers ────────────────────────────────────────────────

func closeCertificateHash(period string, tb TrialBalance, pnl PnL, bs BalanceSheet) string {
	payload := struct {
		Period       string       `json:"period"`
		TrialBalance TrialBalance `json:"trialBalance"`
		PnL          PnL          `json:"pnl"`
		BalanceSheet BalanceSheet `json:"balanceSheet"`
	}{
		Period:       period,
		TrialBalance: tb,
		PnL:          pnl,
		BalanceSheet: bs,
	}
	b, _ := json.Marshal(payload)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func diligencePackageHash(pkg DiligencePackage) string {
	payload := struct {
		Org               string            `json:"org"`
		From              string            `json:"from,omitempty"`
		To                string            `json:"to,omitempty"`
		TrialBalance      TrialBalance      `json:"trialBalance"`
		PnL               PnL               `json:"pnl"`
		BalanceSheet      BalanceSheet      `json:"balanceSheet"`
		Metrics           MetricsResponse   `json:"metrics"`
		GLCount           int64             `json:"glCount"`
		GLHash            string            `json:"glHash"`
		LatestCertificate *CloseCertificate `json:"latestCertificate,omitempty"`
	}{
		Org:               pkg.Org,
		From:              pkg.From,
		To:                pkg.To,
		TrialBalance:      pkg.TrialBalance,
		PnL:               pkg.PnL,
		BalanceSheet:      pkg.BalanceSheet,
		Metrics:           pkg.Metrics,
		GLCount:           pkg.GLCount,
		GLHash:            pkg.GLHash,
		LatestCertificate: pkg.CloseStatus.LatestCertificate,
	}
	b, _ := json.Marshal(payload)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func scheduleAmountForMonth(sc Schedule, offset int) int64 {
	if offset == sc.Months-1 {
		rem := sc.TotalCents - sc.MonthlyCents*int64(sc.Months-1)
		if rem > 0 {
			return rem
		}
	}
	return sc.MonthlyCents
}

func normalizeEffectiveAt(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Now().UTC().Format(time.RFC3339), nil
	}
	if len(s) == 10 {
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			return "", fmt.Errorf("effectiveAt must be RFC3339 or YYYY-MM-DD")
		}
		return t.UTC().Format(time.RFC3339), nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return "", fmt.Errorf("effectiveAt must be RFC3339 or YYYY-MM-DD")
	}
	return t.UTC().Format(time.RFC3339), nil
}

func parseYearMonth(s string) (time.Time, error) {
	if len(s) != 7 || s[4] != '-' {
		return time.Time{}, fmt.Errorf("invalid YYYY-MM %q", s)
	}
	t, err := time.Parse("2006-01", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid YYYY-MM %q", s)
	}
	return t.UTC(), nil
}

func monthDiff(startMonth, targetMonth string) (int, error) {
	s, err := parseYearMonth(startMonth)
	if err != nil {
		return 0, err
	}
	t, err := parseYearMonth(targetMonth)
	if err != nil {
		return 0, err
	}
	return (t.Year()-s.Year())*12 + int(t.Month()-s.Month()), nil
}

func monthEndRFC3339(ym string) (string, error) {
	t, err := parseYearMonth(ym)
	if err != nil {
		return "", err
	}
	return t.AddDate(0, 1, 0).Add(-time.Second).UTC().Format(time.RFC3339), nil
}

func prevMonthEndRFC3339(ym string) (string, error) {
	t, err := parseYearMonth(ym)
	if err != nil {
		return "", err
	}
	return t.Add(-time.Second).UTC().Format(time.RFC3339), nil
}

func actorOf(ctx context.Context, fallback string) string {
	if u := strings.TrimSpace(zip.CallerOf(ctx).User); u != "" {
		return u
	}
	if c, ok := cloud.Request(ctx); ok {
		if u := strings.TrimSpace(c.User()); u != "" {
			return u
		}
	}
	return fallback
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
