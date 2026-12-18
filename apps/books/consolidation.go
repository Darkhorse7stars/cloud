package books

// consolidation.go — ASC 810 Multi-Entity Holding-Company Consolidation mounted natively
// on /v1/finance:
//
//	GET  /v1/finance/entities     — list registered legal entities (parent, subsidiaries,
//	                                minority affiliates) with ownership % and ASC 810
//	                                consolidation eligibility (>= 51%)
//	POST /v1/finance/entities     — register or update a legal entity in the org's
//	                                holding-company hierarchy
//	GET  /v1/finance/consolidated — execute full ASC 810 consolidation across the parent
//	                                and every >= 51%-owned subsidiary: standalone rollups,
//	                                intercompany receivable/payable & revenue/expense
//	                                eliminations, Noncontrolling Interest (NCI) split,
//	                                balanced Consolidated P&L, Balance Sheet, Trial Balance,
//	                                and deterministic SHA-256 packageHash
//
// Each legal entity keeps an isolated double-entry ledger under OrgNamespace(org, entityID)
// while entityID == "" remains the org's default ledger with zero regressions.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"zap-proto.io/zip"
)

// EntityRole classifies a legal entity's standing in a multi-entity holding-company group.
type EntityRole string

const (
	// EntityRoleParent is the parent holding company, always consolidated at 100%
	// controlling interest.
	EntityRoleParent EntityRole = "parent"
	// EntityRoleSubsidiary is a subsidiary entity consolidated line-by-line under ASC 810
	// whenever parent ownership is at least 51% (5100 basis points).
	EntityRoleSubsidiary EntityRole = "subsidiary"
	// EntityRoleAffiliate is a minority-owned or associated entity excluded from
	// line-by-line consolidation when ownership is below 51% (5100 basis points).
	EntityRoleAffiliate EntityRole = "affiliate"
)

const (
	// controlThresholdBps is the ASC 810 voting-interest consolidation threshold (51.00%).
	controlThresholdBps int64 = 5100
	// fullOwnershipBps represents 100.00% ownership in basis points.
	fullOwnershipBps int64 = 10000
	// maxEntityIDLen caps entity slug length to keep namespace segments bounded.
	maxEntityIDLen = 64
)

func validEntityRole(r EntityRole) bool {
	switch r {
	case EntityRoleParent, EntityRoleSubsidiary, EntityRoleAffiliate:
		return true
	default:
		return false
	}
}

// normalizeEntityID lowercases, trims, and validates an entity slug against the namespace
// segment rule [a-z0-9][a-z0-9_-]{0,63}.
func normalizeEntityID(raw string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(raw))
	if id == "" {
		return "", fmt.Errorf("entity id is required")
	}
	if len(id) > maxEntityIDLen {
		return "", fmt.Errorf("entity id must be at most %d characters", maxEntityIDLen)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlphaNum {
			return "", fmt.Errorf("entity id %q must start with a lowercase letter or digit", raw)
		}
		if !isAlphaNum && c != '-' && c != '_' {
			return "", fmt.Errorf("entity id %q may contain only lowercase letters, digits, '-' and '_'", raw)
		}
	}
	return id, nil
}

func formatBpsPct(bps int64) string {
	return fmt.Sprintf("%d.%02d%%", bps/100, bps%100)
}

func entityConsolidates(role EntityRole, ownershipBps int64) bool {
	return role == EntityRoleParent || ownershipBps >= controlThresholdBps
}

// consolidationRoutes registers the ASC 810 multi-entity holding-company consolidation
// endpoints on /v1/finance. The literal prefix lets cmd/zipdoc lift handler prose.
func consolidationRoutes(app cloud.Router, s *cloud.Service[*state]) {
	g := app.Group("/v1/finance")
	g.Use(noStore())
	o := booksOps{s: s}
	g.Get("/entities", o.listEntities)
	g.Post("/entities", o.upsertEntity)
	g.Get("/consolidated", o.consolidatedReport)
}

// ── Wire Types ────────────────────────────────────────────────────────────────

// Entity represents one registered legal entity in the org's multi-entity corporate group.
type Entity struct {
	// ID is the unique lowercase slug identifying this legal entity and its isolated
	// double-entry ledger namespace (e.g. "hanzo-industries", "hanzo-ai", "yadota", "7-stars-dev").
	ID string `json:"id"`
	// Name is the legal entity display name (e.g. "Hanzo Industries, Inc.").
	Name string `json:"name"`
	// Role classifies the entity as "parent", "subsidiary", or "affiliate".
	Role EntityRole `json:"role"`
	// OwnershipBps is the parent holding company's ownership percentage in basis points
	// (0 to 10000, where 5100 = 51.00% and 10000 = 100.00%).
	OwnershipBps int64 `json:"ownershipBps"`
	// OwnershipPct is the formatted ownership percentage (e.g. "100.00%" or "51.00%").
	OwnershipPct string `json:"ownershipPct"`
	// Consolidate is true when this entity rolls up line-by-line under ASC 810
	// (role == "parent" or ownershipBps >= 5100).
	Consolidate bool `json:"consolidate"`
	// Source tags the accounting system or data source backing this entity's standalone
	// ledger (e.g. "quickbooks:z@hanzo.ai", "bank-statements", "manual").
	Source string `json:"source,omitempty"`
	// CreatedAt is the RFC3339 UTC timestamp when the entity was first registered.
	CreatedAt string `json:"createdAt"`
}

// EntitiesIn is the GET /v1/finance/entities query input.
type EntitiesIn struct {
	// Sandbox reads the org's SANDBOX entity registry when it is exactly "true".
	Sandbox string `json:"sandbox"`
}

// EntitiesResponse is the GET /v1/finance/entities response envelope.
type EntitiesResponse struct {
	// Entities lists every registered legal entity in the org's corporate hierarchy,
	// ordered parent first, then subsidiaries and affiliates by id.
	Entities []Entity `json:"entities"`
}

// UpsertEntityRequest is the POST /v1/finance/entities request body.
type UpsertEntityRequest struct {
	// Sandbox writes to the org's sandbox entity registry when true; false writes live.
	Sandbox bool `json:"sandbox,omitempty"`
	// ID is the unique lowercase slug for this legal entity (e.g. "hanzo-industries",
	// "hanzo-ai", "yadota", "7-stars-dev"), matching ^[a-z0-9][a-z0-9_-]{0,63}$.
	ID string `json:"id"`
	// Name is the legal entity display name (e.g. "Hanzo AI, Inc.").
	Name string `json:"name"`
	// Role classifies the entity as "parent", "subsidiary", or "affiliate".
	Role EntityRole `json:"role"`
	// OwnershipBps is the parent's ownership stake in basis points (0..10000; 5100 = 51%,
	// 10000 = 100%). Defaults to 10000 when omitted (0) for role "parent".
	OwnershipBps int64 `json:"ownershipBps"`
	// Source optionally tags the accounting data feed (e.g. "quickbooks:z@hanzo.ai",
	// "bank-statements", "manual").
	Source string `json:"source,omitempty"`
}

// ConsolidatedIn is the GET /v1/finance/consolidated query input.
type ConsolidatedIn struct {
	// Sandbox reads the org's SANDBOX entity registry and entity ledgers when it is
	// exactly "true".
	Sandbox string `json:"sandbox"`
	// From is the optional RFC3339 exclusive start of the P&L and Trial Balance window.
	// Empty means from the beginning of each entity's ledger.
	From string `json:"from"`
	// To is the optional RFC3339 inclusive end of the reporting window and Balance Sheet
	// snapshot date. Empty means up to now.
	To string `json:"to"`
}

// IntercompanyElimination records one matched intercompany balance or revenue/expense pair
// eliminated during ASC 810 consolidation so neither assets/liabilities nor revenue/expense
// are double-counted across the consolidated group.
type IntercompanyElimination struct {
	// Kind classifies the elimination as "balance_sheet" (receivable vs payable) or
	// "income_statement" (intercompany revenue vs expense).
	Kind string `json:"kind"`
	// FromEntity is the entity slug holding the eliminated asset (receivable) or revenue.
	FromEntity string `json:"fromEntity"`
	// FromAccount is the chart-of-accounts number reduced on FromEntity (e.g. "1200" or "4100").
	FromAccount string `json:"fromAccount"`
	// ToEntity is the counterparty entity slug holding the matching liability (payable) or expense.
	ToEntity string `json:"toEntity"`
	// ToAccount is the chart-of-accounts number reduced on ToEntity (e.g. "2001", "2400", or "5800").
	ToAccount string `json:"toAccount"`
	// AmountCents is the exact positive integer cents eliminated equally from both sides.
	AmountCents int64 `json:"amountCents"`
	// Reason describes the matched intercompany pair and chart-of-accounts lines eliminated.
	Reason string `json:"reason"`
}

// ConsolidatedEntityReport carries one consolidated entity's standalone financial statements
// and its ASC 810 controlling vs noncontrolling interest (NCI) attribution.
type ConsolidatedEntityReport struct {
	// Entity is the legal entity's registration metadata (id, name, role, ownership, source).
	Entity Entity `json:"entity"`
	// PnL is the entity's standalone accrual Profit & Loss over (from, to].
	PnL PnL `json:"pnl"`
	// BalanceSheet is the entity's standalone Balance Sheet as of To.
	BalanceSheet BalanceSheet `json:"balanceSheet"`
	// ControllingNetIncome is the parent holding company's share of this entity's standalone
	// net income in cents (ownershipBps / 10000, or 100% for the parent).
	ControllingNetIncome int64 `json:"controllingNetIncome"`
	// NoncontrollingNetIncome is the minority/NCI shareholders' share of this entity's
	// standalone net income in cents (0 for the parent and 100%-owned subsidiaries).
	NoncontrollingNetIncome int64 `json:"noncontrollingNetIncome"`
	// ControllingEquity is the parent holding company's share of this entity's standalone
	// total equity in cents.
	ControllingEquity int64 `json:"controllingEquity"`
	// NoncontrollingEquity is the minority/NCI shareholders' share of this entity's
	// standalone total equity in cents.
	NoncontrollingEquity int64 `json:"noncontrollingEquity"`
}

// ConsolidatedReport is the full ASC 810 multi-entity holding-company consolidation package
// returned by GET /v1/finance/consolidated.
type ConsolidatedReport struct {
	// Org is the validated organisation slug whose corporate hierarchy was consolidated.
	Org string `json:"org"`
	// From is the exclusive RFC3339 start of the reporting window, absent for all time.
	From string `json:"from,omitempty"`
	// To is the inclusive RFC3339 end of the reporting window and balance sheet date.
	To string `json:"to,omitempty"`
	// Entities holds standalone statements and NCI attribution for the parent and every
	// subsidiary consolidated line-by-line (role == "parent" or ownershipBps >= 5100).
	Entities []ConsolidatedEntityReport `json:"entities"`
	// ExcludedEntities lists minority affiliates (< 51% ownership) explicitly excluded from
	// line-by-line ASC 810 consolidation.
	ExcludedEntities []Entity `json:"excludedEntities"`
	// Eliminations lists every matched intercompany receivable/payable and revenue/expense
	// pair eliminated between consolidated entities.
	Eliminations []IntercompanyElimination `json:"eliminations"`
	// TotalEliminatedAssets is the total intercompany asset/receivable cents eliminated.
	TotalEliminatedAssets int64 `json:"totalEliminatedAssets"`
	// TotalEliminatedLiabilities is the total intercompany liability/payable cents eliminated.
	TotalEliminatedLiabilities int64 `json:"totalEliminatedLiabilities"`
	// TotalEliminatedRevenue is the total intercompany revenue cents eliminated over (from, to].
	TotalEliminatedRevenue int64 `json:"totalEliminatedRevenue"`
	// TotalEliminatedExpense is the total intercompany expense cents eliminated over (from, to].
	TotalEliminatedExpense int64 `json:"totalEliminatedExpense"`
	// ConsolidatedPnL is the post-elimination consolidated accrual Profit & Loss over (from, to].
	ConsolidatedPnL PnL `json:"consolidatedPnL"`
	// ConsolidatedBalanceSheet is the post-elimination consolidated Balance Sheet as of To.
	ConsolidatedBalanceSheet BalanceSheet `json:"consolidatedBalanceSheet"`
	// ConsolidatedTrialBalance is the post-elimination consolidated Trial Balance over [from, to].
	ConsolidatedTrialBalance TrialBalance `json:"consolidatedTrialBalance"`
	// ControllingNetIncome is consolidated net income attributable to the parent holding
	// company in cents; ControllingNetIncome + NoncontrollingNetIncome == ConsolidatedPnL.NetIncome.
	ControllingNetIncome int64 `json:"controllingNetIncome"`
	// NoncontrollingNetIncome is consolidated net income attributable to noncontrolling
	// interests (NCI) in cents.
	NoncontrollingNetIncome int64 `json:"noncontrollingNetIncome"`
	// ControllingEquity is consolidated equity attributable to the parent holding company in
	// cents; ControllingEquity + NoncontrollingEquity == ConsolidatedBalanceSheet.TotalEquity.
	ControllingEquity int64 `json:"controllingEquity"`
	// NoncontrollingEquity is consolidated equity attributable to noncontrolling interests
	// (NCI) in cents.
	NoncontrollingEquity int64 `json:"noncontrollingEquity"`
	// Balanced proves both ConsolidatedBalanceSheet.TotalAssets == TotalLiabilities + TotalEquity
	// and ConsolidatedTrialBalance.TotalDebit == TotalCredit.
	Balanced bool `json:"balanced"`
	// PackageHash is the deterministic SHA-256 hex digest over the consolidated statements,
	// eliminations, entity rollups, and NCI attributions.
	PackageHash string `json:"packageHash"`
}

// ── Typed Handlers ────────────────────────────────────────────────────────────

// ListEntities returns every legal entity registered in the caller's holding-company
// hierarchy, including ownership percentage in basis points, ASC 810 consolidation
// eligibility (parent or >= 51% ownership), and accounting source tags.
//
// Example: {"sandbox": "false"}
func (o booksOps) listEntities(ctx context.Context, in *EntitiesIn) (*EntitiesResponse, error) {
	st, err := o.ledger(ctx, in.Sandbox, "view legal entities")
	if err != nil {
		return nil, err
	}
	items, err := st.listEntities(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books entities read failed")
	}
	return &EntitiesResponse{Entities: items}, nil
}

// UpsertEntity registers or updates a legal entity (parent holding company, subsidiary,
// or minority affiliate) in the caller's org registry for ASC 810 consolidation. Validates
// ownershipBps in 0..10000 and role in parent|subsidiary|affiliate, computes consolidation
// eligibility (role == "parent" || ownershipBps >= 5100), and ships the ledger durably.
//
// Example: {"id": "hanzo-ai", "name": "Hanzo AI, Inc.", "role": "subsidiary", "ownershipBps": 5100, "source": "quickbooks:z@hanzo.ai"}
func (o booksOps) upsertEntity(ctx context.Context, in *UpsertEntityRequest) (*Entity, error) {
	org, err := tenant(ctx, "register an entity")
	if err != nil {
		return nil, err
	}
	id, err := normalizeEntityID(in.ID)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	role := EntityRole(strings.ToLower(strings.TrimSpace(string(in.Role))))
	if !validEntityRole(role) {
		return nil, zip.ErrBadRequest("role must be one of parent, subsidiary, or affiliate")
	}
	ownershipBps := in.OwnershipBps
	if ownershipBps < 0 || ownershipBps > fullOwnershipBps {
		return nil, zip.ErrBadRequest("ownershipBps must be between 0 and 10000")
	}
	if role == EntityRoleParent && ownershipBps == 0 {
		ownershipBps = fullOwnershipBps
	}
	source := strings.TrimSpace(in.Source)
	if err := dialect.Text(id, name, string(role), source); err != nil {
		return nil, zip.ErrBadRequest("entity contains invalid text")
	}

	sandbox := in.Sandbox || sandboxFrom(ctx)
	st, err := o.s.State.storeFor(org, sandbox)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books open failed")
	}

	e := Entity{
		ID:           id,
		Name:         name,
		Role:         role,
		OwnershipBps: ownershipBps,
		OwnershipPct: formatBpsPct(ownershipBps),
		Consolidate:  entityConsolidates(role, ownershipBps),
		Source:       source,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	stored, err := st.upsertEntity(ctx, e)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books entity upsert failed")
	}
	if _, serr := o.s.State.shipLedger(org, sandbox); serr != nil {
		o.s.State.log.Warn("books durable sync degraded", "org", org, "sandbox", sandbox, "err", serr)
	}
	return &stored, nil
}

// ConsolidatedReport executes full ASC 810 multi-entity holding-company consolidation for
// the caller's org over an optional (from, to] window: reads standalone P&L and Balance
// Sheet for the parent and every >= 51%-owned subsidiary (explicitly excluding < 51%
// minority affiliates into excludedEntities), automatically eliminates matching
// intercompany receivables/payables and revenue/expense tagged with party prefix
// "intercompany:" or "ic:", attributes Noncontrolling Interest (NCI) for every < 100%
// controlled subsidiary, proves Assets == Liabilities + Equity and TotalDebit == TotalCredit,
// and emits a deterministic SHA-256 packageHash.
//
// Example: {"from": "2026-01-01T00:00:00Z", "to": "2026-12-31T23:59:59Z"}
func (o booksOps) consolidatedReport(ctx context.Context, in *ConsolidatedIn) (*ConsolidatedReport, error) {
	org, err := tenant(ctx, "view consolidated financial statements")
	if err != nil {
		return nil, err
	}
	sandbox := sandboxOf(in.Sandbox)
	report, err := o.s.State.buildConsolidatedReport(ctx, org, sandbox, strings.TrimSpace(in.From), strings.TrimSpace(in.To))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "books consolidation failed")
	}
	return &report, nil
}

// ── Entity Registry Store Methods ─────────────────────────────────────────────

func (s *store) upsertEntity(ctx context.Context, e Entity) (Entity, error) {
	cons := int64(0)
	if e.Consolidate {
		cons = 1
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO entity (id, name, role, ownership_bps, consolidate, source, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)
		 ON CONFLICT(id) DO UPDATE SET
		   name = excluded.name,
		   role = excluded.role,
		   ownership_bps = excluded.ownership_bps,
		   consolidate = excluded.consolidate,
		   source = excluded.source`,
		e.ID, e.Name, string(e.Role), e.OwnershipBps, cons, e.Source, e.CreatedAt); err != nil {
		return Entity{}, fmt.Errorf("books upsertEntity: %w", err)
	}
	var out Entity
	var role string
	var consInt int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT id, name, role, ownership_bps, consolidate, source, created_at
		 FROM entity WHERE id = $1`, e.ID).
		Scan(&out.ID, &out.Name, &role, &out.OwnershipBps, &consInt, &out.Source, &out.CreatedAt); err != nil {
		return Entity{}, fmt.Errorf("books upsertEntity readback: %w", err)
	}
	out.Role = EntityRole(role)
	out.OwnershipPct = formatBpsPct(out.OwnershipBps)
	out.Consolidate = entityConsolidates(out.Role, out.OwnershipBps)
	return out, nil
}

func (s *store) listEntities(ctx context.Context) ([]Entity, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, role, ownership_bps, consolidate, source, created_at
		 FROM entity
		 ORDER BY CASE role WHEN 'parent' THEN 0 WHEN 'subsidiary' THEN 1 ELSE 2 END, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("books listEntities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Entity{}
	for rows.Next() {
		var e Entity
		var role string
		var consInt int64
		if err := rows.Scan(&e.ID, &e.Name, &role, &e.OwnershipBps, &consInt, &e.Source, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Role = EntityRole(role)
		e.OwnershipPct = formatBpsPct(e.OwnershipBps)
		e.Consolidate = entityConsolidates(e.Role, e.OwnershipBps)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ── ASC 810 Consolidation Engine ──────────────────────────────────────────────

type glICRow struct {
	voucherID  int64
	postingAt  string
	account    string
	debit      int64
	credit     int64
	sourceKind string
	sourceID   string
	party      string
	remarks    string
}

func (s *store) listGLForIC(ctx context.Context, asOf string) ([]glICRow, error) {
	var q strings.Builder
	q.WriteString(`SELECT voucher_id, posting_at, account, debit, credit, source_kind, source_id, party, remarks FROM gl_entry`)
	var args []any
	if asOf != "" {
		q.WriteString(` WHERE posting_at <= $1`)
		args = append(args, asOf)
	}
	q.WriteString(` ORDER BY id ASC`)
	rows, err := s.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("books listGLForIC: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []glICRow
	for rows.Next() {
		var r glICRow
		if err := rows.Scan(&r.voucherID, &r.postingAt, &r.account, &r.debit, &r.credit, &r.sourceKind, &r.sourceID, &r.party, &r.remarks); err != nil {
			return nil, err
		}
		if r.party == "" && r.remarks != "" {
			leg := s.fields.Row("gl_entry", r.sourceKind, r.sourceID, r.account)
			r.remarks = leg.Open("remarks", r.remarks)
			if err := leg.Err(); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// parseICTarget extracts a normalized counterparty entity slug from a party string or
// remarks carrying an explicit "intercompany:<slug>" or "ic:<slug>" tag.
func parseICTarget(text string) (string, bool) {
	s := strings.TrimSpace(text)
	if s == "" {
		return "", false
	}
	// First check direct party value ("intercompany:hanzo-ai" or "ic:hanzo-ai").
	if target, ok := extractICPrefix(s); ok {
		return target, true
	}
	// Otherwise scan whitespace/comma/semicolon-separated tokens (e.g. "party: intercompany:hanzo-ai").
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == ',' || r == ';' || r == '(' || r == ')' || r == '[' || r == ']'
	})
	for _, f := range fields {
		if target, ok := extractICPrefix(f); ok {
			return target, true
		}
	}
	return "", false
}

func extractICPrefix(token string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(token))
	var rest string
	switch {
	case strings.HasPrefix(lower, "intercompany:"):
		rest = lower[len("intercompany:"):]
	case strings.HasPrefix(lower, "ic:"):
		rest = lower[len("ic:"):]
	default:
		return "", false
	}
	rest = strings.TrimRight(rest, ".,;:")
	norm, err := normalizeEntityID(rest)
	if err != nil {
		return "", false
	}
	return norm, true
}

func isEligibleICAsset(acct string) bool {
	a, ok := accountByNumber[acct]
	if !ok || a.Type != Asset {
		return false
	}
	// Cash (1000 Bank) and processor clearing (1010) are external cash, never eliminated
	// as intercompany receivables even if a cash-settled IC voucher carried a party tag.
	return acct != Bank && acct != SquareClearing && acct != FixedAssets && acct != AccumDepreciation
}

func isEligibleICLiability(acct string) bool {
	a, ok := accountByNumber[acct]
	if !ok || a.Type != Liability {
		return false
	}
	return acct != SalesTaxPayable
}

type icResolvedLeg struct {
	postingAt string
	account   string
	debit     int64
	credit    int64
	target    string
}

// resolveEntityICLegs assigns an intercompany target to every qualifying GL leg for
// selfID, propagating an unambiguous voucher-level intercompany party onto offsetting
// Income/Expense legs in the same voucher when the caller tagged only the AR/AP leg.
func resolveEntityICLegs(selfID string, rows []glICRow, consolidatedSet map[string]bool) []icResolvedLeg {
	// Group by voucherID so an AR/AP intercompany party propagates onto offsetting
	// revenue/expense legs in the same voucher.
	type vMeta struct {
		target    string
		ambiguous bool
	}
	byVoucher := make(map[int64]*vMeta)
	explicit := make([]string, len(rows))

	for i, r := range rows {
		t, ok := parseICTarget(r.party)
		if !ok {
			t, ok = parseICTarget(r.remarks)
		}
		if !ok || t == selfID || !consolidatedSet[t] {
			continue
		}
		explicit[i] = t
		vm := byVoucher[r.voucherID]
		if vm == nil {
			byVoucher[r.voucherID] = &vMeta{target: t}
		} else if vm.target != t {
			vm.ambiguous = true
		}
	}

	var out []icResolvedLeg
	for i, r := range rows {
		t := explicit[i]
		if t == "" {
			if vm := byVoucher[r.voucherID]; vm != nil && !vm.ambiguous {
				if a, ok := accountByNumber[r.account]; ok && (a.Type == Income || a.Type == Expense) {
					t = vm.target
				}
			}
		}
		if t == "" {
			continue
		}
		out = append(out, icResolvedLeg{
			postingAt: r.postingAt,
			account:   r.account,
			debit:     r.debit,
			credit:    r.credit,
			target:    t,
		})
	}
	return out
}

type entityPair struct {
	from, to string
}

type icAccountBal struct {
	account string
	amount  int64
}

// computeBSEliminations detects and matches intercompany asset (receivable) balances on
// entity A against entity B with matching intercompany liability (payable) balances on
// entity B against entity A, cumulatively up to asOf ("" = all time).
func computeBSEliminations(
	entityIDs []string,
	legsByEntity map[string][]icResolvedLeg,
	asOf string,
) (elims []IntercompanyElimination, adj sums, totalElim int64) {
	adj = sums{}
	// assets[pair{A,B}][acct] = net debit receivable A holds against B
	// liabs[pair{B,A}][acct]  = net credit payable B owes to A
	assets := map[entityPair]map[string]int64{}
	liabs := map[entityPair]map[string]int64{}

	for _, eid := range entityIDs {
		for _, leg := range legsByEntity[eid] {
			if asOf != "" && leg.postingAt > asOf {
				continue
			}
			p := entityPair{from: eid, to: leg.target}
			switch {
			case isEligibleICAsset(leg.account):
				if assets[p] == nil {
					assets[p] = map[string]int64{}
				}
				assets[p][leg.account] += leg.debit - leg.credit
			case isEligibleICLiability(leg.account):
				if liabs[p] == nil {
					liabs[p] = map[string]int64{}
				}
				liabs[p][leg.account] += leg.credit - leg.debit
			}
		}
	}

	sortedIDs := append([]string(nil), entityIDs...)
	sort.Strings(sortedIDs)

	for _, aID := range sortedIDs {
		for _, bID := range sortedIDs {
			if aID == bID {
				continue
			}
			aPos := positiveCOAOrder(assets[entityPair{from: aID, to: bID}])
			bPos := positiveCOAOrder(liabs[entityPair{from: bID, to: aID}])
			if len(aPos) == 0 || len(bPos) == 0 {
				continue
			}
			ai, bi := 0, 0
			for ai < len(aPos) && bi < len(bPos) {
				amt := min64(aPos[ai].amount, bPos[bi].amount)
				if amt > 0 {
					aAcct, bAcct := aPos[ai].account, bPos[bi].account
					elims = append(elims, IntercompanyElimination{
						Kind:        "balance_sheet",
						FromEntity:  aID,
						FromAccount: aAcct,
						ToEntity:    bID,
						ToAccount:   bAcct,
						AmountCents: amt,
						Reason: fmt.Sprintf("Eliminate intercompany %s (%s) on %s against %s (%s) on %s",
							aAcct, accountByNumber[aAcct].Name, aID, bAcct, accountByNumber[bAcct].Name, bID),
					})
					// Dr Liability / Cr Asset — strictly balanced elimination.
					addSum(adj, bAcct, amt, 0)
					addSum(adj, aAcct, 0, amt)
					totalElim += amt
				}
				aPos[ai].amount -= amt
				bPos[bi].amount -= amt
				if aPos[ai].amount == 0 {
					ai++
				}
				if bPos[bi].amount == 0 {
					bi++
				}
			}
		}
	}
	return elims, adj, totalElim
}

// computePnLEliminations detects and matches intercompany revenue on entity A from entity B
// against intercompany expense on entity B to entity A over (fromExclusive, toInclusive].
func computePnLEliminations(
	entityIDs []string,
	legsByEntity map[string][]icResolvedLeg,
	fromExclusive, toInclusive string,
) (elims []IntercompanyElimination, adj sums, totalElim int64) {
	adj = sums{}
	revs := map[entityPair]map[string]int64{}
	exps := map[entityPair]map[string]int64{}

	for _, eid := range entityIDs {
		for _, leg := range legsByEntity[eid] {
			if fromExclusive != "" && leg.postingAt <= fromExclusive {
				continue
			}
			if toInclusive != "" && leg.postingAt > toInclusive {
				continue
			}
			a, ok := accountByNumber[leg.account]
			if !ok {
				continue
			}
			p := entityPair{from: eid, to: leg.target}
			switch a.Type {
			case Income:
				if revs[p] == nil {
					revs[p] = map[string]int64{}
				}
				revs[p][leg.account] += leg.credit - leg.debit
			case Expense:
				if exps[p] == nil {
					exps[p] = map[string]int64{}
				}
				exps[p][leg.account] += leg.debit - leg.credit
			}
		}
	}

	sortedIDs := append([]string(nil), entityIDs...)
	sort.Strings(sortedIDs)

	for _, aID := range sortedIDs {
		for _, bID := range sortedIDs {
			if aID == bID {
				continue
			}
			aPos := positiveCOAOrder(revs[entityPair{from: aID, to: bID}])
			bPos := positiveCOAOrder(exps[entityPair{from: bID, to: aID}])
			if len(aPos) == 0 || len(bPos) == 0 {
				continue
			}
			ai, bi := 0, 0
			for ai < len(aPos) && bi < len(bPos) {
				amt := min64(aPos[ai].amount, bPos[bi].amount)
				if amt > 0 {
					aAcct, bAcct := aPos[ai].account, bPos[bi].account
					elims = append(elims, IntercompanyElimination{
						Kind:        "income_statement",
						FromEntity:  aID,
						FromAccount: aAcct,
						ToEntity:    bID,
						ToAccount:   bAcct,
						AmountCents: amt,
						Reason: fmt.Sprintf("Eliminate intercompany revenue %s (%s) on %s against expense %s (%s) on %s",
							aAcct, accountByNumber[aAcct].Name, aID, bAcct, accountByNumber[bAcct].Name, bID),
					})
					// Dr Income / Cr Expense — strictly balanced elimination (net income delta = 0).
					addSum(adj, aAcct, amt, 0)
					addSum(adj, bAcct, 0, amt)
					totalElim += amt
				}
				aPos[ai].amount -= amt
				bPos[bi].amount -= amt
				if aPos[ai].amount == 0 {
					ai++
				}
				if bPos[bi].amount == 0 {
					bi++
				}
			}
		}
	}
	return elims, adj, totalElim
}

func positiveCOAOrder(m map[string]int64) []icAccountBal {
	if len(m) == 0 {
		return nil
	}
	var out []icAccountBal
	for _, a := range chartOfAccounts {
		if amt := m[a.Number]; amt > 0 {
			out = append(out, icAccountBal{account: a.Number, amount: amt})
		}
	}
	return out
}

func addSum(dst sums, acct string, debit, credit int64) {
	cur := dst[acct]
	cur[0] += debit
	cur[1] += credit
	dst[acct] = cur
}

func mergeSums(dst, src sums) {
	for acct, dc := range src {
		addSum(dst, acct, dc[0], dc[1])
	}
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// splitByBps splits an exact integer-cent amount into controlling (parent) and
// noncontrolling (NCI) shares using ownershipBps out of 10000 with symmetric half-up
// rounding and overflow-safe quotient/remainder decomposition. Always preserves
// controlling + noncontrolling == amount with zero penny drift.
func splitByBps(amount, ownershipBps int64) (controlling, noncontrolling int64) {
	if ownershipBps >= fullOwnershipBps {
		return amount, 0
	}
	if ownershipBps <= 0 {
		return 0, amount
	}
	q := amount / fullOwnershipBps
	r := amount % fullOwnershipBps
	var remPart int64
	if r >= 0 {
		remPart = (r*ownershipBps + fullOwnershipBps/2) / fullOwnershipBps
	} else {
		remPart = -(((-r)*ownershipBps + fullOwnershipBps/2) / fullOwnershipBps)
	}
	controlling = q*ownershipBps + remPart
	noncontrolling = amount - controlling
	return controlling, noncontrolling
}

// buildConsolidatedReport executes ASC 810 consolidation for org over (from, to].
func (s *state) buildConsolidatedReport(ctx context.Context, org string, sandbox bool, from, to string) (ConsolidatedReport, error) {
	rootStore, err := s.storeFor(org, sandbox)
	if err != nil {
		return ConsolidatedReport{}, err
	}
	allEntities, err := rootStore.listEntities(ctx)
	if err != nil {
		return ConsolidatedReport{}, err
	}

	var included []Entity
	excluded := []Entity{}
	consolidatedSet := map[string]bool{}
	for _, e := range allEntities {
		if e.Consolidate {
			included = append(included, e)
			consolidatedSet[e.ID] = true
		} else {
			excluded = append(excluded, e)
		}
	}

	entityReports := make([]ConsolidatedEntityReport, 0, len(included))
	includedIDs := make([]string, 0, len(included))
	legsByEntity := make(map[string][]icResolvedLeg, len(included))

	combinedOpening := sums{}
	combinedPeriod := sums{}
	combinedClosing := sums{}

	var (
		controllingNI    int64
		noncontrollingNI int64
		controllingEQ    int64
		noncontrollingEQ int64
	)

	for _, e := range included {
		est, err := s.storeForEntity(org, e.ID, sandbox)
		if err != nil {
			return ConsolidatedReport{}, err
		}
		if from != "" {
			op, err := est.sums(ctx, "", from)
			if err != nil {
				return ConsolidatedReport{}, err
			}
			mergeSums(combinedOpening, op)
		}
		per, err := est.sums(ctx, from, to)
		if err != nil {
			return ConsolidatedReport{}, err
		}
		mergeSums(combinedPeriod, per)

		cl, err := est.sums(ctx, "", to)
		if err != nil {
			return ConsolidatedReport{}, err
		}
		mergeSums(combinedClosing, cl)

		standalonePnL := pnlFromSums(per, from, to, false)
		standaloneBS := balanceSheetFromSums(cl, to, false)

		effOwnership := e.OwnershipBps
		if e.Role == EntityRoleParent {
			effOwnership = fullOwnershipBps
		}
		cNI, nciNI := splitByBps(standalonePnL.NetIncome, effOwnership)
		cEQ, nciEQ := splitByBps(standaloneBS.TotalEquity, effOwnership)

		controllingNI += cNI
		noncontrollingNI += nciNI
		controllingEQ += cEQ
		noncontrollingEQ += nciEQ

		entityReports = append(entityReports, ConsolidatedEntityReport{
			Entity:                  e,
			PnL:                     standalonePnL,
			BalanceSheet:            standaloneBS,
			ControllingNetIncome:    cNI,
			NoncontrollingNetIncome: nciNI,
			ControllingEquity:       cEQ,
			NoncontrollingEquity:    nciEQ,
		})
		includedIDs = append(includedIDs, e.ID)

		icRows, err := est.listGLForIC(ctx, to)
		if err != nil {
			return ConsolidatedReport{}, err
		}
		legsByEntity[e.ID] = resolveEntityICLegs(e.ID, icRows, consolidatedSet)
	}

	// 1. Balance sheet intercompany eliminations as of `to` (reported in eliminations[]).
	bsElims, closingBSAdj, totalElimBS := computeBSEliminations(includedIDs, legsByEntity, to)
	// 2. Period P&L intercompany eliminations over (from, to] (reported in eliminations[]).
	pnlElims, periodPnLAdj, totalElimPnL := computePnLEliminations(includedIDs, legsByEntity, from, to)
	// 3. Cumulative P&L eliminations up to `to` (for Consolidated Trial Balance / BS closing).
	_, cumPnLAdj, _ := computePnLEliminations(includedIDs, legsByEntity, "", to)
	// 4. Opening eliminations up to `from` (when `from != ""`, for Trial Balance opening).
	if from != "" {
		_, openBSAdj, _ := computeBSEliminations(includedIDs, legsByEntity, from)
		_, openPnLAdj, _ := computePnLEliminations(includedIDs, legsByEntity, "", from)
		mergeSums(combinedOpening, openBSAdj)
		mergeSums(combinedOpening, openPnLAdj)
	}

	mergeSums(combinedPeriod, periodPnLAdj)
	mergeSums(combinedClosing, closingBSAdj)
	mergeSums(combinedClosing, cumPnLAdj)

	eliminations := make([]IntercompanyElimination, 0, len(bsElims)+len(pnlElims))
	eliminations = append(eliminations, bsElims...)
	eliminations = append(eliminations, pnlElims...)

	consPnL := pnlFromSums(combinedPeriod, from, to, true)
	consBS := balanceSheetFromSums(combinedClosing, to, true)
	consTB := trialBalanceFromSums(combinedOpening, combinedClosing, from, to)

	rep := ConsolidatedReport{
		Org:                        org,
		From:                       from,
		To:                         to,
		Entities:                   entityReports,
		ExcludedEntities:           excluded,
		Eliminations:               eliminations,
		TotalEliminatedAssets:      totalElimBS,
		TotalEliminatedLiabilities: totalElimBS,
		TotalEliminatedRevenue:     totalElimPnL,
		TotalEliminatedExpense:     totalElimPnL,
		ConsolidatedPnL:            consPnL,
		ConsolidatedBalanceSheet:   consBS,
		ConsolidatedTrialBalance:   consTB,
		ControllingNetIncome:       controllingNI,
		NoncontrollingNetIncome:    noncontrollingNI,
		ControllingEquity:          controllingEQ,
		NoncontrollingEquity:       noncontrollingEQ,
		Balanced:                   consBS.Balanced && consTB.Balanced,
	}
	rep.PackageHash = consolidatedPackageHash(rep)
	return rep, nil
}

// pnlFromSums builds a PnL statement from pre-aggregated per-account debit/credit sums.
// When omitZero is true, accounts whose net eliminated cleanly to 0 are omitted.
func pnlFromSums(period sums, from, to string, omitZero bool) PnL {
	p := PnL{From: from, To: to, Income: []PnLLine{}, Expense: []PnLLine{}}
	for _, a := range chartOfAccounts {
		dc, ok := period[a.Number]
		if !ok {
			continue
		}
		net := dc[0] - dc[1]
		if omitZero && net == 0 {
			continue
		}
		switch a.Type {
		case Income:
			amt := -net
			p.Income = append(p.Income, PnLLine{Account: a.Number, Name: a.Name, Type: a.Type, Amount: amt})
			p.TotalIncome += amt
		case Expense:
			p.Expense = append(p.Expense, PnLLine{Account: a.Number, Name: a.Name, Type: a.Type, Amount: net})
			p.TotalExpense += net
		}
	}
	p.NetIncome = p.TotalIncome - p.TotalExpense
	return p
}

// balanceSheetFromSums builds a BalanceSheet from cumulative per-account debit/credit sums.
func balanceSheetFromSums(bal sums, asOf string, omitZero bool) BalanceSheet {
	bs := BalanceSheet{AsOf: asOf, Assets: []BalanceLine{}, Liabilities: []BalanceLine{}, Equity: []BalanceLine{}}
	var retained int64
	for _, a := range chartOfAccounts {
		dc, ok := bal[a.Number]
		if !ok {
			continue
		}
		net := dc[0] - dc[1]
		switch a.Type {
		case Asset:
			if omitZero && net == 0 {
				continue
			}
			bs.Assets = append(bs.Assets, BalanceLine{Account: a.Number, Name: a.Name, Type: a.Type, Amount: net})
			bs.TotalAssets += net
		case Liability:
			if omitZero && net == 0 {
				continue
			}
			bs.Liabilities = append(bs.Liabilities, BalanceLine{Account: a.Number, Name: a.Name, Type: a.Type, Amount: -net})
			bs.TotalLiabilities += -net
		case Equity:
			if omitZero && net == 0 {
				continue
			}
			bs.Equity = append(bs.Equity, BalanceLine{Account: a.Number, Name: a.Name, Type: a.Type, Amount: -net})
			bs.TotalEquity += -net
		case Income, Expense:
			retained += -net
		}
	}
	if retained != 0 {
		bs.Equity = append(bs.Equity, BalanceLine{Name: "Retained earnings", Type: Equity, Amount: retained})
		bs.TotalEquity += retained
	}
	bs.Balanced = bs.TotalAssets == bs.TotalLiabilities+bs.TotalEquity
	return bs
}

// trialBalanceFromSums builds a TrialBalance from opening and closing sums.
func trialBalanceFromSums(opening, closing sums, from, to string) TrialBalance {
	tb := TrialBalance{From: from, To: to, Rows: []TrialBalanceRow{}}
	for _, a := range chartOfAccounts {
		o := opening[a.Number]
		c := closing[a.Number]
		oNet := o[0] - o[1]
		cNet := c[0] - c[1]
		pNet := cNet - oNet
		if oNet == 0 && cNet == 0 && pNet == 0 {
			continue
		}
		row := TrialBalanceRow{Account: a.Number, Name: a.Name, Type: a.Type}
		placeNet(&row.OpeningDebit, &row.OpeningCredit, oNet)
		placeNet(&row.Debit, &row.Credit, pNet)
		placeNet(&row.ClosingDebit, &row.ClosingCredit, cNet)
		tb.Rows = append(tb.Rows, row)
		tb.TotalDebit += row.ClosingDebit
		tb.TotalCredit += row.ClosingCredit
	}
	tb.Balanced = tb.TotalDebit == tb.TotalCredit
	return tb
}

func consolidatedPackageHash(r ConsolidatedReport) string {
	r.PackageHash = ""
	raw, _ := json.Marshal(r)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
