package captable

// summary_test.go checks the arithmetic of rules.go where the engine uses it: the
// summary's counts and percentages, the option pool, priced-round shares, vesting on
// the lists and conversions on a round. Numbers are worked by hand in the comments.

import (
	"encoding/json"
	"math"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

// openPlan opens an equity plan of reserved shares with a cancellation behavior.
func (b *book) openPlan(t *testing.T, name string, reserved int64, behavior string) string {
	t.Helper()
	return post(t, b.app, b.org, http.MethodPost, "/v1/captable/plans", http.StatusCreated, map[string]any{
		"name": name, "boardApprovalDate": "2026-01-05", "initialSharesReserved": reserved,
		"shareClassId": b.class, "defaultCancellatonBehavior": behavior,
	})["id"].(string)
}

// grant records an option grant in a status.
func (b *book) grant(t *testing.T, id, plan, holder string, qty int64, status string) {
	t.Helper()
	post(t, b.app, b.org, http.MethodPost, "/v1/captable/options", http.StatusCreated, map[string]any{
		"grantId": id, "stakeholderId": holder, "equityPlanId": plan, "quantity": qty,
		"exercisePrice": 0.5, "type": "ISO", "status": status, "cliffYears": 1, "vestingYears": 4,
		"issueDate": "2026-02-01", "expirationDate": "2036-02-01", "vestingStartDate": "2026-02-01",
		"boardApprovalDate": "2026-02-01", "rule144Date": "2026-08-01",
	})
}

// addClass adds a class and returns its id.
func (b *book) addClass(t *testing.T, name, kind string) string {
	t.Helper()
	return post(t, b.app, b.org, http.MethodPost, "/v1/captable/classes", http.StatusCreated, map[string]any{
		"name": name, "classType": kind, "initialSharesAuthorized": 10000000,
		"boardApprovalDate": "2026-01-01", "stockholderApprovalDate": "2026-01-02",
		"votesPerShare": 1, "parValue": 0.0001, "pricePerShare": 1, "seniority": 1,
		"conversionRights": "CONVERTS_TO_FUTURE_ROUND", "liquidationPreferenceMultiple": 1,
		"participationCapMultiple": 0,
	})["id"].(string)
}

// issueIn records a certificate in a given class.
func (b *book) issueIn(t *testing.T, class, holder, cert string, qty int64) {
	t.Helper()
	post(t, b.app, b.org, http.MethodPost, "/v1/captable/shares", http.StatusCreated, map[string]any{
		"stakeholderId": holder, "shareClassId": class, "certificateId": cert, "quantity": qty,
		"status": "ACTIVE", "issueDate": "2026-01-10", "boardApprovalDate": "2026-01-10",
		"cliffYears": 0, "vestingYears": 0,
	})
}

func sumOf(t *testing.T, s captableSummary) (holders, classes float64) {
	t.Helper()
	for _, h := range s.ByStakeholder {
		holders += h.OwnershipPct
	}
	for _, c := range s.ByShareClass {
		classes += c.OwnershipPct
	}
	return math.Round(holders*100) / 100, math.Round(classes*100) / 100
}

// TestSummaryCountsAndPool: outstanding against fully diluted, the option pool, and
// percentages that add to 100.
//
//	Ada 600 Common, Babbage 300 Preferred, Carol: grants on two plans.
//	Plan A (RETIRE, 1,000 reserved):          ACTIVE 100, DRAFT 20, EXERCISED 50, CANCELLED 30
//	Plan B (RETURN_TO_POOL, 500 reserved):    ACTIVE 60, CANCELLED 40, EXPIRED 10
//
//	outstanding   600 + 300                     = 900
//	granted       the open grants: 100 + 20 + 60 = 180 (exercised and lapsed ones are not)
//	fully diluted 900 + 180                     = 1,080
//	exercised     50
//	reserved      1,000 + 500                   = 1,500
//	available     A: 1,000 - (100+20+50 open or exercised) - 30 retired     = 800
//	              B: 500 - 60 open, the cancelled 50 go back to the pool     = 440
//	              total 1,240
//
//	holders  600 / 1,080 = 55.555%, 300 / 1,080 = 27.777%, 180 / 1,080 = 16.666%.
//	         Floors in hundredths give 5555 + 2777 + 1666 = 9998; the two points left go to the
//	         largest remainders (.78 and .67): 55.55 + 27.78 + 16.67 = 100.00. Rounding each on
//	         its own gives 55.56 + 27.78 + 16.67 = 100.01.
//	classes  600 / 900 = 66.67%, 300 / 900 = 33.33%.
func TestSummaryCountsAndPool(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		pref := b.addClass(t, "Preferred", "PREFERRED")
		b.issueIn(t, b.class, b.ada, "CS-1", 600)
		b.issueIn(t, pref, b.babbage, "PS-1", 300)
		a := b.openPlan(t, "Plan A", 1000, "RETIRE")
		c := b.openPlan(t, "Plan B", 500, "RETURN_TO_POOL")
		b.grant(t, "A-1", a, b.carol, 100, "ACTIVE")
		b.grant(t, "A-2", a, b.carol, 20, "DRAFT")
		b.grant(t, "A-3", a, b.carol, 50, "EXERCISED")
		b.grant(t, "A-4", a, b.carol, 30, "CANCELLED")
		b.grant(t, "B-1", c, b.carol, 60, "ACTIVE")
		b.grant(t, "B-2", c, b.carol, 40, "CANCELLED")
		b.grant(t, "B-3", c, b.carol, 10, "EXPIRED")

		s := b.summary(t)
		tot := s.Totals
		if tot.OutstandingShares != 900 || tot.GrantedOptions != 180 || tot.FullyDilutedShares != 1080 {
			t.Errorf("outstanding %d granted %d fully diluted %d, want 900, 180, 1080", tot.OutstandingShares, tot.GrantedOptions, tot.FullyDilutedShares)
		}
		// The newBook plan reserves 1,000,000 and nothing is granted from it.
		if tot.ExercisedOptions != 50 || tot.ReservedOptions != 1000000+1500 || tot.AvailableOptions != 1000000+1240 {
			t.Errorf("exercised %d reserved %d available %d, want 50, 1001500, 1001240", tot.ExercisedOptions, tot.ReservedOptions, tot.AvailableOptions)
		}
		want := []struct {
			name string
			fd   int64
			pct  float64
		}{{"Ada Lovelace", 600, 55.55}, {"Babbage Capital", 300, 27.78}, {"Carol Engineer", 180, 16.67}}
		if len(s.ByStakeholder) != len(want) {
			t.Fatalf("holders: %+v", s.ByStakeholder)
		}
		for i, w := range want {
			if h := s.ByStakeholder[i]; h.Name != w.name || h.FullyDiluted != w.fd || h.OwnershipPct != w.pct {
				t.Errorf("holder %d: %+v, want %+v", i, h, w)
			}
		}
		if len(s.ByShareClass) != 2 || s.ByShareClass[0].OwnershipPct != 66.67 || s.ByShareClass[1].OwnershipPct != 33.33 {
			t.Errorf("classes: %+v", s.ByShareClass)
		}
		if h, c := sumOf(t, s); h != 100 || c != 100 {
			t.Errorf("the percentages add to %v and %v, want 100", h, c)
		}
	})
}

// TestSummaryOfNothingIsZero: no shares, no percentages, no division by zero.
func TestSummaryOfNothingIsZero(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		s := b.summary(t)
		if h, c := sumOf(t, s); h != 0 || c != 0 || s.Totals.FullyDilutedShares != 0 {
			t.Errorf("an empty cap table: %+v", s)
		}
	})
}

// TestPricedRoundMath: a $4.00 round on a company worth $51,400,000 before it.
//
//	before   Ada 10,000,000 shares + Carol 2,850,000 options = 12,850,000 fully diluted
//	         12,850,000 x $4.00                               = $51,400,000 pre-money
//	round    Babbage $8,000,000 / 4.00 = 2,000,000 shares; Fund $2,000,000 / 4.00 = 500,000
//	after    12,850,000 + 2,500,000 = 15,350,000 fully diluted, x $4.00 = $61,400,000
//	         = pre-money + $10,000,000 raised
//	holders  in hundredths of a percent, over 15,350,000:
//	           Ada    6514.66   Carol  1856.68   Babbage 1302.93   Fund 325.73
//	         floors 6514 + 1856 + 1302 + 325 = 9997; the three left go to the largest
//	         remainders (.93 Babbage, .73 Fund, .68 Carol): 65.14, 18.57, 13.03, 3.26.
func TestPricedRoundMath(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		post(t, app, b.org, http.MethodPost, "/v1/captable/stakeholders", http.StatusCreated, map[string]any{
			"name": "Fund", "email": "fund@example.com", "stakeholderType": "INSTITUTION", "currentRelationship": "INVESTOR",
		})
		fund := ""
		_, body := req(t, app, http.MethodGet, "/v1/captable/stakeholders", b.org, nil)
		var hs []struct{ ID, Email string }
		_ = json.Unmarshal(body, &hs)
		for _, h := range hs {
			if h.Email == "fund@example.com" {
				fund = h.ID
			}
		}
		b.issueIn(t, b.class, b.ada, "CS-1", 10000000)
		pool := b.openPlan(t, "Pool", 3000000, "RETIRE")
		b.grant(t, "G-1", pool, b.carol, 2850000, "ACTIVE")
		round := post(t, app, b.org, http.MethodPost, "/v1/captable/rounds", http.StatusCreated, map[string]any{
			"name": "Series A", "roundType": "PRICED", "targetAmount": 10000000, "shareClassId": b.class,
			"pricePerShare": 4.0, "preMoneyValuation": 51400000,
		})["id"].(string)
		for holder, want := range map[string]float64{b.babbage: 2000000, fund: 500000} {
			amount := want * 4
			out := post(t, app, b.org, http.MethodPost, "/v1/captable/rounds/"+round+"/investments", http.StatusCreated, map[string]any{
				"stakeholderId": holder, "amount": amount, "date": "2026-05-15",
			})
			if out["sharesIssued"].(float64) != want {
				t.Errorf("$%v at $4.00 issued %v shares, want %v", amount, out["sharesIssued"], want)
			}
		}

		s := b.summary(t)
		if s.Totals.FullyDilutedShares != 15350000 {
			t.Fatalf("fully diluted after the round: %d, want 15,350,000", s.Totals.FullyDilutedShares)
		}
		if post := float64(s.Totals.FullyDilutedShares) * 4; post != 51400000+10000000 {
			t.Errorf("post-money %v, want pre-money 51,400,000 + raised 10,000,000", post)
		}
		if s.Rounds.TotalRaised != 10000000 {
			t.Errorf("raised %v", s.Rounds.TotalRaised)
		}
		want := []struct {
			name string
			pct  float64
		}{{"Ada Lovelace", 65.14}, {"Carol Engineer", 18.57}, {"Babbage Capital", 13.03}, {"Fund", 3.26}}
		for i, w := range want {
			if h := s.ByStakeholder[i]; h.Name != w.name || h.OwnershipPct != w.pct {
				t.Errorf("holder %d: %s %v, want %s %v", i, h.Name, h.OwnershipPct, w.name, w.pct)
			}
		}
		if h, _ := sumOf(t, s); h != 100 {
			t.Errorf("the holders add to %v", h)
		}
	})
}

// TestInvestmentSharesAreExact: money is divided as written. $0.30 at $0.10 buys 3
// shares (binary floats say 2.9999999999999996), $1,000 at $3.00 buys 333, and $2.99 at
// $3.00 buys none and is refused.
func TestInvestmentSharesAreExact(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		for _, c := range []struct {
			price, amount float64
			want          float64
		}{{0.10, 0.30, 3}, {3, 1000, 333}, {3, 2.99, 0}} {
			round := post(t, app, b.org, http.MethodPost, "/v1/captable/rounds", http.StatusCreated, map[string]any{
				"name": "R", "roundType": "PRICED", "targetAmount": 1000, "shareClassId": b.class, "pricePerShare": c.price,
			})["id"].(string)
			code, body := req(t, app, http.MethodPost, "/v1/captable/rounds/"+round+"/investments", b.org, map[string]any{
				"stakeholderId": b.babbage, "amount": c.amount, "date": "2026-05-15",
			})
			if c.want == 0 {
				if code != http.StatusBadRequest {
					t.Errorf("$%v at $%v: want 400, got %d (%s)", c.amount, c.price, code, body)
				}
				continue
			}
			var out captableInvested
			if err := json.Unmarshal(body, &out); err != nil || code != http.StatusCreated || float64(out.SharesIssued) != c.want {
				t.Errorf("$%v at $%v: %d %s, want %v shares", c.amount, c.price, code, body, c.want)
			}
		}
	})
}

// TestVestingOnTheLists: dates are chosen so the answer does not depend on today. A
// grant that started in 2000 with a four-year term is fully vested, one that starts in
// 2999 has none, a vesting start date outranks the issue date, a certificate with no
// vesting start vests from its issue date, and no term is fully vested.
func TestVestingOnTheLists(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		cert := func(id string, years int64, start string) {
			body := map[string]any{
				"stakeholderId": b.ada, "shareClassId": b.class, "certificateId": id, "quantity": 1000,
				"status": "ACTIVE", "issueDate": "2999-01-01", "boardApprovalDate": "2999-01-01",
				"cliffYears": 1, "vestingYears": years,
			}
			if start != "" {
				body["vestingStartDate"] = start
			}
			post(t, app, b.org, http.MethodPost, "/v1/captable/shares", http.StatusCreated, body)
		}
		cert("OLD", 4, "2000-01-01") // the vesting start date, not the 2999 issue date
		cert("NEW", 4, "")           // no start date: the 2999 issue date
		cert("FREE", 0, "")          // no term
		code, body := req(t, app, http.MethodGet, "/v1/captable/shares", b.org, nil)
		var shares captableShares
		if err := json.Unmarshal(body, &shares); err != nil || code != http.StatusOK {
			t.Fatalf("shares: %d %s", code, body)
		}
		got := map[string]int64{}
		for _, s := range shares.Data {
			got[s.CertificateID] = s.Vested
		}
		if got["OLD"] != 1000 || got["NEW"] != 0 || got["FREE"] != 1000 {
			t.Errorf("vested by certificate: %v, want OLD 1000, NEW 0, FREE 1000", got)
		}

		plan := b.openPlan(t, "Plan", 5000, "RETIRE")
		for id, start := range map[string]string{"OLD": "2000-01-01", "NEW": "2999-01-01"} {
			post(t, app, b.org, http.MethodPost, "/v1/captable/options", http.StatusCreated, map[string]any{
				"grantId": id, "stakeholderId": b.carol, "equityPlanId": plan, "quantity": 400,
				"exercisePrice": 1, "type": "NSO", "status": "ACTIVE", "cliffYears": 1, "vestingYears": 4,
				"issueDate": "2026-01-01", "expirationDate": "3009-01-01", "vestingStartDate": start,
				"boardApprovalDate": "2026-01-01", "rule144Date": "2026-01-01",
			})
		}
		_, body = req(t, app, http.MethodGet, "/v1/captable/options", b.org, nil)
		var opts captableOptions
		if err := json.Unmarshal(body, &opts); err != nil {
			t.Fatal(err)
		}
		vestedOpts := map[string]int64{}
		for _, o := range opts.Data {
			vestedOpts[o.GrantID] = o.Vested
		}
		if vestedOpts["OLD"] != 400 || vestedOpts["NEW"] != 0 {
			t.Errorf("vested by grant: %v, want OLD 400, NEW 0", vestedOpts)
		}
	})
}

// TestRoundConversions: what the SAFEs and notes become at a priced round.
//
//	before   Ada 8,000,000 shares and the 1,000,000 the book's plan leaves available,
//	         no grants: base 9,000,000
//	round    Series A, $2.00, closed 2026-07-01
//	note     CN-1 $100,000 at 8% from 2026-01-01: 181 days, 100,000 x 8% x 181/365 = $3,967.12
//	         on a $10M cap, pre-money, so $10M / 9,000,000 = $1.111: 103,967.12 x 0.9 = 93,570.4
//	         shares (its 20% discount, $1.60, would give 64,979)
//	SAFE     SAFE-1 $1,000,000 on a $10M post-money cap: f = 0.1 of the capitalization
//	         that counts the note's 93,570.408 shares too:
//	         K = (9,000,000 + 93,570.408) / 0.9 = 10,103,967.12, so the SAFE gets 1,010,396.7
//	A DRAFT SAFE is not converting and is left out.
func TestRoundConversions(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		b.issueIn(t, b.class, b.ada, "CS-1", 8000000)
		post(t, app, b.org, http.MethodPost, "/v1/captable/safes", http.StatusCreated, map[string]any{
			"publicId": "SAFE-1", "stakeholderId": b.babbage, "capital": 1000000, "type": "POST_MONEY",
			"status": "ACTIVE", "valuationCap": 10000000, "issueDate": "2026-01-01", "boardApprovalDate": "2026-01-01",
		})
		post(t, app, b.org, http.MethodPost, "/v1/captable/safes", http.StatusCreated, map[string]any{
			"publicId": "SAFE-2", "stakeholderId": b.carol, "capital": 5000000, "type": "POST_MONEY",
			"status": "DRAFT", "valuationCap": 10000000, "issueDate": "2026-01-01", "boardApprovalDate": "2026-01-01",
		})
		post(t, app, b.org, http.MethodPost, "/v1/captable/convertibles", http.StatusCreated, map[string]any{
			"publicId": "CN-1", "stakeholderId": b.carol, "capital": 100000, "type": "NOTE",
			"status": "ACTIVE", "conversionCap": 10000000, "discountRate": 20, "interestRate": 8,
			"issueDate": "2026-01-01", "boardApprovalDate": "2026-01-01",
		})
		round := post(t, app, b.org, http.MethodPost, "/v1/captable/rounds", http.StatusCreated, map[string]any{
			"name": "Series A", "roundType": "PRICED", "targetAmount": 5000000, "shareClassId": b.class, "pricePerShare": 2.0,
		})["id"].(string)
		post(t, app, b.org, http.MethodPost, "/v1/captable/rounds/"+round+"/close", http.StatusOK, map[string]any{"closeDate": "2026-07-01"})

		_, body := req(t, app, http.MethodGet, "/v1/captable/rounds/"+round, b.org, nil)
		var d captableRoundDetail
		if err := json.Unmarshal(body, &d); err != nil {
			t.Fatalf("decode: %v (%s)", err, body)
		}
		if len(d.Conversions) != 2 {
			t.Fatalf("want the note and the one ACTIVE SAFE, got %+v", d.Conversions)
		}
		note, safe := d.Conversions[0], d.Conversions[1]
		if note.Instrument != "NOTE" || note.PublicID != "CN-1" || note.Interest != 3967.12 || note.Shares != 93570 || note.Capital != 100000 {
			t.Errorf("note: %+v, want interest 3967.12 and 93,570 shares", note)
		}
		if safe.Instrument != "SAFE" || safe.PublicID != "SAFE-1" || safe.Interest != 0 || safe.Shares != 1010396 {
			t.Errorf("SAFE: %+v, want 1,010,396 shares", safe)
		}

		// A round with no price converts nothing, and says so with an empty list.
		bridge := post(t, app, b.org, http.MethodPost, "/v1/captable/rounds", http.StatusCreated, map[string]any{
			"name": "Bridge", "roundType": "SAFE", "targetAmount": 1000,
		})["id"].(string)
		_, body = req(t, app, http.MethodGet, "/v1/captable/rounds/"+bridge, b.org, nil)
		var e map[string]any
		_ = json.Unmarshal(body, &e)
		if c, ok := e["conversions"].([]any); !ok || len(c) != 0 {
			t.Errorf("an unpriced round has no conversions: %s", body)
		}
	})
}

// TestSharesAreWholeNumbers: a certificate, a grant and a transfer count whole shares,
// and a draft certificate is still outstanding (delete it to take it off).
func TestSharesAreWholeNumbers(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		b := newBook(t, app, "acme")
		issue := func(qty any) int {
			code, _ := req(t, app, http.MethodPost, "/v1/captable/shares", b.org, map[string]any{
				"stakeholderId": b.ada, "shareClassId": b.class, "certificateId": "X", "quantity": qty,
				"status": "ACTIVE", "issueDate": "2026-01-10", "boardApprovalDate": "2026-01-10",
				"cliffYears": 0, "vestingYears": 0,
			})
			return code
		}
		for _, qty := range []any{1.5, "1.5", 0, -3, "many"} {
			if code := issue(qty); code != http.StatusBadRequest {
				t.Errorf("issuing %v shares: want 400, got %d", qty, code)
			}
		}
		if code := issue("2.0"); code != http.StatusCreated {
			t.Errorf("issuing \"2.0\" shares is the whole number 2: got %d", code)
		}
		src := b.issue(t, b.ada, "CS-1", 10, "2026-01-10")
		if code, _ := req(t, app, http.MethodPost, "/v1/captable/shares/transfer", b.org, map[string]any{
			"shareId": src, "toStakeholderId": b.babbage, "quantity": 2.5, "certificateId": "CS-2",
		}); code != http.StatusBadRequest {
			t.Errorf("transferring 2.5 shares: want 400, got %d", code)
		}

		// A DRAFT certificate counts: outstanding is what is on the table.
		post(t, app, b.org, http.MethodPost, "/v1/captable/shares", http.StatusCreated, map[string]any{
			"stakeholderId": b.carol, "shareClassId": b.class, "certificateId": "DRAFT-1", "quantity": 5,
			"status": "DRAFT", "issueDate": "2026-01-10", "boardApprovalDate": "2026-01-10",
			"cliffYears": 0, "vestingYears": 0,
		})
		if s := b.summary(t); s.Totals.OutstandingShares != 2+10+5 {
			t.Errorf("outstanding %d, want 17", s.Totals.OutstandingShares)
		}
	})
}
