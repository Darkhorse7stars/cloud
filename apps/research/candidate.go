package research

// candidate.go — the lifecycle acts on an EvolutionCandidate other than
// promotion: independent qualification (HIP-1401 §5) and retraction by
// CounterEvidence (HIP-1401 §5.2), and who a candidate was filed by.
//
// FILED BY THE VALIDATED CALLER. contributors are the client's attribution and
// feed the XP projection; they are not identity. An explicit proposer must be
// one of the caller's own validated identities (ownProposer), so the
// candidate_id that hashes it is the filer's alone. When a
// candidate is posted the server records the validated caller under every name
// the identity boundary knows it by across credential kinds (identitiesOf): a
// person's IAM subject and their `<org>/<username>` row, an API key's holder row
// (the same row as its person's), an application's user and subject. A
// qualifier or a promoter who shares any of those names with the filer is not
// independent of it.
//
// THE CALLER'S PROJECT. Qualify and retract reach only a candidate of the
// project the caller is scoped to, as promote and rollback do.
//
// RETRACTION IS THE FILER'S OR AN ORG ADMIN'S. A candidate that is not promoted
// is retracted by whoever filed it (any of its recorded identities) or by an
// org admin signed in as themselves (approver, promotion.go); anyone else is
// 403, so no member retires another member's candidate. The retraction is
// attested by its caller. It retires that one candidate_id and blocks no other.
//
// A LIVE CANDIDATE IS CHANGED ONLY BY ROLLBACK. A promoted candidate is what its
// surface runs, and taking it off that surface is an org admin's act with a
// receipt (promotion.go). Qualifying it again or retracting it is refused 409
// candidate_promoted until it is rolled back.

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

// identitiesOf is every name p is known by across credential kinds, with the
// user the request was attributed to.
func identitiesOf(p principal.Principal, user string) []string {
	var out []string
	for _, id := range []string{p.User, p.Subject, p.Holder, user} {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// callerIdentities is identitiesOf the validated caller of this request.
func callerIdentities(ctx context.Context) []string {
	var p principal.Principal
	if c, ok := cloud.Request(ctx); ok {
		p, _ = principal.Minted(c)
	}
	return identitiesOf(p, by(ctx))
}

// digestsOf spells each of refs as sha256:<64 lowercase hex>, once each, in the
// order given; a ref that is not a sha256 digest is an error.
func digestsOf(refs []string) ([]string, error) {
	var out []string
	for _, r := range refs {
		h := bareDigest(r)
		if !isDigest(h) {
			return nil, fmt.Errorf("%q is not a sha256 digest", r)
		}
		if d := "sha256:" + h; !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out, nil
}

// callerIsPerson is whether the validated caller is a person signed in as
// themselves (principal.Signed): not an API key, an application, an agent acting
// for a person or an operator inspecting the org.
func callerIsPerson(ctx context.Context) bool {
	_, err := signed(ctx)
	return err == nil
}

// shares reports whether two identity sets name anyone in common.
func shares(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

// ownProposer refuses a proposer that is not one of the caller's own validated
// identities. An agent's delegated token carries the identities of the person
// it acts as, so it may name them; nothing outside the token counts. So a
// candidate_id, which hashes the proposer, is never one another member files.
//
// The proposer is compared exactly, as one of those identities or as
// did:hanzo: followed by one: candidate_id hashes it as given, so any other
// spelling of the same identity would mint another id for the same content.
func ownProposer(ctx context.Context, given string) error {
	if given == "" {
		return nil
	}
	g := strings.TrimPrefix(given, "did:hanzo:")
	if slices.Contains(callerIdentities(ctx), g) {
		return nil
	}
	return zip.Errorf(http.StatusUnprocessableEntity, "proposer must be the caller, spelled exactly as one of the identities its credential validates (optionally after did:hanzo:)")
}

// isArtifact reports whether s is an artifact digest as candidates and runs
// spell one: sha256: and 64 lowercase hex digits.
func isArtifact(s string) bool {
	return strings.HasPrefix(s, "sha256:") && isDigest(strings.TrimPrefix(s, "sha256:"))
}

// notLive refuses a change to a promoted candidate other than its rollback.
func notLive(cur candidateRecord) error {
	if cur.Status == "promoted" {
		return refusal("candidate_promoted", "candidate "+strconv.Quote(cur.CandidateID)+" is promoted; an org admin rolls it back first (POST /v1/research/candidates/{id}/rollback)")
	}
	return nil
}

// qualifyCandidateIn submits an independent qualification or promotion verdict
// for an EvolutionCandidate (HIP-1401 §5).
type qualifyCandidateIn struct {
	// ID is the target candidate's sha256:... candidate_id from the URL path.
	ID string `json:"id" path:"id"`
	// EvidenceRefs lists the holdout Evidence or Run digests establishing fitness.
	EvidenceRefs []string `json:"evidence_refs"`
	// HoldoutInfluencedSelection is the qualifier's report that holdout data
	// influenced selection. It can only fail the promotion gate closed.
	HoldoutInfluencedSelection bool `json:"holdout_influenced_selection,omitempty"`
	// ProvenanceAuditRef names the decontamination record in the store, an artifact
	// by its sha256 or a piece of evidence by its uri, hash or id.
	ProvenanceAuditRef string `json:"provenance_audit_ref,omitempty"`
	// ProductFitness is the verified Level 1 fitness vector measured by the qualifier.
	ProductFitness *ProductFitness `json:"product_fitness"`
	// EvolutionFitness is the optional Level 2 meta-evolutionary fitness vector.
	EvolutionFitness *EvolutionFitness `json:"evolution_fitness,omitempty"`
	// Promote is refused when true: qualification is evidence, and promotion is
	// a person's act (POST /v1/research/candidates/{id}/promote).
	Promote bool `json:"promote"`
	// Signature is the qualifier's optional cryptographic signature over candidate_id.
	Signature string `json:"signature,omitempty"`
}

// QualifyEvolutionCandidate records independent holdout qualification for an
// EvolutionCandidate of the caller's project (HIP-1401 §5). The qualifier MUST
// share no identity with whoever filed it, its proposer or contributors, safety
// MUST equal 1.0 (zero violations), and parent_ids[0] is pinned as
// rollback_target. A promoted candidate is not qualified again.
func (o ops) qualifyCandidate(ctx context.Context, in *qualifyCandidateIn) (*EvolutionCandidate, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdable(in); err != nil {
		return nil, err
	}
	proj := project(ctx)
	qualifier := actorPrincipal(ctx)
	if qualifier == "" {
		return nil, zip.ErrForbidden("qualification requires an authenticated qualifier principal")
	}
	if in.Promote {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "qualification does not promote: an org admin promotes the qualified state they read with POST /v1/research/candidates/{id}/promote")
	}
	cid := strings.TrimSpace(in.ID)
	evs := cleanStrings(in.EvidenceRefs)
	if cid == "" || len(evs) == 0 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "qualification requires candidate id and at least one evidence_ref")
	}
	if err := validateProductFitness(in.ProductFitness); err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%s", err.Error())
	}

	var updated candidateRecord
	err = o.inTx(ctx, st, org, "candidate qualification", func(tx orm.DB) error {
		cur, ok, err := candidateInTx(ctx, tx, proj, cid)
		if err != nil {
			return err
		}
		if !ok || cur.Project != proj {
			return zip.ErrNotFound("no candidate " + strconv.Quote(cid) + " in this project")
		}
		if cur.Status == "retracted" {
			return zip.ErrConflict("candidate " + strconv.Quote(cid) + " has been retracted")
		}
		if err := notLive(cur); err != nil {
			return err
		}
		if shares(callerIdentities(ctx), cur.FiledAs) || samePrincipal(qualifier, cur.Proposer) || hasContributor(cur.Contributors, qualifier) {
			return zip.ErrForbidden("independent qualification requires a principal distinct from the candidate proposer and contributors (HIP-1401 §5.1)")
		}

		pf := in.ProductFitness
		if pf == nil {
			pf = cur.ProductFitness
		}
		if pf == nil {
			return zip.Errorf(http.StatusUnprocessableEntity, "qualification requires product_fitness metrics")
		}
		if pf.Safety < 1.0 {
			return zip.Errorf(http.StatusUnprocessableEntity, "qualification refused: safety is %.4f, must be 1.0 (zero policy/sandbox violations)", pf.Safety)
		}

		// The pinned parent (HIP-1401 §5.2). What a rollback restores is never
		// this: it is the candidate a promotion superseded (promotion.go).
		rollback := cur.ParentIDs[0]
		role, status := "qualifier", "qualified"
		t := now()
		next := cur
		next.ProductFitness = pf
		if in.EvolutionFitness != nil {
			next.EvolutionFitness = in.EvolutionFitness
		}
		next.EvidenceRefs = mergeStrings(cur.EvidenceRefs, evs)
		if in.HoldoutInfluencedSelection {
			next.HoldoutInfluencedSelection = true
		}
		if ref := strings.TrimSpace(in.ProvenanceAuditRef); ref != "" {
			next.ProvenanceAuditRef = ref
		}
		if err := next.derive(ctx, tx); err != nil {
			return err
		}
		next.Status = status
		next.WasQualified = true
		next.QualifiedBy = canonicalDID(qualifier)
		next.QualifiedAt = t
		next.RollbackTarget = rollback
		next.Attestations = append(slices.Clone(cur.Attestations), CandidateAttestation{
			Verifier:    canonicalDID(qualifier),
			Role:        role,
			EvidenceRef: evs[0],
			Signature:   strings.TrimSpace(in.Signature),
			AttestedAt:  t,
		})
		if err := next.seal(); err != nil {
			return err
		}
		if _, err := appendTx(ctx, tx, kindCandidate, []candidateRecord{next}, func(r *candidateRecord, seq int64) { r.Seq = seq }); err != nil {
			return err
		}
		return tx.Get(ctx, tx.NewKey(kindCandidate, next.key(), 0, nil), &updated)
	})
	if err != nil {
		return nil, err
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	out := updated.wire()
	return &out, nil
}

// RetractEvolutionCandidate files CounterEvidence retracting a proposed or
// qualified EvolutionCandidate of the caller's project, reversing any derived
// XP (HIP-1401 §5.2 & HIP-1402 §3). Only its filer or an org admin signed in as
// themselves may, and the retraction is attested by its caller. A promoted
// candidate is rolled back first.
func (o ops) retractCandidate(ctx context.Context, in *retractIn) (*EvolutionCandidate, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdable(in); err != nil {
		return nil, err
	}
	proj, who := project(ctx), actorPrincipal(ctx)
	cid := strings.TrimSpace(in.ID)
	evRef := strings.TrimSpace(in.EvidenceRef)
	if cid == "" || evRef == "" || strings.TrimSpace(in.Summary) == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "retraction requires id, evidence_ref, and summary")
	}

	var updated candidateRecord
	err = o.inTx(ctx, st, org, "candidate retraction", func(tx orm.DB) error {
		cur, ok, err := candidateInTx(ctx, tx, proj, cid)
		if err != nil {
			return err
		}
		if !ok || cur.Project != proj {
			return zip.ErrNotFound("no candidate " + strconv.Quote(cid) + " in this project")
		}
		if err := notLive(cur); err != nil {
			return err
		}
		if !shares(callerIdentities(ctx), cur.FiledAs) {
			if _, err := approver(ctx); err != nil {
				return zip.ErrForbidden("a candidate is retracted by whoever filed it or by an admin of this org signed in as themselves")
			}
		}
		next := attest(cur, who, "retraction", evRef, now())
		next.Status = "retracted"
		next.RetractedBy = evRef
		if err := next.seal(); err != nil {
			return err
		}
		if _, err := appendTx(ctx, tx, kindCandidate, []candidateRecord{next}, func(r *candidateRecord, seq int64) { r.Seq = seq }); err != nil {
			return err
		}
		return tx.Get(ctx, tx.NewKey(kindCandidate, next.key(), 0, nil), &updated)
	})
	if err != nil {
		return nil, err
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	out := updated.wire()
	return &out, nil
}
