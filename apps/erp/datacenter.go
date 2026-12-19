package erp

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"strings"

	"hanzo.ai/cloud/apps/framework"
)

// datacenter.go — native-Go Datacenter Buildout, GPU Hardware Fleet, GPU Acquisition
// (CapEx & Stock Receipt), and Compute Cycle Metering & Sales DocTypes + hooks.
//
// Everything declared here is a first-class framework DocType in module "erp", so:
//   - admin.hanzo.ai/erp (@hanzo/gui CollectionsBrowser / DocTypeRecords / DocTypeDetail)
//     renders create, list, detail, submit, and cancel automatically with ZERO bespoke UI.
//   - Every submittable voucher enforces strict finite math in before_save, gates invariants
//     in on_submit, posts deterministic idempotent balanced GL + stock ledger entries,
//     reverses them cleanly in on_cancel, and mirrors GAAP postings into /v1/finance when
//     the in-process finance sink is mounted (finance_bridge.go).

// Datacenter & GPU DocType identifiers.
var (
	dtGPUAcquisitionItem = framework.ID{Module: Module, Name: "gpu-acquisition-item"}
	dtDatacenter         = framework.ID{Module: Module, Name: "datacenter"}
	dtGPURack            = framework.ID{Module: Module, Name: "gpu-rack"}
	dtGPUAsset           = framework.ID{Module: Module, Name: "gpu-asset"}
	dtGPURateCard        = framework.ID{Module: Module, Name: "gpu-rate-card"}
	dtDatacenterBuild    = framework.ID{Module: Module, Name: "datacenter-build"}
	dtGPUAcquisition     = framework.ID{Module: Module, Name: "gpu-acquisition"}
	dtGPULease           = framework.ID{Module: Module, Name: "gpu-lease"}
	dtComputeCycle       = framework.ID{Module: Module, Name: "compute-cycle"}
)

// datacenterDocTypes returns the datacenter construction, GPU fleet, sourcing/lease,
// acquisition, and compute-cycle schemas appended into DocTypes().
func datacenterDocTypes() []framework.DocType {
	return []framework.DocType{
		// Child table schema.
		gpuAcquisitionItem(),
		// Infrastructure, fleet & sourcing masters.
		datacenter(),
		gpuRack(),
		gpuAsset(),
		gpuRateCard(),
		// Submittable CapEx, hardware acquisition, long-term leases & compute-cycle vouchers.
		datacenterBuild(),
		gpuAcquisition(),
		gpuLease(),
		computeCycle(),
	}
}

// registerDatacenterHooks attaches before_save, on_submit, and on_cancel hooks for
// the datacenter & GPU DocTypes. Called from registerHooks().
func registerDatacenterHooks() {
	framework.RegisterHook(dtGPUAsset, framework.ActionBeforeSave, computeGPUAssetDepreciation)
	framework.RegisterHook(dtGPURateCard, framework.ActionBeforeSave, computeGPURateCardEconomics)
	framework.RegisterHook(dtGPUAcquisition, framework.ActionBeforeSave, computeGPUAcquisitionTotals)
	framework.RegisterHook(dtGPULease, framework.ActionBeforeSave, computeGPULeaseTotals)
	framework.RegisterHook(dtComputeCycle, framework.ActionBeforeSave, computeComputeCycleTotals)

	framework.RegisterHook(dtDatacenterBuild, framework.ActionOnSubmit, datacenterBuildSubmit)
	framework.RegisterHook(dtGPUAcquisition, framework.ActionOnSubmit, gpuAcquisitionSubmit)
	framework.RegisterHook(dtGPULease, framework.ActionOnSubmit, gpuLeaseSubmit)
	framework.RegisterHook(dtComputeCycle, framework.ActionOnSubmit, computeCycleSubmit)

	framework.RegisterHook(dtDatacenterBuild, framework.ActionOnCancel, datacenterBuildCancel)
	framework.RegisterHook(dtGPUAcquisition, framework.ActionOnCancel, gpuAcquisitionCancel)
	framework.RegisterHook(dtGPULease, framework.ActionOnCancel, gpuLeaseCancel)
	framework.RegisterHook(dtComputeCycle, framework.ActionOnCancel, computeCycleCancel)
}

// ---- masters ----

// datacenter models a physical AI datacenter or colocation facility: power envelope,
// cooling topology, PUE target, power rate, backing ERP warehouse, and legal entity.
func datacenter() framework.DocType {
	return framework.DocType{
		Name: dtDatacenter.Name, Module: dtDatacenter.Module, Autoname: "field:site_code", TitleField: "site_name",
		Fields: []framework.DocField{
			{Fieldname: "site_code", Fieldtype: framework.FieldData, Label: "Site Code", Reqd: true, InListView: true},
			{Fieldname: "site_name", Fieldtype: framework.FieldData, Label: "Datacenter Name", Reqd: true, InListView: true},
			{Fieldname: "location", Fieldtype: framework.FieldData, Label: "Location", InListView: true},
			{Fieldname: "tier", Fieldtype: framework.FieldSelect, Label: "Tier", Options: "Tier II\nTier III\nTier IV", Default: "Tier III", InListView: true},
			{Fieldname: "power_capacity_kw", Fieldtype: framework.FieldFloat, Label: "Power Capacity (kW)", InListView: true},
			{Fieldname: "cooling_type", Fieldtype: framework.FieldSelect, Label: "Cooling", Options: "Direct Liquid\nAir\nRear-Door Heat Exchanger\nImmersion", Default: "Direct Liquid"},
			{Fieldname: "rack_capacity", Fieldtype: framework.FieldInt, Label: "Rack Capacity"},
			{Fieldname: "pue_target", Fieldtype: framework.FieldFloat, Label: "Target PUE", Default: "1.20"},
			{Fieldname: "power_cost_per_kwh", Fieldtype: framework.FieldCurrency, Label: "Power Rate ($/kWh)", Default: "0.065"},
			{Fieldname: "monthly_lease_usd", Fieldtype: framework.FieldCurrency, Label: "Monthly Lease (USD)"},
			{Fieldname: "warehouse", Fieldtype: framework.FieldLink, Label: "Backing Warehouse", Options: dtWarehouse.String()},
			{Fieldname: "entity", Fieldtype: framework.FieldData, Label: "Legal Entity"},
			{Fieldname: "status", Fieldtype: framework.FieldSelect, Label: "Status", Options: "Planning\nConstruction\nCommissioning\nLive\nMaintenance\nDecommissioned", Default: "Planning", InListView: true},
		},
		Perms: erpPerms(),
	}
}

// gpuRack models one high-density rack inside a datacenter (power budget, U capacity,
// InfiniBand / RoCEv2 / NVLink fabric, and liquid/air cooling loop).
func gpuRack() framework.DocType {
	return framework.DocType{
		Name: dtGPURack.Name, Module: dtGPURack.Module, Autoname: "field:rack_code", TitleField: "rack_code",
		Fields: []framework.DocField{
			{Fieldname: "rack_code", Fieldtype: framework.FieldData, Label: "Rack Code", Reqd: true, InListView: true},
			{Fieldname: "datacenter", Fieldtype: framework.FieldLink, Label: "Datacenter", Options: dtDatacenter.String(), Reqd: true, InListView: true},
			{Fieldname: "row_aisle", Fieldtype: framework.FieldData, Label: "Row / Aisle"},
			{Fieldname: "power_kw", Fieldtype: framework.FieldFloat, Label: "Power Budget (kW)", Default: "120", InListView: true},
			{Fieldname: "u_capacity", Fieldtype: framework.FieldInt, Label: "Rack Units (U)", Default: "42"},
			{Fieldname: "network_fabric", Fieldtype: framework.FieldSelect, Label: "Network Fabric", Options: "InfiniBand XDR 800G\nInfiniBand NDR 400G\nRoCEv2 400G\nEthernet 400G\nNVLink Spine", Default: "InfiniBand NDR 400G", InListView: true},
			{Fieldname: "cooling_loop", Fieldtype: framework.FieldSelect, Label: "Cooling Loop", Options: "Direct Liquid\nAir\nImmersion", Default: "Direct Liquid"},
			{Fieldname: "status", Fieldtype: framework.FieldSelect, Label: "Status", Options: "Planned\nCabling\nActive\nMaintenance\nFull", Default: "Planned", InListView: true},
		},
		Perms: erpPerms(),
	}
}

// gpuAsset tracks a serialized GPU server/rack asset across its entire lifecycle:
// procurement, capitalization, straight-line monthly depreciation, rack placement,
// warranty, legal entity ownership, and retirement/resale.
func gpuAsset() framework.DocType {
	return framework.DocType{
		Name: dtGPUAsset.Name, Module: dtGPUAsset.Module, Autoname: "field:asset_tag", TitleField: "asset_tag",
		Fields: []framework.DocField{
			{Fieldname: "asset_tag", Fieldtype: framework.FieldData, Label: "Asset Tag", Reqd: true, InListView: true},
			{Fieldname: "serial_number", Fieldtype: framework.FieldData, Label: "Serial Number", Reqd: true, InListView: true},
			{Fieldname: "model", Fieldtype: framework.FieldSelect, Label: "GPU Model", Options: "NVIDIA GB200 NVL72\nNVIDIA B200 8x\nNVIDIA H200 8x\nNVIDIA H100 SXM 8x\nNVIDIA RTX PRO 6000\nNVIDIA DGX Spark\nAMD MI325X 8x\nAMD Strix Halo\nCustom ASIC", Default: "NVIDIA B200 8x", InListView: true},
			{Fieldname: "item", Fieldtype: framework.FieldLink, Label: "Catalog Item", Options: dtItem.String()},
			{Fieldname: "gpu_count", Fieldtype: framework.FieldInt, Label: "GPU Count", Default: "8", InListView: true},
			{Fieldname: "vram_gb", Fieldtype: framework.FieldInt, Label: "Total VRAM (GB)", Default: "1440"},
			{Fieldname: "tdp_kw", Fieldtype: framework.FieldFloat, Label: "Peak Power (kW)", Default: "10.2"},
			{Fieldname: "vendor", Fieldtype: framework.FieldLink, Label: "Vendor", Options: dtSupplier.String()},
			{Fieldname: "datacenter", Fieldtype: framework.FieldLink, Label: "Datacenter", Options: dtDatacenter.String(), InListView: true},
			{Fieldname: "rack", Fieldtype: framework.FieldLink, Label: "Rack", Options: dtGPURack.String(), InListView: true},
			{Fieldname: "acquisition_date", Fieldtype: framework.FieldDate, Label: "Acquisition Date"},
			{Fieldname: "acquisition_cost", Fieldtype: framework.FieldCurrency, Label: "Acquisition Cost", Reqd: true, InListView: true},
			{Fieldname: "useful_life_months", Fieldtype: framework.FieldInt, Label: "Useful Life (Months)", Default: "36"},
			{Fieldname: "salvage_value", Fieldtype: framework.FieldCurrency, Label: "Salvage Value", Default: "0"},
			{Fieldname: "monthly_depreciation", Fieldtype: framework.FieldCurrency, Label: "Monthly Depreciation", ReadOnly: true, InListView: true},
			{Fieldname: "warranty_expiry", Fieldtype: framework.FieldDate, Label: "Warranty Expiry"},
			{Fieldname: "entity", Fieldtype: framework.FieldData, Label: "Legal Entity"},
			{Fieldname: "status", Fieldtype: framework.FieldSelect, Label: "Status", Options: "Ordered\nIn Transit\nReceiving\nRacked\nActive\nReserved\nRMA\nSold\nRetired", Default: "Ordered", InListView: true},
		},
		Perms: erpPerms(),
	}
}

// gpuRateCard benchmarks GPU sourcing options (buy vs 1-yr/3-yr cloud lease vs
// wholesale liquid-cooled colocation) and derives target gross margin % and CapEx
// payback months for pricing cloud & reserved GPU clusters.
func gpuRateCard() framework.DocType {
	return framework.DocType{
		Name: dtGPURateCard.Name, Module: dtGPURateCard.Module, Autoname: "field:sku_code", TitleField: "gpu_model",
		Fields: []framework.DocField{
			{Fieldname: "sku_code", Fieldtype: framework.FieldData, Label: "SKU Code", Reqd: true, InListView: true},
			{Fieldname: "gpu_model", Fieldtype: framework.FieldSelect, Label: "GPU Model", Options: "NVIDIA GB200 NVL72\nNVIDIA B200 8x\nNVIDIA H200 8x\nNVIDIA H100 SXM 8x\nNVIDIA RTX PRO 6000\nNVIDIA DGX Spark\nAMD MI325X 8x\nAMD Strix Halo", Default: "NVIDIA B200 8x", Reqd: true, InListView: true},
			{Fieldname: "vendor", Fieldtype: framework.FieldLink, Label: "Sourcing Vendor / Cloud", Options: dtSupplier.String(), InListView: true},
			{Fieldname: "region", Fieldtype: framework.FieldData, Label: "Region / Market", Default: "US Central", InListView: true},
			{Fieldname: "capex_per_gpu", Fieldtype: framework.FieldCurrency, Label: "Hardware CapEx / GPU", InListView: true},
			{Fieldname: "cloud_1yr_rate", Fieldtype: framework.FieldCurrency, Label: "1-Yr Reserved ($/GPU-hr)", InListView: true},
			{Fieldname: "cloud_3yr_rate", Fieldtype: framework.FieldCurrency, Label: "3-Yr Reserved ($/GPU-hr)", InListView: true},
			{Fieldname: "colo_kw_monthly", Fieldtype: framework.FieldCurrency, Label: "Colo Rate ($/kW/mo)", Default: "185"},
			{Fieldname: "power_colo_per_gpu_hr", Fieldtype: framework.FieldCurrency, Label: "Power + Colo ($/GPU-hr)", Default: "0.45"},
			{Fieldname: "sell_rate_on_demand", Fieldtype: framework.FieldCurrency, Label: "Hanzo Sell Rate ($/GPU-hr)", Reqd: true, InListView: true},
			{Fieldname: "target_utilization_pct", Fieldtype: framework.FieldFloat, Label: "Target Utilization (%)", Default: "75"},
			{Fieldname: "target_margin_pct", Fieldtype: framework.FieldFloat, Label: "Target Gross Margin (%)", ReadOnly: true, InListView: true},
			{Fieldname: "capex_payback_months", Fieldtype: framework.FieldFloat, Label: "CapEx Payback (Months)", ReadOnly: true, InListView: true},
			{Fieldname: "notes", Fieldtype: framework.FieldSmall, Label: "Sourcing Notes"},
		},
		Perms: erpPerms(),
	}
}

// ---- child table schema ----

// gpuAcquisitionItem is one hardware line on a GPU Acquisition voucher: catalog item,
// hardware model, unit qty, GPUs per unit, unit cost, and hook-computed amount.
func gpuAcquisitionItem() framework.DocType {
	return framework.DocType{
		Name: dtGPUAcquisitionItem.Name, Module: dtGPUAcquisitionItem.Module,
		Fields: []framework.DocField{
			{Fieldname: "item", Fieldtype: framework.FieldLink, Label: "Item", Options: dtItem.String(), Reqd: true, InListView: true},
			{Fieldname: "model", Fieldtype: framework.FieldData, Label: "GPU Model", InListView: true},
			{Fieldname: "qty", Fieldtype: framework.FieldFloat, Label: "Units", Reqd: true, Default: "1", InListView: true},
			{Fieldname: "gpu_per_unit", Fieldtype: framework.FieldInt, Label: "GPUs / Unit", Default: "8", InListView: true},
			{Fieldname: "unit_cost", Fieldtype: framework.FieldCurrency, Label: "Unit Cost", Reqd: true, InListView: true},
			{Fieldname: "amount", Fieldtype: framework.FieldCurrency, Label: "Line Total", ReadOnly: true, InListView: true},
		},
		Perms: erpPerms(),
	}
}

// ---- submittable transactions ----

// datacenterBuild records a datacenter construction milestone voucher (civil, substation,
// liquid cooling, cabling, networking spine, commissioning). On submit it capitalizes
// into Fixed Assets (1500) — or expenses into Professional Services (5800) when
// capitalize is unchecked — against the chosen funding source (2001/1000/2400/2500).
func datacenterBuild() framework.DocType {
	return framework.DocType{
		Name: dtDatacenterBuild.Name, Module: dtDatacenterBuild.Module, Autoname: "erp-dcb-.#####", TitleField: "milestone", IsSubmittable: true,
		Fields: []framework.DocField{
			{Fieldname: "datacenter", Fieldtype: framework.FieldLink, Label: "Datacenter", Options: dtDatacenter.String(), Reqd: true, InListView: true},
			{Fieldname: "contractor", Fieldtype: framework.FieldLink, Label: "Contractor", Options: dtSupplier.String(), Reqd: true, InListView: true},
			{Fieldname: "milestone", Fieldtype: framework.FieldSelect, Label: "Milestone", Options: "Site Prep & Civil\nPower & Substation\nLiquid Cooling & CDU\nRack & Cable Plant\nNetworking Spine\nCommissioning & Burn-In", Reqd: true, InListView: true},
			{Fieldname: "posting_date", Fieldtype: framework.FieldDate, Label: "Posting Date", InListView: true},
			{Fieldname: "amount", Fieldtype: framework.FieldCurrency, Label: "Amount", Reqd: true, InListView: true},
			{Fieldname: "capitalize", Fieldtype: framework.FieldCheck, Label: "Capitalize to Fixed Assets (1500)", Default: "1"},
			{Fieldname: "funding_source", Fieldtype: framework.FieldSelect, Label: "Funding Source", Options: "Vendor Payable\nCash / Bank\nEquipment Debt / Notes\nSAFE Proceeds", Default: "Vendor Payable", InListView: true},
			{Fieldname: "entity", Fieldtype: framework.FieldData, Label: "Legal Entity"},
			{Fieldname: "remarks", Fieldtype: framework.FieldSmall, Label: "Remarks"},
		},
		Perms: erpPerms(),
	}
}

// gpuAcquisition records a GPU hardware CapEx purchase, posting balanced capitalization
// GL entries (Dr 1500 Fixed Assets / Cr funding account) AND receiving units into the
// target datacenter warehouse stock ledger on submit, with full reversal on cancel.
func gpuAcquisition() framework.DocType {
	return framework.DocType{
		Name: dtGPUAcquisition.Name, Module: dtGPUAcquisition.Module, Autoname: "erp-gpu-.#####", TitleField: "supplier", IsSubmittable: true,
		Fields: []framework.DocField{
			{Fieldname: "supplier", Fieldtype: framework.FieldLink, Label: "Supplier", Options: dtSupplier.String(), Reqd: true, InListView: true},
			{Fieldname: "datacenter", Fieldtype: framework.FieldLink, Label: "Datacenter", Options: dtDatacenter.String(), Reqd: true, InListView: true},
			{Fieldname: "target_warehouse", Fieldtype: framework.FieldLink, Label: "Receiving Warehouse", Options: dtWarehouse.String(), InListView: true},
			{Fieldname: "posting_date", Fieldtype: framework.FieldDate, Label: "Posting Date", InListView: true},
			{Fieldname: "items", Fieldtype: framework.FieldTable, Label: "GPU Hardware Lines", Options: dtGPUAcquisitionItem.String()},
			{Fieldname: "total_gpus", Fieldtype: framework.FieldInt, Label: "Total GPUs", ReadOnly: true, InListView: true},
			{Fieldname: "grand_total", Fieldtype: framework.FieldCurrency, Label: "Grand Total", ReadOnly: true, InListView: true},
			{Fieldname: "financing_source", Fieldtype: framework.FieldSelect, Label: "Financing Source", Options: "Vendor Payable\nCash / Bank\nEquipment Financing\nSAFE Proceeds", Default: "Vendor Payable", InListView: true},
			{Fieldname: "asset_account", Fieldtype: framework.FieldData, Label: "Asset Account", Default: "1500"},
			{Fieldname: "po_reference", Fieldtype: framework.FieldLink, Label: "Purchase Order", Options: dtPurchaseOrder.String()},
			{Fieldname: "entity", Fieldtype: framework.FieldData, Label: "Legal Entity"},
			{Fieldname: "remarks", Fieldtype: framework.FieldSmall, Label: "Remarks"},
		},
		Perms: erpPerms(),
	}
}

// gpuLease records a long-term GPU cloud reservation, bare-metal multi-year lease,
// wholesale liquid-cooled colocation commitment ($/kW/mo), or equipment finance lease.
// before_save computes monthly_commitment and total_contract_value; on_submit posts
// any upfront deposit to Prepaid Expenses (Dr 1300 / Cr Bank or AP) and mirrors to /v1/finance.
func gpuLease() framework.DocType {
	return framework.DocType{
		Name: dtGPULease.Name, Module: dtGPULease.Module, Autoname: "erp-gpl-.#####", TitleField: "provider", IsSubmittable: true,
		Fields: []framework.DocField{
			{Fieldname: "provider", Fieldtype: framework.FieldLink, Label: "Provider / Lessor", Options: dtSupplier.String(), Reqd: true, InListView: true},
			{Fieldname: "datacenter", Fieldtype: framework.FieldLink, Label: "Datacenter", Options: dtDatacenter.String(), InListView: true},
			{Fieldname: "lease_type", Fieldtype: framework.FieldSelect, Label: "Commitment Type", Options: "Cloud 1-Yr Reserved\nCloud 3-Yr Reserved\nBare-Metal Multi-Year Lease\nColocation Wholesale kW\nEquipment Finance Lease", Default: "Cloud 3-Yr Reserved", Reqd: true, InListView: true},
			{Fieldname: "gpu_model", Fieldtype: framework.FieldData, Label: "GPU Model / Spec", InListView: true},
			{Fieldname: "gpu_count", Fieldtype: framework.FieldInt, Label: "Committed GPUs", Default: "0", InListView: true},
			{Fieldname: "hourly_rate_per_gpu", Fieldtype: framework.FieldCurrency, Label: "Rate ($/GPU-hr)", Default: "0"},
			{Fieldname: "power_kw", Fieldtype: framework.FieldFloat, Label: "Committed Power (kW)", Default: "0"},
			{Fieldname: "monthly_rate_per_kw", Fieldtype: framework.FieldCurrency, Label: "Colo Rate ($/kW/mo)", Default: "0"},
			{Fieldname: "take_or_pay_floor_pct", Fieldtype: framework.FieldFloat, Label: "Take-or-Pay Floor (%)", Default: "80"},
			{Fieldname: "term_months", Fieldtype: framework.FieldInt, Label: "Term (Months)", Reqd: true, Default: "36", InListView: true},
			{Fieldname: "monthly_commitment", Fieldtype: framework.FieldCurrency, Label: "Monthly Commitment", ReadOnly: true, InListView: true},
			{Fieldname: "total_contract_value", Fieldtype: framework.FieldCurrency, Label: "Total Contract Value", ReadOnly: true, InListView: true},
			{Fieldname: "deposit_amount", Fieldtype: framework.FieldCurrency, Label: "Upfront Deposit / Prepay", Default: "0"},
			{Fieldname: "funding_source", Fieldtype: framework.FieldSelect, Label: "Deposit Funding", Options: "Cash / Bank\nVendor Payable\nEquipment Debt / Notes\nSAFE Proceeds", Default: "Cash / Bank"},
			{Fieldname: "posting_date", Fieldtype: framework.FieldDate, Label: "Start / Posting Date", InListView: true},
			{Fieldname: "end_date", Fieldtype: framework.FieldDate, Label: "End Date"},
			{Fieldname: "entity", Fieldtype: framework.FieldData, Label: "Legal Entity"},
			{Fieldname: "remarks", Fieldtype: framework.FieldSmall, Label: "Contract Terms & SLA"},
		},
		Perms: erpPerms(),
	}
}

// computeCycle records metered GPU compute sales & unit economics for a customer/period:
// GPU-hours, token throughput, revenue recognition (On-Demand, Reserved Cluster MRR,
// Prepaid Credit Burn drawdown from 2000, or Hardware Resale), metered power + colocation
// COGS (Dr 5000 / Cr 2300), and optional allocated depreciation (Dr 5860 / Cr 1510).
func computeCycle() framework.DocType {
	return framework.DocType{
		Name: dtComputeCycle.Name, Module: dtComputeCycle.Module, Autoname: "erp-cyc-.#####", TitleField: "customer", IsSubmittable: true,
		Fields: []framework.DocField{
			{Fieldname: "customer", Fieldtype: framework.FieldLink, Label: "Customer", Options: dtCustomer.String(), Reqd: true, InListView: true},
			{Fieldname: "datacenter", Fieldtype: framework.FieldLink, Label: "Datacenter", Options: dtDatacenter.String(), Reqd: true, InListView: true},
			{Fieldname: "gpu_asset", Fieldtype: framework.FieldLink, Label: "GPU Asset", Options: dtGPUAsset.String(), InListView: true},
			{Fieldname: "posting_date", Fieldtype: framework.FieldDate, Label: "Posting Date", InListView: true},
			{Fieldname: "billing_period", Fieldtype: framework.FieldData, Label: "Billing Period (YYYY-MM)", InListView: true},
			{Fieldname: "sale_type", Fieldtype: framework.FieldSelect, Label: "Sale Type", Options: "On-Demand Compute\nReserved Cluster\nPrepaid Credit Burn\nHardware Resale", Default: "On-Demand Compute", InListView: true},
			{Fieldname: "gpu_hours", Fieldtype: framework.FieldFloat, Label: "GPU Hours", Reqd: true, InListView: true},
			{Fieldname: "tokens_millions", Fieldtype: framework.FieldFloat, Label: "Tokens (Millions)"},
			{Fieldname: "rate_per_gpu_hour", Fieldtype: framework.FieldCurrency, Label: "Rate ($/GPU-hr)", Reqd: true, InListView: true},
			{Fieldname: "gross_revenue", Fieldtype: framework.FieldCurrency, Label: "Gross Revenue", ReadOnly: true, InListView: true},
			{Fieldname: "power_kwh", Fieldtype: framework.FieldFloat, Label: "Metered Power (kWh)"},
			{Fieldname: "power_cost_per_kwh", Fieldtype: framework.FieldCurrency, Label: "Power Rate ($/kWh)", Default: "0.065"},
			{Fieldname: "colo_and_network_cost", Fieldtype: framework.FieldCurrency, Label: "Colo & Network Cost", Default: "0"},
			{Fieldname: "power_and_colo_cogs", Fieldtype: framework.FieldCurrency, Label: "Direct Compute COGS", ReadOnly: true, InListView: true},
			{Fieldname: "depreciation_alloc", Fieldtype: framework.FieldCurrency, Label: "Allocated Depreciation", Default: "0"},
			{Fieldname: "gross_margin", Fieldtype: framework.FieldCurrency, Label: "Gross Margin", ReadOnly: true, InListView: true},
			{Fieldname: "utilization_pct", Fieldtype: framework.FieldFloat, Label: "Utilization (%)"},
			{Fieldname: "entity", Fieldtype: framework.FieldData, Label: "Legal Entity"},
			{Fieldname: "remarks", Fieldtype: framework.FieldSmall, Label: "Remarks"},
		},
		Perms: erpPerms(),
	}
}

// ---- before_save hooks (derived math, finite-guarded) ----

// computeGPUAssetDepreciation calculates straight-line monthly depreciation:
// (acquisition_cost - salvage_value) / useful_life_months.
func computeGPUAssetDepreciation(_ context.Context, ev *framework.Event) error {
	cost := toFloat(ev.Doc.Data["acquisition_cost"])
	salvage := toFloat(ev.Doc.Data["salvage_value"])
	life := toFloat(ev.Doc.Data["useful_life_months"])
	if !finite(cost) || !finite(salvage) || !finite(life) {
		return fmt.Errorf("gpu-asset financials must be finite numbers")
	}
	if cost < 0 || salvage < 0 {
		return fmt.Errorf("acquisition_cost and salvage_value cannot be negative")
	}
	if salvage > cost {
		return fmt.Errorf("salvage_value (%.2f) cannot exceed acquisition_cost (%.2f)", salvage, cost)
	}
	if life <= 0 {
		life = 36
		ev.Doc.Data["useful_life_months"] = int64(36)
	}
	monthly := roundCents((cost - salvage) / life)
	if !finite(monthly) {
		return fmt.Errorf("monthly_depreciation is not finite")
	}
	ev.Doc.Data["monthly_depreciation"] = monthly
	return nil
}

// computeGPURateCardEconomics derives target_margin_pct (against direct power/colo
// or 3-yr lease cost) and capex_payback_months at target utilization (730 hrs/mo).
func computeGPURateCardEconomics(_ context.Context, ev *framework.Event) error {
	sell := toFloat(ev.Doc.Data["sell_rate_on_demand"])
	costHr := toFloat(ev.Doc.Data["power_colo_per_gpu_hr"])
	lease3 := toFloat(ev.Doc.Data["cloud_3yr_rate"])
	capex := toFloat(ev.Doc.Data["capex_per_gpu"])
	util := toFloat(ev.Doc.Data["target_utilization_pct"])
	if !finite(sell) || !finite(costHr) || !finite(lease3) || !finite(capex) || !finite(util) {
		return fmt.Errorf("gpu-rate-card fields must be finite numbers")
	}
	if sell <= 0 {
		return fmt.Errorf("sell_rate_on_demand must be positive")
	}
	if util <= 0 || util > 100 {
		util = 75
		ev.Doc.Data["target_utilization_pct"] = util
	}
	// If owned (capex > 0), margin compares sell rate against power+colo cost;
	// otherwise (cloud arbitrage), compare against 3-yr reserved lease cost.
	baseCost := costHr
	if capex <= 0 && lease3 > 0 {
		baseCost = lease3
	}
	marginPct := roundCents(((sell - baseCost) / sell) * 100)
	var payback float64
	if capex > 0 && sell > costHr {
		monthlyContribution := (sell - costHr) * 730 * (util / 100)
		if monthlyContribution > 0 {
			payback = roundCents(capex / monthlyContribution)
		}
	}
	ev.Doc.Data["target_margin_pct"] = marginPct
	ev.Doc.Data["capex_payback_months"] = payback
	return nil
}

// computeGPULeaseTotals computes monthly_commitment (gpu_count*hourly*730 + power_kw*kw_rate)
// and total_contract_value (monthly_commitment * term_months).
func computeGPULeaseTotals(_ context.Context, ev *framework.Event) error {
	gpus := toFloat(ev.Doc.Data["gpu_count"])
	hourly := toFloat(ev.Doc.Data["hourly_rate_per_gpu"])
	kw := toFloat(ev.Doc.Data["power_kw"])
	kwRate := toFloat(ev.Doc.Data["monthly_rate_per_kw"])
	months := toFloat(ev.Doc.Data["term_months"])
	deposit := toFloat(ev.Doc.Data["deposit_amount"])
	if !finite(gpus) || !finite(hourly) || !finite(kw) || !finite(kwRate) || !finite(months) || !finite(deposit) {
		return fmt.Errorf("gpu-lease numbers must be finite")
	}
	if gpus < 0 || hourly < 0 || kw < 0 || kwRate < 0 || deposit < 0 {
		return fmt.Errorf("gpu-lease amounts and quantities cannot be negative")
	}
	if months <= 0 {
		months = 36
		ev.Doc.Data["term_months"] = int64(36)
	}
	monthly := roundCents(gpus*hourly*730 + kw*kwRate)
	tcv := roundCents(monthly * months)
	if !finite(monthly) || !finite(tcv) {
		return fmt.Errorf("gpu-lease totals are not finite")
	}
	ev.Doc.Data["monthly_commitment"] = monthly
	ev.Doc.Data["total_contract_value"] = tcv
	return nil
}

func gpuLeaseSubmit(ctx context.Context, ev *framework.Event) error {
	if toFloat(ev.Doc.Data["monthly_commitment"]) <= 0 && toFloat(ev.Doc.Data["deposit_amount"]) <= 0 {
		return fmt.Errorf("gpu-lease requires a positive monthly commitment or upfront deposit")
	}
	if floor := toFloat(ev.Doc.Data["take_or_pay_floor_pct"]); floor < 0 || floor > 100 {
		return fmt.Errorf("take_or_pay_floor_pct must be between 0 and 100")
	}
	date, legs := gpuLeaseLegs(ev)
	if len(legs) == 0 {
		return nil // pure commitment schedule with $0 upfront deposit
	}
	return postGL(ctx, ev, date, legs)
}

func gpuLeaseCancel(ctx context.Context, ev *framework.Event) error {
	date, legs := gpuLeaseLegs(ev)
	if len(legs) == 0 {
		return nil
	}
	return reverseGL(ctx, ev, date, legs)
}

func gpuLeaseLegs(ev *framework.Event) (string, []glLeg) {
	deposit := roundCents(toFloat(ev.Doc.Data["deposit_amount"]))
	if deposit <= 0 {
		return toStr(ev.Doc.Data["posting_date"]), nil
	}
	creditAcct := fundingAccount(toStr(ev.Doc.Data["funding_source"]))
	provider := toStr(ev.Doc.Data["provider"])
	remark := fmt.Sprintf("GPU Lease Deposit %s (%s · %s · %d mo)", ev.Doc.Name, provider, toStr(ev.Doc.Data["lease_type"]), int64(toFloat(ev.Doc.Data["term_months"])))
	return toStr(ev.Doc.Data["posting_date"]), []glLeg{
		{account: "1300", debit: deposit, remarks: remark},
		{account: creditAcct, credit: deposit, party: provider, remarks: remark},
	}
}

// computeGPUAcquisitionTotals fills each hardware line's amount = qty * unit_cost,
// plus header grand_total and total_gpus.
func computeGPUAcquisitionTotals(_ context.Context, ev *framework.Event) error {
	var total float64
	var totalGPUs int64
	for _, row := range childRows(ev.Doc.Data["items"]) {
		qty := toFloat(row["qty"])
		cost := toFloat(row["unit_cost"])
		amount := roundCents(qty * cost)
		if !finite(amount) {
			return fmt.Errorf("gpu acquisition line amount is not finite")
		}
		row["amount"] = amount
		total += amount
		perUnit := toFloat(row["gpu_per_unit"])
		if perUnit <= 0 {
			perUnit = 1
		}
		gpus := qty * perUnit
		if !finite(gpus) || gpus < 0 || gpus > 1e12 {
			return fmt.Errorf("gpu count is out of valid range")
		}
		totalGPUs += int64(math.Round(gpus))
	}
	total = roundCents(total)
	if !finite(total) {
		return fmt.Errorf("gpu acquisition grand_total is not finite")
	}
	ev.Doc.Data["grand_total"] = total
	ev.Doc.Data["total_gpus"] = totalGPUs
	return nil
}

// computeComputeCycleTotals derives gross_revenue, power_and_colo_cogs, and gross_margin.
func computeComputeCycleTotals(_ context.Context, ev *framework.Event) error {
	hours := toFloat(ev.Doc.Data["gpu_hours"])
	rate := toFloat(ev.Doc.Data["rate_per_gpu_hour"])
	gross := roundCents(hours * rate)
	if !finite(gross) {
		return fmt.Errorf("compute cycle gross_revenue is not finite")
	}
	kwh := toFloat(ev.Doc.Data["power_kwh"])
	kwhRate := toFloat(ev.Doc.Data["power_cost_per_kwh"])
	colo := toFloat(ev.Doc.Data["colo_and_network_cost"])
	cogs := roundCents(kwh*kwhRate + colo)
	if !finite(cogs) {
		return fmt.Errorf("compute cycle power_and_colo_cogs is not finite")
	}
	depr := roundCents(toFloat(ev.Doc.Data["depreciation_alloc"]))
	if !finite(depr) {
		return fmt.Errorf("compute cycle depreciation_alloc is not finite")
	}
	margin := roundCents(gross - cogs - depr)
	if !finite(margin) {
		return fmt.Errorf("compute cycle gross_margin is not finite")
	}
	ev.Doc.Data["gross_revenue"] = gross
	ev.Doc.Data["power_and_colo_cogs"] = cogs
	ev.Doc.Data["gross_margin"] = margin
	return nil
}

// ---- on_submit / on_cancel hooks ----

func datacenterBuildSubmit(ctx context.Context, ev *framework.Event) error {
	if toFloat(ev.Doc.Data["amount"]) <= 0 {
		return fmt.Errorf("datacenter build amount must be positive")
	}
	date, legs := datacenterBuildLegs(ev)
	return postGL(ctx, ev, date, legs)
}

func datacenterBuildCancel(ctx context.Context, ev *framework.Event) error {
	date, legs := datacenterBuildLegs(ev)
	return reverseGL(ctx, ev, date, legs)
}

func gpuAcquisitionSubmit(ctx context.Context, ev *framework.Event) error {
	rows := childRows(ev.Doc.Data["items"])
	if len(rows) == 0 {
		return fmt.Errorf("cannot submit a GPU acquisition with no hardware lines")
	}
	for _, row := range rows {
		if toStr(row["item"]) == "" || toFloat(row["qty"]) <= 0 || toFloat(row["unit_cost"]) <= 0 {
			return fmt.Errorf("every GPU acquisition line requires an item, positive qty, and positive unit_cost")
		}
	}
	if toFloat(ev.Doc.Data["grand_total"]) <= 0 {
		return fmt.Errorf("cannot submit a GPU acquisition with a non-positive grand_total")
	}
	date, legs := gpuAcquisitionLegs(ev)
	if err := postGL(ctx, ev, date, legs); err != nil {
		return err
	}
	if moves := gpuAcquisitionMovements(ctx, ev); len(moves) > 0 {
		if err := postSLE(ctx, ev, date, moves); err != nil {
			return err
		}
	}
	return nil
}

func gpuAcquisitionCancel(ctx context.Context, ev *framework.Event) error {
	date, legs := gpuAcquisitionLegs(ev)
	if err := reverseGL(ctx, ev, date, legs); err != nil {
		return err
	}
	if moves := gpuAcquisitionMovements(ctx, ev); len(moves) > 0 {
		if err := reverseSLE(ctx, ev, date, moves); err != nil {
			return err
		}
	}
	return nil
}

func computeCycleSubmit(ctx context.Context, ev *framework.Event) error {
	if toFloat(ev.Doc.Data["gpu_hours"]) <= 0 {
		return fmt.Errorf("compute cycle gpu_hours must be positive")
	}
	if toFloat(ev.Doc.Data["gross_revenue"]) <= 0 {
		return fmt.Errorf("compute cycle gross_revenue must be positive")
	}
	if toFloat(ev.Doc.Data["power_and_colo_cogs"]) < 0 || toFloat(ev.Doc.Data["depreciation_alloc"]) < 0 {
		return fmt.Errorf("compute cycle costs cannot be negative")
	}
	if util := toFloat(ev.Doc.Data["utilization_pct"]); util < 0 || util > 100 {
		return fmt.Errorf("utilization_pct must be between 0 and 100")
	}
	date, legs := computeCycleLegs(ev)
	return postGL(ctx, ev, date, legs)
}

func computeCycleCancel(ctx context.Context, ev *framework.Event) error {
	date, legs := computeCycleLegs(ev)
	return reverseGL(ctx, ev, date, legs)
}

// ---- GL & stock derivation (shared by submit and cancel) ----

func datacenterBuildLegs(ev *framework.Event) (string, []glLeg) {
	amount := roundCents(toFloat(ev.Doc.Data["amount"]))
	debitAcct := "1500" // Fixed Assets (capitalized datacenter buildout)
	if !isTruthy(ev.Doc.Data["capitalize"]) {
		debitAcct = "5800" // Professional / Contractor Services (expensed OpEx)
	}
	creditAcct := fundingAccount(toStr(ev.Doc.Data["funding_source"]))
	contractor := toStr(ev.Doc.Data["contractor"])
	remark := fmt.Sprintf("Datacenter Build %s (%s — %s)", ev.Doc.Name, toStr(ev.Doc.Data["datacenter"]), toStr(ev.Doc.Data["milestone"]))
	return toStr(ev.Doc.Data["posting_date"]), []glLeg{
		{account: debitAcct, debit: amount, remarks: remark},
		{account: creditAcct, credit: amount, party: contractor, remarks: remark},
	}
}

func gpuAcquisitionLegs(ev *framework.Event) (string, []glLeg) {
	total := roundCents(toFloat(ev.Doc.Data["grand_total"]))
	assetAcct := cmp.Or(strings.TrimSpace(toStr(ev.Doc.Data["asset_account"])), "1500")
	creditAcct := fundingAccount(toStr(ev.Doc.Data["financing_source"]))
	supplier := toStr(ev.Doc.Data["supplier"])
	remark := fmt.Sprintf("GPU Acquisition %s (%s, %d GPUs)", ev.Doc.Name, toStr(ev.Doc.Data["datacenter"]), int64(toFloat(ev.Doc.Data["total_gpus"])))
	return toStr(ev.Doc.Data["posting_date"]), []glLeg{
		{account: assetAcct, debit: total, remarks: remark},
		{account: creditAcct, credit: total, party: supplier, remarks: remark},
	}
}

// gpuAcquisitionMovements resolves the receiving warehouse (explicit target_warehouse,
// or falling back to the datacenter master's linked warehouse) and emits +qty stock
// movements for every hardware line.
func gpuAcquisitionMovements(ctx context.Context, ev *framework.Event) []sleMove {
	wh := strings.TrimSpace(toStr(ev.Doc.Data["target_warehouse"]))
	if wh == "" {
		if dcName := strings.TrimSpace(toStr(ev.Doc.Data["datacenter"])); dcName != "" && ev.Store != nil {
			if dc, err := ev.Store.GetDocument(ctx, ev.Org, dtDatacenter, dcName); err == nil {
				wh = strings.TrimSpace(toStr(dc.Data["warehouse"]))
			}
		}
	}
	if wh == "" {
		return nil
	}
	rows := childRows(ev.Doc.Data["items"])
	moves := make([]sleMove, 0, len(rows))
	for _, row := range rows {
		if item, qty := toStr(row["item"]), toFloat(row["qty"]); item != "" && qty > 0 {
			moves = append(moves, sleMove{item: item, warehouse: wh, qty: qty})
		}
	}
	return moves
}

func computeCycleLegs(ev *framework.Event) (string, []glLeg) {
	gross := roundCents(toFloat(ev.Doc.Data["gross_revenue"]))
	cogs := roundCents(toFloat(ev.Doc.Data["power_and_colo_cogs"]))
	depr := roundCents(toFloat(ev.Doc.Data["depreciation_alloc"]))
	customer := toStr(ev.Doc.Data["customer"])
	saleType := toStr(ev.Doc.Data["sale_type"])
	period := cmp.Or(toStr(ev.Doc.Data["billing_period"]), toStr(ev.Doc.Data["posting_date"]))
	remark := fmt.Sprintf("Compute Cycle %s (%s · %s · %.2f GPU-hrs)", ev.Doc.Name, toStr(ev.Doc.Data["datacenter"]), period, toFloat(ev.Doc.Data["gpu_hours"]))

	debitAcct, revAcct := "1200", "4000" // On-Demand Compute: Dr AR / Cr AI Usage Revenue
	switch saleType {
	case "Reserved Cluster":
		debitAcct, revAcct = "1200", "4100" // Dr AR / Cr Recurring Revenue (MRR)
	case "Prepaid Credit Burn":
		debitAcct, revAcct = "2000", "4000" // Dr Customer Wallet (deferred rev) / Cr AI Usage Revenue
	case "Hardware Resale":
		debitAcct, revAcct = "1200", "4200" // Dr AR / Cr Product Revenue
	}

	legs := []glLeg{
		{account: debitAcct, debit: gross, party: customer, remarks: remark},
		{account: revAcct, credit: gross, remarks: remark},
	}
	if cogs > 0 {
		legs = append(legs,
			glLeg{account: "5000", debit: cogs, remarks: remark + " [Power/Colo COGS]"},
			glLeg{account: "2300", credit: cogs, remarks: remark + " [Accrued Infra]"},
		)
	}
	if depr > 0 {
		legs = append(legs,
			glLeg{account: "5860", debit: depr, remarks: remark + " [GPU Depreciation]"},
			glLeg{account: "1510", credit: depr, remarks: remark + " [Accum Depreciation]"},
		)
	}
	return toStr(ev.Doc.Data["posting_date"]), legs
}

// fundingAccount maps a human-readable financing/funding selector to the exact GAAP
// chart-of-accounts number in /v1/finance (apps/books/coa.go).
func fundingAccount(source string) string {
	switch strings.TrimSpace(source) {
	case "Cash / Bank":
		return "1000"
	case "Equipment Financing", "Equipment Debt / Notes":
		return "2400"
	case "SAFE Proceeds":
		return "2500"
	default:
		return "2001" // Vendor Payable
	}
}

func isTruthy(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case int64:
		return b != 0
	case int:
		return b != 0
	case float64:
		return b != 0
	case string:
		s := strings.ToLower(strings.TrimSpace(b))
		return s == "1" || s == "true" || s == "yes"
	default:
		return false
	}
}

func roundCents(v float64) float64 {
	if !finite(v) {
		return v
	}
	return math.Round(v*100) / 100
}
