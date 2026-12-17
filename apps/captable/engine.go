package captable

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/sdk/dialect"
)

// engine is captable's native Go engine: every route is a Go handler that reads
// and writes the tenant's tables inside one transaction. It runs over a store-only
// goja.BaseHost, which carries no script runtime and only gives each tenant
// isolated storage (a SQLite file, or a schema on hanzo-sql), lazy migration,
// company seeding, pooled handles and single-writer transactions via
// dialect.BeginWrite.
type engine struct {
	base *goja.BaseHost
}

// newEngine opens a store-only per-tenant BaseHost rooted at dataDir.
func newEngine(dataDir string) (*engine, error) {
	base, err := goja.NewBase(goja.BaseConfig{
		Name:    "captable",
		Migrate: migrate,
		DataDir: dataDir,
		OnOpen:  seedCompany,
	})
	if err != nil {
		return nil, err
	}
	return &engine{base: base}, nil
}

// Close releases all pooled tenant database handles. Idempotent.
func (e *engine) Close() error {
	if e == nil || e.base == nil {
		return nil
	}
	return e.base.Close()
}

// Dispatch executes one named cap-table route against org's tenant store inside a
// single serialized transaction. A response with status < 400 commits; a 4xx
// refusal or an error rolls back, leaving the store untouched.
func (e *engine) Dispatch(ctx context.Context, org string, req goja.BaseRequest) (*goja.Response, error) {
	body, err := normalizeBody(req.Body)
	if err != nil {
		return nil, err
	}

	var resp *goja.Response
	txErr := e.base.Tx(ctx, org, func(tx *sql.Tx) error {
		r, hErr := e.handle(ctx, tx, org, req.Route, req.Params, body)
		if hErr != nil {
			if isDialectTextErr(hErr) {
				dr, mErr := dialectRefusedResp(hErr)
				if mErr != nil {
					return mErr
				}
				return &errRollback{resp: dr}
			}
			return hErr
		}
		if r.Status >= 400 {
			return &errRollback{resp: r}
		}
		resp = r
		return nil
	})
	if txErr != nil {
		var rb *errRollback
		if errors.As(txErr, &rb) {
			return rb.resp, nil
		}
		return nil, txErr
	}
	return resp, nil
}

// handle routes an operation name to its native Go handler inside tx.
func (e *engine) handle(ctx context.Context, tx *sql.Tx, org, route string, params map[string]string, body any) (*goja.Response, error) {
	id := ""
	if params != nil {
		id = params["id"]
	}
	if err := checkText(org, id); err != nil {
		return nil, err
	}

	switch route {
	case "company.get":
		return handleGetCompany(ctx, tx, org)
	case "company.update":
		return handleUpdateCompany(ctx, tx, org, body)
	case "stakeholders.list":
		return handleListStakeholders(ctx, tx, org)
	case "stakeholders.add":
		return handleAddStakeholders(ctx, tx, org, body)
	case "stakeholders.update":
		return handleUpdateStakeholder(ctx, tx, org, id, body)
	case "stakeholders.delete":
		return handleDeleteStakeholder(ctx, tx, org, id)
	case "shareClasses.list":
		return handleListShareClasses(ctx, tx, org)
	case "shareClasses.create":
		return handleCreateShareClass(ctx, tx, org, body)
	case "shareClasses.update":
		return handleUpdateShareClass(ctx, tx, org, id, body)
	case "equityPlans.list":
		return handleListEquityPlans(ctx, tx, org)
	case "equityPlans.create":
		return handleCreateEquityPlan(ctx, tx, org, body)
	case "shares.list":
		return handleListShares(ctx, tx, org)
	case "shares.add":
		return handleAddShare(ctx, tx, org, body)
	case "shares.transfer":
		return handleTransferShares(ctx, tx, org, body)
	case "shares.delete":
		return handleDeleteShare(ctx, tx, org, id)
	case "options.list":
		return handleListOptions(ctx, tx, org)
	case "options.add":
		return handleAddOption(ctx, tx, org, body)
	case "options.delete":
		return handleDeleteOption(ctx, tx, org, id)
	case "safes.list":
		return handleListSafes(ctx, tx, org)
	case "safes.create":
		return handleCreateSafe(ctx, tx, org, body)
	case "safes.delete":
		return handleDeleteSafe(ctx, tx, org, id)
	case "convertibles.list":
		return handleListConvertibles(ctx, tx, org)
	case "convertibles.create":
		return handleCreateConvertible(ctx, tx, org, body)
	case "convertibles.delete":
		return handleDeleteConvertible(ctx, tx, org, id)
	case "rounds.list":
		return handleListRounds(ctx, tx, org)
	case "rounds.create":
		return handleCreateRound(ctx, tx, org, body)
	case "rounds.get":
		return handleGetRound(ctx, tx, org, id)
	case "rounds.close":
		return handleCloseRound(ctx, tx, org, id, body)
	case "rounds.investments.list":
		return handleListInvestments(ctx, tx, org)
	case "rounds.investments.add":
		return handleAddInvestment(ctx, tx, org, id, body)
	case "captable":
		return handleSummary(ctx, tx, org)
	case "ledger":
		return handleLedger(ctx, tx, org)
	default:
		return notFoundResp("route not found")
	}
}

// ---- answers that only the raw stakeholder route and the investment route carry ----

type captableStakeholdersAdded struct {
	Inserted int    `json:"inserted"`
	Message  string `json:"message"`
	Success  bool   `json:"success"`
}

type captableInvestmentAdded struct {
	ID           string  `json:"id"`
	Message      string  `json:"message"`
	NewShareID   *string `json:"newShareId"`
	SharesIssued int64   `json:"sharesIssued"`
	Success      bool    `json:"success"`
}

// ---- existence helpers ----

func existsInCompany(ctx context.Context, tx *sql.Tx, query, id, org string) (bool, error) {
	var n int64
	if err := tx.QueryRowContext(ctx, query, id, org).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ---- company ----

func handleGetCompany(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	var out captableCompany
	err := tx.QueryRowContext(ctx, `
		SELECT id, name, public_id, incorporation_type, incorporation_country,
		       incorporation_state, created_at, updated_at
		FROM company
		WHERE id = $1`, org).Scan(
		&out.ID, &out.Name, &out.PublicID, &out.IncorporationType,
		&out.IncorporationCountry, &out.IncorporationState,
		&out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return notFoundResp("company not found")
	}
	if err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

func handleUpdateCompany(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	obj := asObj(body)
	var v validator
	name := v.reqString(obj, "name")
	if !v.ok() {
		return validationResp(v.errs...)
	}
	incType := optString(obj, "incorporationType")
	incCountry := optString(obj, "incorporationCountry")
	incState := optString(obj, "incorporationState")
	if err := checkText(name, incType, incCountry, incState); err != nil {
		return nil, err
	}

	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `
		UPDATE company
		SET name = $1, incorporation_type = $2, incorporation_country = $3,
		    incorporation_state = $4, updated_at = $5
		WHERE id = $6`,
		name, incType, incCountry, incState, now, org)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return notFoundResp("company not found")
	}
	return jsonResponse(http.StatusOK, captableUpdated{Message: "Company updated", Success: true})
}

// ---- stakeholders ----

func handleListStakeholders(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.name, s.email, s.institution_name, s.stakeholder_type,
		       s.current_relationship, s.tax_id, s.street_address, s.city,
		       s.state, s.zipcode, s.country, s.created_at, c.name
		FROM stakeholder s
		JOIN company c ON c.id = s.company_id
		WHERE s.company_id = $1
		ORDER BY s.created_at DESC, s.id DESC`, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(captableStakeholders, 0)
	for rows.Next() {
		var r captableStakeholder
		var inst, tax, street, city, st, zip sql.NullString
		if err := rows.Scan(
			&r.ID, &r.Name, &r.Email, &inst, &r.StakeholderType,
			&r.CurrentRelationship, &tax, &street, &city,
			&st, &zip, &r.Country, &r.CreatedAt, &r.CompanyName,
		); err != nil {
			return nil, err
		}
		r.InstitutionName = nullStrPtr(inst)
		r.TaxID = nullStrPtr(tax)
		r.StreetAddress = nullStrPtr(street)
		r.City = nullStrPtr(city)
		r.State = nullStrPtr(st)
		r.Zipcode = nullStrPtr(zip)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

var allowedRelationships = []string{
	"FOUNDER", "INVESTOR", "EMPLOYEE", "ADVISOR",
	"BOARD_MEMBER", "CONSULTANT", "CONTRACTOR", "EX_EMPLOYEE", "OFFICER", "OTHER",
}

func handleAddStakeholders(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	var rawList []any
	switch val := body.(type) {
	case []any:
		rawList = val
	case map[string]any:
		rawList = []any{val}
	default:
		return validationResp("stakeholder object or array is required")
	}
	if len(rawList) == 0 {
		return validationResp("at least one stakeholder is required")
	}

	type parsedStakeholder struct {
		name, email, sType, rel, country string
		inst, tax, street, city, st, zip *string
	}

	var v validator
	items := make([]parsedStakeholder, 0, len(rawList))
	for i, entry := range rawList {
		m, ok := entry.(map[string]any)
		if !ok || m == nil {
			v.add(fmt.Sprintf("item[%d] must be an object", i))
			continue
		}
		var itemV validator
		name := itemV.reqString(m, "name")
		email := itemV.reqEmail(m, "email")
		sType := itemV.optOneOf(m, "stakeholderType", "INDIVIDUAL", "INDIVIDUAL", "INSTITUTION")
		rel := itemV.optOneOf(m, "currentRelationship", "EMPLOYEE", allowedRelationships...)
		if !itemV.ok() {
			for _, e := range itemV.errs {
				v.add(e)
			}
			continue
		}
		country := optString(m, "country")
		if country == "" {
			country = "US"
		}
		p := parsedStakeholder{
			name:    name,
			email:   email,
			sType:   sType,
			rel:     rel,
			country: country,
			inst:    optNullableString(m, "institutionName"),
			tax:     optNullableString(m, "taxId"),
			street:  optNullableString(m, "streetAddress"),
			city:    optNullableString(m, "city"),
			st:      optNullableString(m, "state"),
			zip:     optNullableString(m, "zipcode"),
		}
		if err := checkText(p.name, p.email, p.sType, p.rel, p.country, p.inst, p.tax, p.street, p.city, p.st, p.zip); err != nil {
			return nil, err
		}
		items = append(items, p)
	}
	if !v.ok() {
		return validationResp(v.errs...)
	}

	now := time.Now().UnixMilli()
	inserted := 0
	for _, p := range items {
		sid, err := newID()
		if err != nil {
			return nil, err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO stakeholder
			  (id, company_id, name, email, institution_name, stakeholder_type,
			   current_relationship, tax_id, street_address, city, state, zipcode,
			   country, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
			ON CONFLICT (company_id, email) DO NOTHING`,
			sid, org, p.name, p.email, strPtrArg(p.inst), p.sType, p.rel,
			strPtrArg(p.tax), strPtrArg(p.street), strPtrArg(p.city),
			strPtrArg(p.st), strPtrArg(p.zip), p.country, now, now)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		inserted += int(n)
	}
	return jsonResponse(http.StatusCreated, captableStakeholdersAdded{
		Inserted: inserted,
		Message:  "Stakeholders added",
		Success:  true,
	})
}

var stakeholderPatchCols = []struct {
	key      string
	col      string
	nullable bool
}{
	{"name", "name", false},
	{"email", "email", false},
	{"institutionName", "institution_name", true},
	{"stakeholderType", "stakeholder_type", false},
	{"currentRelationship", "current_relationship", false},
	{"taxId", "tax_id", true},
	{"streetAddress", "street_address", true},
	{"city", "city", true},
	{"state", "state", true},
	{"zipcode", "zipcode", true},
}

func handleUpdateStakeholder(ctx context.Context, tx *sql.Tx, org, id string, body any) (*goja.Response, error) {
	obj := asObj(body)

	var sets []string
	var args dialect.Args
	for _, spec := range stakeholderPatchCols {
		raw, present := obj[spec.key]
		if !present {
			continue
		}
		if raw == nil {
			if spec.nullable {
				sets = append(sets, spec.col+" = "+args.Mark(nil))
			} else {
				sets = append(sets, spec.col+" = "+args.Mark(""))
			}
			continue
		}
		s, ok := scalarToString(raw)
		if !ok {
			if spec.nullable {
				sets = append(sets, spec.col+" = "+args.Mark(nil))
			} else {
				sets = append(sets, spec.col+" = "+args.Mark(""))
			}
			continue
		}
		if err := checkText(s); err != nil {
			return nil, err
		}
		sets = append(sets, spec.col+" = "+args.Mark(s))
	}
	if len(sets) == 0 {
		return validationResp("at least one updatable field is required")
	}

	now := time.Now().UnixMilli()
	sets = append(sets, "updated_at = "+args.Mark(now))
	idMark := args.Mark(id)
	orgMark := args.Mark(org)
	query := "UPDATE stakeholder SET " + strings.Join(sets, ", ") + " WHERE id = " + idMark + " AND company_id = " + orgMark

	res, err := tx.ExecContext(ctx, query, args.Values()...)
	if err != nil {
		if dialect.Unique(err) {
			return conflictResp("stakeholder email already exists")
		}
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return notFoundResp("stakeholder not found")
	}
	return jsonResponse(http.StatusOK, captableUpdated{Message: "Stakeholder updated", Success: true})
}

func handleDeleteStakeholder(ctx context.Context, tx *sql.Tx, org, id string) (*goja.Response, error) {
	ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM stakeholder WHERE id = $1 AND company_id = $2`, id, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return notFoundResp("stakeholder not found")
	}

	var held int64
	if err := tx.QueryRowContext(ctx, `
		SELECT
		  (SELECT COUNT(*) FROM share WHERE company_id = $1 AND stakeholder_id = $2) +
		  (SELECT COUNT(*) FROM option WHERE company_id = $3 AND stakeholder_id = $4) +
		  (SELECT COUNT(*) FROM safe WHERE company_id = $5 AND stakeholder_id = $6) +
		  (SELECT COUNT(*) FROM convertible_note WHERE company_id = $7 AND stakeholder_id = $8) +
		  (SELECT COUNT(*) FROM investment WHERE company_id = $9 AND stakeholder_id = $10)`,
		org, id, org, id, org, id, org, id, org, id).Scan(&held); err != nil {
		return nil, err
	}
	if held > 0 {
		return validationResp("Cannot delete stakeholder with existing shares, options, SAFEs, notes or investments")
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM stakeholder WHERE id = $1 AND company_id = $2`, id, org); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, captableDeleted{Success: true})
}

// ---- share classes ----

func handleListShareClasses(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sc.id, sc.idx, sc.name, sc.class_type, sc.prefix,
		       sc.initial_shares_authorized, sc.votes_per_share, sc.par_value,
		       sc.price_per_share, sc.seniority, sc.conversion_rights,
		       sc.liquidation_preference_multiple, sc.participation_cap_multiple,
		       c.name
		FROM share_class sc
		JOIN company c ON c.id = sc.company_id
		WHERE sc.company_id = $1
		ORDER BY sc.idx ASC`, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(captableShareClasses, 0)
	for rows.Next() {
		var r captableShareClass
		if err := rows.Scan(
			&r.ID, &r.Idx, &r.Name, &r.ClassType, &r.Prefix,
			&r.InitialSharesAuthorized, &r.VotesPerShare, &r.ParValue,
			&r.PricePerShare, &r.Seniority, &r.ConversionRights,
			&r.LiquidationPreferenceMultiple, &r.ParticipationCapMultiple,
			&r.CompanyName,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

type parsedShareClass struct {
	name, classType, boardDate, holderDate, convRights string
	convertsTo                                         *string
	authorized, votes, seniority                       int64
	parValue, price, liqPref, partCap                  float64
}

func parseShareClassBody(ctx context.Context, tx *sql.Tx, org string, body any) (parsedShareClass, []string, error) {
	obj := asObj(body)
	var v validator
	var p parsedShareClass
	p.name = v.reqString(obj, "name")
	p.classType = v.oneOf(obj, "classType", "COMMON", "PREFERRED")
	p.authorized = v.reqInt(obj, "initialSharesAuthorized", 0)
	p.boardDate = v.reqDateString(obj, "boardApprovalDate")
	p.holderDate = v.reqDateString(obj, "stockholderApprovalDate")
	p.votes = v.reqInt(obj, "votesPerShare", 0)
	p.parValue = v.reqNum(obj, "parValue", 0, false)
	p.price = v.reqNum(obj, "pricePerShare", 0, false)
	p.seniority = v.reqInt(obj, "seniority", 0)
	p.convRights = v.oneOf(obj, "conversionRights", "CONVERTS_TO_FUTURE_ROUND", "CONVERTS_TO_SHARE_CLASS_ID")
	p.liqPref = v.reqNum(obj, "liquidationPreferenceMultiple", 0, false)
	p.partCap = v.reqNum(obj, "participationCapMultiple", 0, false)

	if p.convRights == "CONVERTS_TO_SHARE_CLASS_ID" {
		target := v.reqString(obj, "convertsToShareClassId")
		if target != "" {
			p.convertsTo = &target
		}
	}
	if !v.ok() {
		return p, v.errs, nil
	}
	if err := checkText(p.name, p.classType, p.boardDate, p.holderDate, p.convRights, p.convertsTo); err != nil {
		return p, nil, err
	}
	if p.convertsTo != nil {
		ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM share_class WHERE id = $1 AND company_id = $2`, *p.convertsTo, org)
		if err != nil {
			return p, nil, err
		}
		if !ok {
			return p, []string{"convertsToShareClassId not found"}, nil
		}
	}
	return p, nil, nil
}

func handleCreateShareClass(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	p, vErrs, err := parseShareClassBody(ctx, tx, org, body)
	if err != nil {
		return nil, err
	}
	if len(vErrs) > 0 {
		return validationResp(vErrs...)
	}

	var nextIdx int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(idx), 0) + 1 FROM share_class WHERE company_id = $1`, org).Scan(&nextIdx); err != nil {
		return nil, err
	}

	prefix := "PS"
	if p.classType == "COMMON" {
		prefix = "CS"
	}

	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO share_class
		  (id, company_id, idx, name, class_type, prefix, initial_shares_authorized,
		   board_approval_date, stockholder_approval_date, votes_per_share, par_value,
		   price_per_share, seniority, conversion_rights, converts_to_share_class_id,
		   liquidation_preference_multiple, participation_cap_multiple, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
		id, org, nextIdx, p.name, p.classType, prefix, p.authorized,
		p.boardDate, p.holderDate, p.votes, p.parValue,
		p.price, p.seniority, p.convRights, strPtrArg(p.convertsTo),
		p.liqPref, p.partCap, now, now); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusCreated, captableCreated{
		ID:      id,
		Message: "Share class created",
		Success: true,
	})
}

func handleUpdateShareClass(ctx context.Context, tx *sql.Tx, org, id string, body any) (*goja.Response, error) {
	p, vErrs, err := parseShareClassBody(ctx, tx, org, body)
	if err != nil {
		return nil, err
	}
	if len(vErrs) > 0 {
		return validationResp(vErrs...)
	}

	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `
		UPDATE share_class
		SET name = $1, class_type = $2, initial_shares_authorized = $3,
		    board_approval_date = $4, stockholder_approval_date = $5,
		    votes_per_share = $6, par_value = $7, price_per_share = $8,
		    seniority = $9, conversion_rights = $10, converts_to_share_class_id = $11,
		    liquidation_preference_multiple = $12, participation_cap_multiple = $13,
		    updated_at = $14
		WHERE id = $15 AND company_id = $16`,
		p.name, p.classType, p.authorized,
		p.boardDate, p.holderDate,
		p.votes, p.parValue, p.price,
		p.seniority, p.convRights, strPtrArg(p.convertsTo),
		p.liqPref, p.partCap, now, id, org)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return notFoundResp("share class not found")
	}
	return jsonResponse(http.StatusOK, captableUpdated{Message: "Share class updated", Success: true})
}

// ---- equity plans ----

func handleListEquityPlans(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, name, board_approval_date, plan_effective_date,
		       initial_shares_reserved, default_cancellation_behavior,
		       share_class_id, comments, created_at
		FROM equity_plan
		WHERE company_id = $1
		ORDER BY created_at DESC, id DESC`, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := captableEquityPlans{Data: make([]captableEquityPlan, 0)}
	for rows.Next() {
		var r captableEquityPlan
		var board, eff, comments sql.NullString
		if err := rows.Scan(
			&r.ID, &r.Name, &board, &eff,
			&r.InitialSharesReserved, &r.DefaultCancellatonBehavior,
			&r.ShareClassID, &comments, &r.CreatedAt,
		); err != nil {
			return nil, err
		}
		r.BoardApprovalDate = nullStrPtr(board)
		r.PlanEffectiveDate = nullStrPtr(eff)
		r.Comments = nullStrPtr(comments)
		out.Data = append(out.Data, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

func handleCreateEquityPlan(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	obj := asObj(body)
	var v validator
	name := v.reqString(obj, "name")
	boardDate := v.reqDateString(obj, "boardApprovalDate")
	reserved := v.reqInt(obj, "initialSharesReserved", 0)
	shareClassID := v.reqString(obj, "shareClassId")
	cancelBehavior := v.oneOf(obj, "defaultCancellatonBehavior",
		"RETIRE", "RETURN_TO_POOL", "HOLD_AS_CAPITAL_STOCK", "DEFINED_PER_PLAN_SECURITY")
	if !v.ok() {
		return validationResp(v.errs...)
	}
	effectiveDate := optDateString(obj, "planEffectiveDate")
	comments := optNullableString(obj, "comments")
	if err := checkText(name, boardDate, shareClassID, cancelBehavior, effectiveDate, comments); err != nil {
		return nil, err
	}

	ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM share_class WHERE id = $1 AND company_id = $2`, shareClassID, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return validationResp("shareClassId not found")
	}

	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO equity_plan
		  (id, company_id, name, board_approval_date, plan_effective_date,
		   initial_shares_reserved, default_cancellation_behavior,
		   share_class_id, comments, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		id, org, name, boardDate, strPtrArg(effectiveDate),
		reserved, cancelBehavior, shareClassID, strPtrArg(comments), now, now); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusCreated, captableCreated{
		ID:      id,
		Message: "Equity plan created",
		Success: true,
	})
}

// ---- shares ----

func handleListShares(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sh.id, sh.stakeholder_id, st.name, sh.share_class_id,
		       sc.name, sc.class_type, sh.status, sh.certificate_id,
		       sh.quantity, sh.price_per_share, sh.capital_contribution,
		       sh.company_legends, sh.issue_date, sh.cliff_years, sh.vesting_years,
		       sh.vesting_start_date
		FROM share sh
		JOIN stakeholder st ON st.id = sh.stakeholder_id
		JOIN share_class sc ON sc.id = sh.share_class_id
		WHERE sh.company_id = $1
		ORDER BY sh.created_at DESC, sh.id DESC`, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := captableShares{Data: make([]captableShare, 0)}
	for rows.Next() {
		var r captableShare
		var price, capContrib sql.NullFloat64
		var legendsJSON string
		var issueDate, vestingStart sql.NullString
		var cliffYears, vestingYears int64
		if err := rows.Scan(
			&r.ID, &r.StakeholderID, &r.StakeholderName, &r.ShareClassID,
			&r.ShareClassName, &r.ShareClassType, &r.Status, &r.CertificateID,
			&r.Quantity, &price, &capContrib, &legendsJSON, &issueDate,
			&cliffYears, &vestingYears, &vestingStart,
		); err != nil {
			return nil, err
		}
		start := vestingStart.String
		if start == "" {
			start = issueDate.String
		}
		r.Vested = vestedToday(r.Quantity, start, cliffYears, vestingYears)
		r.PricePerShare = nullFloatPtr(price)
		r.CapitalContribution = nullFloatPtr(capContrib)
		r.IssueDate = nullStrPtr(issueDate)
		var legends []string
		if legendsJSON != "" {
			_ = json.Unmarshal([]byte(legendsJSON), &legends)
		}
		if legends == nil {
			legends = []string{}
		}
		r.CompanyLegends = legends
		out.Data = append(out.Data, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

func handleAddShare(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	obj := asObj(body)
	var v validator
	stakeholderID := v.reqString(obj, "stakeholderId")
	shareClassID := v.reqString(obj, "shareClassId")
	certID := v.reqString(obj, "certificateId")
	quantity := v.reqInt(obj, "quantity", 1)
	status := v.oneOf(obj, "status", "ACTIVE", "DRAFT", "SIGNED", "PENDING")
	cliffYears := v.reqInt(obj, "cliffYears", 0)
	vestingYears := v.reqInt(obj, "vestingYears", 0)
	issueDate := v.reqDateString(obj, "issueDate")
	boardDate := v.reqDateString(obj, "boardApprovalDate")
	pricePerShare := v.optNum(obj, "pricePerShare", 0)
	capContrib := v.optNum(obj, "capitalContribution", 0)
	ipContrib := v.optNum(obj, "ipContribution", 0)
	debtCancelled := v.optNum(obj, "debtCancelled", 0)
	otherContrib := v.optNum(obj, "otherContributions", 0)
	if !v.ok() {
		return validationResp(v.errs...)
	}

	legends := optStringArray(obj, "companyLegends")
	rule144Date := optDateString(obj, "rule144Date")
	vestingStartDate := optDateString(obj, "vestingStartDate")
	if vestingStartDate == nil {
		d := issueDate
		vestingStartDate = &d
	}

	if err := checkText(stakeholderID, shareClassID, certID, status, issueDate, boardDate, rule144Date, vestingStartDate, legends); err != nil {
		return nil, err
	}

	ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM stakeholder WHERE id = $1 AND company_id = $2`, stakeholderID, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return validationResp("stakeholderId not found")
	}

	ok, err = existsInCompany(ctx, tx, `SELECT COUNT(*) FROM share_class WHERE id = $1 AND company_id = $2`, shareClassID, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return validationResp("shareClassId not found")
	}

	legendsBytes, err := json.Marshal(legends)
	if err != nil {
		return nil, err
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO share
		  (id, company_id, stakeholder_id, share_class_id, status, certificate_id,
		   quantity, price_per_share, capital_contribution, ip_contribution,
		   debt_cancelled, other_contributions, cliff_years, vesting_years,
		   company_legends, issue_date, rule144_date, vesting_start_date,
		   board_approval_date, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)`,
		id, org, stakeholderID, shareClassID, status, certID,
		quantity, floatPtrArg(pricePerShare), floatPtrArg(capContrib), floatPtrArg(ipContrib),
		floatPtrArg(debtCancelled), floatPtrArg(otherContrib), cliffYears, vestingYears,
		string(legendsBytes), issueDate, strPtrArg(rule144Date), strPtrArg(vestingStartDate),
		boardDate, now, now); err != nil {
		if dialect.Unique(err) {
			return conflictResp("certificateId already exists")
		}
		return nil, err
	}
	return jsonResponse(http.StatusCreated, captableCreated{
		ID:      id,
		Message: "Share issued",
		Success: true,
	})
}

func handleTransferShares(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	obj := asObj(body)
	var v validator
	shareID := v.reqString(obj, "shareId")
	toStakeholderID := v.reqString(obj, "toStakeholderId")
	qty := v.optInt(obj, "quantity")
	price := v.optNum(obj, "pricePerShare", 0)
	if !v.ok() {
		return validationResp(v.errs...)
	}
	certID := optNullableString(obj, "certificateId")
	date := todayUTC()
	if d := optDateString(obj, "date"); d != nil && strings.TrimSpace(*d) != "" {
		date = *d
	}
	if err := checkText(shareID, toStakeholderID, certID, date); err != nil {
		return nil, err
	}

	var src struct {
		certificateID string
		stakeholderID string
		shareClassID  string
		status        string
		quantity      int64
		pricePerShare sql.NullFloat64
		cliffYears    int64
		vestingYears  int64
		legends       string
		issueDate     sql.NullString
		rule144Date   sql.NullString
		vestingStart  sql.NullString
		boardDate     sql.NullString
	}
	err := tx.QueryRowContext(ctx, `
		SELECT certificate_id, stakeholder_id, share_class_id, status, quantity,
		       price_per_share, cliff_years, vesting_years, company_legends, issue_date,
		       rule144_date, vesting_start_date, board_approval_date
		FROM share
		WHERE id = $1 AND company_id = $2`, shareID, org).Scan(
		&src.certificateID, &src.stakeholderID, &src.shareClassID, &src.status, &src.quantity,
		&src.pricePerShare, &src.cliffYears, &src.vestingYears, &src.legends, &src.issueDate,
		&src.rule144Date, &src.vestingStart, &src.boardDate,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return notFoundResp("share not found")
	}
	if err != nil {
		return nil, err
	}

	ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM stakeholder WHERE id = $1 AND company_id = $2`, toStakeholderID, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return validationResp("toStakeholderId not found")
	}
	if toStakeholderID == src.stakeholderID {
		return validationResp("toStakeholderId already holds this certificate")
	}
	if price == nil {
		price = nullFloatPtr(src.pricePerShare)
	}

	now := time.Now().UnixMilli()
	if qty == nil || *qty == src.quantity {
		// Full transfer: reassign the existing certificate in place.
		if _, err := tx.ExecContext(ctx, `
			UPDATE share SET stakeholder_id = $1, updated_at = $2
			WHERE id = $3 AND company_id = $4`,
			toStakeholderID, now, shareID, org); err != nil {
			return nil, err
		}
		if err := recordTransfer(ctx, tx, org, transfer{
			shareID: shareID, newShareID: shareID, certificate: src.certificateID,
			fromID: src.stakeholderID, toID: toStakeholderID, shareClassID: src.shareClassID,
			quantity: src.quantity, price: price, date: date,
		}); err != nil {
			return nil, err
		}
		return jsonResponse(http.StatusOK, captableTransferred{
			Message:     "Share transferred",
			NewShareID:  nil,
			Success:     true,
			Transferred: src.quantity,
		})
	}

	if *qty < 1 || *qty > src.quantity {
		return validationResp(fmt.Sprintf("quantity must be between 1 and %d", src.quantity))
	}
	if certID == nil || strings.TrimSpace(*certID) == "" {
		return validationResp("certificateId is required for a partial transfer")
	}

	// Partial transfer: shrink source certificate and issue a new certificate to recipient.
	if _, err := tx.ExecContext(ctx, `
		UPDATE share SET quantity = $1, updated_at = $2
		WHERE id = $3 AND company_id = $4`,
		src.quantity-*qty, now, shareID, org); err != nil {
		return nil, err
	}

	newShareID, err := newID()
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO share
		  (id, company_id, stakeholder_id, share_class_id, status, certificate_id,
		   quantity, price_per_share, cliff_years, vesting_years, company_legends,
		   issue_date, rule144_date, vesting_start_date, board_approval_date,
		   created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
		newShareID, org, toStakeholderID, src.shareClassID, src.status, *certID,
		*qty, floatPtrArg(nullFloatPtr(src.pricePerShare)), src.cliffYears,
		src.vestingYears, src.legends, strPtrArg(nullStrPtr(src.issueDate)),
		strPtrArg(nullStrPtr(src.rule144Date)), strPtrArg(nullStrPtr(src.vestingStart)),
		strPtrArg(nullStrPtr(src.boardDate)), now, now); err != nil {
		if dialect.Unique(err) {
			return conflictResp("certificateId already exists")
		}
		return nil, err
	}
	if err := recordTransfer(ctx, tx, org, transfer{
		shareID: shareID, newShareID: newShareID, certificate: *certID,
		fromID: src.stakeholderID, toID: toStakeholderID, shareClassID: src.shareClassID,
		quantity: *qty, price: price, date: date,
	}); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, captableTransferred{
		Message:     "Share transferred",
		NewShareID:  &newShareID,
		Success:     true,
		Transferred: *qty,
	})
}

func handleDeleteShare(ctx context.Context, tx *sql.Tx, org, id string) (*goja.Response, error) {
	c := cancelled{instrument: instrumentShares, rowID: id}
	var cls string
	var price sql.NullFloat64
	var issued sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT certificate_id, stakeholder_id, share_class_id, quantity, price_per_share,
		       issue_date, created_at
		FROM share
		WHERE id = $1 AND company_id = $2`, id, org).Scan(
		&c.ref, &c.stakeholder, &cls, &c.quantity, &price, &issued, &c.rowCreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return notFoundResp("share not found")
	}
	if err != nil {
		return nil, err
	}
	c.shareClassID, c.price, c.issueDate = &cls, nullFloatPtr(price), nullStrPtr(issued)
	return cancel(ctx, tx, org, c, `DELETE FROM share WHERE id = $1 AND company_id = $2`)
}

// cancel records what a row held, then deletes it with del (which takes the row's id
// and the company). The record is written first and in the same transaction, so a
// deleted row's issuance stays on the ledger and a refusal leaves neither.
func cancel(ctx context.Context, tx *sql.Tx, org string, c cancelled, del string) (*goja.Response, error) {
	if err := recordCancellation(ctx, tx, org, c); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, del, c.rowID, org); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, captableDeleted{Success: true})
}

// ---- options ----

func handleListOptions(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT o.id, o.stakeholder_id, st.name, o.equity_plan_id, ep.name,
		       o.grant_id, o.quantity, o.exercise_price, o.type, o.status,
		       o.cliff_years, o.vesting_years, o.issue_date, o.expiration_date,
		       o.vesting_start_date
		FROM option o
		JOIN stakeholder st ON st.id = o.stakeholder_id
		JOIN equity_plan ep ON ep.id = o.equity_plan_id
		WHERE o.company_id = $1
		ORDER BY o.created_at DESC, o.id DESC`, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := captableOptions{Data: make([]captableOption, 0)}
	for rows.Next() {
		var r captableOption
		var issueDate, expDate, vestingStart sql.NullString
		if err := rows.Scan(
			&r.ID, &r.StakeholderID, &r.StakeholderName, &r.EquityPlanID, &r.EquityPlanName,
			&r.GrantID, &r.Quantity, &r.ExercisePrice, &r.Type, &r.Status,
			&r.CliffYears, &r.VestingYears, &issueDate, &expDate, &vestingStart,
		); err != nil {
			return nil, err
		}
		r.Vested = vestedToday(r.Quantity, vestingStart.String, r.CliffYears, r.VestingYears)
		r.IssueDate = nullStrPtr(issueDate)
		r.ExpirationDate = nullStrPtr(expDate)
		out.Data = append(out.Data, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

func handleAddOption(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	obj := asObj(body)
	var v validator
	grantID := v.reqString(obj, "grantId")
	stakeholderID := v.reqString(obj, "stakeholderId")
	equityPlanID := v.reqString(obj, "equityPlanId")
	quantity := v.reqInt(obj, "quantity", 1)
	exercisePrice := v.reqNum(obj, "exercisePrice", 0, false)
	optType := v.oneOf(obj, "type", "ISO", "NSO", "RSU")
	status := v.oneOf(obj, "status", "DRAFT", "ACTIVE", "EXERCISED", "EXPIRED", "CANCELLED")
	cliffYears := v.reqInt(obj, "cliffYears", 0)
	vestingYears := v.reqInt(obj, "vestingYears", 0)
	issueDate := v.reqDateString(obj, "issueDate")
	expDate := v.reqDateString(obj, "expirationDate")
	vestingStart := v.reqDateString(obj, "vestingStartDate")
	boardDate := v.reqDateString(obj, "boardApprovalDate")
	rule144Date := v.reqDateString(obj, "rule144Date")
	if !v.ok() {
		return validationResp(v.errs...)
	}
	notes := optNullableString(obj, "notes")
	if err := checkText(grantID, stakeholderID, equityPlanID, optType, status,
		issueDate, expDate, vestingStart, boardDate, rule144Date, notes); err != nil {
		return nil, err
	}

	ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM stakeholder WHERE id = $1 AND company_id = $2`, stakeholderID, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return validationResp("stakeholderId not found")
	}

	ok, err = existsInCompany(ctx, tx, `SELECT COUNT(*) FROM equity_plan WHERE id = $1 AND company_id = $2`, equityPlanID, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return validationResp("equityPlanId not found")
	}

	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO option
		  (id, company_id, stakeholder_id, equity_plan_id, grant_id, notes,
		   quantity, exercise_price, type, status, cliff_years, vesting_years,
		   issue_date, expiration_date, vesting_start_date, board_approval_date,
		   rule144_date, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
		id, org, stakeholderID, equityPlanID, grantID, strPtrArg(notes),
		quantity, exercisePrice, optType, status, cliffYears, vestingYears,
		issueDate, expDate, vestingStart, boardDate, rule144Date, now, now); err != nil {
		if dialect.Unique(err) {
			return conflictResp("grantId already exists")
		}
		return nil, err
	}
	return jsonResponse(http.StatusCreated, captableCreated{
		ID:      id,
		Message: "Option granted",
		Success: true,
	})
}

func handleDeleteOption(ctx context.Context, tx *sql.Tx, org, id string) (*goja.Response, error) {
	c := cancelled{instrument: instrumentOption, rowID: id}
	var cls, issued sql.NullString
	var price float64
	err := tx.QueryRowContext(ctx, `
		SELECT o.grant_id, o.stakeholder_id, ep.share_class_id, o.quantity, o.exercise_price,
		       o.issue_date, o.created_at
		FROM option o
		LEFT JOIN equity_plan ep ON ep.id = o.equity_plan_id
		WHERE o.id = $1 AND o.company_id = $2`, id, org).Scan(
		&c.ref, &c.stakeholder, &cls, &c.quantity, &price, &issued, &c.rowCreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return notFoundResp("option not found")
	}
	if err != nil {
		return nil, err
	}
	c.shareClassID, c.price, c.issueDate = nullStrPtr(cls), &price, nullStrPtr(issued)
	return cancel(ctx, tx, org, c, `DELETE FROM option WHERE id = $1 AND company_id = $2`)
}

// ---- SAFEs ----

func handleListSafes(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sf.id, sf.stakeholder_id, st.name, sf.public_id, sf.type, sf.status,
		       sf.capital, sf.valuation_cap, sf.discount_rate, sf.mfn, sf.pro_rata,
		       sf.issue_date
		FROM safe sf
		JOIN stakeholder st ON st.id = sf.stakeholder_id
		WHERE sf.company_id = $1
		ORDER BY sf.created_at DESC, sf.id DESC`, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := captableSafes{Data: make([]captableSafe, 0)}
	for rows.Next() {
		var r captableSafe
		var valCap, disc sql.NullFloat64
		var mfn, proRata int64
		var issueDate sql.NullString
		if err := rows.Scan(
			&r.ID, &r.StakeholderID, &r.StakeholderName, &r.PublicID, &r.Type,
			&r.Status, &r.Capital, &valCap, &disc, &mfn, &proRata, &issueDate,
		); err != nil {
			return nil, err
		}
		r.ValuationCap = nullFloatPtr(valCap)
		r.DiscountRate = nullFloatPtr(disc)
		r.MFN = mfn != 0
		r.ProRata = proRata != 0
		r.IssueDate = nullStrPtr(issueDate)
		out.Data = append(out.Data, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

func handleCreateSafe(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	obj := asObj(body)
	var v validator
	publicID := v.reqString(obj, "publicId")
	stakeholderID := v.reqString(obj, "stakeholderId")
	capital := v.reqNum(obj, "capital", 0, true)
	safeType := v.oneOf(obj, "type", "PRE_MONEY", "POST_MONEY")
	status := v.oneOf(obj, "status", "DRAFT", "ACTIVE", "PENDING", "EXPIRED", "CANCELLED")
	issueDate := v.reqDateString(obj, "issueDate")
	boardDate := v.reqDateString(obj, "boardApprovalDate")
	valCap := v.optNum(obj, "valuationCap", 0)
	discRate := v.optNum(obj, "discountRate", 0)
	if !v.ok() {
		return validationResp(v.errs...)
	}
	mfn := optBool(obj, "mfn")
	proRata := optBool(obj, "proRata")
	additionalTerms := optNullableString(obj, "additionalTerms")
	if err := checkText(publicID, stakeholderID, safeType, status, issueDate, boardDate, additionalTerms); err != nil {
		return nil, err
	}

	ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM stakeholder WHERE id = $1 AND company_id = $2`, stakeholderID, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return validationResp("stakeholderId not found")
	}

	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO safe
		  (id, company_id, stakeholder_id, public_id, type, status, capital,
		   valuation_cap, discount_rate, mfn, pro_rata, additional_terms,
		   issue_date, board_approval_date, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		id, org, stakeholderID, publicID, safeType, status, capital,
		floatPtrArg(valCap), floatPtrArg(discRate), boolToInt(mfn), boolToInt(proRata),
		strPtrArg(additionalTerms), issueDate, boardDate, now, now); err != nil {
		if dialect.Unique(err) {
			return conflictResp("publicId already exists")
		}
		return nil, err
	}
	return jsonResponse(http.StatusCreated, captableCreated{
		ID:      id,
		Message: "SAFE created",
		Success: true,
	})
}

func handleDeleteSafe(ctx context.Context, tx *sql.Tx, org, id string) (*goja.Response, error) {
	return deleteMoney(ctx, tx, org, id, instrumentSafe, "safe", "safe not found")
}

// deleteMoney deletes a SAFE or a convertible note, whose capital is money rather
// than shares, recording what it held.
func deleteMoney(ctx context.Context, tx *sql.Tx, org, id, instrument, table, missing string) (*goja.Response, error) {
	c := cancelled{instrument: instrument, rowID: id}
	var capital float64
	var issued sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT public_id, stakeholder_id, capital, issue_date, created_at
		FROM `+table+`
		WHERE id = $1 AND company_id = $2`, id, org).Scan(
		&c.ref, &c.stakeholder, &capital, &issued, &c.rowCreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return notFoundResp(missing)
	}
	if err != nil {
		return nil, err
	}
	c.amount, c.issueDate = &capital, nullStrPtr(issued)
	return cancel(ctx, tx, org, c, `DELETE FROM `+table+` WHERE id = $1 AND company_id = $2`)
}

// ---- convertible notes ----

func handleListConvertibles(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT cn.id, cn.stakeholder_id, st.name, cn.public_id, cn.type, cn.status,
		       cn.capital, cn.conversion_cap, cn.discount_rate, cn.interest_rate,
		       cn.issue_date
		FROM convertible_note cn
		JOIN stakeholder st ON st.id = cn.stakeholder_id
		WHERE cn.company_id = $1
		ORDER BY cn.created_at DESC, cn.id DESC`, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := captableNotes{Data: make([]captableNote, 0)}
	for rows.Next() {
		var r captableNote
		var convCap, disc, interest sql.NullFloat64
		var issueDate sql.NullString
		if err := rows.Scan(
			&r.ID, &r.StakeholderID, &r.StakeholderName, &r.PublicID, &r.Type,
			&r.Status, &r.Capital, &convCap, &disc, &interest, &issueDate,
		); err != nil {
			return nil, err
		}
		r.ConversionCap = nullFloatPtr(convCap)
		r.DiscountRate = nullFloatPtr(disc)
		r.InterestRate = nullFloatPtr(interest)
		r.IssueDate = nullStrPtr(issueDate)
		out.Data = append(out.Data, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

func handleCreateConvertible(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	obj := asObj(body)
	var v validator
	publicID := v.reqString(obj, "publicId")
	stakeholderID := v.reqString(obj, "stakeholderId")
	capital := v.reqNum(obj, "capital", 0, true)
	noteType := v.oneOf(obj, "type", "CCD", "OCD", "NOTE")
	status := v.oneOf(obj, "status", "DRAFT", "ACTIVE", "PENDING", "EXPIRED", "CANCELLED")
	issueDate := v.reqDateString(obj, "issueDate")
	boardDate := v.reqDateString(obj, "boardApprovalDate")
	convCap := v.optNum(obj, "conversionCap", 0)
	discRate := v.optNum(obj, "discountRate", 0)
	interestRate := v.optNum(obj, "interestRate", 0)
	if !v.ok() {
		return validationResp(v.errs...)
	}
	mfn := optBool(obj, "mfn")
	additionalTerms := optNullableString(obj, "additionalTerms")
	if err := checkText(publicID, stakeholderID, noteType, status, issueDate, boardDate, additionalTerms); err != nil {
		return nil, err
	}

	ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM stakeholder WHERE id = $1 AND company_id = $2`, stakeholderID, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return validationResp("stakeholderId not found")
	}

	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO convertible_note
		  (id, company_id, stakeholder_id, public_id, type, status, capital,
		   conversion_cap, discount_rate, mfn, interest_rate, additional_terms,
		   issue_date, board_approval_date, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		id, org, stakeholderID, publicID, noteType, status, capital,
		floatPtrArg(convCap), floatPtrArg(discRate), boolToInt(mfn), floatPtrArg(interestRate),
		strPtrArg(additionalTerms), issueDate, boardDate, now, now); err != nil {
		if dialect.Unique(err) {
			return conflictResp("publicId already exists")
		}
		return nil, err
	}
	return jsonResponse(http.StatusCreated, captableCreated{
		ID:      id,
		Message: "Convertible note created",
		Success: true,
	})
}

func handleDeleteConvertible(ctx context.Context, tx *sql.Tx, org, id string) (*goja.Response, error) {
	return deleteMoney(ctx, tx, org, id, instrumentNote, "convertible_note", "convertible note not found")
}

// ---- rounds & investments ----

func scanRound(scanner interface{ Scan(dest ...any) error }) (captableRound, error) {
	var r captableRound
	var preMoney, price sql.NullFloat64
	var shareClassID, closeDate sql.NullString
	err := scanner.Scan(
		&r.ID, &r.Name, &r.RoundType, &r.Status,
		&r.TargetAmount, &r.RaisedAmount, &preMoney, &price,
		&shareClassID, &closeDate, &r.CreatedAt,
	)
	if err != nil {
		return r, err
	}
	r.PreMoneyValuation = nullFloatPtr(preMoney)
	r.PricePerShare = nullFloatPtr(price)
	r.ShareClassID = nullStrPtr(shareClassID)
	r.CloseDate = nullStrPtr(closeDate)
	return r, nil
}

func handleListRounds(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, name, round_type, status, target_amount, raised_amount,
		       pre_money_valuation, price_per_share, share_class_id, close_date,
		       created_at
		FROM round
		WHERE company_id = $1
		ORDER BY created_at DESC, id DESC`, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := captableRounds{Data: make([]captableRound, 0)}
	for rows.Next() {
		r, err := scanRound(rows)
		if err != nil {
			return nil, err
		}
		out.Data = append(out.Data, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

func handleCreateRound(ctx context.Context, tx *sql.Tx, org string, body any) (*goja.Response, error) {
	obj := asObj(body)
	var v validator
	name := v.reqString(obj, "name")
	roundType := v.oneOf(obj, "roundType", "PRICED", "SAFE", "CONVERTIBLE", "CONVERTIBLE_NOTE")
	targetAmount := v.reqNum(obj, "targetAmount", 0, true)

	var shareClassID *string
	var pricePerShare *float64
	var preMoneyValuation *float64

	if roundType == "PRICED" {
		sc := v.reqString(obj, "shareClassId")
		if sc != "" {
			shareClassID = &sc
		}
		p := v.reqNum(obj, "pricePerShare", 0, true)
		pricePerShare = &p
		preMoneyValuation = v.optNum(obj, "preMoneyValuation", 0)
	}
	if !v.ok() {
		return validationResp(v.errs...)
	}
	if err := checkText(name, roundType, shareClassID); err != nil {
		return nil, err
	}
	if shareClassID != nil {
		ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM share_class WHERE id = $1 AND company_id = $2`, *shareClassID, org)
		if err != nil {
			return nil, err
		}
		if !ok {
			return validationResp("shareClassId not found")
		}
	}

	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO round
		  (id, company_id, name, round_type, status, target_amount, raised_amount,
		   pre_money_valuation, price_per_share, share_class_id, close_date,
		   created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		id, org, name, roundType, "OPEN", targetAmount, 0.0,
		floatPtrArg(preMoneyValuation), floatPtrArg(pricePerShare),
		strPtrArg(shareClassID), nil, now, now); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusCreated, captableCreated{
		ID:      id,
		Message: "Round created",
		Success: true,
	})
}

func handleGetRound(ctx context.Context, tx *sql.Tx, org, id string) (*goja.Response, error) {
	round, err := scanRound(tx.QueryRowContext(ctx, `
		SELECT id, name, round_type, status, target_amount, raised_amount,
		       pre_money_valuation, price_per_share, share_class_id, close_date,
		       created_at
		FROM round
		WHERE id = $1 AND company_id = $2`, id, org))
	if errors.Is(err, sql.ErrNoRows) {
		return notFoundResp("round not found")
	}
	if err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT inv.id, inv.stakeholder_id, st.name, inv.amount, inv.shares,
		       inv.date, inv.comments
		FROM investment inv
		JOIN stakeholder st ON st.id = inv.stakeholder_id
		WHERE inv.round_id = $1 AND inv.company_id = $2
		ORDER BY inv.created_at ASC, inv.id ASC`, id, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	investments := make([]captableRoundInvestment, 0)
	for rows.Next() {
		var inv captableRoundInvestment
		var date, comments sql.NullString
		if err := rows.Scan(
			&inv.ID, &inv.StakeholderID, &inv.StakeholderName,
			&inv.Amount, &inv.Shares, &date, &comments,
		); err != nil {
			return nil, err
		}
		inv.Date = nullStrPtr(date)
		inv.Comments = nullStrPtr(comments)
		investments = append(investments, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	converting := []captableConversion{}
	if round.RoundType == "PRICED" && round.PricePerShare != nil {
		converting, err = conversions(ctx, tx, org, *round.PricePerShare, round.CloseDate)
		if err != nil {
			return nil, err
		}
	}
	return jsonResponse(http.StatusOK, captableRoundDetail{
		Conversions: converting,
		Investments: investments,
		Round:       round,
	})
}

func handleCloseRound(ctx context.Context, tx *sql.Tx, org, id string, body any) (*goja.Response, error) {
	obj := asObj(body)
	closeDate := todayUTC()
	if d := optDateString(obj, "closeDate"); d != nil && strings.TrimSpace(*d) != "" {
		closeDate = *d
	}
	if err := checkText(closeDate); err != nil {
		return nil, err
	}

	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `
		UPDATE round
		SET status = 'CLOSED', close_date = $1, updated_at = $2
		WHERE id = $3 AND company_id = $4 AND status = 'OPEN'`,
		closeDate, now, id, org)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return notFoundResp("round not found")
	}
	return jsonResponse(http.StatusOK, captableUpdated{Message: "Round closed", Success: true})
}

func handleListInvestments(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT inv.id, inv.round_id, inv.stakeholder_id, st.name,
		       inv.share_class_id, inv.amount, inv.shares, inv.date
		FROM investment inv
		JOIN stakeholder st ON st.id = inv.stakeholder_id
		WHERE inv.company_id = $1
		ORDER BY inv.created_at DESC, inv.id DESC`, org)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := captableInvestments{Data: make([]captableInvestment, 0)}
	for rows.Next() {
		var r captableInvestment
		var shareClassID, date sql.NullString
		if err := rows.Scan(
			&r.ID, &r.RoundID, &r.StakeholderID, &r.StakeholderName,
			&shareClassID, &r.Amount, &r.Shares, &date,
		); err != nil {
			return nil, err
		}
		r.ShareClassID = nullStrPtr(shareClassID)
		r.Date = nullStrPtr(date)
		out.Data = append(out.Data, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jsonResponse(http.StatusOK, out)
}

func handleAddInvestment(ctx context.Context, tx *sql.Tx, org, roundID string, body any) (*goja.Response, error) {
	obj := asObj(body)
	var v validator
	stakeholderID := v.reqString(obj, "stakeholderId")
	amount := v.reqNum(obj, "amount", 0, true)
	if !v.ok() {
		return validationResp(v.errs...)
	}
	date := todayUTC()
	if d := optDateString(obj, "date"); d != nil && strings.TrimSpace(*d) != "" {
		date = *d
	}
	comments := optNullableString(obj, "comments")
	if err := checkText(stakeholderID, date, comments); err != nil {
		return nil, err
	}

	var roundType, status string
	var pricePerShare sql.NullFloat64
	var shareClassID sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT round_type, status, price_per_share, share_class_id
		FROM round
		WHERE id = $1 AND company_id = $2`, roundID, org).Scan(
		&roundType, &status, &pricePerShare, &shareClassID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return notFoundResp("round not found")
	}
	if err != nil {
		return nil, err
	}
	if status != "OPEN" {
		return validationResp("round is not open")
	}

	ok, err := existsInCompany(ctx, tx, `SELECT COUNT(*) FROM stakeholder WHERE id = $1 AND company_id = $2`, stakeholderID, org)
	if err != nil {
		return nil, err
	}
	if !ok {
		return validationResp("stakeholderId not found")
	}

	now := time.Now().UnixMilli()
	var shares int64
	var newShareID *string

	if roundType == "PRICED" && pricePerShare.Valid && pricePerShare.Float64 > 0 && shareClassID.Valid {
		var fits bool
		if shares, fits = wholeShares(amount, pricePerShare.Float64); !fits {
			return validationResp("amount is too large")
		}
		if shares < 1 {
			return validationResp("amount is too small to issue at least one share")
		}

		var prefix string
		if err := tx.QueryRowContext(ctx, `SELECT prefix FROM share_class WHERE id = $1 AND company_id = $2`,
			shareClassID.String, org).Scan(&prefix); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return validationResp("round shareClassId not found")
			}
			return nil, err
		}
		if prefix == "" {
			prefix = "PS"
		}

		sid, err := newID()
		if err != nil {
			return nil, err
		}
		certID := fmt.Sprintf("%s-%s", prefix, sid[len(sid)-8:])
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO share
			  (id, company_id, stakeholder_id, share_class_id, status, certificate_id,
			   quantity, price_per_share, capital_contribution, cliff_years, vesting_years,
			   company_legends, issue_date, vesting_start_date, board_approval_date,
			   created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
			sid, org, stakeholderID, shareClassID.String, "ACTIVE", certID,
			shares, pricePerShare.Float64, amount, int64(0), int64(0),
			"[]", date, date, date, now, now); err != nil {
			return nil, err
		}
		newShareID = &sid
	}

	invID, err := newID()
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO investment
		  (id, company_id, round_id, stakeholder_id, share_class_id,
		   amount, shares, date, comments, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		invID, org, roundID, stakeholderID, strPtrArg(nullStrPtr(shareClassID)),
		amount, shares, date, strPtrArg(comments), now, now); err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE round
		SET raised_amount = raised_amount + $1, updated_at = $2
		WHERE id = $3 AND company_id = $4`,
		amount, now, roundID, org); err != nil {
		return nil, err
	}

	return jsonResponse(http.StatusCreated, captableInvestmentAdded{
		ID:           invID,
		Message:      "Investment recorded",
		NewShareID:   newShareID,
		SharesIssued: shares,
		Success:      true,
	})
}

// ---- computed cap table summary ----

// handleSummary computes the tenant's deterministic fully-diluted cap table:
// outstanding shares, non-terminal granted options (excluding EXERCISED, EXPIRED
// and CANCELLED so equity is never double-counted), the option pool, per-stakeholder
// and per-class ownership percentages in hundredths of a percent that add to
// exactly 100.00, per-share-class authorized vs. issued totals, unconverted
// SAFE/note capital, and round totals.
func handleSummary(ctx context.Context, tx *sql.Tx, org string) (*goja.Response, error) {
	var company captableSummaryCompany
	err := tx.QueryRowContext(ctx, `SELECT id, name FROM company WHERE id = $1`, org).Scan(&company.ID, &company.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return notFoundResp("company not found")
	}
	if err != nil {
		return nil, err
	}

	// Load share classes in creation order (idx ASC).
	scRows, err := tx.QueryContext(ctx, `
		SELECT id, name, class_type, initial_shares_authorized
		FROM share_class
		WHERE company_id = $1
		ORDER BY idx ASC`, org)
	if err != nil {
		return nil, err
	}
	byClass := make([]captableClassHolding, 0)
	classIdx := make(map[string]int)
	for scRows.Next() {
		var c captableClassHolding
		if err := scRows.Scan(&c.ShareClassID, &c.Name, &c.ClassType, &c.Authorized); err != nil {
			_ = scRows.Close()
			return nil, err
		}
		classIdx[c.ShareClassID] = len(byClass)
		byClass = append(byClass, c)
	}
	if err := scRows.Err(); err != nil {
		_ = scRows.Close()
		return nil, err
	}
	_ = scRows.Close()

	// Load stakeholders.
	stRows, err := tx.QueryContext(ctx, `
		SELECT id, name
		FROM stakeholder
		WHERE company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	byStakeholder := make([]captableHolding, 0)
	stakeIdx := make(map[string]int)
	for stRows.Next() {
		var h captableHolding
		if err := stRows.Scan(&h.StakeholderID, &h.Name); err != nil {
			_ = stRows.Close()
			return nil, err
		}
		stakeIdx[h.StakeholderID] = len(byStakeholder)
		byStakeholder = append(byStakeholder, h)
	}
	if err := stRows.Err(); err != nil {
		_ = stRows.Close()
		return nil, err
	}
	_ = stRows.Close()

	// Aggregate issued shares across stakeholders and share classes.
	var outstandingShares int64
	shRows, err := tx.QueryContext(ctx, `
		SELECT stakeholder_id, share_class_id, quantity
		FROM share
		WHERE company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for shRows.Next() {
		var stID, scID string
		var qty int64
		if err := shRows.Scan(&stID, &scID, &qty); err != nil {
			_ = shRows.Close()
			return nil, err
		}
		outstandingShares += qty
		if idx, ok := stakeIdx[stID]; ok {
			byStakeholder[idx].Shares += qty
		}
		if idx, ok := classIdx[scID]; ok {
			byClass[idx].Issued += qty
		}
	}
	if err := shRows.Err(); err != nil {
		_ = shRows.Close()
		return nil, err
	}
	_ = shRows.Close()

	// Aggregate dilutive (non-terminal) option grants.
	var grantedOptions int64
	optRows, err := tx.QueryContext(ctx, `
		SELECT stakeholder_id, quantity
		FROM option
		WHERE company_id = $1
		  AND status NOT IN ('EXERCISED', 'EXPIRED', 'CANCELLED')`, org)
	if err != nil {
		return nil, err
	}
	for optRows.Next() {
		var stID string
		var qty int64
		if err := optRows.Scan(&stID, &qty); err != nil {
			_ = optRows.Close()
			return nil, err
		}
		grantedOptions += qty
		if idx, ok := stakeIdx[stID]; ok {
			byStakeholder[idx].Options += qty
		}
	}
	if err := optRows.Err(); err != nil {
		_ = optRows.Close()
		return nil, err
	}
	_ = optRows.Close()

	fullyDilutedShares := outstandingShares + grantedOptions

	// Per-stakeholder fully-diluted totals, ordered largest holding first with
	// deterministic tie-breaking, then their ownership percentages shared out so
	// they add to exactly 100.00.
	for i := range byStakeholder {
		byStakeholder[i].FullyDiluted = byStakeholder[i].Shares + byStakeholder[i].Options
	}
	sort.Slice(byStakeholder, func(i, j int) bool {
		if byStakeholder[i].FullyDiluted != byStakeholder[j].FullyDiluted {
			return byStakeholder[i].FullyDiluted > byStakeholder[j].FullyDiluted
		}
		if byStakeholder[i].Name != byStakeholder[j].Name {
			return byStakeholder[i].Name < byStakeholder[j].Name
		}
		return byStakeholder[i].StakeholderID < byStakeholder[j].StakeholderID
	})
	held := make([]int64, len(byStakeholder))
	for i, h := range byStakeholder {
		held[i] = h.FullyDiluted
	}
	for i, p := range points(held) {
		byStakeholder[i].OwnershipPct = percent(p)
	}
	issued := make([]int64, len(byClass))
	for i, c := range byClass {
		issued[i] = c.Issued
	}
	for i, p := range points(issued) {
		byClass[i].OwnershipPct = percent(p)
	}

	plans, err := loadPool(ctx, tx, org)
	if err != nil {
		return nil, err
	}

	// Aggregate SAFEs.
	var safes captableInstrumentTotal
	safeRows, err := tx.QueryContext(ctx, `SELECT capital FROM safe WHERE company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for safeRows.Next() {
		var capAmt float64
		if err := safeRows.Scan(&capAmt); err != nil {
			_ = safeRows.Close()
			return nil, err
		}
		safes.Count++
		safes.Capital += capAmt
	}
	if err := safeRows.Err(); err != nil {
		_ = safeRows.Close()
		return nil, err
	}
	_ = safeRows.Close()

	// Aggregate convertible notes.
	var notes captableInstrumentTotal
	noteRows, err := tx.QueryContext(ctx, `SELECT capital FROM convertible_note WHERE company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for noteRows.Next() {
		var capAmt float64
		if err := noteRows.Scan(&capAmt); err != nil {
			_ = noteRows.Close()
			return nil, err
		}
		notes.Count++
		notes.Capital += capAmt
	}
	if err := noteRows.Err(); err != nil {
		_ = noteRows.Close()
		return nil, err
	}
	_ = noteRows.Close()

	// Aggregate funding rounds.
	var rounds captableRoundTotals
	rndRows, err := tx.QueryContext(ctx, `SELECT raised_amount FROM round WHERE company_id = $1`, org)
	if err != nil {
		return nil, err
	}
	for rndRows.Next() {
		var raised float64
		if err := rndRows.Scan(&raised); err != nil {
			_ = rndRows.Close()
			return nil, err
		}
		rounds.Count++
		rounds.TotalRaised += raised
	}
	if err := rndRows.Err(); err != nil {
		_ = rndRows.Close()
		return nil, err
	}
	_ = rndRows.Close()

	return jsonResponse(http.StatusOK, captableSummary{
		ByShareClass:  byClass,
		ByStakeholder: byStakeholder,
		Company:       company,
		Convertibles: captableConvertibles{
			Notes: notes,
			Safes: safes,
		},
		Rounds: rounds,
		Totals: captableTotals{
			AvailableOptions:   plans.available,
			ExercisedOptions:   plans.exercised,
			FullyDilutedShares: fullyDilutedShares,
			GrantedOptions:     grantedOptions,
			OutstandingShares:  outstandingShares,
			ReservedOptions:    plans.reserved,
			ShareClasses:       int64(len(byClass)),
			Stakeholders:       int64(len(byStakeholder)),
		},
	})
}
