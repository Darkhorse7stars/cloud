package books

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	_ "hanzo.ai/cloud/apps/erp"
	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/internal/planetest"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestERPDatacenterGPUToFinanceConsolidation proves end-to-end that operational
// vouchers submitted in the native Go ERP (/v1/framework/erp.*) — Datacenter Build
// CapEx, GPU Hardware Acquisition, and Compute Cycle Metering/Sales — automatically
// post balanced double-entry GAAP journals into isolated legal-entity ledgers in
// /v1/finance AND roll up into the balanced ASC 810 Holding-Company Consolidated
// P&L and Balance Sheet with exact 51% Controlling / 49% NCI attribution.
func TestERPDatacenterGPUToFinanceConsolidation(t *testing.T) {
	planetest.Roled(t, func(string, string) []string { return []string{"System Manager"} })
	planetest.Entitled(t, func(_, product string) bool { return product == "erp" })

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	if err := framework.Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("mount framework: %v", err)
	}
	t.Cleanup(func() { _ = framework.Shutdown() })

	if err := Use(app, cloud.Deps{MasterKey: testMaster}); err != nil {
		t.Fatalf("mount books: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })

	const org = "hanzo-holding-e2e"
	req := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		httpReq := httptest.NewRequest(method, path, r)
		if body != nil {
			httpReq.Header.Set("Content-Type", "application/json")
		}
		httpReq.Header.Set("X-Org-Id", org)
		httpReq.Header.Set("X-User-Id", "u_founder")
		resp, err := app.Test(httpReq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	must := func(want int, method, path string, body any) map[string]any {
		t.Helper()
		code, raw := req(method, path, body)
		if code != want {
			t.Fatalf("%s %s want %d, got %d (%s)", method, path, want, code, raw)
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}

	// 1. Register Hanzo corporate entities in /v1/finance (Parent 100%, Hanzo AI 51% → 49% NCI).
	must(http.StatusOK, http.MethodPost, "/v1/finance/entities", map[string]any{
		"id": "hanzo-industries", "name": "Hanzo Industries, Inc.", "role": "parent", "ownershipBps": 10000, "source": "native-erp",
	})
	must(http.StatusOK, http.MethodPost, "/v1/finance/entities", map[string]any{
		"id": "hanzo-ai", "name": "Hanzo AI, Inc.", "role": "subsidiary", "ownershipBps": 5100, "source": "native-erp+qbo",
	})

	// 2. Install ERP module and create masters.
	must(http.StatusOK, http.MethodPost, "/v1/framework/modules/erp/install", nil)
	must(http.StatusCreated, http.MethodPost, "/v1/framework/erp.warehouse", map[string]any{"warehouse_name": "kc-dc1"})
	must(http.StatusCreated, http.MethodPost, "/v1/framework/erp.datacenter", map[string]any{
		"site_code": "us-kc-dc1", "site_name": "Hanzo KC AI DC1", "warehouse": "kc-dc1", "entity": "hanzo-industries", "status": "Live",
	})
	must(http.StatusCreated, http.MethodPost, "/v1/framework/erp.supplier", map[string]any{"supplier_name": "nvidia"})
	must(http.StatusCreated, http.MethodPost, "/v1/framework/erp.customer", map[string]any{"customer_name": "frontier-lab"})
	must(http.StatusCreated, http.MethodPost, "/v1/framework/erp.item", map[string]any{"item_code": "gb200-rack", "item_name": "GB200 NVL72", "standard_rate": 3000000})

	// 3. Submit Datacenter Build CapEx ($1,250,000) + GPU Acquisition ($6,000,000) under Hanzo Industries, Inc.
	dcb := must(http.StatusCreated, http.MethodPost, "/v1/framework/erp.datacenter-build", map[string]any{
		"datacenter": "us-kc-dc1", "contractor": "nvidia", "milestone": "Power & Substation",
		"posting_date": "2026-12-05", "amount": 1250000, "capitalize": 1, "funding_source": "Vendor Payable", "entity": "hanzo-industries",
	})
	must(http.StatusOK, http.MethodPost, "/v1/framework/erp.datacenter-build/"+dcb["name"].(string)+"/submit", nil)

	acq := must(http.StatusCreated, http.MethodPost, "/v1/framework/erp.gpu-acquisition", map[string]any{
		"supplier": "nvidia", "datacenter": "us-kc-dc1", "posting_date": "2026-12-10",
		"financing_source": "Equipment Financing", "entity": "hanzo-industries",
		"items": []map[string]any{{"item": "gb200-rack", "model": "GB200 NVL72", "qty": 2, "gpu_per_unit": 72, "unit_cost": 3000000}},
	})
	must(http.StatusOK, http.MethodPost, "/v1/framework/erp.gpu-acquisition/"+acq["name"].(string)+"/submit", nil)

	// 4. Submit Compute Cycle Sale under Hanzo AI, Inc.:
	//    1,000 GPU-hrs @ $4.50 = $4,500 rev; $200 power/colo COGS; $800 depr => $3,500 net income.
	cyc := must(http.StatusCreated, http.MethodPost, "/v1/framework/erp.compute-cycle", map[string]any{
		"customer": "frontier-lab", "datacenter": "us-kc-dc1", "posting_date": "2026-12-18",
		"billing_period": "2026-12", "sale_type": "On-Demand Compute",
		"gpu_hours": 1000, "rate_per_gpu_hour": 4.50,
		"power_kwh": 1500, "power_cost_per_kwh": 0.06, "colo_and_network_cost": 110,
		"depreciation_alloc": 800, "utilization_pct": 88, "entity": "hanzo-ai",
	})
	must(http.StatusOK, http.MethodPost, "/v1/framework/erp.compute-cycle/"+cyc["name"].(string)+"/submit", nil)

	// 5. Verify isolated entity Balance Sheet for Hanzo Industries, Inc.: Fixed Assets == $7,250,000.00!
	_, parentRaw := req(http.MethodGet, "/v1/finance/position?entity=hanzo-industries", nil)
	var parentBS BalanceSheet
	if err := json.Unmarshal(parentRaw, &parentBS); err != nil {
		t.Fatalf("decode parent BS: %v", err)
	}
	if !parentBS.Balanced || parentBS.TotalAssets != 725000000 {
		t.Fatalf("Hanzo Industries BS want balanced assets=$7,250,000 (725000000c), got balanced=%v assets=%d", parentBS.Balanced, parentBS.TotalAssets)
	}

	// 6. Verify isolated entity P&L for Hanzo AI, Inc.: Revenue $4,500, Expenses $1,000, Net Income $3,500!
	_, subRaw := req(http.MethodGet, "/v1/finance/pnl?entity=hanzo-ai", nil)
	var subPnL PnL
	if err := json.Unmarshal(subRaw, &subPnL); err != nil {
		t.Fatalf("decode sub PnL: %v", err)
	}
	if subPnL.TotalIncome != 450000 || subPnL.TotalExpense != 100000 || subPnL.NetIncome != 350000 {
		t.Fatalf("Hanzo AI P&L want rev=450000 exp=100000 net=350000, got %+v", subPnL)
	}

	// 7. Verify ASC 810 Consolidated Holding-Company Statements:
	//    Consolidated Net Income = $3,500.00 → 51% Controlling ($1,785.00) + 49% NCI ($1,715.00)!
	//    Consolidated Assets = $7,250,000 (Fixed) + $4,500 (AR) - $800 (Accum Depr) = $7,253,700.00!
	_, consRaw := req(http.MethodGet, "/v1/finance/consolidated", nil)
	var cons ConsolidatedReport
	if err := json.Unmarshal(consRaw, &cons); err != nil {
		t.Fatalf("decode consolidated: %v (%s)", err, consRaw)
	}
	if !cons.Balanced {
		t.Fatalf("consolidated statements must be balanced")
	}
	if cons.ConsolidatedPnL.NetIncome != 350000 {
		t.Fatalf("consolidated net income want 350000, got %d", cons.ConsolidatedPnL.NetIncome)
	}
	if cons.ControllingNetIncome != 178500 || cons.NoncontrollingNetIncome != 171500 {
		t.Fatalf("NCI split want 178500/171500 (51%%/49%%), got %d/%d", cons.ControllingNetIncome, cons.NoncontrollingNetIncome)
	}
	if cons.ConsolidatedBalanceSheet.TotalAssets != 725370000 {
		t.Fatalf("consolidated total assets want 725370000c ($7,253,700), got %d", cons.ConsolidatedBalanceSheet.TotalAssets)
	}
}
