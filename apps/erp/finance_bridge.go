package erp

import (
	"context"
	"math"
	"strings"
	"sync"

	"hanzo.ai/cloud/apps/framework"
)

// finance_bridge.go — zero-cycle in-process bridge from ERP GL postings into Hanzo's
// canonical GAAP double-entry ledger (/v1/finance, apps/books).
//
// When apps/books mounts (books.Use), it registers a FinanceSink via SetFinanceSink.
// Every submitted ERP voucher (datacenter-build, gpu-acquisition, compute-cycle, invoice,
// payment, journal) and every cancel reversal then mirrors its balanced GAAP journal entry
// atomically into /v1/finance under sourceKind="erp" with deterministic idempotency key
// "<voucher_no>-<kind>" — unifying operational ERP and GAAP financial statements with
// zero duplicate books and zero import cycles.
//
// When no sink is registered (e.g. standalone framework tests), mirrorToFinance is a no-op
// and ERP continues posting to its own immutable erp.gl-entry DocType.

// FinanceLeg is one debit or credit side forwarded to /v1/finance in exact integer cents.
type FinanceLeg struct {
	Account     string
	DebitCents  int64
	CreditCents int64
	Party       string
}

// FinancePosting is one balanced double-entry voucher emitted by an ERP lifecycle hook.
type FinancePosting struct {
	Org         string
	Entity      string
	SourceID    string
	VoucherType string
	VoucherNo   string
	PostingDate string
	Description string
	Legs        []FinanceLeg
}

// FinanceSink receives balanced GAAP postings from ERP submit/cancel hooks.
type FinanceSink func(ctx context.Context, p FinancePosting) error

var (
	financeSinkMu sync.RWMutex
	financeSink   FinanceSink
)

// SetFinanceSink wires (or clears, when fn == nil) the process-wide /v1/finance mirror.
func SetFinanceSink(fn FinanceSink) {
	financeSinkMu.Lock()
	financeSink = fn
	financeSinkMu.Unlock()
}

func currentFinanceSink() FinanceSink {
	financeSinkMu.RLock()
	fn := financeSink
	financeSinkMu.RUnlock()
	return fn
}

// mirrorToFinance translates ERP glLegs into exact integer-cent GAAP FinanceLegs and
// forwards them to the registered /v1/finance sink. Custom non-GAAP account names that
// have no mapping in the canonical chart of accounts are skipped cleanly so legacy
// ad-hoc ERP journal entries never fail submit.
func mirrorToFinance(ctx context.Context, ev *framework.Event, date string, legs []glLeg, kind string) error {
	sink := currentFinanceSink()
	if sink == nil || len(legs) == 0 {
		return nil
	}
	fLegs := make([]FinanceLeg, 0, len(legs))
	var sumDebit, sumCredit int64
	for _, l := range legs {
		acct, ok := resolveGAAPAccount(l.account)
		if !ok {
			return nil // ad-hoc org account outside the canonical GAAP chart
		}
		d := int64(math.Round(l.debit * 100))
		c := int64(math.Round(l.credit * 100))
		if d == 0 && c == 0 {
			continue
		}
		sumDebit += d
		sumCredit += c
		fLegs = append(fLegs, FinanceLeg{
			Account:     acct,
			DebitCents:  d,
			CreditCents: c,
			Party:       l.party,
		})
	}
	if len(fLegs) < 2 || sumDebit == 0 || sumDebit != sumCredit {
		return nil
	}
	desc := legs[0].remarks
	if desc == "" {
		desc = ev.DocType.String() + " " + ev.Doc.Name
	}
	return sink(ctx, FinancePosting{
		Org:         ev.Org,
		Entity:      strings.TrimSpace(toStr(ev.Doc.Data["entity"])),
		SourceID:    ev.Doc.Name + "-" + kind,
		VoucherType: ev.DocType.String(),
		VoucherNo:   ev.Doc.Name,
		PostingDate: date,
		Description: desc,
		Legs:        fLegs,
	})
}

// resolveGAAPAccount maps an ERP account name or 4-digit code to Hanzo's canonical
// /v1/finance chart of accounts (apps/books/coa.go).
func resolveGAAPAccount(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	switch s {
	case "1000", "1010", "1200", "1300", "1500", "1510",
		"2000", "2001", "2100", "2200", "2300", "2400", "2500",
		"3000", "3100", "3900",
		"4000", "4100", "4200",
		"5000", "5100", "5200", "5300", "5400", "5500", "5600", "5700", "5800", "5850", "5860", "5900":
		return s, true
	}
	switch strings.ToLower(s) {
	case "cash", "bank", "checking", "operating cash":
		return "1000", true
	case "debtors", "accounts receivable", "ar", "receivable":
		return "1200", true
	case "prepaid", "prepaid expenses":
		return "1300", true
	case "fixed assets", "gpu hardware", "equipment", "datacenter capex":
		return "1500", true
	case "accumulated depreciation", "accum depreciation":
		return "1510", true
	case "customer wallet", "deferred revenue", "prepaid credits":
		return "2000", true
	case "creditors", "accounts payable", "ap", "vendor payable":
		return "2001", true
	case "accrued infra", "accrued infrastructure":
		return "2300", true
	case "notes payable", "equipment financing", "debt":
		return "2400", true
	case "safe", "safe liabilities", "convertible notes":
		return "2500", true
	case "ai usage revenue", "compute revenue", "usage revenue":
		return "4000", true
	case "mrr", "recurring revenue", "reserved cluster":
		return "4100", true
	case "sales", "sales-income", "product revenue", "hardware sales":
		return "4200", true
	case "cloud cogs", "gpu cogs", "compute cogs", "cogs":
		return "5000", true
	case "services", "professional services":
		return "5800", true
	case "depreciation", "depreciation expense":
		return "5860", true
	default:
		return "", false
	}
}
