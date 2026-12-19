package books

// quickbooks_sync.go — automated multi-company QuickBooks Online API sync into
// Hanzo Finance per-entity ledgers and ASC 810 consolidation:
//
//	POST /v1/finance/sync/quickbooks — pulls Chart of Accounts, Trial Balance, and
//	                                   recent Journal Entries from every connected
//	                                   QuickBooks Online company (or one realmId),
//	                                   auto-registers each company's ASC 810 Legal
//	                                   Entity, posts idempotent balanced double-entry
//	                                   vouchers tagged qbo:{realmId}:..., and
//	                                   recomputes the ASC 810 consolidated package.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/sdk/dialect"
	"zap-proto.io/zip"
)

// qboSyncSource abstracts the in-process provider QuickBooks client for tests.
type qboSyncSource interface {
	Companies(org string) []provider.QuickBooksCompany
	Query(ctx context.Context, org, realmID, query string) (map[string]any, error)
	Report(ctx context.Context, org, realmID, report string, params url.Values) (map[string]any, error)
}

type providerQBOSource struct{}

func (providerQBOSource) Companies(org string) []provider.QuickBooksCompany {
	return provider.QuickBooksCompanies(org)
}

func (providerQBOSource) Query(ctx context.Context, org, realmID, query string) (map[string]any, error) {
	return provider.QuickBooksQuery(ctx, org, realmID, query)
}

func (providerQBOSource) Report(ctx context.Context, org, realmID, report string, params url.Values) (map[string]any, error) {
	return provider.QuickBooksReport(ctx, org, realmID, report, params)
}

func (s *state) qboClient() qboSyncSource {
	if s != nil && s.qbo != nil {
		return s.qbo
	}
	return providerQBOSource{}
}

// ── Wire Types ────────────────────────────────────────────────────────────────

// SyncQuickBooksRequest is the POST /v1/finance/sync/quickbooks request payload.
type SyncQuickBooksRequest struct {
	// Sandbox targets the org's sandbox entity registry and ledgers when true; false writes live books.
	Sandbox bool `json:"sandbox,omitempty"`
	// RealmID restricts syncing to a single connected QuickBooks Online company realmId.
	// When omitted (or when syncAll is true), every connected QuickBooks company for the org is synced.
	RealmID string `json:"realmId,omitempty"`
	// EntityID explicitly assigns the synced QuickBooks company to a specific ASC 810 legal entity
	// slug (e.g. "hanzo-industries" or "hanzo-ai"). Only valid when syncing a single company; when
	// omitted, the entity slug and ASC 810 ownership are resolved automatically from the company name.
	EntityID string `json:"entityId,omitempty"`
	// From is the optional inclusive start date of the QuickBooks Trial Balance and journal sync
	// window in YYYY-MM-DD or RFC3339 format.
	From string `json:"from,omitempty"`
	// To is the optional inclusive end date of the QuickBooks Trial Balance and journal sync window
	// in YYYY-MM-DD or RFC3339 format.
	To string `json:"to,omitempty"`
	// SyncAll syncs every connected QuickBooks Online company for the org in a single pass when true.
	SyncAll bool `json:"syncAll,omitempty"`
}

// QuickBooksSyncedCompany summarizes one QuickBooks Online company synced into an ASC 810 entity ledger.
type QuickBooksSyncedCompany struct {
	// RealmID is Intuit's QuickBooks Online company identifier (realmId).
	RealmID string `json:"realmId"`
	// CompanyName is the connected QuickBooks company display name.
	CompanyName string `json:"companyName"`
	// EntityID is the resolved ASC 810 legal entity slug whose ledger received this company's entries.
	EntityID string `json:"entityId"`
	// AccountsSynced is the count of QuickBooks Chart of Accounts records fetched and mapped.
	AccountsSynced int `json:"accountsSynced"`
	// VouchersPosted is the count of newly posted balanced double-entry vouchers written for this company.
	VouchersPosted int `json:"vouchersPosted"`
	// SkippedDuplicates is the count of already-synced vouchers skipped idempotently.
	SkippedDuplicates int `json:"skippedDuplicates"`
	// Warnings lists non-fatal account mapping or journal notices recorded while syncing this company.
	Warnings []string `json:"warnings"`
}

// SyncQuickBooksResponse reports the multi-company QuickBooks sync tally and recomputed ASC 810 consolidation.
type SyncQuickBooksResponse struct {
	// SyncedCompanies lists each QuickBooks Online company synced during this run.
	SyncedCompanies []QuickBooksSyncedCompany `json:"syncedCompanies"`
	// AccountsSynced is the total count of QuickBooks accounts inspected across all synced companies.
	AccountsSynced int `json:"accountsSynced"`
	// VouchersPosted is the total count of newly posted balanced vouchers across all synced companies.
	VouchersPosted int `json:"vouchersPosted"`
	// SkippedDuplicates is the total count of already-posted vouchers skipped idempotently.
	SkippedDuplicates int `json:"skippedDuplicates"`
	// Entities lists every registered legal entity in the org's ASC 810 corporate hierarchy after sync.
	Entities []Entity `json:"entities"`
	// Consolidated is the recomputed ASC 810 consolidated financial report across all controlled entities.
	Consolidated ConsolidatedReport `json:"consolidated"`
}

// ── Typed Handler ─────────────────────────────────────────────────────────────

// SyncQuickBooks pulls live Chart of Accounts, Trial Balance reports, and recent Journal
// Entries from connected QuickBooks Online companies for the caller's org, resolves or
// registers each company's ASC 810 Legal Entity, maps QuickBooks accounts onto Hanzo's
// fixed GAAP chart of accounts, posts idempotent balanced double-entry vouchers tagged
// `qbo:{realmId}:...`, and recomputes the full ASC 810 consolidated package. Repeated
// calls are 100% idempotent and skip previously posted vouchers without double-posting.
//
// Example: {"syncAll": true, "from": "2026-01-01", "to": "2026-12-31"}
func (o booksOps) syncQuickBooks(ctx context.Context, in *SyncQuickBooksRequest) (*SyncQuickBooksResponse, error) {
	org, err := tenant(ctx, "sync QuickBooks Online companies")
	if err != nil {
		return nil, err
	}
	sandbox := in.Sandbox || sandboxFrom(ctx)
	return o.s.State.runQuickBooksSync(ctx, org, sandbox, in)
}

// ── Sync Engine ───────────────────────────────────────────────────────────────

func (s *state) runQuickBooksSync(ctx context.Context, org string, sandbox bool, in *SyncQuickBooksRequest) (*SyncQuickBooksResponse, error) {
	fromDate, fromRFC, err := normalizeSyncWindowBound(in.From, false)
	if err != nil {
		return nil, zip.ErrBadRequest("invalid from date: " + err.Error())
	}
	toDate, toRFC, err := normalizeSyncWindowBound(in.To, true)
	if err != nil {
		return nil, zip.ErrBadRequest("invalid to date: " + err.Error())
	}
	if fromDate != "" && toDate != "" && fromDate > toDate {
		return nil, zip.ErrBadRequest("from date must be on or before to date")
	}

	src := s.qboClient()
	allCompanies := src.Companies(org)
	if len(allCompanies) == 0 {
		return nil, zip.Errorf(http.StatusFailedDependency, "quickbooks is not connected for this org; connect via POST /v1/provider/quickbooks/connect")
	}

	realmFilter := strings.TrimSpace(in.RealmID)
	var targets []provider.QuickBooksCompany
	if realmFilter != "" && !in.SyncAll {
		for _, c := range allCompanies {
			if c.RealmID == realmFilter {
				targets = append(targets, c)
				break
			}
		}
		if len(targets) == 0 {
			return nil, zip.ErrNotFound(fmt.Sprintf("quickbooks company realmId %q is not connected for this org", realmFilter))
		}
	} else {
		targets = allCompanies
	}

	explicitEntity := strings.TrimSpace(in.EntityID)
	if explicitEntity != "" {
		norm, nerr := normalizeEntityID(explicitEntity)
		if nerr != nil {
			return nil, zip.ErrBadRequest(nerr.Error())
		}
		if len(targets) > 1 {
			return nil, zip.ErrBadRequest("entityId may only be set when syncing a single QuickBooks company (specify realmId)")
		}
		explicitEntity = norm
	}

	rootStore, err := s.storeFor(org, sandbox)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
	}
	existingEntities, err := rootStore.listEntities(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books entities read failed")
	}
	entityByID := make(map[string]Entity, len(existingEntities))
	for _, e := range existingEntities {
		entityByID[e.ID] = e
	}

	resp := &SyncQuickBooksResponse{
		SyncedCompanies: make([]QuickBooksSyncedCompany, 0, len(targets)),
	}

	for _, company := range targets {
		ent := resolveQBOEntity(company, explicitEntity, existingEntities, entityByID)
		if err := dialect.Text(ent.ID, ent.Name, string(ent.Role), ent.Source); err != nil {
			return nil, zip.ErrBadRequest("resolved entity metadata contains invalid text")
		}
		storedEnt, err := rootStore.upsertEntity(ctx, ent)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "books entity upsert failed: %v", err)
		}
		entityByID[storedEnt.ID] = storedEnt

		entityStore, err := s.storeForEntity(org, storedEnt.ID, sandbox)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "books entity ledger open failed")
		}

		synced, err := syncOneQBOCompany(ctx, src, org, company, storedEnt, entityStore, fromDate, toDate)
		if err != nil {
			if isPeriodClosedErr(err) {
				return nil, err
			}
			return nil, zip.Errorf(http.StatusBadGateway, "quickbooks sync for %s (%s) failed: %v", company.Label, company.RealmID, err)
		}
		if synced.VouchersPosted > 0 {
			if _, serr := s.shipLedgerEntity(org, storedEnt.ID, sandbox); serr != nil {
				s.log.Warn("books entity durable sync degraded", "org", org, "entity", storedEnt.ID, "sandbox", sandbox, "err", serr)
			}
		}

		resp.SyncedCompanies = append(resp.SyncedCompanies, synced)
		resp.AccountsSynced += synced.AccountsSynced
		resp.VouchersPosted += synced.VouchersPosted
		resp.SkippedDuplicates += synced.SkippedDuplicates
	}

	if _, serr := s.shipLedger(org, sandbox); serr != nil {
		s.log.Warn("books root durable sync degraded", "org", org, "sandbox", sandbox, "err", serr)
	}

	entities, err := rootStore.listEntities(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books entities reload failed")
	}
	consolidated, err := s.buildConsolidatedReport(ctx, org, sandbox, fromRFC, toRFC)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books consolidation failed: %v", err)
	}
	resp.Entities = entities
	resp.Consolidated = consolidated
	return resp, nil
}

// ── Per-Company Pull + Double-Entry Posting ──────────────────────────────────

func syncOneQBOCompany(
	ctx context.Context,
	src qboSyncSource,
	org string,
	company provider.QuickBooksCompany,
	ent Entity,
	st *store,
	fromDate, toDate string,
) (QuickBooksSyncedCompany, error) {
	result := QuickBooksSyncedCompany{
		RealmID:     company.RealmID,
		CompanyName: company.Label,
		EntityID:    ent.ID,
		Warnings:    []string{},
	}

	// 1. Pull Chart of Accounts to build a high-accuracy account mapping table.
	acctPayload, err := src.Query(ctx, org, company.RealmID, "SELECT * FROM Account MAXRESULTS 1000")
	if err != nil {
		return result, fmt.Errorf("fetch Chart of Accounts: %w", err)
	}
	catalog := parseQBOAccountCatalog(acctPayload)
	result.AccountsSynced = catalog.count

	// 2. Pull recent JournalEntry rows so granular JEs (including intercompany
	// party tags) post as individual balanced vouchers.
	jePayload, err := src.Query(ctx, org, company.RealmID, "SELECT * FROM JournalEntry MAXRESULTS 100")
	if err != nil {
		return result, fmt.Errorf("fetch JournalEntry rows: %w", err)
	}
	jeVouchers, jeNetByAcct, jeWarnings := buildQBOJournalVouchers(company.RealmID, jePayload, catalog, fromDate, toDate)
	result.Warnings = append(result.Warnings, jeWarnings...)

	// 3. Pull TrialBalance report for the window and compute the balanced
	// residual (TB - ΣJEs) so Invoices/Bills/Purchases/Deposits/Opening Balances
	// are captured with zero double-counting against the synced JEs.
	reportParams := url.Values{"accounting_method": {"Accrual"}}
	if fromDate != "" {
		reportParams.Set("start_date", fromDate)
	}
	if toDate != "" {
		reportParams.Set("end_date", toDate)
	}
	tbPayload, err := src.Report(ctx, org, company.RealmID, "TrialBalance", reportParams)
	if err != nil {
		return result, fmt.Errorf("fetch TrialBalance report: %w", err)
	}
	tbVoucher, tbWarnings, err := buildQBOTrialBalanceVoucher(company, tbPayload, catalog, jeNetByAcct, fromDate, toDate)
	if err != nil {
		return result, fmt.Errorf("build TrialBalance voucher: %w", err)
	}
	result.Warnings = append(result.Warnings, tbWarnings...)

	vouchers := make([]Voucher, 0, len(jeVouchers)+1)
	if tbVoucher != nil {
		vouchers = append(vouchers, *tbVoucher)
	}
	vouchers = append(vouchers, jeVouchers...)

	// Pre-flight period lock check before writing any voucher for this company.
	for _, v := range vouchers {
		if len(v.PostingAt) >= 7 {
			if perr := st.checkPeriodOpen(ctx, v.PostingAt[:7]); perr != nil {
				return result, perr
			}
		}
	}

	for _, v := range vouchers {
		posted, perr := st.post(ctx, v, 0)
		if perr != nil {
			return result, fmt.Errorf("post voucher %s: %w", v.SourceID, perr)
		}
		if posted {
			result.VouchersPosted++
		} else {
			result.SkippedDuplicates++
		}
	}

	return result, nil
}

// ── Entity Resolution ─────────────────────────────────────────────────────────

func resolveQBOEntity(company provider.QuickBooksCompany, explicitID string, existing []Entity, byID map[string]Entity) Entity {
	sourceTag := "quickbooks:" + company.RealmID
	now := time.Now().UTC().Format(time.RFC3339)

	// 1. Explicit entityId requested by caller.
	if explicitID != "" {
		if prev, ok := byID[explicitID]; ok {
			prev.Source = sourceTag
			if strings.TrimSpace(prev.Name) == "" {
				prev.Name = company.Label
			}
			return prev
		}
		role, bps := defaultOwnershipForSlug(explicitID)
		return Entity{
			ID:           explicitID,
			Name:         cmp.Or(strings.TrimSpace(company.Label), explicitID),
			Role:         role,
			OwnershipBps: bps,
			OwnershipPct: formatBpsPct(bps),
			Consolidate:  entityConsolidates(role, bps),
			Source:       sourceTag,
			CreatedAt:    now,
		}
	}

	// 2. Match existing registered entity already bound to this realmId.
	for _, prev := range existing {
		if strings.EqualFold(strings.TrimSpace(prev.Source), sourceTag) {
			if strings.TrimSpace(prev.Name) == "" {
				prev.Name = company.Label
			}
			return prev
		}
	}

	// 3. Match canonical Hanzo holding-company group names or slugify company name.
	slug, defaultRole, defaultBps := inferEntityFromCompanyName(company.Label, company.RealmID)
	if prev, ok := byID[slug]; ok {
		prev.Source = sourceTag
		if strings.TrimSpace(prev.Name) == "" {
			prev.Name = company.Label
		}
		return prev
	}

	return Entity{
		ID:           slug,
		Name:         cmp.Or(strings.TrimSpace(company.Label), slug),
		Role:         defaultRole,
		OwnershipBps: defaultBps,
		OwnershipPct: formatBpsPct(defaultBps),
		Consolidate:  entityConsolidates(defaultRole, defaultBps),
		Source:       sourceTag,
		CreatedAt:    now,
	}
}

func inferEntityFromCompanyName(name, realmID string) (string, EntityRole, int64) {
	low := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(low, "hanzo industries"):
		return "hanzo-industries", EntityRoleParent, fullOwnershipBps
	case strings.Contains(low, "hanzo ai") || strings.Contains(low, "hanzo.ai"):
		return "hanzo-ai", EntityRoleSubsidiary, controlThresholdBps
	case strings.Contains(low, "yadota"):
		return "yadota", EntityRoleSubsidiary, fullOwnershipBps
	case strings.Contains(low, "7 stars") || strings.Contains(low, "7-stars") || strings.Contains(low, "seven stars"):
		return "7-stars-dev", EntityRoleSubsidiary, fullOwnershipBps
	default:
		slug := slugifyEntityName(name)
		if slug == "" {
			slug = "qbo-" + strings.ToLower(realmID)
		}
		if norm, err := normalizeEntityID(slug); err == nil {
			slug = norm
		} else {
			slug = "qbo-" + strings.ToLower(realmID)
		}
		role, bps := defaultOwnershipForSlug(slug)
		return slug, role, bps
	}
}

func defaultOwnershipForSlug(slug string) (EntityRole, int64) {
	switch slug {
	case "hanzo-industries":
		return EntityRoleParent, fullOwnershipBps
	case "hanzo-ai":
		return EntityRoleSubsidiary, controlThresholdBps
	default:
		return EntityRoleSubsidiary, fullOwnershipBps
	}
}

func slugifyEntityName(name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	var sb strings.Builder
	prevDash := false
	for _, r := range low {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			sb.WriteRune(r)
			prevDash = false
		default:
			if sb.Len() > 0 && !prevDash {
				sb.WriteByte('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(sb.String(), "-")
	if len(out) > maxEntityIDLen {
		out = strings.TrimRight(out[:maxEntityIDLen], "-")
	}
	return out
}

// ── QBO Account Catalog Mapping ───────────────────────────────────────────────

type qboAccountCatalog struct {
	count  int
	byID   map[string]string
	byName map[string]string
}

func parseQBOAccountCatalog(payload map[string]any) qboAccountCatalog {
	cat := qboAccountCatalog{
		byID:   map[string]string{},
		byName: map[string]string{},
	}
	var env struct {
		QueryResponse struct {
			Account []struct {
				ID                 string `json:"Id"`
				Name               string `json:"Name"`
				FullyQualifiedName string `json:"FullyQualifiedName"`
				AcctNum            string `json:"AcctNum"`
				AccountType        string `json:"AccountType"`
				AccountSubType     string `json:"AccountSubType"`
				Classification     string `json:"Classification"`
			} `json:"Account"`
		} `json:"QueryResponse"`
	}
	if err := remarshalJSON(payload, &env); err != nil {
		return cat
	}
	cat.count = len(env.QueryResponse.Account)
	for _, a := range env.QueryResponse.Account {
		hanzoAcct := mapQBOAccountRecord(a.AcctNum, a.Name, a.FullyQualifiedName, a.AccountType, a.Classification)
		if id := strings.TrimSpace(a.ID); id != "" {
			cat.byID[id] = hanzoAcct
		}
		if name := strings.ToLower(strings.TrimSpace(a.Name)); name != "" {
			cat.byName[name] = hanzoAcct
		}
		if fqn := strings.ToLower(strings.TrimSpace(a.FullyQualifiedName)); fqn != "" {
			cat.byName[fqn] = hanzoAcct
		}
	}
	return cat
}

func (c qboAccountCatalog) resolve(id, name string) (string, bool) {
	if id = strings.TrimSpace(id); id != "" {
		if acct, ok := c.byID[id]; ok {
			return acct, true
		}
	}
	if low := strings.ToLower(strings.TrimSpace(name)); low != "" {
		if acct, ok := c.byName[low]; ok {
			return acct, true
		}
	}
	return mapQBOAccount(name)
}

func mapQBOAccountRecord(acctNum, name, fqn, acctType, classification string) string {
	if acctNum = strings.TrimSpace(acctNum); acctNum != "" {
		if mapped, ok := mapQBOAccount(acctNum); ok {
			return mapped
		}
	}
	if name = strings.TrimSpace(name); name != "" {
		if mapped, ok := mapQBOAccount(name); ok {
			return mapped
		}
	}
	if fqn = strings.TrimSpace(fqn); fqn != "" {
		if mapped, ok := mapQBOAccount(fqn); ok {
			return mapped
		}
	}
	switch strings.ToLower(strings.TrimSpace(acctType)) {
	case "bank":
		return Bank
	case "accounts receivable":
		return AR
	case "other current asset", "other asset":
		return PrepaidExpenses
	case "fixed asset":
		return FixedAssets
	case "accounts payable", "credit card", "other current liability":
		return VendorPayable
	case "long term liability":
		return NotesPayable
	case "equity":
		return OwnerEquity
	case "income", "other income":
		return ProductRevenue
	case "cost of goods sold":
		return CloudCOGS
	case "expense", "other expense":
		return UncategorizedExpense
	}
	switch strings.ToLower(strings.TrimSpace(classification)) {
	case "asset":
		return PrepaidExpenses
	case "liability":
		return VendorPayable
	case "equity":
		return OwnerEquity
	case "revenue":
		return ProductRevenue
	default:
		return UncategorizedExpense
	}
}

// ── QBO JournalEntry Parser ───────────────────────────────────────────────────

func buildQBOJournalVouchers(
	realmID string,
	payload map[string]any,
	catalog qboAccountCatalog,
	fromDate, toDate string,
) ([]Voucher, map[string]int64, []string) {
	var env struct {
		QueryResponse struct {
			JournalEntry []struct {
				ID          string `json:"Id"`
				DocNumber   string `json:"DocNumber"`
				TxnDate     string `json:"TxnDate"`
				PrivateNote string `json:"PrivateNote"`
				Line        []struct {
					Amount                 float64 `json:"Amount"`
					Description            string  `json:"Description"`
					DetailType             string  `json:"DetailType"`
					JournalEntryLineDetail struct {
						PostingType string `json:"PostingType"`
						AccountRef  struct {
							Value string `json:"value"`
							Name  string `json:"name"`
						} `json:"AccountRef"`
						Entity struct {
							EntityRef struct {
								Name string `json:"name"`
							} `json:"EntityRef"`
						} `json:"Entity"`
					} `json:"JournalEntryLineDetail"`
				} `json:"Line"`
			} `json:"JournalEntry"`
		} `json:"QueryResponse"`
	}
	if err := remarshalJSON(payload, &env); err != nil {
		return nil, map[string]int64{}, nil
	}

	var (
		vouchers  []Voucher
		warnings  []string
		netByAcct = map[string]int64{}
	)
	for _, je := range env.QueryResponse.JournalEntry {
		id := strings.TrimSpace(je.ID)
		if id == "" {
			continue
		}
		txnDate := strings.TrimSpace(je.TxnDate)
		if len(txnDate) >= 10 {
			day := txnDate[:10]
			if fromDate != "" && day < fromDate {
				continue
			}
			if toDate != "" && day > toDate {
				continue
			}
		}
		postingAt, err := parseQBODateOrNow(txnDate)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("journal entry %s: invalid TxnDate %q", id, txnDate))
			continue
		}

		legs := make([]Leg, 0, len(je.Line))
		for _, ln := range je.Line {
			if ln.DetailType != "" && ln.DetailType != "JournalEntryLineDetail" {
				continue
			}
			cents := int64(math.Round(ln.Amount * 100))
			if cents == 0 {
				continue
			}
			acct, exact := catalog.resolve(ln.JournalEntryLineDetail.AccountRef.Value, ln.JournalEntryLineDetail.AccountRef.Name)
			if !exact {
				warnings = append(warnings, fmt.Sprintf("journal entry %s: unmapped account %q -> %s", id, ln.JournalEntryLineDetail.AccountRef.Name, acct))
			}
			party := strings.TrimSpace(ln.JournalEntryLineDetail.Entity.EntityRef.Name)
			if party != "" && dialect.Text(party) != nil {
				party = ""
			}
			pt := strings.ToLower(strings.TrimSpace(ln.JournalEntryLineDetail.PostingType))
			switch pt {
			case "debit":
				if cents > 0 {
					legs = append(legs, Leg{Account: acct, Debit: cents, Party: party})
				} else {
					legs = append(legs, Leg{Account: acct, Credit: -cents, Party: party})
				}
			case "credit":
				if cents > 0 {
					legs = append(legs, Leg{Account: acct, Credit: cents, Party: party})
				} else {
					legs = append(legs, Leg{Account: acct, Debit: -cents, Party: party})
				}
			}
		}
		if len(legs) < 2 {
			continue
		}
		norm, err := processGLMap(legs, RoundOffAllowance, RoundOff)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("journal entry %s skipped: %v", id, err))
			continue
		}
		if len(norm) < 2 {
			continue
		}
		for _, l := range norm {
			netByAcct[l.Account] += l.Debit - l.Credit
		}

		desc := strings.TrimSpace(je.PrivateNote)
		if desc == "" {
			desc = "QuickBooks JournalEntry #" + cmp.Or(strings.TrimSpace(je.DocNumber), id)
		}
		if dialect.Text(desc) != nil {
			desc = "QuickBooks JournalEntry #" + id
		}
		sourceID := fmt.Sprintf("qbo:%s:je:%s", realmID, id)
		vouchers = append(vouchers, Voucher{
			SourceKind:  qboSourceKind,
			SourceID:    sourceID,
			Ref:         sourceID,
			PostingAt:   postingAt,
			Description: desc,
			Legs:        norm,
		})
	}
	return vouchers, netByAcct, warnings
}

// ── QBO TrialBalance Report Parser ────────────────────────────────────────────

type qboReportEnvelope struct {
	Header struct {
		StartPeriod string `json:"StartPeriod"`
		EndPeriod   string `json:"EndPeriod"`
		ReportName  string `json:"ReportName"`
	} `json:"Header"`
	Rows struct {
		Row []qboReportRow `json:"Row"`
	} `json:"Rows"`
}

type qboReportRow struct {
	Type    string `json:"type"`
	ColData []struct {
		Value string `json:"value"`
		ID    string `json:"id"`
	} `json:"ColData"`
	Rows *struct {
		Row []qboReportRow `json:"Row"`
	} `json:"Rows"`
}

func buildQBOTrialBalanceVoucher(
	company provider.QuickBooksCompany,
	payload map[string]any,
	catalog qboAccountCatalog,
	jeNetByAcct map[string]int64,
	fromDate, toDate string,
) (*Voucher, []string, error) {
	var env qboReportEnvelope
	if err := remarshalJSON(payload, &env); err != nil {
		return nil, nil, nil
	}

	var (
		legs     []Leg
		warnings []string
	)
	var walk func(rows []qboReportRow)
	walk = func(rows []qboReportRow) {
		for _, r := range rows {
			if r.Rows != nil && len(r.Rows.Row) > 0 {
				walk(r.Rows.Row)
			}
			if len(r.ColData) < 3 {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(r.Type), "Section") {
				continue
			}
			acctName := strings.TrimSpace(r.ColData[0].Value)
			acctID := strings.TrimSpace(r.ColData[0].ID)
			if acctName == "" || isSummaryLabel(acctName) {
				continue
			}
			debit, derr := parseQBOCents(r.ColData[1].Value)
			credit, cerr := parseQBOCents(r.ColData[2].Value)
			if derr != nil || cerr != nil {
				warnings = append(warnings, fmt.Sprintf("trial balance row %q: unparseable amount", acctName))
				continue
			}
			if debit == 0 && credit == 0 {
				continue
			}
			hanzoAcct, exact := catalog.resolve(acctID, acctName)
			if !exact {
				warnings = append(warnings, fmt.Sprintf("trial balance account %q -> %s", acctName, hanzoAcct))
			}
			if debit > 0 {
				legs = append(legs, Leg{Account: hanzoAcct, Debit: debit})
			}
			if credit > 0 {
				legs = append(legs, Leg{Account: hanzoAcct, Credit: credit})
			}
		}
	}
	walk(env.Rows.Row)

	if len(legs) == 0 {
		return nil, warnings, nil
	}

	// Subtract the balanced net of already-extracted JournalEntries so the
	// combined ledger (JEs + TB residual) equals QuickBooks's Trial Balance
	// exactly without double-counting any JournalEntry.
	for acct, net := range jeNetByAcct {
		if net > 0 {
			legs = append(legs, Leg{Account: acct, Credit: net})
		} else if net < 0 {
			legs = append(legs, Leg{Account: acct, Debit: -net})
		}
	}

	// Merge and cancel zero-net accounts. If the JEs completely accounted for
	// the entire Trial Balance, no extra residual voucher is needed.
	reduced := toggleNegative(mergeSimilar(legs))
	if len(reduced) == 0 {
		return nil, warnings, nil
	}
	norm, err := processGLMap(reduced, RoundOffAllowance, RoundOff)
	if err != nil {
		return nil, warnings, err
	}
	if len(norm) < 2 {
		return nil, warnings, nil
	}

	fromKey := cmp.Or(fromDate, strings.TrimSpace(env.Header.StartPeriod), "all")
	toKey := cmp.Or(toDate, strings.TrimSpace(env.Header.EndPeriod), "current")
	postingDate := cmp.Or(toDate, strings.TrimSpace(env.Header.EndPeriod))
	postingAt, perr := parseQBODateOrNow(postingDate)
	if perr != nil {
		postingAt = time.Now().UTC().Truncate(24 * time.Hour).Format(time.RFC3339)
	}

	sourceID := fmt.Sprintf("qbo:%s:tb:%s:%s", company.RealmID, fromKey, toKey)
	desc := fmt.Sprintf("QuickBooks Trial Balance (%s, %s..%s)", company.Label, fromKey, toKey)
	if dialect.Text(desc) != nil {
		desc = fmt.Sprintf("QuickBooks Trial Balance (%s)", company.RealmID)
	}
	return &Voucher{
		SourceKind:  qboSourceKind,
		SourceID:    sourceID,
		Ref:         sourceID,
		PostingAt:   postingAt,
		Description: desc,
		Legs:        norm,
	}, warnings, nil
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func normalizeSyncWindowBound(raw string, endOfDay bool) (yyyyMMDD, rfc3339 string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", nil
	}
	if t, perr := time.Parse(time.RFC3339Nano, s); perr == nil {
		u := t.UTC()
		return u.Format("2006-01-02"), u.Format(time.RFC3339), nil
	}
	if t, perr := time.Parse("2006-01-02", s); perr == nil {
		if endOfDay {
			u := time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 0, time.UTC)
			return s, u.Format(time.RFC3339), nil
		}
		u := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		return s, u.Format(time.RFC3339), nil
	}
	return "", "", fmt.Errorf("expected YYYY-MM-DD or RFC3339, got %q", raw)
}

func remarshalJSON(src any, dst any) error {
	if src == nil {
		return nil
	}
	b, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}
