package research

// promotion.go — a qualified EvolutionCandidate goes live only by a person's act.
//
//	POST /v1/research/candidates/{id}/promote    an org admin promotes the state they read
//	POST /v1/research/candidates/{id}/rollback   an org admin rolls a promotion back
//	GET  /v1/research/promotions                 the receipts of both, newest first
//
// HUMAN AND ADMIN. Qualification (HIP-1401 §5) is evidence any independent
// principal may file, a harness or an agent among them. Promotion is not
// evidence: it is the decision that a candidate is what a surface now runs, and
// only a person signed in as themselves (principal.Signed, the predicate an
// action's authorization already uses) who is an admin of their own org may make
// it. An API key, an application, an agent acting for a person through a
// delegated grant, a support session and a SuperAdmin switched into another org
// are refused 403, and so is anyone who shares a validated identity with whoever
// filed the candidate (candidate.go), its proposer or a contributor.
//
// THE CALLER'S PROJECT. Promote and rollback reach only a candidate of the
// project the caller is scoped to; any other is 404.
//
// BOUND TO WHAT WAS READ. The request names the candidate's content_hash. A
// candidate whose state is not that one is refused 409 candidate_changed. Once
// promoted, a candidate's state changes only by its rollback: qualifying or
// retracting it is refused 409 candidate_promoted (candidate.go).
//
// REGRESSION GATE (gate.go). Every canonical run that names the candidate's
// artifact_digest in a study with an ImprovementPolicy is reviewed again in the
// transaction, and every review must be improved and must be the one research
// filed. No such run is 409 no_improvement_review; a regression is 409
// regression_gate; blocked or inconclusive is 409 improvement_not_shown; a
// review missing or not filed by research is 409 review_unverified.
//
// ONE LIVE CANDIDATE PER SURFACE. Promoting a candidate retires every candidate
// promoted on the same project and mutation surface, and its rollback_target
// is the one it superseded, or none: the server's own supersession record,
// never a qualifier's (qualify takes no rollback_target). A rollback retires
// the promoted candidate and restores its target only when the target is still
// retired by that supersession (a candidate a rollback retired never comes
// back), is of the same project and surface, nothing else is live there, and
// the target passes independence and the regression gate again for the person
// rolling back, exactly as a promotion would. Otherwise it restores nothing and
// the receipt says why (unrestored). So at most one candidate is ever promoted
// on a surface, and every promoted state was approved by a person past the gate.
//
// RECEIPTS. Every promotion and rollback appends one receipt: the act, the
// candidate and the content_hash approved, the review evidence (each review's
// action content hash and the run hash it read), the person and the time, and
// the promotion it superseded or restored, with the restored state's
// content_hash. Its digest is sha256 over its RFC
// 8785 canonical JSON without the digest, so anyone holding the receipt can
// check it. A receipt is not SIGNED: the one Ed25519 key this module holds
// (apps/principals) is published as signing agent-principal statements and
// nothing else, and KMS's signing op fails closed without an MPC backend, so a
// signature here would be a key custody this deployment does not have. The
// request itself is on the host's audit trail like every other mutation.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

const kindPromotion = "research-promotion"

func init() { orm.Register[promotionRecord](kindPromotion) }

// The two acts a receipt records.
const (
	actPromote  = "promote"
	actRollback = "rollback"
)

// ReceiptEvidence is one improvement review a promotion rested on.
type ReceiptEvidence struct {
	// Run is the candidate run whose review this is.
	Run string `json:"run,omitempty"`
	// Review is the review action's id (improvement/<identity>).
	Review string `json:"review"`
	// ReviewHash is the content hash of the review action's state that was read.
	ReviewHash string `json:"review_hash"`
	// Study is the study whose ImprovementPolicy filed the review.
	Study string `json:"study"`
	// BaselineHash pins the baseline run the review compared against.
	BaselineHash string `json:"baseline_hash"`
	// RunHash pins the candidate run, as the candidate's evidence_refs name it.
	RunHash string `json:"run_hash"`
	// Verdict is the review's status: improved, regressed, inconclusive or blocked.
	Verdict string `json:"verdict"`
	// RunFiledBy is who recorded the candidate run's version the review read.
	RunFiledBy string `json:"run_filed_by"`
	// BaselineFiledBy is who recorded the baseline run's version the review read.
	BaselineFiledBy string `json:"baseline_filed_by"`
	// Derived is what research derived about that run when it decided: holdout_blind
	// and provenance_clean, each with its basis.
	Derived []Derivation `json:"derived,omitempty"`
}

// PromotionReceipt is the record of one promotion or rollback.
type PromotionReceipt struct {
	// Digest is sha256:<hex> of this receipt's RFC 8785 canonical JSON without
	// the digest member.
	Digest string `json:"digest,omitempty"`
	// Act is promote or rollback.
	Act string `json:"act"`
	// Project is the project the candidate belongs to.
	Project string `json:"project"`
	// MutationSurface is the surface the candidate changes.
	MutationSurface string `json:"mutation_surface"`
	// CandidateID is the candidate acted on.
	CandidateID string `json:"candidate_id"`
	// ContentHash is the candidate state the approver read and approved.
	ContentHash string `json:"content_hash"`
	// Evidence is the review evidence a promotion rested on; empty for a rollback.
	Evidence []ReceiptEvidence `json:"evidence"`
	// Derived is what research derived about the candidate when it decided:
	// holdout_blind, provenance_clean and was_replicated, each with its basis.
	Derived []Derivation `json:"derived,omitempty"`
	// Approver is the person who acted: their IAM user.
	Approver string `json:"approver"`
	// At is when, RFC 3339 UTC.
	At string `json:"at"`
	// Superseded is the candidate a promotion retired from its surface.
	Superseded string `json:"superseded,omitempty"`
	// Restored is the candidate a rollback promoted again.
	Restored string `json:"restored,omitempty"`
	// RestoredHash is the content_hash of the restored candidate's new state.
	RestoredHash string `json:"restored_hash,omitempty"`
	// Unrestored says why a rollback promoted nothing again.
	Unrestored string `json:"unrestored,omitempty"`
}

type promotionRecord struct {
	PromotionReceipt
	Seq int64 `json:"seq"`
}

func (r promotionRecord) stable() string { return r.Digest }
func (r promotionRecord) key() string    { return "pr:" + r.Digest }
func (r promotionRecord) clock() int64   { return r.Seq }
func (r promotionRecord) gone() bool     { return false }

// sealReceipt sets the receipt's digest over the rest of it.
func sealReceipt(r *PromotionReceipt) error {
	r.Digest = ""
	if r.Evidence == nil {
		r.Evidence = []ReceiptEvidence{}
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	c, err := canon(raw)
	if err != nil {
		return err
	}
	r.Digest = "sha256:" + sha(c)
	return nil
}

// candidateActIn names a candidate and the state of it the caller read.
type candidateActIn struct {
	// ID is the candidate's sha256:... candidate_id from the URL path.
	ID string `json:"id" path:"id"`
	// Hash is the content_hash of the candidate state the person read and acts on.
	Hash string `json:"hash"`
}

// approver is the person a promotion or rollback is made by: signed in as
// themselves in their own org, and an admin of it.
func approver(ctx context.Context) (principal.Principal, error) {
	p, err := signed(ctx)
	if err != nil {
		return principal.Principal{}, err
	}
	if c, ok := cloud.Request(ctx); ok && principal.IsOrgAdmin(c) {
		return p, nil
	}
	return principal.Principal{}, zip.ErrForbidden("only an admin of this org, signed in as themselves, may promote or roll back a candidate")
}

// refusal is a 409 with a problem code a client can branch on.
func refusal(code, msg string) error {
	return &zip.HTTPError{Status: http.StatusConflict, Code: code, Msg: msg}
}

// attest appends one lifecycle attestation by who to a candidate state.
func attest(r candidateRecord, who, role, ref, at string) candidateRecord {
	r.Attestations = append(slices.Clone(r.Attestations), CandidateAttestation{Verifier: canonicalDID(who), Role: role, EvidenceRef: ref, AttestedAt: at})
	return r
}

// PromoteEvolutionCandidate promotes a qualified candidate to what its surface
// runs. Only an org admin signed in as themselves may, never the candidate's
// proposer or a contributor, and only for the state they read (hash, the
// candidate's content_hash). The study reviews of the runs its evidence_refs
// name must all be improved under the study's current ImprovementPolicy. The
// candidate promoted on the same surface is retired and becomes the rollback
// target. A receipt is appended.
//
// Example: {"hash": "3f2a9c0e5b7d1f4a6c8e0b2d4f6a8c0e2b4d6f8a0c2e4b6d8f0a2c4e6b8d0f2a"}
func (o ops) promoteCandidate(ctx context.Context, in *candidateActIn) (*EvolutionCandidate, error) {
	return o.lifecycle(ctx, in, actPromote)
}

// RollbackEvolutionCandidate rolls a promoted candidate back: it is retired, and
// its rollback_target is promoted again when that is a retired, qualified
// candidate of the project. Only an org admin signed in as themselves may, for
// the state they read. A receipt is appended.
//
// Example: {"hash": "3f2a9c0e5b7d1f4a6c8e0b2d4f6a8c0e2b4d6f8a0c2e4b6d8f0a2c4e6b8d0f2a"}
func (o ops) rollbackCandidate(ctx context.Context, in *candidateActIn) (*EvolutionCandidate, error) {
	return o.lifecycle(ctx, in, actRollback)
}

func (o ops) lifecycle(ctx context.Context, in *candidateActIn, act string) (*EvolutionCandidate, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdable(in); err != nil {
		return nil, err
	}
	p, err := approver(ctx)
	if err != nil {
		return nil, err
	}
	read := digest(in.Hash)
	if !isDigest(read) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%s names the content_hash of the candidate state it approves, 64 hex digits", act)
	}
	proj, cid := project(ctx), strings.TrimSpace(in.ID)
	var saved candidateRecord
	err = o.inTx(ctx, st, org, "candidate "+act, func(tx orm.DB) error {
		cur, ok, err := candidateInTx(ctx, tx, proj, cid)
		if err != nil {
			return err
		}
		if !ok || cur.Project != proj {
			return zip.ErrNotFound("no candidate " + strconv.Quote(cid) + " in this project")
		}
		if cur.ContentHash != read {
			return refusal("candidate_changed", "candidate "+strconv.Quote(cid)+" has changed since it was read: its content_hash is now "+cur.ContentHash)
		}
		t := now()
		rec := PromotionReceipt{Act: act, Project: cur.Project, MutationSurface: cur.MutationSurface, CandidateID: cur.CandidateID, ContentHash: read, Approver: p.User, At: t}
		var writes []candidateRecord
		var next candidateRecord
		if act == actPromote {
			if next, err = promotion(ctx, tx, cur, p, t, &rec, &writes); err != nil {
				return err
			}
		} else if next, err = rollback(ctx, tx, cur, p, t, &rec, &writes); err != nil {
			return err
		}
		for i := range writes {
			if err := writes[i].seal(); err != nil {
				return err
			}
			if writes[i].CandidateID == rec.Restored {
				rec.RestoredHash = writes[i].ContentHash
			}
		}
		if err := sealReceipt(&rec); err != nil {
			return err
		}
		// The acted-on candidate is written last, so it holds the newest clock.
		if _, err := appendTx(ctx, tx, kindCandidate, writes, func(r *candidateRecord, seq int64) { r.Seq = seq }); err != nil {
			return err
		}
		if _, err := appendTx(ctx, tx, kindPromotion, []promotionRecord{{PromotionReceipt: rec}}, func(r *promotionRecord, seq int64) { r.Seq = seq }); err != nil {
			return err
		}
		if err := next.seal(); err != nil {
			return err
		}
		return tx.Get(ctx, tx.NewKey(kindCandidate, next.key(), 0, nil), &saved)
	})
	if err != nil {
		return nil, err
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	out := saved.wire()
	return &out, nil
}

// approvable is what makes cand promotable by p, whatever its status: p is
// independent of it, and the regression gate's evidence.
func approvable(ctx context.Context, tx orm.DB, cand candidateRecord, p principal.Principal) ([]ReceiptEvidence, []Derivation, error) {
	if err := independent(cand, p); err != nil {
		return nil, nil, err
	}
	return gate(ctx, tx, cand, identitiesOf(p, p.User))
}

// independent refuses p for a candidate whose filer is unrecorded, or that p
// shares an identity with: its filer, its proposer or a contributor.
func independent(cand candidateRecord, p principal.Principal) error {
	who := p.User
	if len(cand.FiledAs) == 0 {
		return refusal("candidate_filer_unknown", "candidate "+strconv.Quote(cand.CandidateID)+" was filed before research recorded who files a candidate, so independence cannot be shown; file it again as a new candidate")
	}
	if shares(identitiesOf(p, who), cand.FiledAs) || samePrincipal(who, cand.Proposer) || hasContributor(cand.Contributors, who) {
		return zip.ErrForbidden("a candidate is promoted by a person independent of whoever filed it, its proposer and its contributors")
	}
	return nil
}

// promotion decides a promotion of cur and the writes it makes, the promoted
// state last. Its rollback_target is the candidate it supersedes, or none: the
// server's record, never a qualifier's.
func promotion(ctx context.Context, tx orm.DB, cur candidateRecord, p principal.Principal, t string, rec *PromotionReceipt, writes *[]candidateRecord) (candidateRecord, error) {
	if err := independent(cur, p); err != nil {
		return cur, err
	}
	if cur.Status != "qualified" {
		return cur, refusal("candidate_not_qualified", "candidate "+strconv.Quote(cur.CandidateID)+" is "+cur.Status+"; only a qualified candidate is promoted")
	}
	evidence, derived, err := gate(ctx, tx, cur, identitiesOf(p, p.User))
	if err != nil {
		return cur, err
	}
	who := p.User
	rec.Evidence, rec.Derived = evidence, derived
	next := cur
	next.setDerived(derived)
	next.RollbackTarget = ""
	live, err := promotedOn(ctx, tx, cur.Project, cur.MutationSurface)
	if err != nil {
		return cur, err
	}
	for _, prev := range live {
		if prev.CandidateID == cur.CandidateID {
			continue
		}
		retired := attest(prev, who, "superseded", cur.CandidateID, t)
		retired.Status = "retired"
		*writes = append(*writes, retired)
		next.RollbackTarget, rec.Superseded = prev.CandidateID, prev.CandidateID
	}
	next = attest(next, who, "promoter", reviewEvidenceRef(evidence), t)
	next.Status = "promoted"
	*writes = append(*writes, next)
	return next, nil
}

// rollback decides a rollback of cur and the writes it makes, the retired state
// last. It restores cur's rollback_target only when that is the candidate cur's
// promotion superseded, still retired by that supersession (a candidate a
// rollback retired never comes back), on the same project and surface, with
// nothing else live there, and when the target passes approvable for the person
// rolling back exactly as a promotion would. Otherwise it restores nothing and
// the receipt says why.
func rollback(ctx context.Context, tx orm.DB, cur candidateRecord, p principal.Principal, t string, rec *PromotionReceipt, writes *[]candidateRecord) (candidateRecord, error) {
	who := p.User
	if cur.Status != "promoted" {
		return cur, refusal("candidate_not_promoted", "candidate "+strconv.Quote(cur.CandidateID)+" is "+cur.Status+"; only a promoted candidate is rolled back")
	}
	target, ok, err := candidateInTx(ctx, tx, cur.Project, cur.RollbackTarget)
	if err != nil {
		return cur, err
	}
	live, err := promotedOn(ctx, tx, cur.Project, cur.MutationSurface)
	if err != nil {
		return cur, err
	}
	switch {
	case cur.RollbackTarget == "":
		rec.Unrestored = "this promotion superseded no candidate"
	case !ok || target.Project != cur.Project:
		rec.Unrestored = "rollback_target " + strconv.Quote(cur.RollbackTarget) + " is not a candidate of this project"
	case target.MutationSurface != cur.MutationSurface:
		rec.Unrestored = "rollback_target is a candidate of surface " + target.MutationSurface + ", not " + cur.MutationSurface
	case target.Status != "retired" || !target.WasQualified || lastRole(target) != "superseded":
		rec.Unrestored = "rollback_target is " + target.Status + " and was not retired by a supersession"
	case len(live) != 1 || live[0].CandidateID != cur.CandidateID:
		rec.Unrestored = "another candidate is live on this surface"
	default:
		evidence, derived, err := approvable(ctx, tx, target, p)
		if he, ok := errors.AsType[*zip.HTTPError](err); ok {
			rec.Unrestored = "rollback_target is not promotable: " + he.Code + ": " + he.Msg
			break
		} else if err != nil {
			return cur, err
		}
		restored := attest(target, who, "restored", cur.CandidateID, t)
		restored.setDerived(derived)
		restored.Status = "promoted"
		*writes = append(*writes, restored)
		rec.Restored, rec.Evidence, rec.Derived = target.CandidateID, evidence, derived
	}
	next := attest(cur, who, "rollback", cur.RollbackTarget, t)
	next.Status = "retired"
	*writes = append(*writes, next)
	return next, nil
}

// lastRole is the role of a candidate's newest attestation.
func lastRole(c candidateRecord) string {
	if len(c.Attestations) == 0 {
		return ""
	}
	return c.Attestations[len(c.Attestations)-1].Role
}

// promotedOn is every candidate promoted on one project's surface.
func promotedOn(ctx context.Context, tx orm.DB, project, surface string) ([]candidateRecord, error) {
	var recs []candidateRecord
	if _, err := tx.Query(kindCandidate).GetAll(ctx, &recs); err != nil {
		return nil, err
	}
	var out []candidateRecord
	for _, r := range canonical(recs) {
		if r.Project == project && r.MutationSurface == surface && r.Status == "promoted" {
			out = append(out, r)
		}
	}
	return out, nil
}

// promotionsIn narrows the receipt listing.
type promotionsIn struct {
	// Project narrows to one project; empty reads every project in the org.
	Project string `json:"project"`
	// Candidate narrows to the receipts of one candidate_id.
	Candidate string `json:"candidate"`
}

// promotionsOut is the receipt listing.
type promotionsOut struct {
	// Data are the receipts, newest first.
	Data []PromotionReceipt `json:"data"`
	// Total is len(data).
	Total int `json:"total"`
}

// ListPromotionReceipts lists the org's promotion and rollback receipts, newest
// first.
func (o ops) listPromotions(ctx context.Context, in *promotionsIn) (*promotionsOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	recs, err := latest[promotionRecord](ctx, st, kindPromotion)
	if err != nil {
		return nil, o.failed("promotion read", org, err)
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].Seq > recs[j].Seq })
	out := []PromotionReceipt{}
	for _, r := range recs {
		if (in.Project != "" && r.Project != in.Project) || (in.Candidate != "" && r.CandidateID != in.Candidate) {
			continue
		}
		out = append(out, r.PromotionReceipt)
	}
	return &promotionsOut{Data: out, Total: len(out)}, nil
}

// promotionRoutes mounts the promotion surface under research's /v1/research.
func promotionRoutes(app cloud.Router, o ops) {
	g := app.Group("/v1/research")
	g.Post("/candidates/:id/promote", o.promoteCandidate)
	g.Post("/candidates/:id/rollback", o.rollbackCandidate)
	g.Get("/promotions", o.listPromotions)
}

// reviewEvidenceRef is the evidence a promoter's attestation names: the first
// reviewed run, by its hash. The receipt names every one.
func reviewEvidenceRef(evidence []ReceiptEvidence) string {
	return "sha256:" + evidence[0].RunHash
}
