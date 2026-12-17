package captable

// typed.go is captable's TYPED plane — the ops that carry In/Out types, and
// therefore the routes that reach the published document, the MCP tool list, the
// CLI and the generated SDKs. A raw route contributes a path and a method and
// nothing else.
//
// This file types the routes with NO request body: the twelve reads (the company,
// the collections, the computed summary and the round detail) and the five
// deletes. A bodyless route has nothing to coerce — its whole input is one path
// segment — so its In is faithful by construction. The body-carrying routes are
// typed in writes.go.
//
// Every op runs an engine route by name and decodes its 2xx answer into Out. A
// non-2xx is the engine's own envelope — 400 {success, message, errors} for a
// validation failure, 404/409/500 {success, message} otherwise — and comes back as
// a goja.BundleErr carrying that status and those bytes, which goja.Envelope writes
// to the client verbatim. So a refusal keeps the `errors` list a client renders,
// where zip's own {status, code, error} would drop it.
//
// The company row is seeded when a tenant's store first opens (seedCompany, under
// OnOpen) and no route deletes it, so getCompany and getSummary never find it
// missing; each still answers a 404 for it rather than assume.
//
// FIELD ORDER IS LOAD-BEARING. A response is built by encoding/json, which writes
// a struct's fields in declaration order, while the engine marshals its rows with
// the same package; every model below declares its fields in ALPHABETICAL json-tag
// order so a typed answer is byte-identical to the engine's own, not merely equal
// as JSON. TestTypedReadsAreByteIdenticalToTheEngine pins that, so a field added
// out of order fails rather than drifting.
//
// NULLABILITY IS THE SCHEMA'S. A column the DDL (schema.go) leaves nullable
// arrives as JSON null, so it is a POINTER here; a NOT NULL column is a value. An
// INTEGER column is int64 and a REAL column float64, matching what the driver
// hands the engine.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// ops binds the service to the typed cap-table ops. A TypedHandler takes no
// service parameter, so the service arrives as a RECEIVER and every op is a
// method value — also the only bound form cmd/zipdoc can lift prose from.
type ops struct{ s *cloud.Service[state] }

// envelopeMessage is the human sentence in an engine envelope, for the Error()
// string an off-HTTP caller sees. A validation failure appends its list, because
// "Validation failed" alone tells a caller nothing. A body that is not an envelope
// falls back to the status text, so the error is never empty.
func envelopeMessage(status int, body []byte) string {
	var env struct {
		Message string   `json:"message"`
		Errors  []string `json:"errors"`
	}
	if json.Unmarshal(body, &env) == nil && env.Message != "" {
		if len(env.Errors) > 0 {
			return env.Message + ": " + strings.Join(env.Errors, "; ")
		}
		return env.Message
	}
	if s := http.StatusText(status); s != "" {
		return s
	}
	return "captable dispatch failed"
}

// call is the ONE response path for every typed read: resolve the tenant for a
// caller who manages it, run the engine route on that tenant's store, and decode a
// 2xx body into out. A non-2xx is the engine's answer and comes back as a
// goja.BundleErr, so the client gets the engine's bytes under the engine's status.
//
// Only a failure of the HOST itself — the engine never ran, or it answered
// something that is not the out shape — becomes cloud's own 500.
func (o ops) call(ctx context.Context, route string, params map[string]string, out any) error {
	org, err := tenant(ctx)
	if err != nil {
		return err
	}
	return o.run(ctx, org, route, params, nil, out)
}

// drop is call for an op that removes something: the removal must be the
// caller's own request (cloud.CSRF), not one a page carried with their cookie.
func (o ops) drop(ctx context.Context, route string, params map[string]string, out any) error {
	if err := cloud.CSRF(ctx); err != nil {
		return err
	}
	return o.call(ctx, route, params, out)
}

// run is the shared tail of the bodyless reads above and the body-carrying writes
// in writes.go, which resolve the tenant on their own path (a write refuses an
// oversized body between the two). It runs the engine route on the tenant's store
// and decodes the answer, so there is ONE place that turns an engine response into
// either an out value or a goja.BundleErr.
func (o ops) run(ctx context.Context, org, route string, params map[string]string, body any, out any) error {
	resp, err := o.s.State.host.Dispatch(ctx, org, goja.BaseRequest{Route: route, Params: params, Body: body})
	if err != nil {
		o.s.Log.Error("captable dispatch failed", "route", route, "err", err)
		return zip.Errorf(http.StatusInternalServerError, "captable dispatch failed")
	}
	if resp.Status/100 != 2 {
		return &goja.BundleErr{Status: resp.Status, Body: resp.Body, Msg: envelopeMessage(resp.Status, resp.Body)}
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		o.s.Log.Error("captable response decode failed", "route", route, "err", err)
		return zip.Errorf(http.StatusInternalServerError, "captable dispatch failed")
	}
	return nil
}

// ---- company ----

// captableCompany is the tenant's cap-table root record.
type captableCompany struct {
	// CreatedAt is when the company row was seeded, in unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
	// ID is the company id, which is the tenant's own org id.
	ID string `json:"id"`
	// IncorporationCountry is the ISO country the entity is incorporated in.
	IncorporationCountry string `json:"incorporationCountry"`
	// IncorporationState is the state or province of incorporation.
	IncorporationState string `json:"incorporationState"`
	// IncorporationType is the entity kind, e.g. LLC or C_CORP.
	IncorporationType string `json:"incorporationType"`
	// Name is the company's legal name.
	Name string `json:"name"`
	// PublicID is the company's shareable public identifier.
	PublicID string `json:"publicId"`
	// UpdatedAt is when the company row last changed, in unix milliseconds.
	UpdatedAt int64 `json:"updatedAt"`
}

// GetCompany returns the caller org's cap-table company record. The row is
// seeded when the tenant's store first opens, so it always exists; its name and
// incorporation details are set with PUT /v1/captable/company.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) getCompany(ctx context.Context, _ *cloud.Unit) (*captableCompany, error) {
	var out captableCompany
	if err := o.call(ctx, "company.get", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- stakeholders ----

// captableStakeholder is one holder of equity in the company — a founder,
// employee, investor or institution.
type captableStakeholder struct {
	// City is the stakeholder's city, if recorded.
	City *string `json:"city"`
	// CompanyName is the name of the company whose cap table this is.
	CompanyName string `json:"companyName"`
	// Country is the stakeholder's two-letter country code.
	Country string `json:"country"`
	// CreatedAt is when the stakeholder was added, in unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
	// CurrentRelationship is how the stakeholder relates to the company, e.g.
	// FOUNDER, INVESTOR or EMPLOYEE.
	CurrentRelationship string `json:"currentRelationship"`
	// Email is the stakeholder's email, unique within the company.
	Email string `json:"email"`
	// ID is the stakeholder id.
	ID string `json:"id"`
	// InstitutionName names the institution, when the stakeholder is one.
	InstitutionName *string `json:"institutionName"`
	// Name is the stakeholder's full name.
	Name string `json:"name"`
	// StakeholderType is INDIVIDUAL or INSTITUTION.
	StakeholderType string `json:"stakeholderType"`
	// State is the stakeholder's state or province, if recorded.
	State *string `json:"state"`
	// StreetAddress is the stakeholder's street address, if recorded.
	StreetAddress *string `json:"streetAddress"`
	// TaxID is the stakeholder's tax identifier, if recorded.
	TaxID *string `json:"taxId"`
	// Zipcode is the stakeholder's postal code, if recorded.
	Zipcode *string `json:"zipcode"`
}

// captableStakeholders is the caller org's stakeholders, newest first. The
// response is the bare array, not an envelope.
type captableStakeholders []captableStakeholder

// ListStakeholders returns the caller org's stakeholders, newest first. The
// response is a bare JSON array, not an envelope. Each row carries the holder's
// contact and address fields alongside the company's name.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) listStakeholders(ctx context.Context, _ *cloud.Unit) (*captableStakeholders, error) {
	var out captableStakeholders
	if err := o.call(ctx, "stakeholders.list", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- share classes ----

// captableShareClass is one class of stock the company has authorized.
type captableShareClass struct {
	// ClassType is COMMON or PREFERRED.
	ClassType string `json:"classType"`
	// CompanyName is the name of the company whose cap table this is.
	CompanyName string `json:"companyName"`
	// ConversionRights describes what the class converts into, e.g.
	// CONVERTS_TO_FUTURE_ROUND.
	ConversionRights string `json:"conversionRights"`
	// ID is the share class id.
	ID string `json:"id"`
	// Idx is the class's 1-based position within the company, in creation order.
	Idx int64 `json:"idx"`
	// InitialSharesAuthorized is how many shares of this class are authorized.
	InitialSharesAuthorized int64 `json:"initialSharesAuthorized"`
	// LiquidationPreferenceMultiple is the preference multiple on liquidation.
	LiquidationPreferenceMultiple float64 `json:"liquidationPreferenceMultiple"`
	// Name is the class name, e.g. "Common" or "Series A Preferred".
	Name string `json:"name"`
	// ParValue is the par value per share.
	ParValue float64 `json:"parValue"`
	// ParticipationCapMultiple caps participation on liquidation; 0 is uncapped.
	ParticipationCapMultiple float64 `json:"participationCapMultiple"`
	// Prefix is the certificate prefix, CS for common and PS for preferred.
	Prefix string `json:"prefix"`
	// PricePerShare is the issue price per share.
	PricePerShare float64 `json:"pricePerShare"`
	// Seniority is the class's rank in the liquidation order. The cap table records it; it does not compute a waterfall.
	Seniority int64 `json:"seniority"`
	// VotesPerShare is how many votes one share of this class carries.
	VotesPerShare int64 `json:"votesPerShare"`
}

// captableShareClasses is the caller org's share classes, in creation order. The
// response is the bare array, not an envelope.
type captableShareClasses []captableShareClass

// ListShareClasses returns the caller org's share classes, in creation order. A
// share class is what a certificate is issued in, and every class the company
// has authorized appears. The response is a bare JSON array, not an envelope.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) listShareClasses(ctx context.Context, _ *cloud.Unit) (*captableShareClasses, error) {
	var out captableShareClasses
	if err := o.call(ctx, "shareClasses.list", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- equity plans ----

// captableEquityPlan is an option pool: a reserve of shares set aside to grant.
type captableEquityPlan struct {
	// BoardApprovalDate is the ISO date the board approved the plan.
	BoardApprovalDate *string `json:"boardApprovalDate"`
	// Comments is free-form notes on the plan.
	Comments *string `json:"comments"`
	// CreatedAt is when the plan was recorded, in unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
	// DefaultCancellatonBehavior is what happens to cancelled grants: RETIRE,
	// RETURN_TO_POOL, HOLD_AS_CAPITAL_STOCK or DEFINED_PER_PLAN_SECURITY. The key is
	// spelled as the cap-table wire spells it.
	DefaultCancellatonBehavior string `json:"defaultCancellatonBehavior"`
	// ID is the equity plan id.
	ID string `json:"id"`
	// InitialSharesReserved is how many shares the plan reserves.
	InitialSharesReserved int64 `json:"initialSharesReserved"`
	// Name is the plan name, e.g. "2026 Stock Option Plan".
	Name string `json:"name"`
	// PlanEffectiveDate is the ISO date the plan takes effect.
	PlanEffectiveDate *string `json:"planEffectiveDate"`
	// ShareClassID is the class the reserved shares come from.
	ShareClassID string `json:"shareClassId"`
}

// captableEquityPlans is the caller org's equity plans.
type captableEquityPlans struct {
	// Data is every equity plan on the caller org's cap table, newest first.
	Data []captableEquityPlan `json:"data"`
}

// ListEquityPlans returns the caller org's equity plans, newest first. An equity
// plan is an option pool: a reserve of shares, drawn from one share class, that
// option grants are written against.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) listEquityPlans(ctx context.Context, _ *cloud.Unit) (*captableEquityPlans, error) {
	var out captableEquityPlans
	if err := o.call(ctx, "equityPlans.list", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- shares ----

// captableShare is one issued share certificate.
type captableShare struct {
	// CapitalContribution is the cash paid for the certificate, if recorded.
	CapitalContribution *float64 `json:"capitalContribution"`
	// CertificateID is the certificate number, unique within the company.
	CertificateID string `json:"certificateId"`
	// CompanyLegends are the restrictive legends printed on the certificate.
	CompanyLegends []string `json:"companyLegends"`
	// ID is the share id.
	ID string `json:"id"`
	// IssueDate is the ISO date the certificate was issued.
	IssueDate *string `json:"issueDate"`
	// PricePerShare is the price paid per share, if recorded.
	PricePerShare *float64 `json:"pricePerShare"`
	// Quantity is how many shares the certificate covers.
	Quantity int64 `json:"quantity"`
	// ShareClassID is the class the shares belong to.
	ShareClassID string `json:"shareClassId"`
	// ShareClassName is that class's name.
	ShareClassName string `json:"shareClassName"`
	// ShareClassType is that class's type, COMMON or PREFERRED.
	ShareClassType string `json:"shareClassType"`
	// StakeholderID is the holder of the certificate.
	StakeholderID string `json:"stakeholderId"`
	// StakeholderName is that holder's name.
	StakeholderName string `json:"stakeholderName"`
	// Status is ACTIVE, DRAFT, SIGNED or PENDING.
	Status string `json:"status"`
	// Vested is how many of the certificate's shares have vested today (UTC): from
	// the vesting start date, or the issue date when none was given, monthly over
	// vestingYears with nothing before the cliff. A certificate with no vesting term
	// is fully vested.
	Vested int64 `json:"vested"`
}

// captableShares is the caller org's issued share certificates.
type captableShares struct {
	// Data is every issued share certificate, newest first.
	Data []captableShare `json:"data"`
}

// ListShares returns the caller org's share certificates, newest first. Each row
// is joined to its holder and its share class, so a certificate names who holds
// it and what class it is in without a second call.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) listShares(ctx context.Context, _ *cloud.Unit) (*captableShares, error) {
	var out captableShares
	if err := o.call(ctx, "shares.list", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- options ----

// captableOption is one option grant against an equity plan.
type captableOption struct {
	// CliffYears is how many years before any of the grant vests.
	CliffYears int64 `json:"cliffYears"`
	// EquityPlanID is the plan the grant draws from.
	EquityPlanID string `json:"equityPlanId"`
	// EquityPlanName is that plan's name.
	EquityPlanName string `json:"equityPlanName"`
	// ExercisePrice is the strike price per share.
	ExercisePrice float64 `json:"exercisePrice"`
	// ExpirationDate is the ISO date the grant expires.
	ExpirationDate *string `json:"expirationDate"`
	// GrantID is the grant number, unique within the company.
	GrantID string `json:"grantId"`
	// ID is the option id.
	ID string `json:"id"`
	// IssueDate is the ISO date the grant was issued.
	IssueDate *string `json:"issueDate"`
	// Quantity is how many shares the grant covers.
	Quantity int64 `json:"quantity"`
	// StakeholderID is the grantee.
	StakeholderID string `json:"stakeholderId"`
	// StakeholderName is that grantee's name.
	StakeholderName string `json:"stakeholderName"`
	// Status is the grant's state, e.g. DRAFT, ACTIVE, EXERCISED, EXPIRED or
	// CANCELLED. Only non-terminal grants dilute the cap table.
	Status string `json:"status"`
	// Type is the grant kind: ISO, NSO or RSU.
	Type string `json:"type"`
	// Vested is how many of the grant's shares have vested today (UTC): monthly from
	// the vesting start date over vestingYears, with nothing before the cliff. A
	// grant with no vesting term is fully vested; one whose start date cannot be read
	// has vested nothing.
	Vested int64 `json:"vested"`
	// VestingYears is the total vesting period in years.
	VestingYears int64 `json:"vestingYears"`
}

// captableOptions is the caller org's option grants.
type captableOptions struct {
	// Data is every option grant, newest first.
	Data []captableOption `json:"data"`
}

// ListOptions returns the caller org's option grants, newest first. Each row is
// joined to its grantee and its equity plan. Grants that are EXERCISED, EXPIRED
// or CANCELLED are listed here but do not dilute the cap table.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) listOptions(ctx context.Context, _ *cloud.Unit) (*captableOptions, error) {
	var out captableOptions
	if err := o.call(ctx, "options.list", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- SAFEs ----

// captableSafe is one SAFE (simple agreement for future equity).
type captableSafe struct {
	// Capital is the cash the investor put in.
	Capital float64 `json:"capital"`
	// DiscountRate is the discount to the next round's price, if any.
	DiscountRate *float64 `json:"discountRate"`
	// ID is the SAFE id.
	ID string `json:"id"`
	// IssueDate is the ISO date the SAFE was signed.
	IssueDate *string `json:"issueDate"`
	// MFN is true when the SAFE carries a most-favoured-nation clause.
	MFN bool `json:"mfn"`
	// ProRata is true when the SAFE carries pro-rata rights.
	ProRata bool `json:"proRata"`
	// PublicID is the SAFE's shareable identifier, unique within the company.
	PublicID string `json:"publicId"`
	// StakeholderID is the investor.
	StakeholderID string `json:"stakeholderId"`
	// StakeholderName is that investor's name.
	StakeholderName string `json:"stakeholderName"`
	// Status is the SAFE's state, e.g. DRAFT or ACTIVE.
	Status string `json:"status"`
	// Type is POST_MONEY or PRE_MONEY.
	Type string `json:"type"`
	// ValuationCap is the valuation cap, if any.
	ValuationCap *float64 `json:"valuationCap"`
}

// captableSafes is the caller org's SAFEs.
type captableSafes struct {
	// Data is every SAFE, newest first.
	Data []captableSafe `json:"data"`
}

// ListSafes returns the caller org's SAFEs, newest first. A SAFE is a simple
// agreement for future equity: its capital sits OUTSIDE issued equity until it
// converts, so it is not part of the share counts.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) listSafes(ctx context.Context, _ *cloud.Unit) (*captableSafes, error) {
	var out captableSafes
	if err := o.call(ctx, "safes.list", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- convertible notes ----

// captableNote is one convertible note.
type captableNote struct {
	// Capital is the principal the investor lent.
	Capital float64 `json:"capital"`
	// ConversionCap is the valuation cap on conversion, if any.
	ConversionCap *float64 `json:"conversionCap"`
	// DiscountRate is the discount to the next round's price, if any.
	DiscountRate *float64 `json:"discountRate"`
	// ID is the note id.
	ID string `json:"id"`
	// InterestRate is the annual interest rate, if any.
	InterestRate *float64 `json:"interestRate"`
	// IssueDate is the ISO date the note was signed.
	IssueDate *string `json:"issueDate"`
	// PublicID is the note's shareable identifier, unique within the company.
	PublicID string `json:"publicId"`
	// StakeholderID is the investor.
	StakeholderID string `json:"stakeholderId"`
	// StakeholderName is that investor's name.
	StakeholderName string `json:"stakeholderName"`
	// Status is the note's state, e.g. DRAFT or ACTIVE.
	Status string `json:"status"`
	// Type is the instrument kind, e.g. NOTE.
	Type string `json:"type"`
}

// captableNotes is the caller org's convertible notes.
type captableNotes struct {
	// Data is every convertible note, newest first.
	Data []captableNote `json:"data"`
}

// ListConvertibles returns the caller org's convertible notes, newest first. A
// note's principal sits OUTSIDE issued equity until it converts, so it is not
// part of the share counts.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) listConvertibles(ctx context.Context, _ *cloud.Unit) (*captableNotes, error) {
	var out captableNotes
	if err := o.call(ctx, "convertibles.list", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- rounds ----

// captableRound is one fundraising round.
type captableRound struct {
	// CloseDate is the ISO date the round closed, once it has.
	CloseDate *string `json:"closeDate"`
	// CreatedAt is when the round was recorded, in unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
	// ID is the round id.
	ID string `json:"id"`
	// Name is the round name, e.g. "Series A".
	Name string `json:"name"`
	// PreMoneyValuation is the pre-money valuation, for a priced round.
	PreMoneyValuation *float64 `json:"preMoneyValuation"`
	// PricePerShare is the price per share, for a priced round.
	PricePerShare *float64 `json:"pricePerShare"`
	// RaisedAmount is how much has been invested so far.
	RaisedAmount float64 `json:"raisedAmount"`
	// RoundType is PRICED, SAFE, CONVERTIBLE or CONVERTIBLE_NOTE.
	RoundType string `json:"roundType"`
	// ShareClassID is the class a priced round issues into.
	ShareClassID *string `json:"shareClassId"`
	// Status is OPEN or CLOSED.
	Status string `json:"status"`
	// TargetAmount is how much the round set out to raise.
	TargetAmount float64 `json:"targetAmount"`
}

// captableRounds is the caller org's fundraising rounds.
type captableRounds struct {
	// Data is every round, newest first.
	Data []captableRound `json:"data"`
}

// ListRounds returns the caller org's fundraising rounds, newest first. A round
// groups a fundraising event; a PRICED round also carries the share class and
// price per share it issues at.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) listRounds(ctx context.Context, _ *cloud.Unit) (*captableRounds, error) {
	var out captableRounds
	if err := o.call(ctx, "rounds.list", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- one round, with its cheques ----

// roundRef addresses one of the caller org's rounds.
type roundRef struct {
	// ID is the round to read. It is the path segment: the URL is the addressing
	// authority, and the org it is resolved in comes from the caller's principal,
	// so an id from another tenant is simply not found.
	ID string `json:"id"`
}

// captableRoundInvestment is one cheque into a round, as the round detail carries
// it. It is a NARROWER row than the flat investment list's: the round is already known from
// the URL, so it names no roundId or shareClassId, and it does carry the comment
// recorded with the cheque.
type captableRoundInvestment struct {
	// Amount is the cash invested.
	Amount float64 `json:"amount"`
	// Comments is the note recorded with the cheque, if any.
	Comments *string `json:"comments"`
	// Date is the ISO date of the investment.
	Date *string `json:"date"`
	// ID is the investment id.
	ID string `json:"id"`
	// Shares is how many shares the investment bought; 0 when the round issues no
	// equity at the time of investment.
	Shares int64 `json:"shares"`
	// StakeholderID is the investor.
	StakeholderID string `json:"stakeholderId"`
	// StakeholderName is that investor's name.
	StakeholderName string `json:"stakeholderName"`
}

// captableConversion is what one SAFE or convertible note would convert into at a
// priced round's price.
type captableConversion struct {
	// Capital is the money converting: a SAFE's purchase amount or a note's
	// principal.
	Capital float64 `json:"capital"`
	// Instrument is SAFE or NOTE.
	Instrument string `json:"instrument"`
	// Interest is the simple interest a note has earned by the day the round closed
	// (today while it is open), to the cent; 0 for a SAFE. It converts with the
	// principal.
	Interest float64 `json:"interest"`
	// PublicID is the SAFE's or note's own number.
	PublicID string `json:"publicId"`
	// Shares is the whole shares it converts into, rounded down.
	Shares int64 `json:"shares"`
	// StakeholderID is the investor.
	StakeholderID string `json:"stakeholderId"`
	// StakeholderName is that investor's name.
	StakeholderName string `json:"stakeholderName"`
}

// captableRoundDetail is one round and every cheque written into it.
type captableRoundDetail struct {
	// Conversions is what the company's ACTIVE SAFEs and convertible notes would
	// convert into at this round's price per share, in the order they were issued;
	// empty unless the round is PRICED. Each converts at the best price its terms
	// give: the round price, its discount price, or its valuation cap measured
	// against the shares in the company before the round (issued, granted and the
	// available pool) — and for a post-money SAFE cap, against that count plus every
	// converting security. Nothing is issued by this answer.
	Conversions []captableConversion `json:"conversions"`
	// Investments is every investment into this round, oldest first.
	Investments []captableRoundInvestment `json:"investments"`
	// Round is the round's own terms — name, type, valuation, target and status —
	// as against the investments beside it.
	Round captableRound `json:"round"`
}

// GetRound returns one of the caller org's fundraising rounds together with every
// investment written into it, oldest first, and — for a priced round — what the
// company's SAFEs and notes would convert into at its price. A round id that does not exist in the
// caller's org is not found — including one that exists in another tenant, since
// the org comes from the caller's principal and is part of the lookup.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) getRound(ctx context.Context, in *roundRef) (*captableRoundDetail, error) {
	var out captableRoundDetail
	if err := o.call(ctx, "rounds.get", map[string]string{"id": in.ID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- investments ----

// captableInvestment is one investor's cheque into a round.
type captableInvestment struct {
	// Amount is the cash invested.
	Amount float64 `json:"amount"`
	// Date is the ISO date of the investment.
	Date *string `json:"date"`
	// ID is the investment id.
	ID string `json:"id"`
	// RoundID is the round the cheque went into.
	RoundID string `json:"roundId"`
	// ShareClassID is the class shares were issued in, for a priced round.
	ShareClassID *string `json:"shareClassId"`
	// Shares is how many shares the investment bought; 0 when the round issues
	// no equity at the time of investment.
	Shares int64 `json:"shares"`
	// StakeholderID is the investor.
	StakeholderID string `json:"stakeholderId"`
	// StakeholderName is that investor's name.
	StakeholderName string `json:"stakeholderName"`
}

// captableInvestments is the caller org's investments across every round.
type captableInvestments struct {
	// Data is every investment across every round, newest first.
	Data []captableInvestment `json:"data"`
}

// ListInvestments returns the caller org's investments, newest first. It spans
// every round, so it is the flat list of cheques written into the company,
// each naming its investor and the round it went into.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) listInvestments(ctx context.Context, _ *cloud.Unit) (*captableInvestments, error) {
	var out captableInvestments
	if err := o.call(ctx, "rounds.investments.list", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- the computed cap table ----

// captableSummaryCompany names the company the summary is computed for.
type captableSummaryCompany struct {
	// ID is the company id, which is the tenant's own org id.
	ID string `json:"id"`
	// Name is the company's legal name.
	Name string `json:"name"`
}

// captableTotals is the company-wide share count.
type captableTotals struct {
	// AvailableOptions is what the equity plans can still grant: each plan's
	// reserve less its grants that are DRAFT, ACTIVE or EXERCISED, and less its
	// EXPIRED or CANCELLED grants too unless the plan returns cancelled grants to
	// the pool (RETURN_TO_POOL). It is not part of fullyDilutedShares.
	AvailableOptions int64 `json:"availableOptions"`
	// ExercisedOptions is the shares of grants marked EXERCISED. They are no longer
	// in grantedOptions; the shares they became are in outstandingShares once a
	// certificate is issued for them.
	ExercisedOptions int64 `json:"exercisedOptions"`
	// FullyDilutedShares is outstandingShares plus grantedOptions. It counts what is
	// issued and what is granted; the unissued pool (availableOptions) and the
	// capital on unconverted SAFEs and notes are not in it.
	FullyDilutedShares int64 `json:"fullyDilutedShares"`
	// GrantedOptions is the shares under non-terminal option grants — grants that
	// are EXERCISED, EXPIRED or CANCELLED are excluded, so nothing double-counts.
	GrantedOptions int64 `json:"grantedOptions"`
	// OutstandingShares is the sum of every share certificate on the table, whatever
	// its status; delete a certificate to take it off.
	OutstandingShares int64 `json:"outstandingShares"`
	// ReservedOptions is the shares the equity plans set aside.
	ReservedOptions int64 `json:"reservedOptions"`
	// ShareClasses is how many share classes the company has authorized.
	ShareClasses int64 `json:"shareClasses"`
	// Stakeholders is how many stakeholders the company has.
	Stakeholders int64 `json:"stakeholders"`
}

// captableHolding is one stakeholder's position on a fully-diluted basis.
type captableHolding struct {
	// FullyDiluted is shares plus options.
	FullyDiluted int64 `json:"fullyDiluted"`
	// Name is the stakeholder's name.
	Name string `json:"name"`
	// Options is the shares under this stakeholder's non-terminal option grants.
	Options int64 `json:"options"`
	// OwnershipPct is fullyDiluted as a percentage of the company's
	// fullyDilutedShares, to two decimals. The holders' percentages are shared out by
	// the largest remainder, so they add to exactly 100.00; 0 when nothing is issued.
	OwnershipPct float64 `json:"ownershipPct"`
	// Shares is the shares this stakeholder holds by certificate.
	Shares int64 `json:"shares"`
	// StakeholderID addresses the stakeholder these totals are for.
	StakeholderID string `json:"stakeholderId"`
}

// captableClassHolding is one share class's authorized-versus-issued position.
type captableClassHolding struct {
	// Authorized is how many shares of the class are authorized.
	Authorized int64 `json:"authorized"`
	// ClassType is COMMON or PREFERRED.
	ClassType string `json:"classType"`
	// Issued is how many shares of the class have been issued.
	Issued int64 `json:"issued"`
	// Name is the class name.
	Name string `json:"name"`
	// OwnershipPct is issued as a percentage of the company's outstandingShares, to
	// two decimals. The classes' percentages add to exactly 100.00, shared out by the
	// largest remainder; 0 when nothing is issued.
	OwnershipPct float64 `json:"ownershipPct"`
	// ShareClassID addresses the class this position is for.
	ShareClassID string `json:"shareClassId"`
}

// captableInstrumentTotal is a count of convertible instruments and the capital
// they carry.
type captableInstrumentTotal struct {
	// Capital is the total capital across those instruments.
	Capital float64 `json:"capital"`
	// Count is how many instruments there are.
	Count int64 `json:"count"`
}

// captableConvertibles is the capital raised on instruments that have not yet
// converted into equity, so it is NOT part of the share counts above.
type captableConvertibles struct {
	// Notes is the convertible notes total.
	Notes captableInstrumentTotal `json:"notes"`
	// Safes is the SAFEs total.
	Safes captableInstrumentTotal `json:"safes"`
}

// captableRoundTotals is the fundraising rollup.
type captableRoundTotals struct {
	// Count is how many rounds the company has recorded.
	Count int64 `json:"count"`
	// TotalRaised is the sum of every round's raised amount.
	TotalRaised float64 `json:"totalRaised"`
}

// captableSummary is the computed cap table: who owns what, on a fully-diluted
// basis, plus the capital sitting on unconverted instruments.
type captableSummary struct {
	// ByShareClass is each share class's authorized-versus-issued position, in
	// class creation order.
	ByShareClass []captableClassHolding `json:"byShareClass"`
	// ByStakeholder is each stakeholder's position, largest holding first.
	ByStakeholder []captableHolding `json:"byStakeholder"`
	// Company names the company the cap table is computed for.
	Company captableSummaryCompany `json:"company"`
	// Convertibles is the capital on SAFEs and notes that have not converted.
	Convertibles captableConvertibles `json:"convertibles"`
	// Rounds is the fundraising rollup.
	Rounds captableRoundTotals `json:"rounds"`
	// Totals is the company-wide share count.
	Totals captableTotals `json:"totals"`
}

// GetSummary computes the caller org's cap table. It answers who owns what on a
// fully-diluted basis: outstanding shares, granted options, per-stakeholder
// ownership percentages, each share class's authorized versus issued position,
// and the capital sitting on SAFEs and convertible notes that have not yet
// converted. Only non-terminal option grants dilute — EXERCISED, EXPIRED and
// CANCELLED grants are excluded, so equity issued through an exercised option is
// never counted twice.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) getSummary(ctx context.Context, _ *cloud.Unit) (*captableSummary, error) {
	var out captableSummary
	if err := o.call(ctx, "captable", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- the ledger ----

// captableLedgerHolder names one side of a ledger entry.
type captableLedgerHolder struct {
	// Name is the holder's name now, or the name recorded with the event once the
	// stakeholder has been deleted.
	Name string `json:"name"`
	// StakeholderID is the holder.
	StakeholderID string `json:"stakeholderId"`
}

// captableLedgerEntry is one thing that happened to the company's securities.
type captableLedgerEntry struct {
	// Amount is the money the entry carries: the capital of a SAFE or a note, or the
	// cheque of an investment. Null for shares and options.
	Amount *float64 `json:"amount"`
	// Date is when it happened: the issue date of an issuance, the date given to a
	// transfer (today when none was), the day a row was deleted for a cancellation.
	Date string `json:"date"`
	// From is who gave the securities up: the transferor of a transfer, the holder a
	// cancellation took them from. Null for an issuance.
	From *captableLedgerHolder `json:"from"`
	// ID identifies the entry. An issuance carries the id of the row that records it
	// (the certificate, grant, SAFE, note or investment), so it is the id a list
	// returns; a transfer and a cancellation carry the id of their own record.
	ID string `json:"id"`
	// Instrument is what the entry is about: SHARES, OPTION, SAFE, NOTE or
	// INVESTMENT.
	Instrument string `json:"instrument"`
	// Kind is ISSUANCE, TRANSFER or CANCELLATION.
	Kind string `json:"kind"`
	// Price is the price per share: what a certificate was issued or moved at, an
	// option's exercise price, a priced round's price for an investment. Null where
	// none was recorded, and always null for a SAFE or a note.
	Price *float64 `json:"price"`
	// Quantity is the number of shares or options the entry moves. It is 0 for a
	// SAFE, a note and an investment, which carry money in amount: the shares a
	// priced investment bought are the SHARES issuance of the certificate it issued.
	Quantity int64 `json:"quantity"`
	// Ref is the instrument's own number: the certificate id, the grant id, the
	// SAFE's or note's public id, or the id of the round an investment went into. A
	// transfer's ref is the certificate the shares landed on.
	Ref string `json:"ref"`
	// ShareClassID is the share class, when the entry has one. An option's class is
	// its plan's; a SAFE or a note has none.
	ShareClassID *string `json:"shareClassId"`
	// ShareClassName is that class's name.
	ShareClassName *string `json:"shareClassName"`
	// To is who received the securities: the holder of an issuance, the recipient of
	// a transfer. Null for a cancellation.
	To *captableLedgerHolder `json:"to"`
}

// captableLedger is the company's ledger.
type captableLedger struct {
	// Data is every entry, oldest first: by date, then issuances before transfers
	// before cancellations, then in the order they were recorded.
	Data []captableLedgerEntry `json:"data"`
}

// ResponseHeaders keeps every proxy and browser from holding a ledger: it is read
// afresh from the rows on each call and is never served from a cache.
func (captableLedger) ResponseHeaders() map[string]string {
	return map[string]string{"Cache-Control": "no-store"}
}

// GetLedger returns the caller org's ledger: the chronological, append-only record
// of what happened to its securities, oldest first. Each entry is an ISSUANCE (a
// share certificate, option grant, SAFE, convertible note or investment was
// recorded), a TRANSFER (shares moved from one holder to another, from
// POST /v1/captable/shares/transfer) or a CANCELLATION (a certificate, grant, SAFE
// or note was deleted). A deleted row's issuance stays on the ledger beside its
// cancellation, so deleting never erases history.
//
// Replaying the SHARES entries — an issuance adds its quantity to its holder, a
// transfer moves it, a cancellation removes it — gives each holder's certificates
// as the summary counts them. A SAFE, a note and an investment carry money in
// amount and a quantity of 0.
//
// The ledger is derived from this company's own rows and recorded transfers on
// every call and is never cached. Nothing here is wired to a chain: it records
// what was entered in this cap table, not what an on-chain registry holds.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) getLedger(ctx context.Context, _ *cloud.Unit) (*captableLedger, error) {
	var out captableLedger
	if err := o.call(ctx, "ledger", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- the deletes ----
//
// A DELETE addresses what it removes with its URL and carries no request body
// (zip's hasBody rule, which the document and every generated client read too), so
// each op below takes exactly the one path segment its route matched on. That is
// also why they are typed while the creates are not: there is no body to coerce.
//
// Every one answers {"success":true}, and refuses through goja.BundleErr — 404
// {success,message} for an id this org does not hold, and for a stakeholder also
// 400 {success,message,errors} when the holder still holds a security.

// captableDeleted is the answer to a successful delete.
type captableDeleted struct {
	// Success is true when the row was removed.
	Success bool `json:"success"`
}

// stakeholderRef addresses one of the caller org's stakeholders.
type stakeholderRef struct {
	// ID is the stakeholder to delete.
	ID string `json:"id"`
}

// DeleteStakeholder removes one of the caller org's stakeholders. It REFUSES to
// orphan issued equity: a holder that still holds share certificates, option
// grants, SAFEs, convertible notes or investments cannot be deleted, and answers
// 400 saying so — transfer or delete the holdings first. An id this org does not
// hold is not found.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) deleteStakeholder(ctx context.Context, in *stakeholderRef) (*captableDeleted, error) {
	var out captableDeleted
	if err := o.drop(ctx, "stakeholders.delete", map[string]string{"id": in.ID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// shareRef addresses one of the caller org's share certificates.
type shareRef struct {
	// ID is the share certificate to delete.
	ID string `json:"id"`
}

// DeleteShare removes one of the caller org's share certificates, taking its
// shares out of the cap table's outstanding and fully-diluted counts. The ledger
// keeps the certificate's issuance and records a cancellation beside it. An id this
// org does not hold is not found.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) deleteShare(ctx context.Context, in *shareRef) (*captableDeleted, error) {
	var out captableDeleted
	if err := o.drop(ctx, "shares.delete", map[string]string{"id": in.ID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// optionRef addresses one of the caller org's option grants.
type optionRef struct {
	// ID is the option grant to delete.
	ID string `json:"id"`
}

// DeleteOption removes one of the caller org's option grants, taking its shares
// out of the cap table's granted-options and fully-diluted counts. The ledger keeps
// the grant's issuance and records a cancellation beside it. An id this org does
// not hold is not found.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) deleteOption(ctx context.Context, in *optionRef) (*captableDeleted, error) {
	var out captableDeleted
	if err := o.drop(ctx, "options.delete", map[string]string{"id": in.ID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// safeRef addresses one of the caller org's SAFEs.
type safeRef struct {
	// ID is the SAFE to delete.
	ID string `json:"id"`
}

// DeleteSafe removes one of the caller org's SAFEs, taking its capital out of the
// cap table's unconverted-instrument totals. The ledger keeps the SAFE's issuance
// and records a cancellation beside it. An id this org does not hold is not found.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) deleteSafe(ctx context.Context, in *safeRef) (*captableDeleted, error) {
	var out captableDeleted
	if err := o.drop(ctx, "safes.delete", map[string]string{"id": in.ID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// noteRef addresses one of the caller org's convertible notes.
type noteRef struct {
	// ID is the convertible note to delete.
	ID string `json:"id"`
}

// DeleteConvertible removes one of the caller org's convertible notes, taking its
// principal out of the cap table's unconverted-instrument totals. The ledger keeps
// the note's issuance and records a cancellation beside it. An id this org does not
// hold is not found.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) deleteConvertible(ctx context.Context, in *noteRef) (*captableDeleted, error) {
	var out captableDeleted
	if err := o.drop(ctx, "convertibles.delete", map[string]string{"id": in.ID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// The ops above are REGISTERED in captable.go's routes(), beside the one raw
// route, so one function shows the whole /v1/captable table and whether each route
// is typed. cmd/zipdoc resolves a group's prefix by finding its assignment
// in the SAME file as the registration, which is the other reason the whole table
// lives there.
