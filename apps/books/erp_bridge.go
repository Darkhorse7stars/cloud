package books

import (
	"context"
	"fmt"
	"strings"

	"hanzo.ai/cloud/apps/erp"
)

// erp_bridge.go — wires the native Go ERP (/v1/framework module=erp) directly into
// Hanzo's canonical GAAP double-entry ledger (/v1/finance). Every submitted or
// cancelled ERP voucher (datacenter-build, gpu-acquisition, compute-cycle, invoice,
// payment, journal) automatically posts an idempotent balanced voucher under
// sourceKind="erp" to the matching org + optional legal entity ledger, and ships
// durably — unifying operations and GAAP financial statements with one source of truth.

const erpSourceKind = "erp"

// postERP is the erp.FinanceSink registered by books.Use and cleared on Shutdown.
func (s *state) postERP(ctx context.Context, p erp.FinancePosting) error {
	if s == nil || strings.TrimSpace(p.Org) == "" || len(p.Legs) < 2 {
		return nil
	}
	st, err := s.storeForEntity(p.Org, p.Entity, false)
	if err != nil {
		return fmt.Errorf("books erp bridge store: %w", err)
	}
	postingAt, err := normalizeEffectiveAt(p.PostingDate)
	if err != nil {
		return fmt.Errorf("books erp bridge date: %w", err)
	}
	if err := st.checkPeriodOpen(ctx, postingAt[:7]); err != nil {
		return fmt.Errorf("cannot post ERP voucher %s into closed accounting period (%s): %w", p.VoucherNo, postingAt[:7], err)
	}

	legs := make([]Leg, 0, len(p.Legs))
	for _, l := range p.Legs {
		if _, ok := accountByNumber[l.Account]; !ok {
			return fmt.Errorf("books erp bridge: unknown chart-of-accounts number %q", l.Account)
		}
		legs = append(legs, Leg{
			Account: l.Account,
			Debit:   l.DebitCents,
			Credit:  l.CreditCents,
			Party:   strings.TrimSpace(l.Party),
		})
	}
	v := Voucher{
		SourceKind:  erpSourceKind,
		SourceID:    p.SourceID,
		PostingAt:   postingAt,
		Ref:         p.VoucherNo,
		Description: p.Description,
		Legs:        legs,
	}
	posted, err := st.post(ctx, v, 0)
	if err != nil {
		return fmt.Errorf("books erp bridge post %s: %w", p.SourceID, err)
	}
	if posted {
		if _, serr := s.shipLedgerEntity(p.Org, p.Entity, false); serr != nil {
			s.log.Warn("books erp bridge durable sync degraded", "org", p.Org, "entity", p.Entity, "source", p.SourceID, "err", serr)
		}
	}
	return nil
}
