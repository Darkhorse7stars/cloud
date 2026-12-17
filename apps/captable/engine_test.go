package captable

import (
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

// TestCleanRoomEngineEdgeCases verifies domain invariants and edge cases of the
// native Go cap-table engine: numeric-string coercion, batch all-or-nothing
// stakeholder validation and email dedup, full vs partial share transfers with
// atomic rollback on conflict, share-class amendment preserving idx/prefix,
// conflict 409s across all unique identifiers, priced vs non-priced round
// investments, closed-round and sub-share refusals, NUL-byte dialect rejection,
// and deterministic fully-diluted ownership rounding.
func TestCleanRoomEngineEdgeCases(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		const org = "edgeco"

		// 1. Stakeholder batch validation is all-or-nothing; dedup skips existing emails.
		code, body := req(t, app, http.MethodPost, "/v1/captable/stakeholders", org, []map[string]any{
			{"name": "Valid Holder", "email": "valid@edge.co", "stakeholderType": "INDIVIDUAL", "currentRelationship": "FOUNDER"},
			{"name": "Bad Email", "email": "not-an-email", "stakeholderType": "INDIVIDUAL", "currentRelationship": "FOUNDER"},
		})
		if code != http.StatusBadRequest {
			t.Fatalf("bad batch want 400, got %d (%s)", code, body)
		}
		_, listBody := req(t, app, http.MethodGet, "/v1/captable/stakeholders", org, nil)
		if string(listBody) != "[]" {
			t.Fatalf("failed batch leaked rows: %s", listBody)
		}

		// Valid batch + re-import dedup.
		code, body = req(t, app, http.MethodPost, "/v1/captable/stakeholders", org, []map[string]any{
			{"name": "Alice", "email": "alice@edge.co", "stakeholderType": "INDIVIDUAL", "currentRelationship": "FOUNDER"},
			{"name": "Bob", "email": "bob@edge.co", "stakeholderType": "INDIVIDUAL", "currentRelationship": "EMPLOYEE"},
			{"name": "Carol VC", "email": "carol@vc.co", "stakeholderType": "INSTITUTION", "currentRelationship": "INVESTOR"},
		})
		if code != http.StatusCreated {
			t.Fatalf("valid batch want 201, got %d (%s)", code, body)
		}
		code, body = req(t, app, http.MethodPost, "/v1/captable/stakeholders", org, []map[string]any{
			{"name": "Alice Dup", "email": "alice@edge.co", "stakeholderType": "INDIVIDUAL", "currentRelationship": "FOUNDER"},
			{"name": "Dave", "email": "dave@edge.co", "stakeholderType": "INDIVIDUAL", "currentRelationship": "ADVISOR"},
		})
		if code != http.StatusCreated {
			t.Fatalf("dedup batch want 201, got %d (%s)", code, body)
		}
		var added struct {
			Inserted int `json:"inserted"`
		}
		if err := json.Unmarshal(body, &added); err != nil || added.Inserted != 1 {
			t.Fatalf("dedup inserted=%d want 1 (%s)", added.Inserted, body)
		}

		idsByEmail := map[string]string{}
		_, listBody = req(t, app, http.MethodGet, "/v1/captable/stakeholders", org, nil)
		var holders []captableStakeholder
		if err := json.Unmarshal(listBody, &holders); err != nil {
			t.Fatalf("decode stakeholders: %v", err)
		}
		for _, h := range holders {
			idsByEmail[h.Email] = h.ID
		}
		alice, bob, carol := idsByEmail["alice@edge.co"], idsByEmail["bob@edge.co"], idsByEmail["carol@vc.co"]

		// 2. Share class creation with COERCED numeric strings, then amendment preserving idx/prefix.
		code, body = req(t, app, http.MethodPost, "/v1/captable/classes", org, map[string]any{
			"name": "Common", "classType": "COMMON", "initialSharesAuthorized": "10000000",
			"boardApprovalDate": "2026-01-01", "stockholderApprovalDate": "2026-01-01",
			"votesPerShare": "1", "parValue": "0.0001", "pricePerShare": "0.001", "seniority": "0",
			"conversionRights":              "CONVERTS_TO_FUTURE_ROUND",
			"liquidationPreferenceMultiple": "1", "participationCapMultiple": "0",
		})
		if code != http.StatusCreated {
			t.Fatalf("create common with numeric strings want 201, got %d (%s)", code, body)
		}
		var createdClass captableCreated
		_ = json.Unmarshal(body, &createdClass)

		// Preferred class converting to Common gets prefix "PS" and idx 2.
		code, body = req(t, app, http.MethodPost, "/v1/captable/classes", org, map[string]any{
			"name": "Series A", "classType": "PREFERRED", "initialSharesAuthorized": "5000000",
			"boardApprovalDate": "2026-02-01", "stockholderApprovalDate": "2026-02-01",
			"votesPerShare": "1", "parValue": "0.0001", "pricePerShare": "2.50", "seniority": "1",
			"conversionRights": "CONVERTS_TO_SHARE_CLASS_ID", "convertsToShareClassId": createdClass.ID,
			"liquidationPreferenceMultiple": "1", "participationCapMultiple": "0",
		})
		if code != http.StatusCreated {
			t.Fatalf("create preferred want 201, got %d (%s)", code, body)
		}
		var prefClass captableCreated
		_ = json.Unmarshal(body, &prefClass)

		// Amend preferred class: authorized updated, idx (2) and prefix ("PS") preserved.
		code, body = req(t, app, http.MethodPatch, "/v1/captable/classes/"+prefClass.ID, org, map[string]any{
			"name": "Series A Amended", "classType": "PREFERRED", "initialSharesAuthorized": "6000000",
			"boardApprovalDate": "2026-02-01", "stockholderApprovalDate": "2026-02-01",
			"votesPerShare": "1", "parValue": "0.0001", "pricePerShare": "3.00", "seniority": "1",
			"conversionRights": "CONVERTS_TO_SHARE_CLASS_ID", "convertsToShareClassId": createdClass.ID,
			"liquidationPreferenceMultiple": "1.5", "participationCapMultiple": "3",
		})
		if code != http.StatusOK {
			t.Fatalf("amend preferred want 200, got %d (%s)", code, body)
		}
		_, scBody := req(t, app, http.MethodGet, "/v1/captable/classes", org, nil)
		var classes []captableShareClass
		_ = json.Unmarshal(scBody, &classes)
		if len(classes) != 2 || classes[0].Prefix != "CS" || classes[1].Prefix != "PS" ||
			classes[1].Idx != 2 || classes[1].InitialSharesAuthorized != 6000000 {
			t.Fatalf("unexpected share classes after amend: %+v", classes)
		}

		// Amending unknown class returns 404.
		code, _ = req(t, app, http.MethodPatch, "/v1/captable/classes/missing", org, map[string]any{
			"name": "X", "classType": "COMMON", "initialSharesAuthorized": 100,
			"boardApprovalDate": "2026-01-01", "stockholderApprovalDate": "2026-01-01",
			"votesPerShare": 1, "parValue": 0, "pricePerShare": 0, "seniority": 0,
			"conversionRights":              "CONVERTS_TO_FUTURE_ROUND",
			"liquidationPreferenceMultiple": 1, "participationCapMultiple": 0,
		})
		if code != http.StatusNotFound {
			t.Fatalf("amend missing class want 404, got %d", code)
		}

		// 3. Issue shares, then test partial transfer atomic rollback on duplicate certId,
		// partial transfer success, and full transfer (quantity omitted -> newShareId null).
		code, body = req(t, app, http.MethodPost, "/v1/captable/shares", org, map[string]any{
			"stakeholderId": alice, "shareClassId": createdClass.ID, "certificateId": "CS-1",
			"quantity": "1000", "status": "ACTIVE", "issueDate": "2026-01-05",
			"boardApprovalDate": "2026-01-05", "cliffYears": "1", "vestingYears": "4",
		})
		if code != http.StatusCreated {
			t.Fatalf("issue CS-1 want 201, got %d (%s)", code, body)
		}
		var share1 captableCreated
		_ = json.Unmarshal(body, &share1)

		// Partial transfer without certificateId -> 400.
		code, body = req(t, app, http.MethodPost, "/v1/captable/shares/transfer", org, map[string]any{
			"shareId": share1.ID, "toStakeholderId": bob, "quantity": 250,
		})
		if code != http.StatusBadRequest {
			t.Fatalf("partial transfer missing certId want 400, got %d (%s)", code, body)
		}

		// Partial transfer with duplicate certificateId -> 409 AND source quantity rolled back to 1000!
		code, body = req(t, app, http.MethodPost, "/v1/captable/shares/transfer", org, map[string]any{
			"shareId": share1.ID, "toStakeholderId": bob, "quantity": 250, "certificateId": "CS-1",
		})
		if code != http.StatusConflict {
			t.Fatalf("partial transfer dup certId want 409, got %d (%s)", code, body)
		}
		_, shBody := req(t, app, http.MethodGet, "/v1/captable/shares", org, nil)
		var shList captableShares
		_ = json.Unmarshal(shBody, &shList)
		if len(shList.Data) != 1 || shList.Data[0].Quantity != 1000 {
			t.Fatalf("source share mutated after 409 rollback: %+v", shList.Data)
		}

		// Partial transfer succeeds: Alice keeps 700, Bob gets 300 on CS-2.
		code, body = req(t, app, http.MethodPost, "/v1/captable/shares/transfer", org, map[string]any{
			"shareId": share1.ID, "toStakeholderId": bob, "quantity": "300", "certificateId": "CS-2",
		})
		if code != http.StatusOK {
			t.Fatalf("partial transfer want 200, got %d (%s)", code, body)
		}
		var tr captableTransferred
		_ = json.Unmarshal(body, &tr)
		if tr.NewShareID == nil || *tr.NewShareID == "" || tr.Transferred != 300 {
			t.Fatalf("partial transfer result mismatch: %+v", tr)
		}

		// Full transfer (quantity omitted): Bob's CS-2 reassigned to Carol, newShareId == null.
		code, body = req(t, app, http.MethodPost, "/v1/captable/shares/transfer", org, map[string]any{
			"shareId": *tr.NewShareID, "toStakeholderId": carol,
		})
		if code != http.StatusOK {
			t.Fatalf("full transfer want 200, got %d (%s)", code, body)
		}
		var trFull captableTransferred
		_ = json.Unmarshal(body, &trFull)
		if trFull.NewShareID != nil || trFull.Transferred != 300 {
			t.Fatalf("full transfer should have nil newShareId and transferred=300: %+v", trFull)
		}

		// 4. Duplicate grantId / SAFE publicId / convertible publicId return 409.
		code, body = req(t, app, http.MethodPost, "/v1/captable/plans", org, map[string]any{
			"name": "Pool", "boardApprovalDate": "2026-01-10", "initialSharesReserved": "500",
			"shareClassId": createdClass.ID, "defaultCancellatonBehavior": "RETURN_TO_POOL",
		})
		if code != http.StatusCreated {
			t.Fatalf("create plan want 201, got %d (%s)", code, body)
		}
		var plan captableCreated
		_ = json.Unmarshal(body, &plan)

		optPayload := map[string]any{
			"grantId": "OPT-1", "stakeholderId": bob, "equityPlanId": plan.ID,
			"quantity": "100", "exercisePrice": "0.1", "type": "ISO", "status": "ACTIVE",
			"cliffYears": "1", "vestingYears": "4", "issueDate": "2026-01-11",
			"expirationDate": "2036-01-11", "vestingStartDate": "2026-01-11",
			"boardApprovalDate": "2026-01-11", "rule144Date": "2026-07-11",
		}
		if c, b := req(t, app, http.MethodPost, "/v1/captable/options", org, optPayload); c != http.StatusCreated {
			t.Fatalf("grant option want 201, got %d (%s)", c, b)
		}
		if c, b := req(t, app, http.MethodPost, "/v1/captable/options", org, optPayload); c != http.StatusConflict {
			t.Fatalf("dup option want 409, got %d (%s)", c, b)
		}

		safePayload := map[string]any{
			"publicId": "S-1", "stakeholderId": carol, "capital": "50000",
			"type": "POST_MONEY", "status": "ACTIVE", "issueDate": "2026-01-12",
			"boardApprovalDate": "2026-01-12",
		}
		if c, b := req(t, app, http.MethodPost, "/v1/captable/safes", org, safePayload); c != http.StatusCreated {
			t.Fatalf("create safe want 201, got %d (%s)", c, b)
		}
		if c, b := req(t, app, http.MethodPost, "/v1/captable/safes", org, safePayload); c != http.StatusConflict {
			t.Fatalf("dup safe want 409, got %d (%s)", c, b)
		}

		notePayload := map[string]any{
			"publicId": "N-1", "stakeholderId": carol, "capital": "25000",
			"type": "NOTE", "status": "ACTIVE", "issueDate": "2026-01-13",
			"boardApprovalDate": "2026-01-13",
		}
		if c, b := req(t, app, http.MethodPost, "/v1/captable/convertibles", org, notePayload); c != http.StatusCreated {
			t.Fatalf("create note want 201, got %d (%s)", c, b)
		}
		if c, b := req(t, app, http.MethodPost, "/v1/captable/convertibles", org, notePayload); c != http.StatusConflict {
			t.Fatalf("dup note want 409, got %d (%s)", c, b)
		}

		// 5. Priced round: sub-share amount refused 400; valid amount rounds down; closed round refuses investment.
		code, body = req(t, app, http.MethodPost, "/v1/captable/rounds", org, map[string]any{
			"name": "Series A", "roundType": "PRICED", "targetAmount": "100000",
			"shareClassId": prefClass.ID, "pricePerShare": "3.00",
		})
		if code != http.StatusCreated {
			t.Fatalf("create priced round want 201, got %d (%s)", code, body)
		}
		var pricedRound captableCreated
		_ = json.Unmarshal(body, &pricedRound)

		// $2.99 at $3.00/share -> floor = 0 shares -> 400!
		if c, b := req(t, app, http.MethodPost, "/v1/captable/rounds/"+pricedRound.ID+"/investments", org, map[string]any{
			"stakeholderId": carol, "amount": "2.99",
		}); c != http.StatusBadRequest {
			t.Fatalf("sub-share investment want 400, got %d (%s)", c, b)
		}

		// $302.50 at $3.00/share -> floor = 100 shares!
		code, body = req(t, app, http.MethodPost, "/v1/captable/rounds/"+pricedRound.ID+"/investments", org, map[string]any{
			"stakeholderId": carol, "amount": "302.50",
		})
		if code != http.StatusCreated {
			t.Fatalf("priced investment want 201, got %d (%s)", code, body)
		}
		var inv captableInvested
		_ = json.Unmarshal(body, &inv)
		if inv.NewShareID == nil || *inv.NewShareID == "" {
			t.Fatalf("priced investment must issue a share: %s", body)
		}

		// Close round, then confirm further investment is refused 400.
		if c, b := req(t, app, http.MethodPost, "/v1/captable/rounds/"+pricedRound.ID+"/close", org, map[string]any{}); c != http.StatusOK {
			t.Fatalf("close round want 200, got %d (%s)", c, b)
		}
		if c, b := req(t, app, http.MethodPost, "/v1/captable/rounds/"+pricedRound.ID+"/investments", org, map[string]any{
			"stakeholderId": carol, "amount": "300",
		}); c != http.StatusBadRequest {
			t.Fatalf("investment into closed round want 400, got %d (%s)", c, b)
		}

		// Non-priced SAFE round: investment records money with newShareId == null and 0 shares.
		code, body = req(t, app, http.MethodPost, "/v1/captable/rounds", org, map[string]any{
			"name": "Bridge SAFE", "roundType": "SAFE", "targetAmount": "50000",
		})
		if code != http.StatusCreated {
			t.Fatalf("create SAFE round want 201, got %d (%s)", code, body)
		}
		var safeRound captableCreated
		_ = json.Unmarshal(body, &safeRound)
		code, body = req(t, app, http.MethodPost, "/v1/captable/rounds/"+safeRound.ID+"/investments", org, map[string]any{
			"stakeholderId": carol, "amount": "10000",
		})
		if code != http.StatusCreated {
			t.Fatalf("SAFE round investment want 201, got %d (%s)", code, body)
		}
		var safeInv captableInvested
		_ = json.Unmarshal(body, &safeInv)
		if safeInv.NewShareID != nil {
			t.Fatalf("non-priced investment must not issue shares: %s", body)
		}

		// 6. Verify deterministic fully-diluted cap table math:
		// Alice: 700 shares, 0 options = 700 (58.34%)
		// Carol: 300 (CS-2) + 100 (Series A) = 400 shares, 0 options = 400 (33.33%)
		// Bob: 0 shares, 100 options = 100 (8.33%)
		// Dave: 0 shares, 0 options = 0 (0%)
		// Each is a third of a point over a hundredth, so rounding them alone gives
		// 99.99; the point left over goes to the largest holder, and they add to 100.00.
		// Total outstanding = 1100, grantedOptions = 100, fullyDiluted = 1200.
		code, body = req(t, app, http.MethodGet, "/v1/captable/summary", org, nil)
		if code != http.StatusOK {
			t.Fatalf("summary want 200, got %d (%s)", code, body)
		}
		var sum captableSummary
		if err := json.Unmarshal(body, &sum); err != nil {
			t.Fatalf("decode summary: %v", err)
		}
		if sum.Totals.OutstandingShares != 1100 || sum.Totals.GrantedOptions != 100 || sum.Totals.FullyDilutedShares != 1200 {
			t.Fatalf("unexpected totals: %+v", sum.Totals)
		}
		if sum.Convertibles.Safes.Count != 1 || sum.Convertibles.Safes.Capital != 50000 ||
			sum.Convertibles.Notes.Count != 1 || sum.Convertibles.Notes.Capital != 25000 {
			t.Fatalf("unexpected convertibles: %+v", sum.Convertibles)
		}
		if sum.Rounds.Count != 2 || sum.Rounds.TotalRaised != 10302.50 {
			t.Fatalf("unexpected rounds: %+v", sum.Rounds)
		}
		if len(sum.ByStakeholder) != 4 ||
			sum.ByStakeholder[0].Name != "Alice" || sum.ByStakeholder[0].OwnershipPct != 58.34 ||
			sum.ByStakeholder[1].Name != "Carol VC" || sum.ByStakeholder[1].OwnershipPct != 33.33 ||
			sum.ByStakeholder[2].Name != "Bob" || sum.ByStakeholder[2].OwnershipPct != 8.33 ||
			sum.ByStakeholder[3].Name != "Dave" || sum.ByStakeholder[3].OwnershipPct != 0 {
			t.Fatalf("unexpected byStakeholder ordering/percentages: %+v", sum.ByStakeholder)
		}

		// 7. Dialect text refusal: NUL byte rejected with 400 on both SQLite and PostgreSQL.
		if c, b := req(t, app, http.MethodPut, "/v1/captable/company", org, map[string]any{
			"name": "Bad\x00Name",
		}); c != http.StatusBadRequest {
			t.Fatalf("NUL byte in company name want 400, got %d (%s)", c, b)
		}
	})
}
