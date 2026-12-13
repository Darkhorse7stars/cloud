package captable

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cek"
)

// TestFullLifecycle drives the native Go cap-table engine against a REAL
// per-tenant SQLite through NewBase — the end-to-end proof that the engine's SQL
// matches the schema and that the whole cap-table lifecycle round-trips
// through Base: company → stakeholders → share class → equity plan → share
// issuance → options → SAFE → priced round + investment (dilution) → transfer →
// computed cap table. Any column/route drift fails here, not in production.
func newHost(t *testing.T) *engine {
	t.Helper()
	h, err := newEngine(t.TempDir())
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// do dispatches a route and returns (status, decoded body).
func do(t *testing.T, h *engine, org, route string, params map[string]string, body any) (int, any) {
	t.Helper()
	resp, err := h.Dispatch(context.Background(), org, goja.BaseRequest{Route: route, Params: params, Body: body})
	if err != nil {
		t.Fatalf("dispatch %s: %v", route, err)
	}
	var decoded any
	if len(resp.Body) > 0 {
		if err := json.Unmarshal(resp.Body, &decoded); err != nil {
			t.Fatalf("decode %s body %q: %v", route, resp.Body, err)
		}
	}
	return resp.Status, decoded
}

func mustStatus(t *testing.T, want, got int, route string, body any) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: status=%d want %d (body=%+v)", route, got, want, body)
	}
}

// firstID pulls the "id" of the first element of a list body that is either an
// array or a {data:[...]} wrapper.
func firstID(t *testing.T, body any) string {
	t.Helper()
	var arr []any
	switch v := body.(type) {
	case []any:
		arr = v
	case map[string]any:
		if d, ok := v["data"].([]any); ok {
			arr = d
		}
	}
	if len(arr) == 0 {
		t.Fatalf("no rows in %+v", body)
	}
	row, _ := arr[0].(map[string]any)
	id, _ := row["id"].(string)
	if id == "" {
		t.Fatalf("first row has no id: %+v", arr[0])
	}
	return id
}

func TestFullLifecycle(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		h := newHost(t)
		const org = "acme"

		// company seeded on open.
		st, body := do(t, h, org, "company.get", nil, nil)
		mustStatus(t, 200, st, "company.get", body)

		// add two stakeholders (array body).
		st, body = do(t, h, org, "stakeholders.add", nil, []map[string]any{
			{"name": "Ada Lovelace", "email": "ada@example.com", "stakeholderType": "INDIVIDUAL", "currentRelationship": "FOUNDER"},
			{"name": "Byron Fund", "email": "byron@example.com", "stakeholderType": "INSTITUTION", "currentRelationship": "INVESTOR"},
		})
		mustStatus(t, 201, st, "stakeholders.add", body)

		st, listBody := do(t, h, org, "stakeholders.list", nil, nil)
		mustStatus(t, 200, st, "stakeholders.list", listBody)
		arr, _ := listBody.([]any)
		if len(arr) != 2 {
			t.Fatalf("want 2 stakeholders, got %d", len(arr))
		}
		// find the founder + investor ids
		var founderID, investorID string
		for _, r := range arr {
			m := r.(map[string]any)
			if m["email"] == "ada@example.com" {
				founderID = m["id"].(string)
			} else {
				investorID = m["id"].(string)
			}
		}

		// create a share class.
		st, body = do(t, h, org, "shareClasses.create", nil, map[string]any{
			"name": "Common", "classType": "COMMON", "initialSharesAuthorized": 10000000,
			"boardApprovalDate": "2026-01-01", "stockholderApprovalDate": "2026-01-02",
			"votesPerShare": 1, "parValue": 0.0001, "pricePerShare": 0.0001, "seniority": 0,
			"conversionRights": "CONVERTS_TO_FUTURE_ROUND", "convertsToShareClassId": nil,
			"liquidationPreferenceMultiple": 1, "participationCapMultiple": 0,
		})
		mustStatus(t, 201, st, "shareClasses.create", body)
		_, scList := do(t, h, org, "shareClasses.list", nil, nil)
		shareClassID := firstID(t, scList)

		// issue 8,000,000 founder shares.
		st, body = do(t, h, org, "shares.add", nil, map[string]any{
			"stakeholderId": founderID, "shareClassId": shareClassID, "certificateId": "CS-1",
			"quantity": 8000000, "status": "ACTIVE", "issueDate": "2026-01-03",
			"boardApprovalDate": "2026-01-03", "companyLegends": []string{"US_SECURITIES_ACT"},
			"cliffYears": 0, "vestingYears": 4,
		})
		mustStatus(t, 201, st, "shares.add", body)

		// duplicate certificate → 409.
		st, dupBody := do(t, h, org, "shares.add", nil, map[string]any{
			"stakeholderId": founderID, "shareClassId": shareClassID, "certificateId": "CS-1",
			"quantity": 1, "status": "ACTIVE", "issueDate": "2026-01-03", "boardApprovalDate": "2026-01-03",
			"cliffYears": 0, "vestingYears": 0,
		})
		mustStatus(t, 409, st, "shares.add dup", dupBody)

		// cap table: founder owns 100% of 8,000,000.
		st, ct := do(t, h, org, "captable", nil, nil)
		mustStatus(t, 200, st, "captable", ct)
		ctm := ct.(map[string]any)
		totals := ctm["totals"].(map[string]any)
		if totals["outstandingShares"].(float64) != 8000000 {
			t.Fatalf("outstanding=%v want 8000000", totals["outstandingShares"])
		}

		// equity plan + option grant to founder.
		st, body = do(t, h, org, "equityPlans.create", nil, map[string]any{
			"name": "2026 Plan", "boardApprovalDate": "2026-01-05", "initialSharesReserved": 1000000,
			"shareClassId": shareClassID, "defaultCancellatonBehavior": "RETURN_TO_POOL",
		})
		mustStatus(t, 201, st, "equityPlans.create", body)
		_, epList := do(t, h, org, "equityPlans.list", nil, nil)
		equityPlanID := firstID(t, epList)

		st, body = do(t, h, org, "options.add", nil, map[string]any{
			"grantId": "GR-1", "stakeholderId": founderID, "equityPlanId": equityPlanID,
			"quantity": 500000, "exercisePrice": 0.10, "type": "ISO", "status": "ACTIVE",
			"cliffYears": 1, "vestingYears": 4, "issueDate": "2026-01-06", "expirationDate": "2036-01-06",
			"vestingStartDate": "2026-01-06", "boardApprovalDate": "2026-01-06", "rule144Date": "2026-07-06",
		})
		mustStatus(t, 201, st, "options.add", body)

		// SAFE from the investor.
		st, body = do(t, h, org, "safes.create", nil, map[string]any{
			"publicId": "SAFE-1", "stakeholderId": investorID, "capital": 250000,
			"type": "POST_MONEY", "status": "ACTIVE", "valuationCap": 10000000,
			"issueDate": "2026-01-07", "boardApprovalDate": "2026-01-07",
		})
		mustStatus(t, 201, st, "safes.create", body)

		// priced round: investor buys shares at $1.00 → 100,000 shares.
		st, roundBody := do(t, h, org, "rounds.create", nil, map[string]any{
			"name": "Seed", "roundType": "PRICED", "targetAmount": 1000000,
			"shareClassId": shareClassID, "pricePerShare": 1.0, "preMoneyValuation": 8000000,
		})
		mustStatus(t, 201, st, "rounds.create", roundBody)
		roundID := roundBody.(map[string]any)["id"].(string)

		st, invBody := do(t, h, org, "rounds.investments.add", map[string]string{"id": roundID}, map[string]any{
			"stakeholderId": investorID, "amount": 100000, "date": "2026-01-08",
		})
		mustStatus(t, 201, st, "rounds.investments.add", invBody)
		if invBody.(map[string]any)["sharesIssued"].(float64) != 100000 {
			t.Fatalf("sharesIssued=%v want 100000", invBody.(map[string]any)["sharesIssued"])
		}

		// cap table now: 8,100,000 outstanding, 8,600,000 fully diluted (+500k options).
		_, ct2 := do(t, h, org, "captable", nil, nil)
		t2 := ct2.(map[string]any)["totals"].(map[string]any)
		if t2["outstandingShares"].(float64) != 8100000 {
			t.Fatalf("outstanding=%v want 8100000", t2["outstandingShares"])
		}
		if t2["fullyDilutedShares"].(float64) != 8600000 {
			t.Fatalf("fullyDiluted=%v want 8600000", t2["fullyDilutedShares"])
		}

		// transfer 1,000,000 founder shares to the investor (partial → new cert).
		st, trBody := do(t, h, org, "shares.transfer", nil, map[string]any{
			"shareId": firstShareID(t, h, org), "toStakeholderId": investorID,
			"quantity": 1000000, "certificateId": "CS-2",
		})
		mustStatus(t, 200, st, "shares.transfer", trBody)

		// investor now holds 1,000,000 (transfer) + 100,000 (round) = 1,100,000 shares.
		_, ct3 := do(t, h, org, "captable", nil, nil)
		byStake := ct3.(map[string]any)["byStakeholder"].([]any)
		var investorShares float64
		for _, r := range byStake {
			m := r.(map[string]any)
			if m["stakeholderId"] == investorID {
				investorShares = m["shares"].(float64)
			}
		}
		if investorShares != 1100000 {
			t.Fatalf("investor shares=%v want 1100000", investorShares)
		}
		t.Logf("cap table after round + transfer: %s", mustJSON(t, ct3))
	})
}

// TestDilutiveOptionsExcludeTerminal proves M5: only OUTSTANDING options dilute.
// Options in a terminal state (EXERCISED/EXPIRED/CANCELLED) are excluded from
// grantedOptions, fullyDilutedShares and per-stakeholder ownership — summing every
// row regardless of status inflated the cap table and understated ownership.
func TestDilutiveOptionsExcludeTerminal(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		h := newHost(t)
		const org = "acme"

		st, body := do(t, h, org, "stakeholders.add", nil, []map[string]any{
			{"name": "Ada Lovelace", "email": "ada@example.com", "stakeholderType": "INDIVIDUAL", "currentRelationship": "FOUNDER"},
		})
		mustStatus(t, 201, st, "stakeholders.add", body)
		_, slist := do(t, h, org, "stakeholders.list", nil, nil)
		founderID := firstID(t, slist)

		st, body = do(t, h, org, "shareClasses.create", nil, map[string]any{
			"name": "Common", "classType": "COMMON", "initialSharesAuthorized": 10000000,
			"boardApprovalDate": "2026-01-01", "stockholderApprovalDate": "2026-01-02",
			"votesPerShare": 1, "parValue": 0.0001, "pricePerShare": 0.0001, "seniority": 0,
			"conversionRights": "CONVERTS_TO_FUTURE_ROUND", "convertsToShareClassId": nil,
			"liquidationPreferenceMultiple": 1, "participationCapMultiple": 0,
		})
		mustStatus(t, 201, st, "shareClasses.create", body)
		_, scList := do(t, h, org, "shareClasses.list", nil, nil)
		shareClassID := firstID(t, scList)

		st, body = do(t, h, org, "equityPlans.create", nil, map[string]any{
			"name": "2026 Plan", "boardApprovalDate": "2026-01-05", "initialSharesReserved": 5000000,
			"shareClassId": shareClassID, "defaultCancellatonBehavior": "RETURN_TO_POOL",
		})
		mustStatus(t, 201, st, "equityPlans.create", body)
		_, epList := do(t, h, org, "equityPlans.list", nil, nil)
		equityPlanID := firstID(t, epList)

		addOption := func(grant, status string, qty int) {
			s, b := do(t, h, org, "options.add", nil, map[string]any{
				"grantId": grant, "stakeholderId": founderID, "equityPlanId": equityPlanID,
				"quantity": qty, "exercisePrice": 0.10, "type": "ISO", "status": status,
				"cliffYears": 1, "vestingYears": 4, "issueDate": "2026-01-06", "expirationDate": "2036-01-06",
				"vestingStartDate": "2026-01-06", "boardApprovalDate": "2026-01-06", "rule144Date": "2026-07-06",
			})
			mustStatus(t, 201, s, "options.add "+status, b)
		}
		// Only the ACTIVE grant should count toward dilution; the three terminal-state
		// grants (large quantities) must be excluded.
		addOption("GR-ACTIVE", "ACTIVE", 500000)
		addOption("GR-EXPIRED", "EXPIRED", 999999)
		addOption("GR-CANCELLED", "CANCELLED", 888888)
		addOption("GR-EXERCISED", "EXERCISED", 777777)

		_, ct := do(t, h, org, "captable", nil, nil)
		totals := ct.(map[string]any)["totals"].(map[string]any)
		if got := totals["grantedOptions"].(float64); got != 500000 {
			t.Fatalf("grantedOptions=%v want 500000 (terminal-state options must not count)", got)
		}
		if got := totals["fullyDilutedShares"].(float64); got != 500000 {
			t.Fatalf("fullyDilutedShares=%v want 500000 (no shares; only the 500k ACTIVE option)", got)
		}
		// Per-stakeholder ownership uses the same filtered base: founder holds the 500k
		// ACTIVE option → 100% fully-diluted (not diluted away by phantom terminal grants).
		bs := ct.(map[string]any)["byStakeholder"].([]any)
		if len(bs) == 0 {
			t.Fatal("no byStakeholder rows")
		}
		f := bs[0].(map[string]any)
		if f["options"].(float64) != 500000 {
			t.Fatalf("founder options=%v want 500000", f["options"])
		}
		if f["ownershipPct"].(float64) != 100 {
			t.Fatalf("founder ownershipPct=%v want 100", f["ownershipPct"])
		}
	})
}

// firstShareID returns the founder's original certificate share id.
func firstShareID(t *testing.T, h *engine, org string) string {
	t.Helper()
	_, body := do(t, h, org, "shares.list", nil, nil)
	data := body.(map[string]any)["data"].([]any)
	for _, r := range data {
		m := r.(map[string]any)
		if m["certificateId"] == "CS-1" {
			return m["id"].(string)
		}
	}
	t.Fatal("CS-1 share not found")
	return ""
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestALegacyFileKeepsItsCapTable proves a tenant file made when the schema said
// INTEGER and REAL is the same file now: it opens through the seam under its own
// key, the migration leaves it as it was, and the rows in it are served. A file is
// SQLite by nature, so there is no PostgreSQL leg.
func TestALegacyFileKeepsItsCapTable(t *testing.T) {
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
	legacy := strings.NewReplacer("BIGINT", "INTEGER", "DOUBLE PRECISION", "REAL").Replace(schema)
	if _, err := old.Exec(legacy); err != nil {
		t.Fatalf("build the old file: %v", err)
	}
	if _, err := old.Exec(`INSERT INTO company (id, name, public_id, incorporation_type, incorporation_country, incorporation_state, created_at, updated_at)
		VALUES ('acme', 'Acme, Inc.', '', '', '', '', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`INSERT INTO stakeholder (id, company_id, name, email, created_at, updated_at)
		VALUES ('s1', 'acme', 'Ada Lovelace', 'ada@example.com', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	h, err := newEngine(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	st, body := do(t, h, "acme", "company.get", nil, nil)
	mustStatus(t, 200, st, "company.get", body)
	if m, _ := body.(map[string]any); m["name"] != "Acme, Inc." {
		t.Fatalf("the seed rewrote the legacy company row: %+v", body)
	}
	st, body = do(t, h, "acme", "stakeholders.list", nil, nil)
	mustStatus(t, 200, st, "stakeholders.list", body)
	if rows, _ := body.([]any); len(rows) != 1 {
		t.Fatalf("the legacy stakeholder is gone: %+v", body)
	}
	// And the old file takes a new write in the new dialect.
	st, body = do(t, h, "acme", "stakeholders.add", nil, map[string]any{
		"name": "Byron Fund", "email": "byron@example.com", "stakeholderType": "INSTITUTION", "currentRelationship": "INVESTOR"})
	mustStatus(t, 201, st, "stakeholders.add", body)
}

// TestConcurrentShareClassesTakeDistinctIndexes proves a request that reads and then
// writes is the only writer of its tenant on either engine: a share class takes
// COUNT+1 as its index under a unique (company, idx), so two requests that both read
// the same count would have one of them refused. On a file the one connection
// serialized them; on hanzo-sql Dialect.BeginWrite does.
func TestConcurrentShareClassesTakeDistinctIndexes(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		h := newHost(t)
		const writers = 12
		var wg sync.WaitGroup
		errs := make(chan string, writers)
		for i := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := h.Dispatch(context.Background(), "acme", goja.BaseRequest{Route: "shareClasses.create", Body: map[string]any{
					"name": fmt.Sprintf("Class %d", i), "classType": "COMMON", "initialSharesAuthorized": 1000,
					"boardApprovalDate": "2026-01-01", "stockholderApprovalDate": "2026-01-02",
					"votesPerShare": 1, "parValue": 0.0001, "pricePerShare": 0.0001, "seniority": 0,
					"conversionRights": "CONVERTS_TO_FUTURE_ROUND", "liquidationPreferenceMultiple": 1, "participationCapMultiple": 0,
				}})
				if err != nil || resp.Status != 201 {
					errs <- fmt.Sprintf("writer %d: err=%v resp=%+v", i, err, resp)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatal(e)
		}
		st, body := do(t, h, "acme", "shareClasses.list", nil, nil)
		mustStatus(t, 200, st, "shareClasses.list", body)
		rows, _ := body.([]any)
		if len(rows) != writers {
			t.Fatalf("want %d share classes, got %d", writers, len(rows))
		}
		for i, r := range rows {
			if idx, _ := r.(map[string]any)["idx"].(float64); int(idx) != i+1 {
				t.Fatalf("row %d has idx %v: indexes are not 1..%d in order", i, idx, writers)
			}
		}
	})
}
