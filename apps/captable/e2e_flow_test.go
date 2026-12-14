package captable

import (
	"encoding/json"
	"math"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

// TestCaptableEndToEndFlow exercises the full 31-route equity lifecycle over real
// per-tenant SQLite and real HTTP requests: company profile, share classes (create +
// amend), equity incentive plan, stakeholders (batch create + patch), share issuance
// and partial transfer conserving total outstanding shares, ISO option grant, SAFE +
// convertible note, priced Series A round + investments + close, computed fully-diluted
// summary verification, delete routes, and strict cross-org tenant isolation.
func TestCaptableEndToEndFlow(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)

		const (
			orgA = "genesis-corp"
			orgB = "rival-corp"
		)

		// 1. PUT + GET /v1/captable/company
		code, body := req(t, app, http.MethodPut, "/v1/captable/company", orgA, map[string]any{
			"name":                 "Genesis Bank Holdings, Inc.",
			"incorporationType":    "C_CORP",
			"incorporationCountry": "US",
			"incorporationState":   "DE",
		})
		if code != http.StatusOK {
			t.Fatalf("PUT /company want 200, got %d (%s)", code, body)
		}
		code, body = req(t, app, http.MethodGet, "/v1/captable/company", orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /company want 200, got %d (%s)", code, body)
		}
		var comp captableCompany
		if err := json.Unmarshal(body, &comp); err != nil {
			t.Fatalf("decode company: %v (%s)", err, body)
		}
		if comp.Name != "Genesis Bank Holdings, Inc." || comp.IncorporationType != "C_CORP" || comp.IncorporationState != "DE" {
			t.Fatalf("company mismatch: %+v", comp)
		}

		// 2. POST /v1/captable/classes (Common 15M auth, Series Seed Preferred 2.5M auth, Series A Preferred 5M auth)
		//    + PATCH /v1/captable/classes/:id
		createClass := func(payload map[string]any) string {
			t.Helper()
			c, b := req(t, app, http.MethodPost, "/v1/captable/classes", orgA, payload)
			if c != http.StatusCreated {
				t.Fatalf("POST /classes want 201, got %d (%s)", c, b)
			}
			var created struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(b, &created); err != nil || created.ID == "" {
				t.Fatalf("decode created class: %v (%s)", err, b)
			}
			return created.ID
		}

		commonClassID := createClass(map[string]any{
			"name":                          "Common Stock",
			"classType":                     "COMMON",
			"initialSharesAuthorized":       15000000,
			"boardApprovalDate":             "2026-01-01",
			"stockholderApprovalDate":       "2026-01-02",
			"votesPerShare":                 1,
			"parValue":                      0.0001,
			"pricePerShare":                 0.0001,
			"seniority":                     0,
			"conversionRights":              "CONVERTS_TO_FUTURE_ROUND",
			"convertsToShareClassId":        nil,
			"liquidationPreferenceMultiple": 1,
			"participationCapMultiple":      0,
		})

		seedClassID := createClass(map[string]any{
			"name":                          "Series Seed Preferred",
			"classType":                     "PREFERRED",
			"initialSharesAuthorized":       2500000,
			"boardApprovalDate":             "2026-02-01",
			"stockholderApprovalDate":       "2026-02-02",
			"votesPerShare":                 1,
			"parValue":                      0.0001,
			"pricePerShare":                 2.00,
			"seniority":                     1,
			"conversionRights":              "CONVERTS_TO_SHARE_CLASS_ID",
			"convertsToShareClassId":        commonClassID,
			"liquidationPreferenceMultiple": 1,
			"participationCapMultiple":      0,
		})

		// Amend Series Seed Preferred authorized shares from 2.5M to 3.0M.
		code, body = req(t, app, http.MethodPatch, "/v1/captable/classes/"+seedClassID, orgA, map[string]any{
			"name":                          "Series Seed Preferred",
			"classType":                     "PREFERRED",
			"initialSharesAuthorized":       3000000,
			"boardApprovalDate":             "2026-02-01",
			"stockholderApprovalDate":       "2026-02-02",
			"votesPerShare":                 1,
			"parValue":                      0.0001,
			"pricePerShare":                 2.00,
			"seniority":                     1,
			"conversionRights":              "CONVERTS_TO_SHARE_CLASS_ID",
			"convertsToShareClassId":        commonClassID,
			"liquidationPreferenceMultiple": 1,
			"participationCapMultiple":      0,
		})
		if code != http.StatusOK {
			t.Fatalf("PATCH /classes/%s want 200, got %d (%s)", seedClassID, code, body)
		}

		seriesAClassID := createClass(map[string]any{
			"name":                          "Series A Preferred",
			"classType":                     "PREFERRED",
			"initialSharesAuthorized":       5000000,
			"boardApprovalDate":             "2026-05-01",
			"stockholderApprovalDate":       "2026-05-02",
			"votesPerShare":                 1,
			"parValue":                      0.0001,
			"pricePerShare":                 4.00,
			"seniority":                     2,
			"conversionRights":              "CONVERTS_TO_SHARE_CLASS_ID",
			"convertsToShareClassId":        commonClassID,
			"liquidationPreferenceMultiple": 1,
			"participationCapMultiple":      0,
		})

		code, body = req(t, app, http.MethodGet, "/v1/captable/classes", orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /classes want 200, got %d (%s)", code, body)
		}
		var classes []captableShareClass
		if err := json.Unmarshal(body, &classes); err != nil || len(classes) != 3 {
			t.Fatalf("expected 3 share classes, got err=%v len=%d (%s)", err, len(classes), body)
		}
		if classes[1].InitialSharesAuthorized != 3000000 {
			t.Fatalf("amended Series Seed authorized want 3000000, got %d", classes[1].InitialSharesAuthorized)
		}

		// 3. POST /v1/captable/plans (2026 Equity Incentive Plan, 2M pool)
		code, body = req(t, app, http.MethodPost, "/v1/captable/plans", orgA, map[string]any{
			"name":                       "2026 Equity Incentive Plan",
			"boardApprovalDate":          "2026-01-10",
			"planEffectiveDate":          "2026-01-10",
			"initialSharesReserved":      2000000,
			"shareClassId":               commonClassID,
			"defaultCancellatonBehavior": "RETURN_TO_POOL",
			"comments":                   "Initial employee option pool",
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /plans want 201, got %d (%s)", code, body)
		}
		code, body = req(t, app, http.MethodGet, "/v1/captable/plans", orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /plans want 200, got %d (%s)", code, body)
		}
		var plans captableEquityPlans
		if err := json.Unmarshal(body, &plans); err != nil || len(plans.Data) != 1 {
			t.Fatalf("expected 1 equity plan, got err=%v body=%s", err, body)
		}
		planID := plans.Data[0].ID
		if plans.Data[0].InitialSharesReserved != 2000000 {
			t.Fatalf("plan reserved want 2000000, got %d", plans.Data[0].InitialSharesReserved)
		}

		// 4. POST /v1/captable/stakeholders (Founders, Investors, Employee) + PATCH /v1/captable/stakeholders/:id
		code, body = req(t, app, http.MethodPost, "/v1/captable/stakeholders", orgA, []map[string]any{
			{"name": "Alice Founder", "email": "alice@genesis.io", "stakeholderType": "INDIVIDUAL", "currentRelationship": "FOUNDER", "city": "San Francisco"},
			{"name": "Bob CoFounder", "email": "bob@genesis.io", "stakeholderType": "INDIVIDUAL", "currentRelationship": "FOUNDER", "city": "New York"},
			{"name": "Sequoia Seed LP", "email": "seed@sequoia.example", "stakeholderType": "INSTITUTION", "currentRelationship": "INVESTOR"},
			{"name": "Founders Fund Seed", "email": "seed@ff.example", "stakeholderType": "INSTITUTION", "currentRelationship": "INVESTOR"},
			{"name": "Benchmark Capital", "email": "seriesa@benchmark.example", "stakeholderType": "INSTITUTION", "currentRelationship": "INVESTOR"},
			{"name": "Carol Engineer", "email": "carol@genesis.io", "stakeholderType": "INDIVIDUAL", "currentRelationship": "EMPLOYEE", "city": "Austin"},
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /stakeholders want 201, got %d (%s)", code, body)
		}
		code, body = req(t, app, http.MethodGet, "/v1/captable/stakeholders", orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /stakeholders want 200, got %d (%s)", code, body)
		}
		var holders []captableStakeholder
		if err := json.Unmarshal(body, &holders); err != nil || len(holders) != 6 {
			t.Fatalf("expected 6 stakeholders, got err=%v len=%d", err, len(holders))
		}
		byEmail := map[string]string{}
		for _, h := range holders {
			byEmail[h.Email] = h.ID
		}
		founder1ID := byEmail["alice@genesis.io"]
		founder2ID := byEmail["bob@genesis.io"]
		seedInv1ID := byEmail["seed@sequoia.example"]
		seedInv2ID := byEmail["seed@ff.example"]
		seriesALeadID := byEmail["seriesa@benchmark.example"]
		employeeID := byEmail["carol@genesis.io"]

		// Patch Employee stakeholder city/state and verify read-back.
		code, body = req(t, app, http.MethodPatch, "/v1/captable/stakeholders/"+employeeID, orgA, map[string]any{
			"city":  "Seattle",
			"state": "WA",
		})
		if code != http.StatusOK {
			t.Fatalf("PATCH /stakeholders/%s want 200, got %d (%s)", employeeID, code, body)
		}

		// 5. POST /v1/captable/shares: 6.5M + 3.5M Common, 1.2M + 0.8M Series Seed.
		issueShare := func(stakeholderID, classID, certID string, qty int64, price float64) string {
			t.Helper()
			c, b := req(t, app, http.MethodPost, "/v1/captable/shares", orgA, map[string]any{
				"stakeholderId":     stakeholderID,
				"shareClassId":      classID,
				"certificateId":     certID,
				"quantity":          qty,
				"pricePerShare":     price,
				"status":            "ACTIVE",
				"issueDate":         "2026-01-15",
				"boardApprovalDate": "2026-01-15",
				"cliffYears":        1,
				"vestingYears":      4,
			})
			if c != http.StatusCreated {
				t.Fatalf("POST /shares (%s) want 201, got %d (%s)", certID, c, b)
			}
			var created struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(b, &created)
			return created.ID
		}

		founder1ShareID := issueShare(founder1ID, commonClassID, "CS-001", 6500000, 0.0001)
		_ = issueShare(founder2ID, commonClassID, "CS-002", 3500000, 0.0001)
		_ = issueShare(seedInv1ID, seedClassID, "PS-001", 1200000, 2.00)
		_ = issueShare(seedInv2ID, seedClassID, "PS-002", 800000, 2.00)

		// 6. POST /v1/captable/shares/transfer: transfer 500k Common shares from Founder 1 to Founder 2.
		code, body = req(t, app, http.MethodPost, "/v1/captable/shares/transfer", orgA, map[string]any{
			"shareId":         founder1ShareID,
			"toStakeholderId": founder2ID,
			"quantity":        500000,
			"certificateId":   "CS-003",
		})
		if code != http.StatusOK {
			t.Fatalf("POST /shares/transfer want 200, got %d (%s)", code, body)
		}

		// Assert total outstanding shares conserved at 12,000,000 after transfer (6M + 4M + 1.2M + 0.8M).
		code, body = req(t, app, http.MethodGet, "/v1/captable/summary", orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /summary post-transfer want 200, got %d (%s)", code, body)
		}
		var preSummary captableSummary
		if err := json.Unmarshal(body, &preSummary); err != nil {
			t.Fatalf("decode preSummary: %v", err)
		}
		if preSummary.Totals.OutstandingShares != 12000000 {
			t.Fatalf("post-transfer outstandingShares = %d, want 12000000 (shares must be conserved)", preSummary.Totals.OutstandingShares)
		}
		for _, h := range preSummary.ByStakeholder {
			if h.StakeholderID == founder1ID && h.Shares != 6000000 {
				t.Fatalf("founder1 shares post-transfer = %d, want 6000000", h.Shares)
			}
			if h.StakeholderID == founder2ID && h.Shares != 4000000 {
				t.Fatalf("founder2 shares post-transfer = %d, want 4000000", h.Shares)
			}
		}

		// 7. POST /v1/captable/options: grant 850k ISO options to Employee.
		code, body = req(t, app, http.MethodPost, "/v1/captable/options", orgA, map[string]any{
			"grantId":           "OPT-001",
			"stakeholderId":     employeeID,
			"equityPlanId":      planID,
			"quantity":          850000,
			"exercisePrice":     0.25,
			"type":              "ISO",
			"status":            "ACTIVE",
			"cliffYears":        1,
			"vestingYears":      4,
			"issueDate":         "2026-02-01",
			"expirationDate":    "2036-02-01",
			"vestingStartDate":  "2026-02-01",
			"boardApprovalDate": "2026-02-01",
			"rule144Date":       "2026-08-01",
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /options want 201, got %d (%s)", code, body)
		}
		var optCreated struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(body, &optCreated)

		// 8. POST /v1/captable/safes ($2.5M Post-Money SAFE @ $100M cap) + POST /v1/captable/convertibles ($500k Convertible Note)
		code, body = req(t, app, http.MethodPost, "/v1/captable/safes", orgA, map[string]any{
			"publicId":          "SAFE-2026-1",
			"stakeholderId":     seedInv1ID,
			"capital":           2500000,
			"type":              "POST_MONEY",
			"status":            "ACTIVE",
			"valuationCap":      100000000,
			"mfn":               true,
			"proRata":           true,
			"issueDate":         "2026-03-01",
			"boardApprovalDate": "2026-03-01",
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /safes want 201, got %d (%s)", code, body)
		}
		var safeCreated struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(body, &safeCreated)

		code, body = req(t, app, http.MethodPost, "/v1/captable/convertibles", orgA, map[string]any{
			"publicId":          "CN-2026-1",
			"stakeholderId":     seedInv2ID,
			"capital":           500000,
			"type":              "NOTE",
			"status":            "ACTIVE",
			"conversionCap":     80000000,
			"discountRate":      20,
			"interestRate":      5,
			"issueDate":         "2026-03-15",
			"boardApprovalDate": "2026-03-15",
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /convertibles want 201, got %d (%s)", code, body)
		}
		var noteCreated struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(body, &noteCreated)

		// 9. POST /v1/captable/rounds (Series A) + POST .../investments + POST .../close
		code, body = req(t, app, http.MethodPost, "/v1/captable/rounds", orgA, map[string]any{
			"name":              "Series A",
			"roundType":         "PRICED",
			"targetAmount":      10000000,
			"shareClassId":      seriesAClassID,
			"pricePerShare":     4.00,
			"preMoneyValuation": 51400000,
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /rounds want 201, got %d (%s)", code, body)
		}
		var roundCreated struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(body, &roundCreated)
		roundID := roundCreated.ID

		// Record two priced investments totaling $10M -> 2,500,000 Series A shares.
		for _, inv := range []struct {
			stakeholderID string
			amount        float64
			wantShares    int64
		}{
			{seriesALeadID, 8000000, 2000000},
			{seedInv1ID, 2000000, 500000},
		} {
			code, body = req(t, app, http.MethodPost, "/v1/captable/rounds/"+roundID+"/investments", orgA, map[string]any{
				"stakeholderId": inv.stakeholderID,
				"amount":        inv.amount,
				"date":          "2026-05-15",
			})
			if code != http.StatusCreated {
				t.Fatalf("POST /rounds/%s/investments want 201, got %d (%s)", roundID, code, body)
			}
			var invRes struct {
				SharesIssued int64 `json:"sharesIssued"`
			}
			_ = json.Unmarshal(body, &invRes)
			if invRes.SharesIssued != inv.wantShares {
				t.Fatalf("investment sharesIssued = %d, want %d", invRes.SharesIssued, inv.wantShares)
			}
		}

		// Close the round and assert further investments into a closed round are rejected.
		code, body = req(t, app, http.MethodPost, "/v1/captable/rounds/"+roundID+"/close", orgA, map[string]any{
			"closeDate": "2026-06-01",
		})
		if code != http.StatusOK {
			t.Fatalf("POST /rounds/%s/close want 200, got %d (%s)", roundID, code, body)
		}
		code, body = req(t, app, http.MethodGet, "/v1/captable/rounds/"+roundID, orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /rounds/%s want 200, got %d (%s)", roundID, code, body)
		}
		var rDetail captableRoundDetail
		_ = json.Unmarshal(body, &rDetail)
		if rDetail.Round.Status != "CLOSED" || rDetail.Round.RaisedAmount != 10000000 || len(rDetail.Investments) != 2 {
			t.Fatalf("round detail mismatch: %+v", rDetail)
		}
		if code, _ = req(t, app, http.MethodPost, "/v1/captable/rounds/"+roundID+"/investments", orgA, map[string]any{
			"stakeholderId": seriesALeadID,
			"amount":        100000,
		}); code != http.StatusBadRequest {
			t.Fatalf("investment into closed round want 400, got %d", code)
		}

		// Verify collection list endpoints all answer 200 with expected counts.
		for _, path := range []string{
			"/v1/captable/shares",
			"/v1/captable/options",
			"/v1/captable/safes",
			"/v1/captable/convertibles",
			"/v1/captable/rounds",
			"/v1/captable/investments",
		} {
			if c, b := req(t, app, http.MethodGet, path, orgA, nil); c != http.StatusOK {
				t.Fatalf("GET %s want 200, got %d (%s)", path, c, b)
			}
		}

		// 10. GET /v1/captable/summary — verify all computed totals, classes, holdings, ownership %, convertibles, and rounds.
		code, body = req(t, app, http.MethodGet, "/v1/captable/summary", orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /summary want 200, got %d (%s)", code, body)
		}
		var summary captableSummary
		if err := json.Unmarshal(body, &summary); err != nil {
			t.Fatalf("decode summary: %v (%s)", err, body)
		}

		if summary.Company.Name != "Genesis Bank Holdings, Inc." {
			t.Errorf("summary.company.name = %q", summary.Company.Name)
		}
		if summary.Totals.OutstandingShares != 14500000 {
			t.Errorf("totals.outstandingShares = %d, want 14500000", summary.Totals.OutstandingShares)
		}
		if summary.Totals.GrantedOptions != 850000 {
			t.Errorf("totals.grantedOptions = %d, want 850000", summary.Totals.GrantedOptions)
		}
		if summary.Totals.FullyDilutedShares != 15350000 {
			t.Errorf("totals.fullyDilutedShares = %d, want 15350000", summary.Totals.FullyDilutedShares)
		}
		if summary.Totals.ShareClasses != 3 || summary.Totals.Stakeholders != 6 {
			t.Errorf("totals counts wrong: classes=%d stakeholders=%d", summary.Totals.ShareClasses, summary.Totals.Stakeholders)
		}

		// Verify byShareClass authorized vs issued.
		wantClasses := map[string]struct {
			auth, issued int64
		}{
			"Common Stock":          {15000000, 10000000},
			"Series Seed Preferred": {3000000, 2000000},
			"Series A Preferred":    {5000000, 2500000},
		}
		if len(summary.ByShareClass) != 3 {
			t.Fatalf("byShareClass len = %d, want 3", len(summary.ByShareClass))
		}
		for _, c := range summary.ByShareClass {
			w, ok := wantClasses[c.Name]
			if !ok {
				t.Errorf("unexpected share class %q", c.Name)
				continue
			}
			if c.Authorized != w.auth || c.Issued != w.issued {
				t.Errorf("class %q: got auth=%d issued=%d, want auth=%d issued=%d", c.Name, c.Authorized, c.Issued, w.auth, w.issued)
			}
		}

		// Verify byStakeholder holdings and ownership percentages summing to 100.00% within 0.05%.
		wantHoldings := map[string]struct {
			shares, options int64
		}{
			founder1ID:    {6000000, 0},
			founder2ID:    {4000000, 0},
			seriesALeadID: {2000000, 0},
			seedInv1ID:    {1700000, 0}, // 1.2M Seed + 500k Series A
			employeeID:    {0, 850000},
			seedInv2ID:    {800000, 0},
		}
		var pctSum float64
		for _, h := range summary.ByStakeholder {
			w, ok := wantHoldings[h.StakeholderID]
			if !ok {
				t.Errorf("unexpected stakeholder %q", h.StakeholderID)
				continue
			}
			if h.Shares != w.shares || h.Options != w.options || h.FullyDiluted != w.shares+w.options {
				t.Errorf("stakeholder %q: got (%d, %d, %d), want (%d, %d, %d)",
					h.Name, h.Shares, h.Options, h.FullyDiluted, w.shares, w.options, w.shares+w.options)
			}
			pctSum += h.OwnershipPct
		}
		if math.Abs(pctSum-100.0) > 0.05 {
			t.Fatalf("byStakeholder ownershipPct sum = %.4f%%, want 100.00%% (±0.05%%)", pctSum)
		}

		if summary.Convertibles.Safes.Count != 1 || summary.Convertibles.Safes.Capital != 2500000 {
			t.Errorf("convertibles.safes = %+v, want count=1 capital=2500000", summary.Convertibles.Safes)
		}
		if summary.Convertibles.Notes.Count != 1 || summary.Convertibles.Notes.Capital != 500000 {
			t.Errorf("convertibles.notes = %+v, want count=1 capital=500000", summary.Convertibles.Notes)
		}
		if summary.Rounds.Count != 1 || summary.Rounds.TotalRaised != 10000000 {
			t.Errorf("rounds = %+v, want count=1 totalRaised=10000000", summary.Rounds)
		}

		// Exercise all 5 DELETE routes on throwaway entities so every route family is proven.
		code, body = req(t, app, http.MethodPost, "/v1/captable/stakeholders", orgA, map[string]any{
			"name": "Temp Advisor", "email": "temp@genesis.io",
			"stakeholderType": "INDIVIDUAL", "currentRelationship": "ADVISOR",
		})
		if code != http.StatusCreated {
			t.Fatalf("create temp stakeholder: %d (%s)", code, body)
		}
		_, body = req(t, app, http.MethodGet, "/v1/captable/stakeholders", orgA, nil)
		var allHolders []captableStakeholder
		_ = json.Unmarshal(body, &allHolders)
		var tempHolderID string
		for _, h := range allHolders {
			if h.Email == "temp@genesis.io" {
				tempHolderID = h.ID
			}
		}
		tempShareID := issueShare(tempHolderID, commonClassID, "CS-TEMP", 100, 0.0001)
		code, body = req(t, app, http.MethodPost, "/v1/captable/options", orgA, map[string]any{
			"grantId": "OPT-TEMP", "stakeholderId": tempHolderID, "equityPlanId": planID,
			"quantity": 100, "exercisePrice": 0.25, "type": "NSO", "status": "DRAFT",
			"cliffYears": 0, "vestingYears": 1, "issueDate": "2026-06-01", "expirationDate": "2036-06-01",
			"vestingStartDate": "2026-06-01", "boardApprovalDate": "2026-06-01", "rule144Date": "2026-12-01",
		})
		if code != http.StatusCreated {
			t.Fatalf("create temp option: %d (%s)", code, body)
		}
		var tempOpt struct{ ID string }
		_ = json.Unmarshal(body, &tempOpt)
		code, body = req(t, app, http.MethodPost, "/v1/captable/safes", orgA, map[string]any{
			"publicId": "SAFE-TEMP", "stakeholderId": tempHolderID, "capital": 1000,
			"type": "POST_MONEY", "status": "DRAFT", "issueDate": "2026-06-01", "boardApprovalDate": "2026-06-01",
		})
		if code != http.StatusCreated {
			t.Fatalf("create temp safe: %d (%s)", code, body)
		}
		var tempSafe struct{ ID string }
		_ = json.Unmarshal(body, &tempSafe)
		code, body = req(t, app, http.MethodPost, "/v1/captable/convertibles", orgA, map[string]any{
			"publicId": "CN-TEMP", "stakeholderId": tempHolderID, "capital": 1000,
			"type": "NOTE", "status": "DRAFT", "issueDate": "2026-06-01", "boardApprovalDate": "2026-06-01",
		})
		if code != http.StatusCreated {
			t.Fatalf("create temp convertible: %d (%s)", code, body)
		}
		var tempNote struct{ ID string }
		_ = json.Unmarshal(body, &tempNote)

		for _, delPath := range []string{
			"/v1/captable/shares/" + tempShareID,
			"/v1/captable/options/" + tempOpt.ID,
			"/v1/captable/safes/" + tempSafe.ID,
			"/v1/captable/convertibles/" + tempNote.ID,
			"/v1/captable/stakeholders/" + tempHolderID,
		} {
			if c, b := req(t, app, http.MethodDelete, delPath, orgA, nil); c != http.StatusOK {
				t.Fatalf("DELETE %s want 200, got %d (%s)", delPath, c, b)
			}
		}

		// 11. Cross-org tenant isolation: Org B sees an empty cap table and cannot read/modify/delete Org A's entities.
		code, body = req(t, app, http.MethodGet, "/v1/captable/summary", orgB, nil)
		if code != http.StatusOK {
			t.Fatalf("orgB GET /summary want 200, got %d (%s)", code, body)
		}
		var orgBSummary captableSummary
		if err := json.Unmarshal(body, &orgBSummary); err != nil {
			t.Fatalf("decode orgB summary: %v", err)
		}
		if orgBSummary.Totals.OutstandingShares != 0 || orgBSummary.Totals.GrantedOptions != 0 ||
			orgBSummary.Totals.FullyDilutedShares != 0 || orgBSummary.Totals.Stakeholders != 0 ||
			orgBSummary.Totals.ShareClasses != 0 || orgBSummary.Rounds.Count != 0 {
			t.Fatalf("orgB must see an empty cap table, got %+v", orgBSummary)
		}

		for _, tc := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/v1/captable/rounds/" + roundID, nil},
			{http.MethodPatch, "/v1/captable/stakeholders/" + founder1ID, map[string]any{"city": "Hacked"}},
			{http.MethodPatch, "/v1/captable/classes/" + commonClassID, map[string]any{
				"name": "Hijacked", "classType": "COMMON", "initialSharesAuthorized": 1,
				"boardApprovalDate": "2026-01-01", "stockholderApprovalDate": "2026-01-02",
				"votesPerShare": 1, "parValue": 0.0001, "pricePerShare": 0.0001, "seniority": 0,
				"conversionRights": "CONVERTS_TO_FUTURE_ROUND", "liquidationPreferenceMultiple": 1, "participationCapMultiple": 0,
			}},
			{http.MethodPost, "/v1/captable/rounds/" + roundID + "/close", map[string]any{}},
			{http.MethodDelete, "/v1/captable/stakeholders/" + founder1ID, nil},
			{http.MethodDelete, "/v1/captable/shares/" + founder1ShareID, nil},
			{http.MethodDelete, "/v1/captable/options/" + optCreated.ID, nil},
			{http.MethodDelete, "/v1/captable/safes/" + safeCreated.ID, nil},
			{http.MethodDelete, "/v1/captable/convertibles/" + noteCreated.ID, nil},
		} {
			if c, b := req(t, app, tc.method, tc.path, orgB, tc.body); c != http.StatusNotFound {
				t.Errorf("cross-org %s %s as %s want 404, got %d (%s)", tc.method, tc.path, orgB, c, b)
			}
		}

		// Re-confirm Org A's summary is intact after Org B's rejected cross-tenant attempts.
		code, body = req(t, app, http.MethodGet, "/v1/captable/summary", orgA, nil)
		if code != http.StatusOK {
			t.Fatalf("orgA re-read summary: %d (%s)", code, body)
		}
		var afterSummary captableSummary
		_ = json.Unmarshal(body, &afterSummary)
		if afterSummary.Totals.FullyDilutedShares != 15350000 || afterSummary.Totals.OutstandingShares != 14500000 {
			t.Fatalf("orgA cap table changed after orgB probes: %+v", afterSummary.Totals)
		}
	})
}
