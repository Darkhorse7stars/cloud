package captable

import (
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cek"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/principal"
)

// TestAnOldStoreIsReadAsItWas: a tenant file written before the ledger's two tables
// existed, with rows as the earlier engine wrote them (REAL and INTEGER columns, NULLs
// where it left things out, a priced investment beside the certificate it minted), is
// opened by the current engine. The summary and the ledger read it correctly, and the
// first transfer and the first delete after it keep the history whole.
//
//	Ada       CS-1  1,000,000 Common, no price, 2025-03-01
//	Babbage   CS-2    250,000 Common at 0.50, 2025-06-01, bought by a $125,000 investment
//	Carol     OPT-1    50,000 options at 0.10, 2025-04-01
//	Babbage   SAFE-1 $100,000 (2025-05-01) and note CN-1 $25,000 (2025-05-05)
//
//	outstanding 1,250,000, granted 50,000, fully diluted 1,300,000
//	holders 1,000,000 / 250,000 / 50,000: 76.92 + 19.23 + 3.85 = 100.00
//	pool 500,000 reserved - 50,000 = 450,000 available
func TestAnOldStoreIsReadAsItWas(t *testing.T) {
	t.Setenv(locus.Env, "")
	dir := t.TempDir()
	ns, err := principal.OrgNamespace("acme", "")
	if err != nil {
		t.Fatal(err)
	}
	old, err := cek.Open(ns, "captable", dir)
	if err != nil {
		t.Fatal(err)
	}
	before := schema[:strings.Index(schema, "CREATE TABLE IF NOT EXISTS transfer")]
	legacy := strings.NewReplacer("BIGINT", "INTEGER", "DOUBLE PRECISION", "REAL").Replace(before)
	if _, err := old.Exec(legacy); err != nil {
		t.Fatalf("build the old file: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO company (id, name, public_id, incorporation_type, incorporation_country, incorporation_state, created_at, updated_at)
		   VALUES ('acme', 'Acme, Inc.', '', 'C_CORP', 'US', 'DE', 1740787200000, 1740787200000)`,
		`INSERT INTO stakeholder (id, company_id, name, email, created_at, updated_at) VALUES
		   ('st-ada', 'acme', 'Ada Lovelace', 'ada@example.com', 1740787200000, 1740787200000),
		   ('st-bab', 'acme', 'Babbage Capital', 'lp@babbage.vc', 1740787200000, 1740787200000),
		   ('st-car', 'acme', 'Carol Engineer', 'carol@example.com', 1740787200000, 1740787200000)`,
		`INSERT INTO share_class (id, company_id, idx, name, class_type, prefix, initial_shares_authorized, created_at, updated_at)
		   VALUES ('cl-com', 'acme', 1, 'Common', 'COMMON', 'CS', 10000000, 1740787200000, 1740787200000)`,
		`INSERT INTO equity_plan (id, company_id, name, initial_shares_reserved, share_class_id, created_at, updated_at)
		   VALUES ('pl-1', 'acme', '2025 Plan', 500000, 'cl-com', 1740787200000, 1740787200000)`,
		`INSERT INTO share (id, company_id, stakeholder_id, share_class_id, status, certificate_id, quantity, price_per_share,
		     company_legends, issue_date, created_at, updated_at) VALUES
		   ('sh-1', 'acme', 'st-ada', 'cl-com', 'ACTIVE', 'CS-1', 1000000, NULL, '[]', '2025-03-01', 1740787200000, 1740787200000),
		   ('sh-2', 'acme', 'st-bab', 'cl-com', 'ACTIVE', 'CS-2', 250000, 0.5, '["US"]', '2025-06-01', 1748736000000, 1748736000000)`,
		`INSERT INTO option (id, company_id, stakeholder_id, equity_plan_id, grant_id, quantity, exercise_price, type, status,
		     cliff_years, vesting_years, issue_date, expiration_date, vesting_start_date, created_at, updated_at)
		   VALUES ('op-1', 'acme', 'st-car', 'pl-1', 'OPT-1', 50000, 0.1, 'ISO', 'ACTIVE', 1, 4,
		     '2025-04-01', '2035-04-01', '2025-04-01', 1743465600000, 1743465600000)`,
		`INSERT INTO safe (id, company_id, stakeholder_id, public_id, type, status, capital, valuation_cap, issue_date, created_at, updated_at)
		   VALUES ('sf-1', 'acme', 'st-bab', 'SAFE-1', 'POST_MONEY', 'ACTIVE', 100000, 5000000, '2025-05-01', 1746057600000, 1746057600000)`,
		`INSERT INTO convertible_note (id, company_id, stakeholder_id, public_id, type, status, capital, interest_rate, issue_date, created_at, updated_at)
		   VALUES ('cn-1', 'acme', 'st-bab', 'CN-1', 'NOTE', 'ACTIVE', 25000, 6, '2025-05-05', 1746403200000, 1746403200000)`,
		`INSERT INTO round (id, company_id, name, round_type, status, target_amount, raised_amount, pre_money_valuation,
		     price_per_share, share_class_id, close_date, created_at, updated_at)
		   VALUES ('rd-1', 'acme', 'Seed', 'PRICED', 'CLOSED', 500000, 125000, 1000000, 0.5, 'cl-com', '2025-06-02', 1748736000000, 1748736000000)`,
		`INSERT INTO investment (id, company_id, round_id, stakeholder_id, share_class_id, amount, shares, date, created_at, updated_at)
		   VALUES ('iv-1', 'acme', 'rd-1', 'st-bab', 'cl-com', 125000, 250000, '2025-06-01', 1748736000000, 1748736000000)`,
	} {
		if _, err := old.Exec(stmt); err != nil {
			t.Fatalf("write the old row: %v\n%s", err, stmt)
		}
	}
	var tables int
	if err := old.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('transfer', 'cancellation')`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("the old file already has the ledger's tables: %d %v", tables, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	app := mountAt(t, dir)
	b := &book{app: app, org: "acme"}

	s := b.summary(t)
	tot := s.Totals
	if s.Company.Name != "Acme, Inc." || tot.OutstandingShares != 1250000 || tot.GrantedOptions != 50000 ||
		tot.FullyDilutedShares != 1300000 || tot.ReservedOptions != 500000 || tot.AvailableOptions != 450000 {
		t.Fatalf("the old store's summary: %+v %+v", s.Company, tot)
	}
	for i, w := range []struct {
		name string
		pct  float64
	}{{"Ada Lovelace", 76.92}, {"Babbage Capital", 19.23}, {"Carol Engineer", 3.85}} {
		if h := s.ByStakeholder[i]; h.Name != w.name || h.OwnershipPct != w.pct {
			t.Errorf("holder %d: %+v, want %s %v", i, h, w.name, w.pct)
		}
	}
	if s.Convertibles.Safes.Capital != 100000 || s.Convertibles.Notes.Capital != 25000 || s.Rounds.TotalRaised != 125000 {
		t.Errorf("the old store's convertibles and rounds: %+v %+v", s.Convertibles, s.Rounds)
	}

	got := b.ledger(t)
	type want struct {
		date, instrument, ref, to string
		qty                       int64
	}
	for i, w := range []want{
		{"2025-03-01", instrumentShares, "CS-1", "st-ada", 1000000},
		{"2025-04-01", instrumentOption, "OPT-1", "st-car", 50000},
		{"2025-05-01", instrumentSafe, "SAFE-1", "st-bab", 0},
		{"2025-05-05", instrumentNote, "CN-1", "st-bab", 0},
		{"2025-06-01", instrumentInvestment, "rd-1", "st-bab", 0},
		{"2025-06-01", instrumentShares, "CS-2", "st-bab", 250000},
	} {
		if len(got) <= i {
			t.Fatalf("the old store's ledger has %d entries: %+v", len(got), got)
		}
		if e := got[i]; e.Kind != kindIssuance || e.Date != w.date || e.Instrument != w.instrument || e.Ref != w.ref ||
			holderID(e.To) != w.to || e.Quantity != w.qty || e.From != nil {
			t.Errorf("ledger %d: %+v, want %+v", i, e, w)
		}
	}
	if len(got) != 6 {
		t.Errorf("the old store's ledger has %d entries, want its 6 issuances: %+v", len(got), got)
	}
	b.agrees(t)

	// The first transfer and the first delete on an old row keep its history.
	post(t, app, b.org, http.MethodPost, "/v1/captable/shares/transfer", http.StatusOK, map[string]any{
		"shareId": "sh-1", "toStakeholderId": "st-car", "quantity": 100000, "certificateId": "CS-9", "date": "2025-07-01",
	})
	got = b.ledger(t)
	if len(got) != 7 || got[0].Quantity != 1000000 || got[6].Kind != kindTransfer || got[6].Quantity != 100000 {
		t.Fatalf("after the first transfer: %+v", got)
	}
	b.agrees(t)
	post(t, app, b.org, http.MethodDelete, "/v1/captable/shares/sh-1", http.StatusOK, nil)
	got = b.ledger(t)
	last := got[len(got)-1]
	if len(got) != 8 || got[0].Kind != kindIssuance || got[0].Quantity != 1000000 || last.Kind != kindCancellation ||
		last.Quantity != 900000 || last.Ref != "CS-1" || holderID(last.From) != "st-ada" {
		t.Fatalf("after deleting the old certificate: %+v", got)
	}
	held := replay(got, instrumentShares)
	if held["st-ada"] != 0 || held["st-car"] != 100000 || held["st-bab"] != 250000 {
		t.Errorf("replay: %v", held)
	}
	b.agrees(t)
}
