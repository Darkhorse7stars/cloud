package erp

import (
	"context"
	"net/http"
	"sync"
	"testing"
)

// TestDatacenterAndGPULifecycle drives the full native-Go datacenter buildout, GPU
// fleet asset depreciation, GPU CapEx acquisition (GL + datacenter warehouse stock
// receipt), compute cycle metering/sales (On-Demand, Reserved Cluster, Prepaid Credit
// Burn, Hardware Resale, COGS + Depreciation), and cancel reversals through the live
// framework HTTP surface.
func TestDatacenterAndGPULifecycle(t *testing.T) {
	app := mount(t)
	const org = "hanzo-dc"

	if code, body := call(t, app, http.MethodPost, "/v1/framework/modules/erp/install", org, nil); code != http.StatusOK {
		t.Fatalf("install erp want 200, got %d (%s)", code, body)
	}

	// Capture every GAAP posting mirrored through the /v1/finance bridge.
	var sinkMu sync.Mutex
	var postings []FinancePosting
	SetFinanceSink(func(_ context.Context, p FinancePosting) error {
		sinkMu.Lock()
		postings = append(postings, p)
		sinkMu.Unlock()
		return nil
	})
	t.Cleanup(func() { SetFinanceSink(nil) })

	// 1. Masters: warehouse, datacenter, rack, suppliers, customer, catalog items.
	mustCreate(t, app, org, dtWarehouse, map[string]any{"warehouse_name": "kc-dc1-cage"})
	dc := mustCreate(t, app, org, dtDatacenter, map[string]any{
		"site_code":          "us-kc-dc1",
		"site_name":          "Hanzo Kansas City AI DC1",
		"location":           "Kansas City, MO",
		"tier":               "Tier III",
		"power_capacity_kw":  12000,
		"cooling_type":       "Direct Liquid",
		"rack_capacity":      96,
		"pue_target":         1.18,
		"power_cost_per_kwh": 0.062,
		"warehouse":          "kc-dc1-cage",
		"entity":             "hanzo-industries",
		"status":             "Construction",
	})
	if str(dc["name"]) != "us-kc-dc1" {
		t.Fatalf("datacenter name want us-kc-dc1, got %v", dc["name"])
	}

	mustCreate(t, app, org, dtGPURack, map[string]any{
		"rack_code":      "kc1-a-r01",
		"datacenter":     "us-kc-dc1",
		"power_kw":       120,
		"u_capacity":     42,
		"network_fabric": "InfiniBand XDR 800G",
		"cooling_loop":   "Direct Liquid",
		"status":         "Active",
	})
	mustCreate(t, app, org, dtSupplier, map[string]any{"supplier_name": "nvidia-direct"})
	mustCreate(t, app, org, dtSupplier, map[string]any{"supplier_name": "turnkey-mep"})
	mustCreate(t, app, org, dtCustomer, map[string]any{"customer_name": "enterprise-ai-co"})
	mustCreate(t, app, org, dtItem, map[string]any{"item_code": "gb200-nvl72", "item_name": "NVIDIA GB200 NVL72 Rack", "standard_rate": 3000000})
	mustCreate(t, app, org, dtItem, map[string]any{"item_code": "h200-8x-node", "item_name": "NVIDIA H200 8x SXM Node", "standard_rate": 320000})

	// 2. GPU Asset master: before_save auto-computes monthly_depreciation.
	asset := mustCreate(t, app, org, dtGPUAsset, map[string]any{
		"asset_tag":          "gpu-gb200-001",
		"serial_number":      "NV-GB200-2026-0001",
		"model":              "NVIDIA GB200 NVL72",
		"item":               "gb200-nvl72",
		"gpu_count":          72,
		"vram_gb":            13824,
		"tdp_kw":             120,
		"vendor":             "nvidia-direct",
		"datacenter":         "us-kc-dc1",
		"rack":               "kc1-a-r01",
		"acquisition_date":   "2026-12-01",
		"acquisition_cost":   3600000,
		"useful_life_months": 36,
		"salvage_value":      360000,
		"entity":             "hanzo-industries",
		"status":             "Active",
	})
	// (3,600,000 - 360,000) / 36 = 90,000.00 / month
	if got := num(asset["monthly_depreciation"]); got != 90000 {
		t.Fatalf("gpu-asset monthly_depreciation want 90000, got %v", asset["monthly_depreciation"])
	}

	// 3. Datacenter Build CapEx milestone: submit posts Dr 1500 / Cr 2001.
	dcb := mustCreate(t, app, org, dtDatacenterBuild, map[string]any{
		"datacenter":     "us-kc-dc1",
		"contractor":     "turnkey-mep",
		"milestone":      "Power & Substation",
		"posting_date":   "2026-12-05",
		"amount":         1250000,
		"capitalize":     1,
		"funding_source": "Vendor Payable",
		"entity":         "hanzo-industries",
	})
	dcbName := str(dcb["name"])
	mustSubmit(t, app, org, dtDatacenterBuild, dcbName)
	dcbGL := listDocs(t, app, org, `/v1/framework/`+dtGLEntry.String()+`?filters={"voucher_no":"`+dcbName+`"}`)
	if len(dcbGL) != 2 {
		t.Fatalf("datacenter-build want 2 GL rows, got %d", len(dcbGL))
	}
	assertBalancedGL(t, dcbGL, 1250000)
	assertHasGLLeg(t, dcbGL, "1500", 1250000, 0)
	assertHasGLLeg(t, dcbGL, "2001", 0, 1250000)

	// 4. GPU Acquisition: multi-line CapEx + automatic warehouse stock receipt via datacenter fallback.
	acq := mustCreate(t, app, org, dtGPUAcquisition, map[string]any{
		"supplier":         "nvidia-direct",
		"datacenter":       "us-kc-dc1",
		"posting_date":     "2026-12-10",
		"financing_source": "Equipment Financing",
		"entity":           "hanzo-industries",
		"items": []map[string]any{
			{"item": "gb200-nvl72", "model": "NVIDIA GB200 NVL72", "qty": 2, "gpu_per_unit": 72, "unit_cost": 3000000},
			{"item": "h200-8x-node", "model": "NVIDIA H200 8x", "qty": 4, "gpu_per_unit": 8, "unit_cost": 320000},
		},
	})
	// 2*3,000,000 + 4*320,000 = 7,280,000; GPUs = 144 + 32 = 176
	if num(acq["grand_total"]) != 7280000 {
		t.Fatalf("gpu-acquisition grand_total want 7280000, got %v", acq["grand_total"])
	}
	if num(acq["total_gpus"]) != 176 {
		t.Fatalf("gpu-acquisition total_gpus want 176, got %v", acq["total_gpus"])
	}
	acqName := str(acq["name"])
	mustSubmit(t, app, org, dtGPUAcquisition, acqName)

	acqGL := listDocs(t, app, org, `/v1/framework/`+dtGLEntry.String()+`?filters={"voucher_no":"`+acqName+`"}`)
	if len(acqGL) != 2 {
		t.Fatalf("gpu-acquisition want 2 GL rows, got %d", len(acqGL))
	}
	assertBalancedGL(t, acqGL, 7280000)
	assertHasGLLeg(t, acqGL, "1500", 7280000, 0)
	assertHasGLLeg(t, acqGL, "2400", 0, 7280000)
	// Stock ledger should have received +2 gb200-nvl72 and +4 h200-8x-node at kc-dc1-cage!
	acqSLE := listDocs(t, app, org, `/v1/framework/`+dtStockLedger.String()+`?filters={"voucher_no":"`+acqName+`"}`)
	if len(acqSLE) != 2 {
		t.Fatalf("gpu-acquisition want 2 SLE rows (fallback datacenter warehouse), got %d", len(acqSLE))
	}
	var sleQty float64
	for _, r := range acqSLE {
		if str(r["warehouse"]) != "kc-dc1-cage" {
			t.Fatalf("gpu-acquisition warehouse want kc-dc1-cage, got %v", r["warehouse"])
		}
		sleQty += num(r["qty"])
	}
	if sleQty != 6 {
		t.Fatalf("gpu-acquisition SLE total qty want 6, got %v", sleQty)
	}

	// Cancel GPU acquisition → GL AND stock ledger both reverse to net zero.
	if code, body := call(t, app, http.MethodPost, "/v1/framework/"+dtGPUAcquisition.String()+"/"+acqName+"/cancel", org, nil); code != http.StatusOK {
		t.Fatalf("cancel gpu-acquisition want 200, got %d (%s)", code, body)
	}
	var netSLE float64
	for _, r := range listDocs(t, app, org, `/v1/framework/`+dtStockLedger.String()+`?filters={"voucher_no":"`+acqName+`"}`) {
		netSLE += num(r["qty"])
	}
	if netSLE != 0 {
		t.Fatalf("cancelled gpu-acquisition SLE net qty want 0, got %v", netSLE)
	}
	if n := len(listDocs(t, app, org, `/v1/framework/`+dtGLEntry.String()+`?filters={"voucher_no":"`+acqName+`"}`)); n != 4 {
		t.Fatalf("cancelled gpu-acquisition want 4 GL rows (2 fwd + 2 rev), got %d", n)
	}

	// 5. Compute Cycle Sale (On-Demand Compute + Power/Colo COGS + Depreciation Allocation).
	cyc := mustCreate(t, app, org, dtComputeCycle, map[string]any{
		"customer":              "enterprise-ai-co",
		"datacenter":            "us-kc-dc1",
		"gpu_asset":             "gpu-gb200-001",
		"posting_date":          "2026-12-18",
		"billing_period":        "2026-12",
		"sale_type":             "On-Demand Compute",
		"gpu_hours":             1000,
		"tokens_millions":       42500,
		"rate_per_gpu_hour":     4.50,
		"power_kwh":             1500,
		"power_cost_per_kwh":    0.06,
		"colo_and_network_cost": 110,
		"depreciation_alloc":    800,
		"utilization_pct":       86.5,
		"entity":                "hanzo-ai",
	})
	// gross = 4500, cogs = 1500*0.06 + 110 = 200, depr = 800, margin = 3500
	if num(cyc["gross_revenue"]) != 4500 || num(cyc["power_and_colo_cogs"]) != 200 || num(cyc["gross_margin"]) != 3500 {
		t.Fatalf("compute-cycle math wrong: rev=%v cogs=%v margin=%v", cyc["gross_revenue"], cyc["power_and_colo_cogs"], cyc["gross_margin"])
	}
	cycName := str(cyc["name"])
	mustSubmit(t, app, org, dtComputeCycle, cycName)
	cycGL := listDocs(t, app, org, `/v1/framework/`+dtGLEntry.String()+`?filters={"voucher_no":"`+cycName+`"}`)
	if len(cycGL) != 6 {
		t.Fatalf("compute-cycle with COGS+depr want 6 GL rows, got %d", len(cycGL))
	}
	assertBalancedGL(t, cycGL, 4500+200+800)

	// 6. Prepaid Credit Burn cycle: Dr 2000 Customer Wallet / Cr 4000 AI Usage Revenue.
	burn := mustCreate(t, app, org, dtComputeCycle, map[string]any{
		"customer":          "enterprise-ai-co",
		"datacenter":        "us-kc-dc1",
		"posting_date":      "2026-12-18",
		"sale_type":         "Prepaid Credit Burn",
		"gpu_hours":         200,
		"rate_per_gpu_hour": 3.00,
		"entity":            "hanzo-ai",
	})
	burnName := str(burn["name"])
	mustSubmit(t, app, org, dtComputeCycle, burnName)
	burnGL := listDocs(t, app, org, `/v1/framework/`+dtGLEntry.String()+`?filters={"voucher_no":"`+burnName+`"}`)
	if len(burnGL) != 2 {
		t.Fatalf("prepaid credit burn want 2 GL rows, got %d", len(burnGL))
	}
	assertHasGLLeg(t, burnGL, "2000", 600, 0)
	assertHasGLLeg(t, burnGL, "4000", 0, 600)

	// Verify /v1/finance bridge received every balanced posting with entity + exact cents!
	sinkMu.Lock()
	defer sinkMu.Unlock()
	// 5 postings: dcb submit, acq submit, acq cancel, cyc submit, burn submit.
	if len(postings) != 5 {
		t.Fatalf("finance bridge postings want 5, got %d", len(postings))
	}
	for _, p := range postings {
		var sd, sc int64
		for _, l := range p.Legs {
			sd += l.DebitCents
			sc += l.CreditCents
		}
		if sd == 0 || sd != sc {
			t.Fatalf("finance bridge posting %s unbalanced: debit=%d credit=%d", p.SourceID, sd, sc)
		}
	}
	if postings[0].Entity != "hanzo-industries" || postings[3].Entity != "hanzo-ai" {
		t.Fatalf("finance bridge entity tags wrong: [0]=%q [3]=%q", postings[0].Entity, postings[3].Entity)
	}
}

// TestDatacenterAndGPUGates verifies fail-closed validation on invalid inputs.
func TestDatacenterAndGPUGates(t *testing.T) {
	app := mount(t)
	const org = "dc-gates"
	call(t, app, http.MethodPost, "/v1/framework/modules/erp/install", org, nil)
	mustCreate(t, app, org, dtDatacenter, map[string]any{"site_code": "dc1", "site_name": "DC 1"})
	mustCreate(t, app, org, dtSupplier, map[string]any{"supplier_name": "sup1"})
	mustCreate(t, app, org, dtCustomer, map[string]any{"customer_name": "cust1"})

	// Salvage > cost refused at create (422).
	if code, _ := call(t, app, http.MethodPost, "/v1/framework/"+dtGPUAsset.String(), org, map[string]any{
		"asset_tag": "bad-gpu", "serial_number": "S1", "acquisition_cost": 1000, "salvage_value": 2000,
	}); code != http.StatusUnprocessableEntity {
		t.Fatalf("salvage > cost want 422, got %d", code)
	}

	// Empty GPU acquisition refused on submit (422).
	emptyAcq := mustCreate(t, app, org, dtGPUAcquisition, map[string]any{
		"supplier": "sup1", "datacenter": "dc1",
	})
	if code, _ := call(t, app, http.MethodPost, "/v1/framework/"+dtGPUAcquisition.String()+"/"+str(emptyAcq["name"])+"/submit", org, nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("empty gpu-acquisition submit want 422, got %d", code)
	}

	// Utilization > 100% refused on submit (422).
	badUtil := mustCreate(t, app, org, dtComputeCycle, map[string]any{
		"customer": "cust1", "datacenter": "dc1", "gpu_hours": 10, "rate_per_gpu_hour": 5, "utilization_pct": 140,
	})
	if code, _ := call(t, app, http.MethodPost, "/v1/framework/"+dtComputeCycle.String()+"/"+str(badUtil["name"])+"/submit", org, nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("utilization > 100 submit want 422, got %d", code)
	}
}

// TestGPUSourcingRateCardAndLongTermLease verifies GPU rate-card economics
// (margin + CapEx payback) and long-term cloud/colocation lease commitments + deposit GL.
func TestGPUSourcingRateCardAndLongTermLease(t *testing.T) {
	app := mount(t)
	const org = "gpu-lease-org"
	call(t, app, http.MethodPost, "/v1/framework/modules/erp/install", org, nil)
	mustCreate(t, app, org, dtSupplier, map[string]any{"supplier_name": "neocloud-wholesale"})
	mustCreate(t, app, org, dtDatacenter, map[string]any{"site_code": "us-tx-dc2", "site_name": "Hanzo Dallas Liquid DC2"})

	// 1. GPU Rate Card: owned B200 ($55,000 capex/GPU, $0.50 power+colo/hr, $7.50 sell, 80% util)
	//    margin = (7.50 - 0.50)/7.50 = 93.33%; monthly contrib = 7.00 * 730 * 0.8 = 4088; payback = 55000 / 4088 = 13.45 mo
	rc := mustCreate(t, app, org, dtGPURateCard, map[string]any{
		"sku_code":               "b200-us-tx",
		"gpu_model":              "NVIDIA B200 8x",
		"vendor":                 "neocloud-wholesale",
		"region":                 "US South (Dallas)",
		"capex_per_gpu":          55000,
		"cloud_1yr_rate":         4.10,
		"cloud_3yr_rate":         3.20,
		"colo_kw_monthly":        185,
		"power_colo_per_gpu_hr":  0.50,
		"sell_rate_on_demand":    7.50,
		"target_utilization_pct": 80,
	})
	if num(rc["target_margin_pct"]) != 93.33 || num(rc["capex_payback_months"]) != 13.45 {
		t.Fatalf("gpu-rate-card economics wrong: margin=%v payback=%v", rc["target_margin_pct"], rc["capex_payback_months"])
	}

	// 2. Long-term 3-Year Cloud GPU + Colocation Lease with $150,000 prepaid deposit.
	//    64 GPUs * $3.20 * 730 = $149,504/mo; 500 kW * $185 = $92,500/mo => $242,004/mo * 36 mo = $8,712,144 TCV
	lease := mustCreate(t, app, org, dtGPULease, map[string]any{
		"provider":              "neocloud-wholesale",
		"datacenter":            "us-tx-dc2",
		"lease_type":            "Cloud 3-Yr Reserved",
		"gpu_model":             "NVIDIA B200 8x",
		"gpu_count":             64,
		"hourly_rate_per_gpu":   3.20,
		"power_kw":              500,
		"monthly_rate_per_kw":   185,
		"take_or_pay_floor_pct": 80,
		"term_months":           36,
		"deposit_amount":        150000,
		"funding_source":        "Cash / Bank",
		"posting_date":          "2026-12-18",
		"entity":                "hanzo-industries",
	})
	if num(lease["monthly_commitment"]) != 242004 || num(lease["total_contract_value"]) != 8712144 {
		t.Fatalf("gpu-lease totals wrong: monthly=%v tcv=%v", lease["monthly_commitment"], lease["total_contract_value"])
	}
	leaseName := str(lease["name"])
	mustSubmit(t, app, org, dtGPULease, leaseName)
	gl := listDocs(t, app, org, `/v1/framework/`+dtGLEntry.String()+`?filters={"voucher_no":"`+leaseName+`"}`)
	if len(gl) != 2 {
		t.Fatalf("gpu-lease deposit submit want 2 GL rows, got %d", len(gl))
	}
	assertHasGLLeg(t, gl, "1300", 150000, 0)
	assertHasGLLeg(t, gl, "1000", 0, 150000)

	// Cancel reverses deposit cleanly to 4 rows (net zero).
	if code, body := call(t, app, http.MethodPost, "/v1/framework/"+dtGPULease.String()+"/"+leaseName+"/cancel", org, nil); code != http.StatusOK {
		t.Fatalf("cancel gpu-lease want 200, got %d (%s)", code, body)
	}
	if n := len(listDocs(t, app, org, `/v1/framework/`+dtGLEntry.String()+`?filters={"voucher_no":"`+leaseName+`"}`)); n != 4 {
		t.Fatalf("cancelled gpu-lease want 4 GL rows, got %d", n)
	}
}

func assertBalancedGL(t *testing.T, rows []map[string]any, wantTotal float64) {
	t.Helper()
	var d, c float64
	for _, r := range rows {
		d += num(r["debit"])
		c += num(r["credit"])
	}
	if !floatEq(d, c) || !floatEq(d, wantTotal) {
		t.Fatalf("GL want balanced %.2f, got debit=%.2f credit=%.2f", wantTotal, d, c)
	}
}

func assertHasGLLeg(t *testing.T, rows []map[string]any, acct string, wantDebit, wantCredit float64) {
	t.Helper()
	for _, r := range rows {
		if str(r["account"]) == acct && floatEq(num(r["debit"]), wantDebit) && floatEq(num(r["credit"]), wantCredit) {
			return
		}
	}
	t.Fatalf("missing GL leg account=%s debit=%.2f credit=%.2f in %+v", acct, wantDebit, wantCredit, rows)
}
