package captable

// endtoend_test.go runs one company's life through the mounted routes as its admin
// and checks the summary and the ledger after every stage, then turns to the people
// who must not get in: another company, a member, a forged cookie, a bad body.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
)

// shareID is the row id of a certificate.
func (b *book) shareID(t *testing.T, cert string) string {
	t.Helper()
	_, body := req(t, b.app, http.MethodGet, "/v1/captable/shares", b.org, nil)
	var shares captableShares
	if err := json.Unmarshal(body, &shares); err != nil {
		t.Fatalf("decode shares: %v (%s)", err, body)
	}
	for _, s := range shares.Data {
		if s.CertificateID == cert {
			return s.ID
		}
	}
	t.Fatalf("no certificate %s in %s", cert, body)
	return ""
}

// TestEndToEnd: holders, classes, a plan, shares, options, a SAFE, a note, a priced
// round with an investment and a close, a transfer, then deletes.
//
//	Ada 6,000,000 Common; Carol 500,000 options; Babbage a $500,000 SAFE ($10M post-money
//	cap) and a $100,000 note at 5%; Series A at $2.00 takes Babbage's $1,000,000 for
//	500,000 Preferred; Ada sends Carol 1,000,000 Common.
//
//	outstanding  5,000,000 + 1,000,000 + 500,000      = 6,500,000   (Ada, Carol, Babbage)
//	granted      500,000                              fully diluted 7,000,000
//	pool         1,000,000 reserved - 500,000 granted = 500,000 available
//	holders      5,000,000 / 1,500,000 / 500,000 of 7,000,000:
//	             71.428, 21.428, 7.142 -> 7142 + 2142 + 714 = 9998 hundredths; the two left go to the
//	             equal largest remainders (.857), the earlier two: 71.43 + 21.43 + 7.14 = 100.00
//	classes      Common 6,000,000 / 6,500,000 = 92.307 (rem .69), Preferred 7.692 (rem .31)
//	             -> 9230 + 769 = 9999, the point goes to Common: 92.31 + 7.69
//	conversions  base 6,500,000 + 500,000 + 500,000 pool = 7,500,000, at the close, 2026-06-01:
//	             note interest 100,000 x 5% x 78/365 = $1,068.49; 101,068.49 / 2.00 = 50,534.2 shares
//	             SAFE f = 0.05, K = (7,500,000 + 50,534.245) / 0.95 = 7,947,930.8,
//	             0.05 x K = 397,396.5 shares, which beats 500,000 / 2.00 = 250,000
func TestEndToEnd(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")

		post(t, app, b.org, http.MethodPut, "/v1/captable/company", http.StatusOK, map[string]any{
			"name": "Acme, Inc.", "incorporationType": "C_CORP", "incorporationCountry": "US", "incorporationState": "DE",
		})
		pref := b.addClass(t, "Series A Preferred", "PREFERRED")
		b.issue(t, b.ada, "CS-1", 6000000, "2026-01-10")
		b.grant(t, "OPT-1", b.plan, b.carol, 500000, "ACTIVE")
		post(t, app, b.org, http.MethodPost, "/v1/captable/safes", http.StatusCreated, map[string]any{
			"publicId": "SAFE-1", "stakeholderId": b.babbage, "capital": 500000, "type": "POST_MONEY",
			"status": "ACTIVE", "valuationCap": 10000000, "issueDate": "2026-03-01", "boardApprovalDate": "2026-03-01",
		})
		post(t, app, b.org, http.MethodPost, "/v1/captable/convertibles", http.StatusCreated, map[string]any{
			"publicId": "CN-1", "stakeholderId": b.babbage, "capital": 100000, "type": "NOTE", "status": "ACTIVE",
			"interestRate": 5, "issueDate": "2026-03-15", "boardApprovalDate": "2026-03-15",
		})
		round := post(t, app, b.org, http.MethodPost, "/v1/captable/rounds", http.StatusCreated, map[string]any{
			"name": "Series A", "roundType": "PRICED", "targetAmount": 5000000, "shareClassId": pref,
			"pricePerShare": 2.0, "preMoneyValuation": 13000000,
		})["id"].(string)
		inv := post(t, app, b.org, http.MethodPost, "/v1/captable/rounds/"+round+"/investments", http.StatusCreated, map[string]any{
			"stakeholderId": b.babbage, "amount": 1000000, "date": "2026-05-15",
		})
		if inv["sharesIssued"].(float64) != 500000 {
			t.Fatalf("investment issued %v shares, want 500,000", inv["sharesIssued"])
		}
		post(t, app, b.org, http.MethodPost, "/v1/captable/rounds/"+round+"/close", http.StatusOK, map[string]any{"closeDate": "2026-06-01"})
		post(t, app, b.org, http.MethodPost, "/v1/captable/shares/transfer", http.StatusOK, map[string]any{
			"shareId": b.shareID(t, "CS-1"), "toStakeholderId": b.carol, "quantity": 1000000, "certificateId": "CS-2",
			"date": "2026-06-15", "pricePerShare": 0.5,
		})

		// The summary.
		s := b.summary(t)
		if s.Company.Name != "Acme, Inc." {
			t.Errorf("company: %+v", s.Company)
		}
		tot := s.Totals
		if tot.OutstandingShares != 6500000 || tot.GrantedOptions != 500000 || tot.FullyDilutedShares != 7000000 ||
			tot.AvailableOptions != 500000 || tot.ReservedOptions != 1000000 || tot.ExercisedOptions != 0 {
			t.Errorf("totals: %+v", tot)
		}
		wantHolders := []struct {
			name         string
			shares, opts int64
			pct          float64
		}{{"Ada Lovelace", 5000000, 0, 71.43}, {"Carol Engineer", 1000000, 500000, 21.43}, {"Babbage Capital", 500000, 0, 7.14}}
		for i, w := range wantHolders {
			if h := s.ByStakeholder[i]; h.Name != w.name || h.Shares != w.shares || h.Options != w.opts || h.OwnershipPct != w.pct {
				t.Errorf("holder %d: %+v, want %+v", i, h, w)
			}
		}
		if len(s.ByShareClass) != 2 || s.ByShareClass[0].Issued != 6000000 || s.ByShareClass[0].OwnershipPct != 92.31 ||
			s.ByShareClass[1].Issued != 500000 || s.ByShareClass[1].OwnershipPct != 7.69 {
			t.Errorf("classes: %+v", s.ByShareClass)
		}
		if s.Convertibles.Safes.Count != 1 || s.Convertibles.Safes.Capital != 500000 ||
			s.Convertibles.Notes.Count != 1 || s.Convertibles.Notes.Capital != 100000 ||
			s.Rounds.Count != 1 || s.Rounds.TotalRaised != 1000000 {
			t.Errorf("convertibles and rounds: %+v %+v", s.Convertibles, s.Rounds)
		}
		if h, c := sumOf(t, s); h != 100 || c != 100 {
			t.Errorf("percentages add to %v and %v", h, c)
		}

		// The ledger, entry by entry.
		got := b.ledger(t)
		type want struct {
			date, kind, instrument string
			qty                    int64
		}
		wants := []want{
			{"2026-01-10", kindIssuance, instrumentShares, 6000000},
			{"2026-02-01", kindIssuance, instrumentOption, 500000},
			{"2026-03-01", kindIssuance, instrumentSafe, 0},
			{"2026-03-15", kindIssuance, instrumentNote, 0},
			{"2026-05-15", kindIssuance, instrumentInvestment, 0},
			{"2026-05-15", kindIssuance, instrumentShares, 500000},
			{"2026-06-15", kindTransfer, instrumentShares, 1000000},
		}
		if len(got) != len(wants) {
			t.Fatalf("ledger has %d entries, want %d: %+v", len(got), len(wants), got)
		}
		for i, w := range wants {
			if e := got[i]; e.Date != w.date || e.Kind != w.kind || e.Instrument != w.instrument || e.Quantity != w.qty {
				t.Errorf("ledger %d: %+v, want %+v", i, e, w)
			}
		}
		if tr := got[6]; tr.Ref != "CS-2" || *tr.Price != 0.5 || holderID(tr.From) != b.ada || holderID(tr.To) != b.carol {
			t.Errorf("the transfer: %+v", tr)
		}
		b.agrees(t)

		// What the round would turn the SAFE and the note into.
		_, body := req(t, app, http.MethodGet, "/v1/captable/rounds/"+round, b.org, nil)
		var detail captableRoundDetail
		if err := json.Unmarshal(body, &detail); err != nil || detail.Round.Status != "CLOSED" || len(detail.Investments) != 1 || len(detail.Conversions) != 2 {
			t.Fatalf("round detail: %v %s", err, body)
		}
		safe, note := detail.Conversions[0], detail.Conversions[1]
		if safe.PublicID != "SAFE-1" || safe.Shares != 397396 || note.PublicID != "CN-1" || note.Interest != 1068.49 || note.Shares != 50534 {
			t.Errorf("conversions: %+v", detail.Conversions)
		}

		// Deleting takes things off the cap table and leaves them on the ledger.
		post(t, app, b.org, http.MethodDelete, "/v1/captable/shares/"+b.shareID(t, "CS-2"), http.StatusOK, nil)
		_, body = req(t, app, http.MethodGet, "/v1/captable/safes", b.org, nil)
		var safes captableSafes
		_ = json.Unmarshal(body, &safes)
		post(t, app, b.org, http.MethodDelete, "/v1/captable/safes/"+safes.Data[0].ID, http.StatusOK, nil)
		s = b.summary(t)
		if s.Totals.OutstandingShares != 5500000 || s.Convertibles.Safes.Count != 0 {
			t.Errorf("after the deletes: %+v %+v", s.Totals, s.Convertibles)
		}
		got = b.ledger(t)
		if len(got) != len(wants)+2 || got[len(got)-1].Kind != kindCancellation || got[len(got)-2].Kind != kindCancellation {
			t.Fatalf("want two cancellations after the seven entries, got %+v", got)
		}
		b.agrees(t)

		// Another company sees none of it, and cannot touch it.
		other := &book{app: app, org: "globex"}
		if n := len(other.ledger(t)); n != 0 {
			t.Errorf("globex saw %d ledger entries of acme's", n)
		}
		if o := other.summary(t); o.Totals.OutstandingShares != 0 || o.Totals.Stakeholders != 0 || o.Rounds.Count != 0 {
			t.Errorf("globex's cap table is not empty: %+v", o)
		}
		share := b.shareID(t, "CS-1")
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/v1/captable/rounds/" + round, nil},
			{http.MethodDelete, "/v1/captable/shares/" + share, nil},
			{http.MethodPost, "/v1/captable/shares/transfer", map[string]any{"shareId": share, "toStakeholderId": b.carol}},
		} {
			if code, resp := req(t, app, c.method, c.path, "globex", c.body); code != http.StatusNotFound {
				t.Errorf("globex %s %s: want 404, got %d (%s)", c.method, c.path, code, resp)
			}
		}
		before := len(b.ledger(t))
		other.issueNew(t, "globex-holder@example.com")
		if n := len(b.ledger(t)); n != before {
			t.Errorf("globex's write changed acme's ledger: %d -> %d", before, n)
		}

		// A member of the org is not its admin, and a page on another site is not the admin.
		for _, c := range []struct {
			method, path string
			body         string
		}{
			{http.MethodGet, "/v1/captable/ledger", ""},
			{http.MethodPost, "/v1/captable/shares/transfer", `{"shareId":"x","toStakeholderId":"y"}`},
			{http.MethodDelete, "/v1/captable/shares/" + share, ""},
		} {
			var raw []byte
			if c.body != "" {
				raw = []byte(c.body)
			}
			if code, resp := send(t, app, member, c.method, c.path, raw); code != http.StatusForbidden {
				t.Errorf("a member %s %s: want 403, got %d (%s)", c.method, c.path, code, resp)
			}
			if c.method == http.MethodGet {
				if code, resp := send(t, app, forged, c.method, c.path, raw); code != http.StatusOK {
					t.Errorf("a read with a forged cookie: want 200, got %d (%s)", code, resp)
				}
				continue
			}
			code, resp := send(t, app, forged, c.method, c.path, raw)
			if code != http.StatusForbidden || !strings.Contains(string(resp), cloud.Unasked) {
				t.Errorf("a forged %s %s: want the anti-forgery 403, got %d (%s)", c.method, c.path, code, resp)
			}
		}
		if n := len(b.ledger(t)); n != before {
			t.Errorf("refused requests changed the ledger: %d -> %d", before, n)
		}

		// The refusals keep the envelopes clients render: validation lists its errors,
		// the others carry a message, all under the bare application/json.
		for _, c := range []struct {
			name, method, path string
			body               any
			status             int
			wire               string
		}{
			{"nothing sent", http.MethodPost, "/v1/captable/shares/transfer", map[string]any{}, http.StatusBadRequest,
				`{"errors":["shareId is required","toStakeholderId is required"],"message":"Validation failed","success":false}`},
			{"an unknown certificate", http.MethodPost, "/v1/captable/shares/transfer",
				map[string]any{"shareId": "nope", "toStakeholderId": b.carol}, http.StatusNotFound,
				`{"message":"share not found","success":false}`},
			{"a certificate id in use", http.MethodPost, "/v1/captable/shares/transfer",
				map[string]any{"shareId": share, "toStakeholderId": b.babbage, "quantity": 1, "certificateId": "CS-1"}, http.StatusConflict,
				`{"message":"certificateId already exists","success":false}`},
			{"a bad email", http.MethodPost, "/v1/captable/stakeholders",
				map[string]any{"name": "X", "email": "not-an-email"}, http.StatusBadRequest,
				`{"errors":["email must be a valid email address"],"message":"Validation failed","success":false}`},
			{"an unknown ledger-adjacent id", http.MethodDelete, "/v1/captable/options/nope", nil, http.StatusNotFound,
				`{"message":"option not found","success":false}`},
		} {
			code, resp, ct := probe(t, app, c.method, c.path, b.org, c.body)
			if code != c.status || string(resp) != c.wire || ct != envelopeJSON {
				t.Errorf("%s: %d %q (%s), want %d %q", c.name, code, resp, ct, c.status, c.wire)
			}
		}
	})
}

// issueNew adds one stakeholder to the book's company, to prove a write elsewhere.
func (b *book) issueNew(t *testing.T, email string) {
	t.Helper()
	post(t, b.app, b.org, http.MethodPost, "/v1/captable/stakeholders", http.StatusCreated, map[string]any{
		"name": "Someone", "email": email, "stakeholderType": "INDIVIDUAL", "currentRelationship": "ADVISOR",
	})
}
