package auto

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/hanzoai/cloud/sdk"
	"github.com/hanzoai/cloud/sdk/principal"
	"github.com/zap-proto/zip"
)

// resumeRun is the decision on a run's approval step: it releases the run parked on
// a `core.wait_for_approval` waitpoint, or denies it.
//
// WHO MAY DECIDE is approverFor (approval.go): a person on their own sign-in
// (principal.Signed) — never an application, an id_token, a delegated run token, a
// support session, an API key or a SuperAdmin switched into the org — who is an admin of the
// run's org (or the one person the step names), and never the requester: not the
// run's person, not who pressed Run, not its flow's person. A caller who is none of
// these gets 403 only when they are the requester (or an admin the step did not name);
// anyone else who may not see the run (an ordinary member, a key, an application, an
// id_token, a delegate, another org's caller) is told it does not exist, 404. A run an
// application requested opens no approval at all (approval_flow.go): the run fails.
//
// WHAT IT DECIDES is the run's open approval record, presented as
// `?approval=<id>&digest=<sha256>`: the id and digest the approver was shown. With
// neither, an authorized approver is answered 428 with the record (operation, target,
// the canonical parameters and their digest, expiry, policy version) and
// nothing is decided. The parameters are the run's own snapshot of what will run,
// rendered with its trigger payload and earlier outputs.
// `&decision=deny` refuses it. A digest that is not the record's is 409, a request past
// its expiry is 410, a request already decided or made under another policy version is
// 409: the first decision wins and nothing later changes it.
//
// The body, if any, is an ARBITRARY JSON value — an object, an array, a string, a
// number, null — and is the approver's note, kept with the decision and handed to the
// steps after the approval as `payload` of the waitpoint's output
// (`{{approve.payload}}`) beside `approved`, `by` and `approval`. It decides nothing.
//
// UNTYPED, because the body and the address pull the In in opposite directions and it
// can only answer to one of them.
//
// The payload is an ARBITRARY JSON value. zip's invoke unmarshals into the In BEFORE
// the handler runs, so a struct In turns every non-object payload into a 400. The
// obvious repair is a non-struct In (`any` accepts all six shapes), and it trades the
// 400 for something quieter: bindURL walks a STRUCT only, so an `any` In never
// receives :id, GetRun is asked for the empty id, and EVERY resume answers 404 — with
// no 400 anywhere to show for it. That is why TestResumeAcceptsAnyJSONValue pins the
// addressing (a seeded run and an unknown one must answer differently) and not only
// the acceptance: acceptance alone is green through that retype, verified.
//
// The size bound is measured on the RAW received bytes before any parse, which is the
// only place it can be measured — a decoded value has no byte count of its own. That
// one IS reachable from a typed op via cloud.Request(ctx), so it is not the blocker.
//
// One retype looks like it beats both and does not: a STRUCT In holding an id field
// plus an UnmarshalJSON that swallows the whole body. Nothing can fail it, and bindURL
// still binds :id, so the REST wire is preserved exactly — measured. What it gives up
// is everything typing was for. A tools/call and a ZAP by-name call carry every
// argument in ONE JSON object and bind no path from it, so an In that discards its own
// keys never receives the address: the tool answers "run not found" for a run that
// exists, while the published schema advertises a body of {"id": string} this route has
// never accepted. TestOpsAddressThroughArgumentsAlone is the pin; the four REST pins
// stay green through it, which is why that fifth one exists.
func resumeRun(s *cloud.Service[state], c *zip.Ctx) error {
	org, ok := principal.Org(c)
	if !ok {
		return principal.Refused(c)
	}
	st := s.State.store
	run, err := st.GetRun(c.Context(), org, idParam(c))
	if err != nil {
		return mapStoreErr(err, "run not found")
	}
	// LOW-4: bound the resume payload — it is delivered verbatim into the workflow
	// as the waitpoint's output, so an unbounded body must not amplify engine state.
	if len(c.Body()) > maxResumePayload {
		return zip.Errorf(http.StatusRequestEntityTooLarge, "resume payload exceeds the %d-byte limit", maxResumePayload)
	}
	var payload any
	if len(c.Body()) > 0 {
		if err := json.Unmarshal(c.Body(), &payload); err != nil {
			return zip.ErrBadRequest("resume payload must be JSON")
		}
	}

	who, err := approverFor(s, c, org, run)
	if err != nil {
		auditEvent(s, c, org, "automations.run.approval.refused", run.ID, "denied", statusOf(err))
		return err
	}
	a, err := st.ApprovalOf(c.Context(), org, run.ID)
	if err != nil {
		return zip.Errorf(http.StatusConflict, "this run is not waiting for an approval")
	}
	if a.Approver != "" && a.Approver != who {
		auditEvent(s, c, org, "automations.run.approval.refused", run.ID, "denied", http.StatusForbidden)
		return zip.ErrForbidden("this approval is for " + a.Approver + " alone")
	}

	id, digest := strings.TrimSpace(c.Query("approval")), strings.TrimSpace(c.Query("digest"))
	if id == "" && digest == "" {
		if a.Status != approvalPending {
			return zip.Errorf(http.StatusConflict, "this run's approval is already %s", a.Status)
		}
		return c.JSON(http.StatusPreconditionRequired, map[string]any{
			"error":    "approval_required",
			"msg":      "present this approval's id and digest to decide it: POST the same address with ?approval=<id>&digest=<paramsDigest>, and &decision=deny to refuse it",
			"approval": a,
		})
	}
	if id != a.ID {
		return zip.Errorf(http.StatusConflict, "that approval is not this run's")
	}
	if subtle.ConstantTimeCompare([]byte(digest), []byte(a.ParamsDigest)) != 1 {
		return zip.Errorf(http.StatusConflict, "the digest is not that of this approval's operation, target and parameters")
	}
	status := approvalApproved
	switch strings.ToLower(strings.TrimSpace(c.Query("decision"))) {
	case "", "approve":
	case "deny":
		status = approvalDenied
	default:
		return zip.ErrBadRequest("decision must be approve or deny")
	}

	now := time.Now().UnixMilli()
	switch {
	case a.Status == approvalExpired || (a.Status == approvalPending && a.ExpiresAt <= now):
		return zip.Errorf(http.StatusGone, "this approval expired")
	case a.Status != approvalPending:
		return zip.Errorf(http.StatusConflict, "this approval was already %s", a.Status)
	case a.PolicyVersion != approvalPolicyVersion:
		return zip.Errorf(http.StatusConflict, "this approval was requested under another policy version")
	}
	note := ""
	if len(c.Body()) > 0 {
		note = strings.TrimSpace(string(c.Body()))
	}
	won, err := st.DecideApproval(c.Context(), a, status, who, note, now, approvalPolicyVersion, digest)
	if err != nil {
		auditEvent(s, c, org, "automations.run.approval."+status, run.ID, "error", http.StatusInternalServerError)
		return zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
	if !won {
		// Another decision, an expiry or a policy change landed between the read and the write.
		auditEvent(s, c, org, "automations.run.approval."+status, run.ID, "denied", http.StatusConflict)
		return zip.Errorf(http.StatusConflict, "this approval was decided or lapsed first")
	}
	// The workflow awaits the row in the store (approval_flow.go): the decision is made,
	// and the trail records the outcome, not the attempt.
	auditEvent(s, c, org, "automations.run.approval."+status, run.ID, "ok", http.StatusOK)
	return c.JSON(http.StatusOK, map[string]any{"resumed": status == approvalApproved, "decision": status, "approval": a.ID})
}

// statusOf is the HTTP status an error answers with.
func statusOf(err error) int {
	if he, ok := err.(*zip.HTTPError); ok {
		return he.Status
	}
	return http.StatusInternalServerError
}

// approverFor answers who the caller is, as the person who may decide run's approval,
// or the refusal. It is the whole rule, in one place (see approval.go).
func approverFor(s *cloud.Service[state], c *zip.Ctx, org string, run FlowRun) (string, error) {
	p, attested := principal.Minted(c)
	if !attested {
		// No boundary ran: nobody vouches for who this is, and nobody decides.
		return "", zip.ErrForbidden("an approval is decided by a person the identity boundary has vouched for")
	}
	// A person is named by the sub on their token and by the holder row an API key of
	// theirs carries as its user; the requester is compared against all of them.
	me := []string{strings.TrimSpace(p.User), strings.TrimSpace(p.Subject), strings.TrimSpace(p.Holder)}
	sub := me[0]
	owner, _ := s.State.store.FlowOwner(c.Context(), org, run.FlowID)
	requested := ""
	if a, err := s.State.store.ApprovalOf(c.Context(), org, run.ID); err == nil {
		requested = a.Actor
	}
	for _, requester := range []string{run.Person, run.Actor, owner.Sub, requested} {
		for _, id := range me {
			if requester != "" && id != "" && strings.EqualFold(requester, id) {
				// The requester sees their own run, whatever credential they present, and is told why not.
				return "", zip.ErrForbidden("the requester cannot approve its own request")
			}
		}
	}
	// Signed is the person who holds their own IAM token and signed this request
	// themselves: not an id_token, an API key, an application, a token acting for
	// someone else, a support session or a SuperAdmin switched into another org. Whoever
	// is none of that is not someone who may see the run, and is told it is not there,
	// as another org's caller is.
	if _, signed := principal.Signed(c); !signed || principal.IsApp(c) || p.Agent != "" || p.Act.Sub != "" || sub == "" {
		return "", zip.ErrNotFound("run not found")
	}
	if !principal.IsOrgAdmin(c) {
		return "", zip.ErrNotFound("run not found")
	}
	return sub, nil
}
