package auto

// approval.go — a waitpoint is a DECISION, and a decision is a record.
//
// `core.wait_for_approval` used to be a bare signal: any caller of
// POST /v1/auto/runs/:id/resume with any JSON body released it, and the caller
// that could do so was the run's own person — the automation's identity approving
// its own wait (hanzo-inc/cloud#1126, CBE-09). It is now an approval REQUEST that
// the workflow writes when it reaches the step, and that exactly one authorized
// human decides.
//
// WHAT AN APPROVAL IS BOUND TO. The record names the operation, the actor (the
// run's own identity: the person it was made as, else its flow's person), the org,
// the target (this flow, this run, this step), the parameters (the step's own input
// and the steps that run after it, which is the effect being approved), an
// expiry and the policy version in force. The approver is handed a digest of all
// of that (sha256 of the canonical JSON) and must present it back: a decision on
// anything else is refused. The workflow recomputes the same digest from the step
// it is parked on before it lets the effect run, so a record rewritten after the
// request releases nothing.
//
// WHO DECIDES (approverFor, the one place):
//
//   - a PERSON who signed the request themselves (principal.Signed): their own IAM
//     token held by them — not an application, an id_token, an API key, a delegated
//     run token (act.sub), a support session, or a SuperAdmin switched into the org;
//   - an admin of THIS org (X-User-IsOrgAdmin). Platform authority (Super) is not
//     org authority and is not enough; a step that names an `approver` narrows this
//     to that person, who must still be an admin of the org;
//   - never the requester: not the run's person, not who pressed Run, not the person
//     of the flow, and not the actor the record was written for. A person is named by
//     the IAM sub on their token and by the holder row <owner>/<name> an API key of
//     theirs carries as its user, so the approver is compared by all of what names
//     them (User, Subject, Holder): a requester who ran the flow with a key does not
//     become someone else by approving with a token. A run whose
//     requester is an application (`app:<owner>/<name>`) opens no approval and fails:
//     IAM does not name the person who made an application, so no approver could be
//     proven distinct from whoever controls it.
//
// An unattested request (no boundary ran) decides nothing: the rule fails closed.
//
// THE DECISION IS ONE GUARDED UPDATE (DecideApproval): status still pending, not
// past its expiry, the policy version still in force, the digest the approver saw.
// The first decision wins; every later one is refused. The row is the authority: the
// workflow awaits it in the store (approval_flow.go) and no signal carries a decision.
//
// CLOCKS. Expiry is compared against the clock of the process that decides or awaits,
// not the database's (a portable now() does not exist across the two engines), so pods
// whose clocks differ by a few seconds disagree by that much about the edge of a window
// that lasts hours.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// approvalOperation is what an approval of this step authorizes, in the op
// vocabulary of the audit trail.
const approvalOperation = "core.wait_for_approval"

const (
	// defaultApprovalTTL is how long a request stays open when its step does not say.
	defaultApprovalTTL = 24 * time.Hour
	// maxApprovalTTL bounds what a step may ask for.
	maxApprovalTTL = 7 * 24 * time.Hour
)

// approvalPolicyVersion is the version of THIS rule (who may decide, and what a
// decision is bound to). It is written into every request and checked at the
// decision and again by the workflow, so a request made under one rule is never
// honoured under another: raising it voids every approval still open. It is a
// package var ONLY so a test can state a new version; production never reassigns it.
var approvalPolicyVersion int64 = 1

// The states an approval is in. Pending moves once to a decision, and approved
// moves at most once to consumed by an authorized downstream executor.
const (
	approvalPending  = "pending"
	approvalApproved = "approved"
	approvalDenied   = "denied"
	approvalExpired  = "expired"
	approvalConsumed = "consumed"
)

// Approval is a request for a human's decision, as the table holds it.
type Approval struct {
	ID           string `json:"id"`
	Org          string `json:"-"`
	RunID        string `json:"runId"`
	Step         string `json:"step"`
	Operation    string `json:"operation"`
	Actor        string `json:"-"`
	Target       string `json:"target"`
	ParamsDigest string `json:"paramsDigest"`
	// Params is the canonical JSON of what is being approved (approvalParams).
	Params        string `json:"-"`
	PolicyVersion int64  `json:"policyVersion"`
	// Approver is the person the step names, or "" for any admin of the org.
	Approver string `json:"approver,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Status   string `json:"status"`
	// DecidedBy is who decided, "" while pending.
	DecidedBy string `json:"decidedBy,omitempty"`
	// Note is the approver's note, a JSON value, handed to the steps after the approval.
	Note            string `json:"-"`
	Created         int64  `json:"created"`
	ExpiresAt       int64  `json:"expiresAt"`
	DecidedAt       int64  `json:"decidedAt,omitempty"`
	ConsumedBy      string `json:"consumedBy,omitempty"`
	ConsumedAt      int64  `json:"consumedAt,omitempty"`
	ConsumedReceipt string `json:"-"`
}

// approvalParams is what an approval is a decision ABOUT, in the one canonical form
// the digest is taken of and the approver is shown: the step's own input, and every
// step that runs once it is approved — the effect, by name, connector, action and
// input — all RENDERED: the trigger payload and the earlier steps' outputs already
// substituted, from the parked run's own snapshot of its steps (FlowRunInput.Steps),
// never from the flow as it is edited later. A reference to a step that has not run
// yet stays as written: it is bound as text, and what it will hold is not known.
func approvalParams(step FlowStep, then []FlowStep) string {
	type thenStep struct {
		Name   string         `json:"name"`
		Piece  string         `json:"piece"`
		Action string         `json:"action"`
		Input  map[string]any `json:"input"`
	}
	p := struct {
		Input map[string]any `json:"input"`
		Then  []thenStep     `json:"then"`
	}{Input: step.Input, Then: make([]thenStep, 0, len(then))}
	for _, s := range then {
		p.Then = append(p.Then, thenStep{Name: s.Name, Piece: s.ProviderName, Action: s.ActionName, Input: s.Input})
	}
	b, _ := json.Marshal(p)
	return string(b)
}

// renderApproval is the step and the steps after it with their references resolved
// against what the run holds now: the trigger payload and the outputs so far.
func renderApproval(step FlowStep, then []FlowStep, outputs map[string]any) (FlowStep, []FlowStep) {
	render := func(s FlowStep) FlowStep {
		in, _ := resolveRefs(s.Input, outputs).(map[string]any)
		s.Input = in
		return s
	}
	out := make([]FlowStep, 0, len(then))
	for _, s := range then {
		out = append(out, render(s))
	}
	return render(step), out
}

// approvalTarget is the one thing an approval is for: this flow, this run, this step.
func approvalTarget(flowID, runID, step string) string {
	return "flows/" + flowID + "/runs/" + runID + "/steps/" + step
}

// approvalDigest is the sha256 of the canonical JSON of the org, operation, actor,
// target and parameters. (Expiry and policy version are not in it: they are columns
// the decision's guarded update checks.) encoding/json writes map keys in sorted
// order, so equal content is equal bytes whatever order it was built in.
func approvalDigest(org, operation, actor, target, params string) string {
	b, _ := json.Marshal(struct {
		Org       string          `json:"org"`
		Operation string          `json:"operation"`
		Actor     string          `json:"actor"`
		Target    string          `json:"target"`
		Params    json.RawMessage `json:"params"`
	}{org, operation, actor, target, json.RawMessage(params)})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// approvalTTL reads a step's `ttl_seconds`, bounded. A run of an automation (one at
// a time) must not outlive the age at which a newer run may start beside it (staleRun),
// so its requests are held well inside that.
func approvalTTL(in map[string]any, exclusive bool) time.Duration {
	var secs float64
	switch v := in["ttl_seconds"].(type) {
	case float64:
		secs = v
	case int:
		secs = float64(v)
	case int64:
		secs = float64(v)
	}
	limit, def := maxApprovalTTL, defaultApprovalTTL
	if exclusive {
		limit = staleRun - time.Hour
		def = min(def, limit)
	}
	d := time.Duration(secs * float64(time.Second))
	switch {
	case d <= 0:
		return def
	case d > limit:
		return limit
	}
	return d
}

// MarshalJSON shows Params as the JSON it is, so an approver reads what the digest binds.
func (a Approval) MarshalJSON() ([]byte, error) {
	type plain Approval
	return json.Marshal(struct {
		plain
		Params json.RawMessage `json:"params,omitempty"`
	}{plain(a), json.RawMessage(a.Params)})
}
