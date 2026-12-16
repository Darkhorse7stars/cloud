package captable

// ledger_test.go states the ledger's rules as examples with hand-computed answers.
// Every scenario is run through the real routes, then the ledger is read back and
// replayed: an issuance adds its quantity to its holder, a transfer moves it and a
// cancellation removes it, and the replay must equal the holdings the summary counts.

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"zap-proto.io/zip"
)

// book is a small company: three holders, one common class, one plan.
type book struct {
	app                              *zip.App
	org                              string
	ada, babbage, carol, class, plan string
}

// post sends a write that must answer want and returns the decoded body.
func post(t *testing.T, app *zip.App, org, method, path string, want int, body any) map[string]any {
	t.Helper()
	code, b := req(t, app, method, path, org, body)
	if code != want {
		t.Fatalf("%s %s: want %d, got %d (%s)", method, path, want, code, b)
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func newBook(t *testing.T, app *zip.App, org string) *book {
	t.Helper()
	b := &book{app: app, org: org}
	post(t, app, org, http.MethodPost, "/v1/captable/stakeholders", http.StatusCreated, []map[string]any{
		{"name": "Ada Lovelace", "email": "ada@example.com", "stakeholderType": "INDIVIDUAL", "currentRelationship": "FOUNDER"},
		{"name": "Babbage Capital", "email": "lp@babbage.vc", "stakeholderType": "INSTITUTION", "currentRelationship": "INVESTOR"},
		{"name": "Carol Engineer", "email": "carol@example.com", "stakeholderType": "INDIVIDUAL", "currentRelationship": "EMPLOYEE"},
	})
	_, body := req(t, app, http.MethodGet, "/v1/captable/stakeholders", org, nil)
	var rows []struct{ ID, Email string }
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("decode stakeholders: %v (%s)", err, body)
	}
	for _, r := range rows {
		switch r.Email {
		case "ada@example.com":
			b.ada = r.ID
		case "lp@babbage.vc":
			b.babbage = r.ID
		case "carol@example.com":
			b.carol = r.ID
		}
	}
	b.class = post(t, app, org, http.MethodPost, "/v1/captable/classes", http.StatusCreated, map[string]any{
		"name": "Common", "classType": "COMMON", "initialSharesAuthorized": 10000000,
		"boardApprovalDate": "2026-01-01", "stockholderApprovalDate": "2026-01-02",
		"votesPerShare": 1, "parValue": 0.0001, "pricePerShare": 0.01, "seniority": 0,
		"conversionRights": "CONVERTS_TO_FUTURE_ROUND", "liquidationPreferenceMultiple": 1,
		"participationCapMultiple": 0,
	})["id"].(string)
	b.plan = post(t, app, org, http.MethodPost, "/v1/captable/plans", http.StatusCreated, map[string]any{
		"name": "2026 Plan", "boardApprovalDate": "2026-01-05", "initialSharesReserved": 1000000,
		"shareClassId": b.class, "defaultCancellatonBehavior": "RETIRE",
	})["id"].(string)
	return b
}

// issue records a certificate and returns its row id.
func (b *book) issue(t *testing.T, holder, cert string, qty int64, date string) string {
	t.Helper()
	return post(t, b.app, b.org, http.MethodPost, "/v1/captable/shares", http.StatusCreated, map[string]any{
		"stakeholderId": holder, "shareClassId": b.class, "certificateId": cert, "quantity": qty,
		"status": "ACTIVE", "pricePerShare": 0.01, "issueDate": date, "boardApprovalDate": date,
		"cliffYears": 0, "vestingYears": 0,
	})["id"].(string)
}

// ledger reads the ledger back.
func (b *book) ledger(t *testing.T) []captableLedgerEntry {
	t.Helper()
	code, body := req(t, b.app, http.MethodGet, "/v1/captable/ledger", b.org, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /ledger: %d (%s)", code, body)
	}
	var out captableLedger
	if err := json.Unmarshal(body, &out); err != nil || out.Data == nil {
		t.Fatalf("decode ledger: %v (%s)", err, body)
	}
	return out.Data
}

// summary reads the computed cap table back.
func (b *book) summary(t *testing.T) captableSummary {
	t.Helper()
	code, body := req(t, b.app, http.MethodGet, "/v1/captable/summary", b.org, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /summary: %d (%s)", code, body)
	}
	var out captableSummary
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode summary: %v (%s)", err, body)
	}
	return out
}

// replay folds the ledger into what each holder holds of an instrument.
func replay(entries []captableLedgerEntry, instrument string) map[string]int64 {
	held := map[string]int64{}
	for _, e := range entries {
		if e.Instrument != instrument {
			continue
		}
		if e.From != nil {
			held[e.From.StakeholderID] -= e.Quantity
		}
		if e.To != nil {
			held[e.To.StakeholderID] += e.Quantity
		}
	}
	return held
}

// agrees fails unless the replayed ledger gives every holder what the summary counts.
func (b *book) agrees(t *testing.T) {
	t.Helper()
	entries, sum := b.ledger(t), b.summary(t)
	shares, options := replay(entries, instrumentShares), replay(entries, instrumentOption)
	seen := map[string]bool{}
	for _, h := range sum.ByStakeholder {
		seen[h.StakeholderID] = true
		if shares[h.StakeholderID] != h.Shares {
			t.Errorf("%s: the ledger replays to %d shares, the summary counts %d", h.Name, shares[h.StakeholderID], h.Shares)
		}
		if options[h.StakeholderID] != h.Options {
			t.Errorf("%s: the ledger replays to %d options, the summary counts %d", h.Name, options[h.StakeholderID], h.Options)
		}
	}
	for id, n := range shares {
		if !seen[id] && n != 0 {
			t.Errorf("the ledger leaves %d shares with %s, who is not on the summary", n, id)
		}
	}
}

func holderID(h *captableLedgerHolder) string {
	if h == nil {
		return "<nil>"
	}
	return h.StakeholderID
}

// TestLedgerRecordsEveryIssuance: one of each instrument, in date order, with the
// fields each carries. A priced investment shows twice by design: its money as an
// INVESTMENT with quantity 0, and the 5,000 shares it bought (10,000 / 2.00) as the
// SHARES issuance of the certificate it minted.
func TestLedgerRecordsEveryIssuance(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		b.issue(t, b.ada, "CS-1", 1000, "2026-01-10")
		post(t, app, b.org, http.MethodPost, "/v1/captable/options", http.StatusCreated, map[string]any{
			"grantId": "OPT-1", "stakeholderId": b.carol, "equityPlanId": b.plan, "quantity": 500,
			"exercisePrice": 0.5, "type": "ISO", "status": "ACTIVE", "cliffYears": 1, "vestingYears": 4,
			"issueDate": "2026-02-01", "expirationDate": "2036-02-01", "vestingStartDate": "2026-02-01",
			"boardApprovalDate": "2026-02-01", "rule144Date": "2026-08-01",
		})
		post(t, app, b.org, http.MethodPost, "/v1/captable/safes", http.StatusCreated, map[string]any{
			"publicId": "SAFE-1", "stakeholderId": b.babbage, "capital": 100000, "type": "POST_MONEY",
			"status": "ACTIVE", "issueDate": "2026-03-01", "boardApprovalDate": "2026-03-01",
		})
		post(t, app, b.org, http.MethodPost, "/v1/captable/convertibles", http.StatusCreated, map[string]any{
			"publicId": "CN-1", "stakeholderId": b.babbage, "capital": 50000, "type": "NOTE",
			"status": "ACTIVE", "issueDate": "2026-03-05", "boardApprovalDate": "2026-03-05",
		})
		round := post(t, app, b.org, http.MethodPost, "/v1/captable/rounds", http.StatusCreated, map[string]any{
			"name": "Series A", "roundType": "PRICED", "targetAmount": 100000, "shareClassId": b.class,
			"pricePerShare": 2.0,
		})["id"].(string)
		post(t, app, b.org, http.MethodPost, "/v1/captable/rounds/"+round+"/investments", http.StatusCreated, map[string]any{
			"stakeholderId": b.babbage, "amount": 10000, "date": "2026-05-15",
		})

		got := b.ledger(t)
		type want struct {
			date, kind, instrument, ref, to string
			quantity                        int64
			amount, price                   *float64
		}
		f := func(v float64) *float64 { return &v }
		wants := []want{
			{"2026-01-10", kindIssuance, instrumentShares, "CS-1", b.ada, 1000, nil, f(0.01)},
			{"2026-02-01", kindIssuance, instrumentOption, "OPT-1", b.carol, 500, nil, f(0.5)},
			{"2026-03-01", kindIssuance, instrumentSafe, "SAFE-1", b.babbage, 0, f(100000), nil},
			{"2026-03-05", kindIssuance, instrumentNote, "CN-1", b.babbage, 0, f(50000), nil},
			{"2026-05-15", kindIssuance, instrumentInvestment, round, b.babbage, 0, f(10000), f(2)},
			{"2026-05-15", kindIssuance, instrumentShares, "", b.babbage, 5000, nil, f(2)},
		}
		if len(got) != len(wants) {
			t.Fatalf("want %d entries, got %d: %+v", len(wants), len(got), got)
		}
		eq := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
		for i, w := range wants {
			e := got[i]
			if e.Date != w.date || e.Kind != w.kind || e.Instrument != w.instrument || e.Quantity != w.quantity ||
				holderID(e.To) != w.to || e.From != nil || !eq(e.Amount, w.amount) || !eq(e.Price, w.price) ||
				(w.ref != "" && e.Ref != w.ref) {
				t.Errorf("entry %d: want %+v, got %+v", i, w, e)
			}
			if e.ID == "" {
				t.Errorf("entry %d has no id", i)
			}
		}
		if got[0].ShareClassName == nil || *got[0].ShareClassName != "Common" {
			t.Errorf("a certificate's entry names its class: %+v", got[0])
		}
		if got[1].ShareClassName == nil || *got[1].ShareClassName != "Common" {
			t.Errorf("an option's entry names its plan's class: %+v", got[1])
		}
		if got[2].ShareClassID != nil {
			t.Errorf("a SAFE has no class: %+v", got[2])
		}
		b.agrees(t)
	})
}

// TestLedgerPartialTransfer: 1,000 issued to Ada, 400 sold to Babbage on 2026-04-01
// at 1.25. The ledger shows the issuance at its full 1,000 (600 held now plus the 400
// taken out), the transfer, and no issuance for the new certificate.
func TestLedgerPartialTransfer(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		src := b.issue(t, b.ada, "CS-1", 1000, "2026-01-10")
		out := post(t, app, b.org, http.MethodPost, "/v1/captable/shares/transfer", http.StatusOK, map[string]any{
			"shareId": src, "toStakeholderId": b.babbage, "quantity": 400, "certificateId": "CS-2",
			"date": "2026-04-01", "pricePerShare": 1.25,
		})
		if out["transferred"].(float64) != 400 || out["newShareId"] == nil {
			t.Fatalf("partial transfer answer: %+v", out)
		}

		got := b.ledger(t)
		if len(got) != 2 {
			t.Fatalf("want an issuance and a transfer, got %+v", got)
		}
		iss, tr := got[0], got[1]
		if iss.Kind != kindIssuance || iss.Quantity != 1000 || holderID(iss.To) != b.ada || iss.Ref != "CS-1" || iss.Date != "2026-01-10" {
			t.Errorf("issuance: %+v", iss)
		}
		if tr.Kind != kindTransfer || tr.Quantity != 400 || holderID(tr.From) != b.ada || holderID(tr.To) != b.babbage ||
			tr.Ref != "CS-2" || tr.Date != "2026-04-01" || tr.Price == nil || *tr.Price != 1.25 ||
			tr.Instrument != instrumentShares || tr.ShareClassName == nil || *tr.ShareClassName != "Common" {
			t.Errorf("transfer: %+v", tr)
		}
		if tr.From.Name != "Ada Lovelace" || tr.To.Name != "Babbage Capital" {
			t.Errorf("transfer names its holders: %+v %+v", tr.From, tr.To)
		}
		held := replay(got, instrumentShares)
		if held[b.ada] != 600 || held[b.babbage] != 400 {
			t.Errorf("replay: Ada %d, Babbage %d, want 600 and 400", held[b.ada], held[b.babbage])
		}
		b.agrees(t)
	})
}

// TestLedgerWholeTransferDefaults: moving a whole certificate reassigns it. The date
// defaults to today and the price to the certificate's own, and the issuance stays
// with the holder it was made to.
func TestLedgerWholeTransferDefaults(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		src := b.issue(t, b.ada, "CS-1", 1000, "2026-01-10")
		post(t, app, b.org, http.MethodPost, "/v1/captable/shares/transfer", http.StatusOK, map[string]any{
			"shareId": src, "toStakeholderId": b.babbage,
		})
		got := b.ledger(t)
		if len(got) != 2 {
			t.Fatalf("want an issuance and a transfer, got %+v", got)
		}
		iss, tr := got[0], got[1]
		if holderID(iss.To) != b.ada || iss.Quantity != 1000 {
			t.Errorf("the issuance moved with the certificate: %+v", iss)
		}
		today := time.Now().UTC().Format("2006-01-02")
		if tr.Kind != kindTransfer || tr.Quantity != 1000 || tr.Ref != "CS-1" || tr.Date != today ||
			tr.Price == nil || *tr.Price != 0.01 || holderID(tr.From) != b.ada || holderID(tr.To) != b.babbage {
			t.Errorf("whole transfer: %+v (today %s)", tr, today)
		}
		b.agrees(t)
	})
}

// TestLedgerChainOfTransfers: Ada's 1,000 goes whole to Babbage, who sends 300 on to
// Carol. The issuance is Ada's, the certificate Carol got is not an issuance, and the
// replay is Ada 0, Babbage 700, Carol 300.
func TestLedgerChainOfTransfers(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		src := b.issue(t, b.ada, "CS-1", 1000, "2026-01-10")
		post(t, app, b.org, http.MethodPost, "/v1/captable/shares/transfer", http.StatusOK, map[string]any{
			"shareId": src, "toStakeholderId": b.babbage, "date": "2026-02-01",
		})
		post(t, app, b.org, http.MethodPost, "/v1/captable/shares/transfer", http.StatusOK, map[string]any{
			"shareId": src, "toStakeholderId": b.carol, "quantity": 300, "certificateId": "CS-9", "date": "2026-03-01",
		})
		got := b.ledger(t)
		kinds := []string{}
		for _, e := range got {
			kinds = append(kinds, e.Kind)
		}
		if len(got) != 3 || kinds[0] != kindIssuance || kinds[1] != kindTransfer || kinds[2] != kindTransfer {
			t.Fatalf("want an issuance and two transfers, got %v: %+v", kinds, got)
		}
		if holderID(got[0].To) != b.ada || got[0].Quantity != 1000 {
			t.Errorf("issuance: %+v", got[0])
		}
		if holderID(got[1].From) != b.ada || holderID(got[1].To) != b.babbage || got[1].Quantity != 1000 {
			t.Errorf("first transfer: %+v", got[1])
		}
		if holderID(got[2].From) != b.babbage || holderID(got[2].To) != b.carol || got[2].Quantity != 300 || got[2].Ref != "CS-9" {
			t.Errorf("second transfer: %+v", got[2])
		}
		held := replay(got, instrumentShares)
		if held[b.ada] != 0 || held[b.babbage] != 700 || held[b.carol] != 300 {
			t.Errorf("replay: Ada %d, Babbage %d, Carol %d, want 0, 700, 300", held[b.ada], held[b.babbage], held[b.carol])
		}
		b.agrees(t)
	})
}

// TestLedgerKeepsWhatIsDeleted: deleting a certificate removes it from the cap table
// and adds a cancellation, and its issuance stays. Deleting the holder afterwards
// does not blank the names the history carries.
func TestLedgerKeepsWhatIsDeleted(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		src := b.issue(t, b.ada, "CS-1", 1000, "2026-01-10")
		moved := post(t, app, b.org, http.MethodPost, "/v1/captable/shares/transfer", http.StatusOK, map[string]any{
			"shareId": src, "toStakeholderId": b.babbage, "quantity": 400, "certificateId": "CS-2", "date": "2026-04-01",
		})["newShareId"].(string)

		// The 400 Babbage holds are cancelled: Ada keeps 600.
		post(t, app, b.org, http.MethodDelete, "/v1/captable/shares/"+moved, http.StatusOK, nil)
		got := b.ledger(t)
		if len(got) != 3 {
			t.Fatalf("want issuance, transfer and cancellation, got %+v", got)
		}
		c := got[2]
		if c.Kind != kindCancellation || c.Instrument != instrumentShares || c.Quantity != 400 || c.Ref != "CS-2" ||
			holderID(c.From) != b.babbage || c.To != nil || c.Date != time.Now().UTC().Format("2006-01-02") {
			t.Errorf("cancellation: %+v", c)
		}
		if s := b.summary(t); s.Totals.OutstandingShares != 600 {
			t.Errorf("outstanding after the delete: %d, want 600", s.Totals.OutstandingShares)
		}
		b.agrees(t)

		// Babbage holds nothing now, so they can be deleted, and the ledger still names them.
		post(t, app, b.org, http.MethodDelete, "/v1/captable/stakeholders/"+b.babbage, http.StatusOK, nil)
		got = b.ledger(t)
		if len(got) != 3 || got[1].To.Name != "Babbage Capital" || got[2].From.Name != "Babbage Capital" {
			t.Errorf("the history lost the deleted holder's name: %+v", got)
		}

		// Cancel the rest. The issuance is still 1,000, and the replay is empty.
		post(t, app, b.org, http.MethodDelete, "/v1/captable/shares/"+src, http.StatusOK, nil)
		got = b.ledger(t)
		if len(got) != 4 || got[0].Kind != kindIssuance || got[0].Quantity != 1000 || got[3].Kind != kindCancellation || got[3].Quantity != 600 {
			t.Fatalf("after cancelling the rest: %+v", got)
		}
		for id, n := range replay(got, instrumentShares) {
			if n != 0 {
				t.Errorf("%s still holds %d in the replay", id, n)
			}
		}
		b.agrees(t)
	})
}

// TestLedgerKeepsDeletedGrantsSafesAndNotes: the other three deletes write a
// cancellation too, and the instrument's issuance survives it.
func TestLedgerKeepsDeletedGrantsSafesAndNotes(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		opt := post(t, app, b.org, http.MethodPost, "/v1/captable/options", http.StatusCreated, map[string]any{
			"grantId": "OPT-1", "stakeholderId": b.carol, "equityPlanId": b.plan, "quantity": 500,
			"exercisePrice": 0.5, "type": "NSO", "status": "ACTIVE", "cliffYears": 0, "vestingYears": 4,
			"issueDate": "2026-02-01", "expirationDate": "2036-02-01", "vestingStartDate": "2026-02-01",
			"boardApprovalDate": "2026-02-01", "rule144Date": "2026-08-01",
		})["id"].(string)
		safe := post(t, app, b.org, http.MethodPost, "/v1/captable/safes", http.StatusCreated, map[string]any{
			"publicId": "SAFE-1", "stakeholderId": b.babbage, "capital": 100000, "type": "POST_MONEY",
			"status": "ACTIVE", "issueDate": "2026-03-01", "boardApprovalDate": "2026-03-01",
		})["id"].(string)
		note := post(t, app, b.org, http.MethodPost, "/v1/captable/convertibles", http.StatusCreated, map[string]any{
			"publicId": "CN-1", "stakeholderId": b.babbage, "capital": 50000, "type": "NOTE",
			"status": "ACTIVE", "issueDate": "2026-03-05", "boardApprovalDate": "2026-03-05",
		})["id"].(string)
		for _, path := range []string{"/v1/captable/options/" + opt, "/v1/captable/safes/" + safe, "/v1/captable/convertibles/" + note} {
			post(t, app, b.org, http.MethodDelete, path, http.StatusOK, nil)
		}

		got := b.ledger(t)
		if len(got) != 6 {
			t.Fatalf("want three issuances and three cancellations, got %+v", got)
		}
		by := map[string]map[string]captableLedgerEntry{}
		for _, e := range got {
			if by[e.Instrument] == nil {
				by[e.Instrument] = map[string]captableLedgerEntry{}
			}
			by[e.Instrument][e.Kind] = e
		}
		o := by[instrumentOption]
		if o[kindIssuance].Quantity != 500 || o[kindCancellation].Quantity != 500 || holderID(o[kindCancellation].From) != b.carol ||
			o[kindIssuance].Date != "2026-02-01" || o[kindCancellation].Ref != "OPT-1" {
			t.Errorf("option: %+v", o)
		}
		for _, in := range []string{instrumentSafe, instrumentNote} {
			e := by[in]
			if e[kindIssuance].Amount == nil || e[kindCancellation].Amount == nil ||
				*e[kindIssuance].Amount != *e[kindCancellation].Amount || e[kindCancellation].Quantity != 0 {
				t.Errorf("%s: %+v", in, e)
			}
		}
		if *by[instrumentSafe][kindIssuance].Amount != 100000 || *by[instrumentNote][kindIssuance].Amount != 50000 {
			t.Errorf("the capital a SAFE and a note carried: %+v", by)
		}
		b.agrees(t)
	})
}

// TestTransferRecordsNothingWhenRefused: a transfer that fails leaves no record and
// moves nothing, and a transfer to the current holder is refused.
func TestTransferRecordsNothingWhenRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		src := b.issue(t, b.ada, "CS-1", 1000, "2026-01-10")
		b.issue(t, b.babbage, "CS-2", 10, "2026-01-11")
		before := len(b.ledger(t))

		for name, body := range map[string]map[string]any{
			"a certificate id already in use": {"shareId": src, "toStakeholderId": b.carol, "quantity": 5, "certificateId": "CS-2"},
			"more than is held":               {"shareId": src, "toStakeholderId": b.carol, "quantity": 1001, "certificateId": "CS-3"},
			"a split with no certificate id":  {"shareId": src, "toStakeholderId": b.carol, "quantity": 5},
			"the holder it is already with":   {"shareId": src, "toStakeholderId": b.ada},
			"a recipient from nowhere":        {"shareId": src, "toStakeholderId": "nobody"},
			"a negative price":                {"shareId": src, "toStakeholderId": b.carol, "pricePerShare": -1},
			"a price that is not a number":    {"shareId": src, "toStakeholderId": b.carol, "pricePerShare": "cheap"},
		} {
			code, resp := req(t, app, http.MethodPost, "/v1/captable/shares/transfer", b.org, body)
			if code < 400 || code >= 500 {
				t.Errorf("%s: want a 4xx, got %d (%s)", name, code, resp)
			}
		}
		if after := len(b.ledger(t)); after != before {
			t.Errorf("refused transfers wrote %d ledger entries", after-before)
		}
		if s := b.summary(t); s.Totals.OutstandingShares != 1010 {
			t.Errorf("a refused transfer moved shares: outstanding %d, want 1010", s.Totals.OutstandingShares)
		}
		b.agrees(t)
	})
}

// TestHolderOfASafeCannotBeDeleted: a SAFE, a note or an investment is held by its
// stakeholder as much as a certificate is, so deleting the stakeholder is refused
// until it is gone — otherwise the row would vanish from every list while the summary
// still counted its capital.
func TestHolderOfASafeCannotBeDeleted(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		safe := post(t, app, b.org, http.MethodPost, "/v1/captable/safes", http.StatusCreated, map[string]any{
			"publicId": "SAFE-1", "stakeholderId": b.babbage, "capital": 100000, "type": "POST_MONEY",
			"status": "ACTIVE", "issueDate": "2026-03-01", "boardApprovalDate": "2026-03-01",
		})["id"].(string)
		round := post(t, app, b.org, http.MethodPost, "/v1/captable/rounds", http.StatusCreated, map[string]any{
			"name": "Bridge", "roundType": "SAFE", "targetAmount": 1000,
		})["id"].(string)
		post(t, app, b.org, http.MethodPost, "/v1/captable/rounds/"+round+"/investments", http.StatusCreated, map[string]any{
			"stakeholderId": b.carol, "amount": 500, "date": "2026-03-02",
		})
		for _, holder := range []string{b.babbage, b.carol} {
			code, body := req(t, app, http.MethodDelete, "/v1/captable/stakeholders/"+holder, b.org, nil)
			if code != http.StatusBadRequest {
				t.Errorf("deleting a holder of a SAFE or an investment: want 400, got %d (%s)", code, body)
			}
		}
		post(t, app, b.org, http.MethodDelete, "/v1/captable/safes/"+safe, http.StatusOK, nil)
		post(t, app, b.org, http.MethodDelete, "/v1/captable/stakeholders/"+b.babbage, http.StatusOK, nil)
	})
}

// TestLedgerIsPrivateAndFresh: an empty company has an empty ledger, one company never
// sees another's, and the answer is marked uncacheable.
func TestLedgerIsPrivateAndFresh(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		code, body, _ := probe(t, app, http.MethodGet, "/v1/captable/ledger", "empty", nil)
		if code != http.StatusOK || string(body) != `{"data":[]}` {
			t.Fatalf("an empty ledger: %d %s", code, body)
		}

		b := newBook(t, app, "acme")
		b.issue(t, b.ada, "CS-1", 1000, "2026-01-10")
		if n := len(b.ledger(t)); n != 1 {
			t.Fatalf("acme's ledger: %d entries, want 1", n)
		}
		other := &book{app: app, org: "globex"}
		if n := len(other.ledger(t)); n != 0 {
			t.Fatalf("globex saw %d of acme's entries", n)
		}

		rq, err := http.NewRequest(http.MethodGet, "/v1/captable/ledger", nil)
		if err != nil {
			t.Fatal(err)
		}
		rq.Header.Set("X-Org-Id", "acme")
		rq.Header.Set("X-User-Id", "u_acme")
		rq.Header.Set("X-User-IsOrgAdmin", "true")
		resp, err := app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control on the ledger: %q, want no-store", cc)
		}

		// A new write shows on the very next read: nothing is held back.
		b.issue(t, b.babbage, "CS-2", 5, "2026-01-11")
		if n := len(b.ledger(t)); n != 2 {
			t.Fatalf("the ledger did not follow the write: %d entries, want 2", n)
		}
	})
}
