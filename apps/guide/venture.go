package guide

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	iampeer "hanzo.ai/cloud/client/iam"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/kube"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// ventureSlugRE validates a venture handle within a studio portfolio.
var ventureSlugRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// VentureSetupState records the idempotent setup checkpoints for a venture so an
// interrupted or repeated launch resumes without duplicating its organization,
// playbook, budget, or team.
type VentureSetupState struct {
	// OrgProvisioned is true once the venture's isolated organization store has been opened.
	OrgProvisioned bool `json:"orgProvisioned"`
	// PlaybookEnrolled is true once the versioned curriculum has been persisted in the venture's store.
	PlaybookEnrolled bool `json:"playbookEnrolled"`
	// BudgetAllocated is true once the initial micro-USD budget has been committed, preventing duplicate allocation.
	BudgetAllocated bool `json:"budgetAllocated"`
	// TeamSeeded is true once the venture's team roster has been enrolled.
	TeamSeeded bool `json:"teamSeeded"`
	// Members lists the subjects seated on this venture. A subject is a person as the identity boundary attests them: an IAM `sub` for a person's token, `<owner>/<name>` for an API key, matched exactly.
	Members []string `json:"members,omitempty"`
	// RevokedMembers lists the subjects whose seat on this venture was revoked; a revoked subject holds no seat whatever role the record gives it.
	RevokedMembers []string `json:"revokedMembers,omitempty"`
	// RevokedBy names, for each revocation a sponsor or owner made, the subject who made it. A revocation it does not name was made by the studio's admin, or before revokers were recorded, and only the admin clears it.
	RevokedBy map[string]string `json:"revokedBy,omitempty"`
}

// VentureRecord is one venture in a studio organization's portfolio, combining
// its thesis, governance, budget, and setup checkpoints with its live checklist
// progress read from the venture's own store.
type VentureRecord struct {
	// Slug is the venture's unique handle inside the studio portfolio.
	Slug string `json:"slug"`
	// VentureOrg is the org store this venture was kept in before ventureStore
	// moved it into its studio's namespace; empty once moved, and for every
	// venture created since.
	VentureOrg string `json:"-"`
	// StudioOrg is the parent studio organization operating the portfolio.
	StudioOrg string `json:"studioOrg"`
	// Title is the human-readable name of the venture.
	Title string `json:"title"`
	// Thesis is the falsifiable venture hypothesis being tested before entity formation.
	Thesis string `json:"thesis"`
	// Sponsor is the subject of the studio partner sponsoring the venture; it holds a seat and manages seats.
	Sponsor string `json:"sponsor,omitempty"`
	// Owner is the subject of the venture lead accountable for executing the playbook; it holds a seat and manages seats.
	Owner string `json:"owner,omitempty"`
	// Stage is the venture's position in the studio funnel: intake, discovery, validation, formation, or scaling.
	Stage string `json:"stage"`
	// Status is the venture's operating state: active, paused, forming, formed, or offboarded.
	Status string `json:"status"`
	// Imported is true when the venture was imported into the studio rather than started from scratch.
	Imported bool `json:"imported"`
	// PlaybookVersion is the version string of the Guide curriculum enrolled for this venture.
	PlaybookVersion string `json:"playbookVersion"`
	// InitialBudgetMicroUSD is the initial venture budget in integer micro-USD, allocated at creation.
	InitialBudgetMicroUSD int64 `json:"initialBudgetMicroUSD"`
	// SpendMicroUSD is the cumulative spend recorded against this venture in integer micro-USD.
	SpendMicroUSD int64 `json:"spendMicroUSD"`
	// PendingDecisions is how many research decisions, role proposals, or external actions await human approval.
	PendingDecisions int `json:"pendingDecisions"`
	// FailedRuns is how many specialist or automation runs have failed and await retry or review.
	FailedRuns int `json:"failedRuns"`
	// Evidence lists the source citations and evidence URIs attached to the venture.
	Evidence []string `json:"evidence"`
	// LatestEvidence is the most recently recorded evidence citation or URI for this venture.
	LatestEvidence string `json:"latestEvidence,omitempty"`
	// FormationID is the legal entity formation identifier from /v1/company once the venture advances to formation.
	FormationID string `json:"formationId,omitempty"`
	// Members lists the teammate subjects explicitly assigned access to this venture.
	Members []string `json:"members,omitempty"`
	// Setup holds the idempotent setup operation checkpoints for this venture.
	Setup VentureSetupState `json:"setup"`
	// Progress is the venture's live checklist completion read from its own store.
	Progress progressView `json:"progress"`
	// Templates are the shared studio templates from the playbook visible in this venture.
	Templates []Page `json:"templates,omitempty"`
	// Resumed is true when a repeated or interrupted create call resumed an existing venture without duplicating budget or team.
	Resumed bool `json:"resumed,omitempty"`
	// CreatedAt is when the venture was first registered in the portfolio, as Unix seconds.
	CreatedAt int64 `json:"createdAt"`
	// UpdatedAt is when the venture record was last updated, as Unix seconds.
	UpdatedAt int64 `json:"updatedAt"`
}

// createVentureIn is the request body for POST /v1/guide/ventures.
type createVentureIn struct {
	// Slug is the venture's unique handle inside the studio portfolio (e.g. "vet-clinic-scheduling").
	Slug string `json:"slug"`
	// Title is the human-readable name of the venture.
	Title string `json:"title"`
	// Thesis is the falsifiable venture hypothesis to test before entity formation.
	Thesis string `json:"thesis,omitempty"`
	// Sponsor is the subject of the studio partner sponsoring the venture. Set at creation only; a resume never changes it.
	Sponsor string `json:"sponsor,omitempty"`
	// Owner is the subject of the venture lead driving the venture. Set at creation only; a resume never changes it.
	Owner string `json:"owner,omitempty"`
	// InitialBudgetMicroUSD is the initial budget allocated to the venture in integer micro-USD.
	InitialBudgetMicroUSD int64 `json:"initialBudgetMicroUSD,omitempty"`
	// Evidence lists initial source citations or evidence URIs for the venture.
	Evidence []string `json:"evidence,omitempty"`
	// Playbook selects a brand playbook name (such as "venture") or supplies a raw YAML/JSON curriculum document; empty defaults to "venture".
	Playbook string `json:"playbook,omitempty"`
	// Stage sets the initial studio funnel stage (intake, discovery, validation, formation, scaling); defaults to "intake".
	Stage string `json:"stage,omitempty"`
	// Imported marks whether this venture is being imported from an existing workspace.
	Imported bool `json:"imported,omitempty"`
	// TeamSeeded marks whether the venture's initial agent roster has been seeded.
	TeamSeeded bool `json:"teamSeeded,omitempty"`
	// Members optionally seats initial subjects on this venture. Set at creation only; seats change afterwards through assign_member and revoke_member.
	Members []string `json:"members,omitempty"`
}

// ventureRef addresses a single venture by its slug in the URL path.
type ventureRef struct {
	// Slug is the venture's unique handle in the studio portfolio, from the path.
	Slug string `json:"slug"`
}

// ventureList is the response shape for GET /v1/guide/ventures.
type ventureList struct {
	// Ventures are the studio organization's ventures in creation order, each with live progress.
	Ventures []VentureRecord `json:"ventures"`
}

// ventureLifecycleIn is the request body for POST /v1/guide/ventures/:slug/lifecycle.
type ventureLifecycleIn struct {
	// Slug is the venture handle from the URL path.
	Slug string `json:"slug"`
	// Action is the lifecycle operation to perform: pause, resume, advance, form, export, sync, offboard, assign_member, or revoke_member.
	Action string `json:"action"`
	// Stage optionally updates the venture's funnel stage (intake, discovery, validation, formation, scaling).
	Stage string `json:"stage,omitempty"`
	// SpendMicroUSD optionally adds or updates recorded venture spend in integer micro-USD.
	SpendMicroUSD *int64 `json:"spendMicroUSD,omitempty"`
	// PendingDecisions optionally updates the count of decisions waiting on human review.
	PendingDecisions *int `json:"pendingDecisions,omitempty"`
	// FailedRuns optionally updates the count of failed runs requiring attention.
	FailedRuns *int `json:"failedRuns,omitempty"`
	// LatestEvidence optionally records a new evidence citation or URI on the venture.
	LatestEvidence string `json:"latestEvidence,omitempty"`
	// FormationID optionally records the /v1/company formation identifier when action is "form".
	FormationID string `json:"formationId,omitempty"`
	// TeamSeeded optionally marks the venture's agent roster checkpoint complete.
	TeamSeeded *bool `json:"teamSeeded,omitempty"`
	// Member names the teammate subject to assign or revoke when action is "assign_member" or "revoke_member".
	Member string `json:"member,omitempty"`
}

// ventureExportBundle is the portable snapshot emitted when a venture lifecycle action is "export".
type ventureExportBundle struct {
	// PlaybookVersion is the enrolled curriculum version at export time.
	PlaybookVersion string `json:"playbookVersion"`
	// Steps are the venture's checklist steps with their recorded states at export time.
	Steps []stepView `json:"steps"`
	// Actions are the Business AI action ledger rows recorded inside the venture's isolated store.
	Actions []ActionRecord `json:"actions"`
}

// ventureLifecycleOut is the response shape for POST /v1/guide/ventures/:slug/lifecycle.
type ventureLifecycleOut struct {
	// Venture is the updated venture record after the lifecycle operation.
	Venture VentureRecord `json:"venture"`
	// Export is populated when action is "export", carrying the portable snapshot of the venture's checklist and action ledger.
	Export *ventureExportBundle `json:"export,omitempty"`
}

// portfolioView is the studio-wide portfolio operations summary returned by GET /v1/guide/portfolio.
type portfolioView struct {
	// StudioOrg is the studio organization whose portfolio is summarized.
	StudioOrg string `json:"studioOrg"`
	// TotalVentures is how many ventures in the studio portfolio the caller holds a seat on.
	TotalVentures int `json:"totalVentures"`
	// ActiveVentures is how many ventures are currently in active execution.
	ActiveVentures int `json:"activeVentures"`
	// PausedVentures is how many ventures are currently paused.
	PausedVentures int `json:"pausedVentures"`
	// FormedVentures is how many ventures have advanced to legal entity formation.
	FormedVentures int `json:"formedVentures"`
	// OffboardedVentures is how many ventures have been offboarded from the studio.
	OffboardedVentures int `json:"offboardedVentures"`
	// TotalBudgetMicroUSD is the sum of initial budgets allocated across all ventures in integer micro-USD.
	TotalBudgetMicroUSD int64 `json:"totalBudgetMicroUSD"`
	// TotalSpendMicroUSD is the cumulative spend across all ventures in integer micro-USD.
	TotalSpendMicroUSD int64 `json:"totalSpendMicroUSD"`
	// PendingDecisions is the total count of decisions, role proposals, and external actions waiting on people across the portfolio.
	PendingDecisions int `json:"pendingDecisions"`
	// FailedRuns is the total count of failed runs across all ventures in the portfolio.
	FailedRuns int `json:"failedRuns"`
	// Ventures is the per-venture operational rollup ordered by creation time.
	Ventures []VentureRecord `json:"ventures"`
}

// CreateVenture creates or imports a venture under the caller studio's portfolio,
// captures its thesis, sponsor, owner, initial budget and seed evidence, and
// enrolls its isolated venture organization in a versioned Guide playbook
// (defaulting to venture). Repeated or interrupted calls with the same slug
// resume idempotently without duplicating the venture, its team checkpoint, or
// its initial budget; resuming takes a seat on the venture, else 403, and never
// changes its sponsor, owner or seats.
func (o ops) createVenture(ctx context.Context, in *createVentureIn) (*VentureRecord, error) {
	studioOrg, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	slug := strings.TrimSpace(in.Slug)
	if !ventureSlugRE.MatchString(slug) {
		return nil, zip.ErrBadRequest("slug is required and must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
	}
	if in.InitialBudgetMicroUSD < 0 {
		return nil, zip.ErrBadRequest("initialBudgetMicroUSD cannot be negative")
	}
	studioStore, err := storeFor(o.s.State.stores, studioOrg)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide studio store: %v", err)
	}

	existing, exists, err := studioStore.GetVenture(ctx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide get venture: %v", err)
	}
	if exists && !seatedOn(ctx, existing) {
		return nil, errUnseated()
	}

	bp, rawPlaybook, err := resolvePlaybookChoice(in.Playbook)
	if err != nil {
		return nil, zip.ErrUnprocessable(err.Error())
	}

	now := time.Now().Unix()
	rec := existing
	if !exists {
		title := strings.TrimSpace(in.Title)
		if title == "" {
			title = slug
		}
		ev := mergeEvidence(nil, in.Evidence)
		latest := ""
		if len(ev) > 0 {
			latest = ev[len(ev)-1]
		}
		members := mergeEvidence(nil, in.Members)
		rec = VentureRecord{
			Slug:                  slug,
			StudioOrg:             studioOrg,
			Title:                 title,
			Thesis:                strings.TrimSpace(in.Thesis),
			Sponsor:               strings.TrimSpace(in.Sponsor),
			Owner:                 strings.TrimSpace(in.Owner),
			Stage:                 normalizeVentureStage(in.Stage),
			Status:                "active",
			Imported:              in.Imported,
			PlaybookVersion:       bp.Version,
			InitialBudgetMicroUSD: in.InitialBudgetMicroUSD,
			Evidence:              ev,
			LatestEvidence:        latest,
			Members:               members,
			Setup: VentureSetupState{
				BudgetAllocated: in.InitialBudgetMicroUSD > 0,
				TeamSeeded:      in.TeamSeeded,
				Members:         members,
			},
			CreatedAt: now,
			UpdatedAt: now,
		}
	}

	// Provision the isolated venture store and enroll the playbook if not already enrolled.
	ventureStore, err := o.ventureStore(ctx, studioStore, studioOrg, &rec, time.Now().Add(iamBudget))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide venture store: %v", err)
	}
	// The record is written as it stands when the write begins: a venture another
	// create made meanwhile is resumed, under the caller's seat on it, and only a
	// caller the write admits enrolls a playbook.
	resumed := false
	rec, err = studioStore.WriteVenture(ctx, slug, func(v *VentureRecord, ok bool) error {
		resumed = ok
		if !ok {
			*v = rec
		} else {
			if !seatedOn(ctx, *v) {
				return errUnseated()
			}
			if t := strings.TrimSpace(in.Title); t != "" {
				v.Title = t
			}
			if th := strings.TrimSpace(in.Thesis); th != "" {
				v.Thesis = th
			}
			if stg := strings.TrimSpace(in.Stage); stg != "" {
				v.Stage = normalizeVentureStage(stg)
			}
			if !v.Setup.BudgetAllocated && in.InitialBudgetMicroUSD > 0 {
				v.InitialBudgetMicroUSD = in.InitialBudgetMicroUSD
				v.Setup.BudgetAllocated = true
			}
			if in.TeamSeeded {
				v.Setup.TeamSeeded = true
			}
			v.Evidence = mergeEvidence(v.Evidence, in.Evidence)
			if len(v.Evidence) > 0 {
				v.LatestEvidence = v.Evidence[len(v.Evidence)-1]
			}
			v.UpdatedAt = now
		}
		v.Setup.OrgProvisioned = true
		// A venture whose old store has not moved yet keeps the playbook it
		// enrolled there; one enrolled here now would be newer and win the move.
		if v.VentureOrg == "" {
			if _, hasCustom, err := ventureStore.GetCurriculum(ctx); err == nil && !hasCustom {
				if err := ventureStore.SetCurriculum(ctx, rawPlaybook, now); err != nil {
					return zip.Errorf(http.StatusInternalServerError, "guide enroll playbook: %v", err)
				}
			}
			v.Setup.PlaybookEnrolled = true
		}
		if v.PlaybookVersion == "" {
			v.PlaybookVersion = bp.Version
		}
		return nil
	})
	if err != nil {
		return nil, ventureWriteErr(err)
	}
	rec.Resumed = resumed
	if err := o.hydrateVenture(ctx, ventureStore, &rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide hydrate venture: %v", err)
	}
	return &rec, nil
}

// ListVentures returns every venture in the caller studio organization's
// portfolio that the caller is authorized to access, with its live checklist
// progress and shared studio templates.
func (o ops) listVentures(ctx context.Context, _ *cloud.Unit) (*ventureList, error) {
	studioOrg, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	studioStore, err := storeFor(o.s.State.stores, studioOrg)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide studio store: %v", err)
	}
	rows, err := studioStore.ListVentures(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide list ventures: %v", err)
	}
	until := time.Now().Add(iamBudget)
	visible := make([]VentureRecord, 0, len(rows))
	for i := range rows {
		if !seatedOn(ctx, rows[i]) {
			continue
		}
		if st, err := o.ventureStore(ctx, studioStore, studioOrg, &rows[i], until); err == nil {
			_ = o.hydrateVenture(ctx, st, &rows[i])
		}
		visible = append(visible, rows[i])
	}
	return &ventureList{Ventures: visible}, nil
}

// GetVenture returns one venture from the caller studio's portfolio by slug,
// including its setup checkpoints, live checklist progress, and shared templates.
func (o ops) getVenture(ctx context.Context, in *ventureRef) (*VentureRecord, error) {
	studioOrg, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	studioStore, err := storeFor(o.s.State.stores, studioOrg)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide studio store: %v", err)
	}
	rec, ok, err := studioStore.GetVenture(ctx, strings.TrimSpace(in.Slug))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide get venture: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("venture not found")
	}
	if !seatedOn(ctx, rec) {
		return nil, errUnseated()
	}
	st, err := o.ventureStore(ctx, studioStore, studioOrg, &rec, time.Now().Add(iamBudget))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide venture store: %v", err)
	}
	if err := o.hydrateVenture(ctx, st, &rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide hydrate venture: %v", err)
	}
	return &rec, nil
}

// UpdateVentureLifecycle executes a portfolio lifecycle operation on a venture
// the caller holds a seat on (pause, resume, advance, form, export, sync,
// offboard, assign_member, or revoke_member) and updates its operational
// telemetry (spend, pending decisions, failed runs, latest evidence, or company
// formation ID). A caller without a seat gets 403.
func (o ops) updateVentureLifecycle(ctx context.Context, in *ventureLifecycleIn) (*ventureLifecycleOut, error) {
	studioOrg, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	studioStore, err := storeFor(o.s.State.stores, studioOrg)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide studio store: %v", err)
	}
	slug := strings.TrimSpace(in.Slug)
	rec, ok, err := studioStore.GetVenture(ctx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide get venture: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("venture not found")
	}
	if !seatedOn(ctx, rec) {
		return nil, errUnseated()
	}
	st, err := o.ventureStore(ctx, studioStore, studioOrg, &rec, time.Now().Add(iamBudget))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide venture store: %v", err)
	}

	action := strings.ToLower(strings.TrimSpace(in.Action))
	var bundle *ventureExportBundle
	if action == "export" {
		b, err := o.exportVenture(ctx, st)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "guide export venture: %v", err)
		}
		bundle = b
	}
	// The action applies to the record as it stands when the write begins, and
	// the caller's seat is read off that record: a revocation that landed since
	// the read above refuses the action, and no write lands between this one's
	// read and its save.
	rec, err = studioStore.WriteVenture(ctx, slug, func(v *VentureRecord, ok bool) error {
		if !ok {
			return zip.ErrNotFound("venture not found")
		}
		if !seatedOn(ctx, *v) {
			return errUnseated()
		}
		return applyLifecycle(ctx, v, action, in)
	})
	if err != nil {
		return nil, ventureWriteErr(err)
	}
	if err := o.hydrateVenture(ctx, st, &rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide hydrate venture: %v", err)
	}
	return &ventureLifecycleOut{Venture: rec, Export: bundle}, nil
}

// applyLifecycle applies lifecycle action, with in's telemetry, to v as stored.
// Seats change only through assign_member and revoke_member, by a lead (leads);
// a lead clears only a revocation a lead made of a subject that is neither
// sponsor nor owner (restorable), and the studio's admin clears any.
func applyLifecycle(ctx context.Context, v *VentureRecord, action string, in *ventureLifecycleIn) error {
	switch action {
	case "pause":
		v.Status = "paused"
	case "resume":
		v.Status = "active"
	case "advance":
		if strings.TrimSpace(in.Stage) != "" {
			v.Stage = normalizeVentureStage(in.Stage)
		} else {
			v.Stage = nextVentureStage(v.Stage)
		}
	case "form":
		v.Stage = "formation"
		if strings.TrimSpace(in.FormationID) != "" {
			v.FormationID = strings.TrimSpace(in.FormationID)
			v.Status = "formed"
		} else {
			v.Status = "forming"
		}
	case "offboard":
		v.Status = "offboarded"
	case "sync":
		if strings.TrimSpace(in.Stage) != "" {
			v.Stage = normalizeVentureStage(in.Stage)
		}
	case "assign_member":
		m := strings.TrimSpace(in.Member)
		if m == "" {
			return zip.ErrBadRequest("member is required when action is assign_member")
		}
		if !leads(ctx, *v) {
			return errNotLead()
		}
		if _, all, _ := seat(ctx, *v); !all && !restorable(*v, m) {
			return zip.ErrForbidden("only the studio's admin restores a seat the admin revoked, or a revoked sponsor or owner")
		}
		v.Setup.Members = mergeEvidence(v.Setup.Members, []string{m})
		v.Setup.RevokedMembers = removeMember(v.Setup.RevokedMembers, m)
		delete(v.Setup.RevokedBy, m)
		v.Members = v.Setup.Members
	case "revoke_member":
		m := strings.TrimSpace(in.Member)
		if m == "" {
			return zip.ErrBadRequest("member is required when action is revoke_member")
		}
		if !leads(ctx, *v) {
			return errNotLead()
		}
		// The admin's revocation replaces a lead's; a lead's never replaces the admin's.
		switch sub, all, _ := seat(ctx, *v); {
		case all:
			delete(v.Setup.RevokedBy, m)
		case !slices.Contains(v.Setup.RevokedMembers, m):
			if v.Setup.RevokedBy == nil {
				v.Setup.RevokedBy = map[string]string{}
			}
			v.Setup.RevokedBy[m] = sub
		}
		v.Setup.Members = removeMember(v.Setup.Members, m)
		v.Setup.RevokedMembers = mergeEvidence(v.Setup.RevokedMembers, []string{m})
		v.Members = v.Setup.Members
	case "export":
	default:
		return zip.ErrBadRequest("action must be pause, resume, advance, form, export, sync, offboard, assign_member, or revoke_member")
	}

	if in.SpendMicroUSD != nil {
		if *in.SpendMicroUSD < 0 {
			return zip.ErrBadRequest("spendMicroUSD cannot be negative")
		}
		v.SpendMicroUSD = *in.SpendMicroUSD
	}
	if in.PendingDecisions != nil {
		v.PendingDecisions = max(*in.PendingDecisions, 0)
	}
	if in.FailedRuns != nil {
		v.FailedRuns = max(*in.FailedRuns, 0)
	}
	if ev := strings.TrimSpace(in.LatestEvidence); ev != "" {
		v.Evidence = mergeEvidence(v.Evidence, []string{ev})
		v.LatestEvidence = ev
	}
	if in.TeamSeeded != nil {
		v.Setup.TeamSeeded = *in.TeamSeeded
	}
	v.UpdatedAt = time.Now().Unix()
	return nil
}

// restorable reports whether a lead may clear m's revocation on v: m holds none,
// or one a lead made (RevokedBy names it) and m is neither sponsor nor owner.
func restorable(v VentureRecord, m string) bool {
	if !slices.Contains(v.Setup.RevokedMembers, m) {
		return true
	}
	_, byLead := v.Setup.RevokedBy[m]
	return byLead && m != v.Sponsor && m != v.Owner
}

// ventureWriteErr is an error from WriteVenture as a response: a refusal the
// change made keeps its status, and a store fault is 500.
func ventureWriteErr(err error) error {
	var he *zip.HTTPError
	if errors.As(err, &he) {
		return err
	}
	return zip.Errorf(http.StatusInternalServerError, "guide write venture: %v", err)
}

// Portfolio returns the studio's portfolio operations rollup: stage, status,
// checklist progress, decisions waiting on people, latest evidence, failed runs,
// and spend for every venture in the studio the caller holds a seat on.
func (o ops) portfolio(ctx context.Context, _ *cloud.Unit) (*portfolioView, error) {
	studioOrg, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	studioStore, err := storeFor(o.s.State.stores, studioOrg)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide studio store: %v", err)
	}
	rows, err := studioStore.ListVentures(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "guide list ventures: %v", err)
	}
	visible := make([]VentureRecord, 0, len(rows))
	for _, v := range rows {
		if seatedOn(ctx, v) {
			visible = append(visible, v)
		}
	}
	out := &portfolioView{
		StudioOrg:     studioOrg,
		TotalVentures: len(visible),
		Ventures:      visible,
	}
	until := time.Now().Add(iamBudget)
	for i := range out.Ventures {
		if st, err := o.ventureStore(ctx, studioStore, studioOrg, &out.Ventures[i], until); err == nil {
			_ = o.hydrateVenture(ctx, st, &out.Ventures[i])
		}
		v := out.Ventures[i]
		switch v.Status {
		case "active":
			out.ActiveVentures++
		case "paused":
			out.PausedVentures++
		case "forming", "formed":
			out.FormedVentures++
		case "offboarded":
			out.OffboardedVentures++
		}
		out.TotalBudgetMicroUSD += v.InitialBudgetMicroUSD
		out.TotalSpendMicroUSD += v.SpendMicroUSD
		out.PendingDecisions += v.PendingDecisions
		out.FailedRuns += v.FailedRuns
	}
	return out, nil
}

// ventureStore opens the store rec, a venture in studioOrg's portfolio, keeps
// its checklist, documents and actions in: studioOrg's namespace with rec.Slug in
// the project slot. An org's own guide store has no project slot, so no org
// reaches a venture's store through its own guide. A venture made before this
// layout names its old org store in rec.VentureOrg; moveVenture moves it here on
// first open and only then is the record marked moved. A store left in place is
// logged for an operator, its record keeps naming it, and the venture is served
// from its own store meanwhile. until is when the request stops waiting on the
// move's questions to IAM and the object store: iamBudget from its start, shared
// by every venture it opens.
func (o ops) ventureStore(ctx context.Context, studio *Store, studioOrg string, rec *VentureRecord, until time.Time) (*Store, error) {
	ns, err := principal.OrgNamespace(studioOrg, rec.Slug)
	if err != nil {
		return nil, err
	}
	st, err := o.s.State.stores.For(ns)
	if err != nil {
		return nil, err
	}
	if rec.VentureOrg == "" {
		return st, nil
	}
	why, err := o.moveVenture(ctx, studioOrg, rec, st, until)
	if err != nil {
		return nil, err
	}
	if why != "" {
		o.s.Log.Warn("guide: venture store left in place for an operator",
			"studio", studioOrg, "venture", rec.Slug, "store", rec.VentureOrg, "why", why)
		return st, nil
	}
	if err := studio.movedVenture(ctx, rec.Slug); err != nil {
		return nil, err
	}
	rec.VentureOrg = ""
	return st, nil
}

// moveVenture moves the org store rec names into st. It moves nothing and says
// why when the record names a store other than <studio>--<slug>, when another
// studio's venture names the same store (the name splits both ways), when IAM
// holds an org by that name, whose own guide the store is, or when either
// question cannot be answered by until; the next open asks again.
func (o ops) moveVenture(ctx context.Context, studioOrg string, rec *VentureRecord, st *Store, until time.Time) (string, error) {
	from := rec.VentureOrg
	if from != studioOrg+kube.Delimiter+rec.Slug {
		return "the record names a store other than <studio>--<slug>", nil
	}
	ask, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	other, err := o.ventureNaming(ask, studioOrg, from)
	if err != nil {
		return "could not read whether another studio's venture names the same store: " + err.Error(), nil
	}
	if other != "" {
		return "studio " + other + "'s venture names the same store", nil
	}
	held, err := orgHeld(ask, from)
	if err != nil {
		return "IAM could not say whether an org by that name exists: " + err.Error(), nil
	}
	if held {
		return "IAM holds an org by that name, whose own guide the store is", nil
	}
	old, err := storeFor(o.s.State.stores, from)
	if err != nil {
		return "", err
	}
	return "", st.adopt(ctx, old)
}

// ventureNaming is a studio other than studioOrg whose venture's record names
// store, splitting it as <other>--<slug> at another delimiter; "" when none
// does. Only a studio whose guide store already exists is read, and a store
// whose existence cannot be told is an error, never a no.
func (o ops) ventureNaming(ctx context.Context, studioOrg, store string) (string, error) {
	for i := 0; ; {
		j := strings.Index(store[i:], kube.Delimiter)
		if j < 0 {
			return "", nil
		}
		at := i + j
		i = at + 1
		other, slug := store[:at], store[at+len(kube.Delimiter):]
		if other == studioOrg || other == "" || !ventureSlugRE.MatchString(slug) {
			continue
		}
		ns, err := principal.OrgNamespace(other, "")
		if err != nil {
			continue
		}
		held, err := o.s.State.stores.Holds(ctx, ns)
		if err != nil {
			return "", err
		}
		if !held {
			continue
		}
		st, err := o.s.State.stores.For(ns)
		if err != nil {
			return "", err
		}
		rec, ok, err := st.GetVenture(ctx, slug)
		if err != nil {
			return "", err
		}
		if ok && rec.VentureOrg == store {
			return other, nil
		}
	}
}

// iamBudget bounds how long one request waits on the move's questions, IAM's
// (orgHeld) and the object store's (ventureNaming), for all the ventures it
// opens together.
const iamBudget = time.Second

// orgHeld reports whether IAM holds a live org named exactly name. It asks as
// the platform, the one caller IAM answers it for. A variable so a test can
// answer it.
var orgHeld = func(ctx context.Context, name string) (bool, error) {
	out, err := iampeer.IAMOrg(cloud.For(ctx, authz.AdminOrg), &client.OrgIn{Name: name})
	if err != nil {
		return false, err
	}
	return out.Held, nil
}

// ventureSignals are the signals auto-detect reads for a venture: only "acted",
// over the venture's own action ledger. A venture is no org, so the growth
// signals, which ask about an org, have nothing to read.
func ventureSignals(st *Store) map[string]Detector {
	return map[string]Detector{"acted": actedIn(func(context.Context, string) (*Store, error) { return st, nil })}
}

// hydrateVenture reads rec's progress and templates out of st, the venture's
// store.
func (o ops) hydrateVenture(ctx context.Context, st *Store, rec *VentureRecord) error {
	vStore, cur, custom, rows, err := snapshotOf(o.s, ctx, st, "", ventureSignals(st))
	if err != nil {
		return err
	}
	ov := buildOverview(cur, custom, rows)
	rec.Progress = ov.Progress
	bp, _ := o.s.State.resolveBlueprint(ctx, vStore)
	if len(bp.Templates) > 0 {
		templates := make([]Page, 0, len(bp.Templates))
		for _, t := range bp.Templates {
			if on(t.Enabled) {
				templates = append(templates, t)
			}
		}
		rec.Templates = templates
	}
	return nil
}

// exportVenture snapshots st, a venture's store.
func (o ops) exportVenture(ctx context.Context, st *Store) (*ventureExportBundle, error) {
	vStore, cur, custom, rows, err := snapshotOf(o.s, ctx, st, "", ventureSignals(st))
	if err != nil {
		return nil, err
	}
	ov := buildOverview(cur, custom, rows)
	acts, err := vStore.ListActions(ctx, listActionsLimit)
	if err != nil {
		return nil, err
	}
	return &ventureExportBundle{
		PlaybookVersion: ov.Version,
		Steps:           ov.Steps,
		Actions:         acts,
	}, nil
}

func resolvePlaybookChoice(choice string) (Blueprint, []byte, error) {
	choice = strings.TrimSpace(choice)
	if choice == "" {
		choice = "venture"
	}
	if bp, ok := brandBlueprint(choice); ok {
		raw, err := json.Marshal(bp)
		return bp, raw, err
	}
	bp, err := Parse([]byte(choice))
	if err != nil {
		return Blueprint{}, nil, fmt.Errorf("unknown brand playbook or invalid curriculum %q: %w", choice, err)
	}
	raw, err := json.Marshal(bp)
	return bp, raw, err
}

func normalizeVentureStage(stage string) string {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case "intake", "discovery", "validation", "formation", "scaling":
		return strings.ToLower(strings.TrimSpace(stage))
	default:
		return "intake"
	}
}

func nextVentureStage(stage string) string {
	switch stage {
	case "intake":
		return "discovery"
	case "discovery":
		return "validation"
	case "validation":
		return "formation"
	case "formation":
		return "scaling"
	default:
		return "scaling"
	}
}

func mergeEvidence(existing, incoming []string) []string {
	seen := make(map[string]bool, len(existing)+len(incoming))
	out := make([]string, 0, len(existing)+len(incoming))
	for _, list := range [][]string{existing, incoming} {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

func removeMember(existing []string, target string) []string {
	target = strings.TrimSpace(target)
	if len(existing) == 0 || target == "" {
		return existing
	}
	out := make([]string, 0, len(existing))
	for _, m := range existing {
		if m != target {
			out = append(out, m)
		}
	}
	return out
}

// seatedOn reports whether the caller holds a seat on v.
//
// The studio's admin (cloud.Admin: its org admin, or platform sudo) holds every
// seat, and so does a call with no person behind it, the org's own work. A
// person holds a seat by their subject (principal.SubjectFrom), matched exactly
// against v's sponsor, owner and members; a person whose credential names no
// stable subject holds none. A revoked subject holds none whatever role v gives
// it. Seats are per venture: one that names no sponsor, owner or member is open
// to every member of its studio, and seating people on one venture closes no
// other.
func seatedOn(ctx context.Context, v VentureRecord) bool {
	sub, all, ok := seat(ctx, v)
	if !ok {
		return false
	}
	if all {
		return true
	}
	if v.Sponsor == "" && v.Owner == "" && len(v.Setup.Members) == 0 {
		return true
	}
	return sub == v.Sponsor || sub == v.Owner || slices.Contains(v.Setup.Members, sub)
}

// leads reports whether the caller may assign and revoke seats on v: the
// studio's admin, the org's own work, or v's unrevoked sponsor or owner.
func leads(ctx context.Context, v VentureRecord) bool {
	sub, all, ok := seat(ctx, v)
	return ok && (all || sub == v.Sponsor || sub == v.Owner)
}

// seat is the caller as seatedOn and leads read them: all when they hold every
// seat, else their subject; ok false when they hold none on v (no stable
// subject, or revoked).
func seat(ctx context.Context, v VentureRecord) (sub string, all, ok bool) {
	if cloud.Admin.Admits(cloud.AuthorityIn(ctx)) {
		return "", true, true
	}
	sub, ok = principal.SubjectFrom(ctx)
	if !ok {
		return "", false, false
	}
	if sub == "" {
		return "", true, true
	}
	if slices.Contains(v.Setup.RevokedMembers, sub) {
		return "", false, false
	}
	return sub, false, true
}

func errUnseated() error { return zip.ErrForbidden("caller holds no seat on this venture") }

func errNotLead() error {
	return zip.ErrForbidden("only the studio's admin or the venture's sponsor or owner assigns and revokes seats")
}

// WriteVenture runs change on venture slug's record as stored (ok false and a
// zero record when there is none) and saves what change leaves, in one write
// transaction that is the only one writing slug's record until it ends: no write
// lands between the read change sees and the save, so a write never puts back a
// seat list, or any field, another write changed meanwhile. An error from change
// is returned as it is and nothing is saved. change must not use this store,
// whose one writer its transaction already is.
func (s *Store) WriteVenture(ctx context.Context, slug string, change func(v *VentureRecord, ok bool) error) (VentureRecord, error) {
	tx, err := dialect.Of(s.db).Serialize(ctx, s.db, "guide_ventures/"+slug)
	if err != nil {
		return VentureRecord{}, fmt.Errorf("write venture: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	v, ok, err := getVenture(ctx, tx, slug)
	if err != nil {
		return VentureRecord{}, err
	}
	if err := change(&v, ok); err != nil {
		return VentureRecord{}, err
	}
	v.Slug = slug
	if err := saveVenture(ctx, tx, v); err != nil {
		return VentureRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return VentureRecord{}, fmt.Errorf("write venture: %w", err)
	}
	v.Members = v.Setup.Members
	return v, nil
}

// saveVenture upserts v through x.
func saveVenture(ctx context.Context, x dialect.Executor, v VentureRecord) error {
	evJSON, err := json.Marshal(v.Evidence)
	if err != nil {
		return fmt.Errorf("marshal evidence: %w", err)
	}
	setupJSON, err := json.Marshal(v.Setup)
	if err != nil {
		return fmt.Errorf("marshal setup: %w", err)
	}
	imported := 0
	if v.Imported {
		imported = 1
	}
	if err := dialect.Text(v.Slug, v.VentureOrg, v.StudioOrg, v.Title, v.Thesis, v.Sponsor, v.Owner, v.Stage, v.Status,
		v.PlaybookVersion, string(evJSON), v.LatestEvidence, v.FormationID, string(setupJSON)); err != nil {
		return fmt.Errorf("save venture: %w", err)
	}
	_, err = x.ExecContext(ctx, `
		INSERT INTO guide_ventures (
			slug, venture_org, studio_org, title, thesis, sponsor, owner,
			stage, status, imported, playbook_version, initial_budget_micro_usd,
			spend_micro_usd, pending_decisions, failed_runs, evidence,
			latest_evidence, formation_id, setup_json, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
		ON CONFLICT(slug) DO UPDATE SET
			title=excluded.title,
			thesis=excluded.thesis,
			sponsor=excluded.sponsor,
			owner=excluded.owner,
			stage=excluded.stage,
			status=excluded.status,
			imported=excluded.imported,
			playbook_version=excluded.playbook_version,
			initial_budget_micro_usd=excluded.initial_budget_micro_usd,
			spend_micro_usd=excluded.spend_micro_usd,
			pending_decisions=excluded.pending_decisions,
			failed_runs=excluded.failed_runs,
			evidence=excluded.evidence,
			latest_evidence=excluded.latest_evidence,
			formation_id=excluded.formation_id,
			setup_json=excluded.setup_json,
			updated_at=excluded.updated_at`,
		v.Slug, v.VentureOrg, v.StudioOrg, v.Title, v.Thesis, v.Sponsor, v.Owner,
		v.Stage, v.Status, imported, v.PlaybookVersion, v.InitialBudgetMicroUSD,
		v.SpendMicroUSD, v.PendingDecisions, v.FailedRuns, string(evJSON),
		v.LatestEvidence, v.FormationID, string(setupJSON), v.CreatedAt, v.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("save venture: %w", err)
	}
	return nil
}

// movedVenture records that venture slug's store is in its studio's namespace.
func (s *Store) movedVenture(ctx context.Context, slug string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE guide_ventures SET venture_org='' WHERE slug=$1`, slug); err != nil {
		return fmt.Errorf("moved venture: %w", err)
	}
	return nil
}

// GetVenture loads one venture record by slug from the studio organization's database.
func (s *Store) GetVenture(ctx context.Context, slug string) (VentureRecord, bool, error) {
	return getVenture(ctx, s.db, slug)
}

// getVenture loads venture slug's record through q.
func getVenture(ctx context.Context, q dialect.Querier, slug string) (VentureRecord, bool, error) {
	row := q.QueryRowContext(ctx, `
		SELECT slug, venture_org, studio_org, title, thesis, sponsor, owner,
		       stage, status, imported, playbook_version, initial_budget_micro_usd,
		       spend_micro_usd, pending_decisions, failed_runs, evidence,
		       latest_evidence, formation_id, setup_json, created_at, updated_at
		FROM guide_ventures WHERE slug = $1`, slug)
	v, err := scanVenture(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return VentureRecord{}, false, nil
	}
	if err != nil {
		return VentureRecord{}, false, err
	}
	return v, true, nil
}

// ListVentures returns every venture registered in the studio organization's database.
func (s *Store) ListVentures(ctx context.Context) ([]VentureRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT slug, venture_org, studio_org, title, thesis, sponsor, owner,
		       stage, status, imported, playbook_version, initial_budget_micro_usd,
		       spend_micro_usd, pending_decisions, failed_runs, evidence,
		       latest_evidence, formation_id, setup_json, created_at, updated_at
		FROM guide_ventures ORDER BY created_at ASC, slug ASC`)
	if err != nil {
		return nil, fmt.Errorf("list ventures: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]VentureRecord, 0, 8)
	for rows.Next() {
		v, err := scanVenture(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanVenture(scan func(dest ...any) error) (VentureRecord, error) {
	var v VentureRecord
	var imported int
	var evJSON, setupJSON string
	if err := scan(
		&v.Slug, &v.VentureOrg, &v.StudioOrg, &v.Title, &v.Thesis, &v.Sponsor, &v.Owner,
		&v.Stage, &v.Status, &imported, &v.PlaybookVersion, &v.InitialBudgetMicroUSD,
		&v.SpendMicroUSD, &v.PendingDecisions, &v.FailedRuns, &evJSON,
		&v.LatestEvidence, &v.FormationID, &setupJSON, &v.CreatedAt, &v.UpdatedAt,
	); err != nil {
		return VentureRecord{}, err
	}
	v.Imported = imported != 0
	_ = json.Unmarshal([]byte(evJSON), &v.Evidence)
	if v.Evidence == nil {
		v.Evidence = []string{}
	}
	_ = json.Unmarshal([]byte(setupJSON), &v.Setup)
	v.Members = v.Setup.Members
	return v, nil
}
