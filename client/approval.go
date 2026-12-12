package client

// AutoApprovalConsume atomically verifies and consumes one approved HIP-1452
// approval record bound to exact org, action/operation, target, and params
// digest. The acting org comes strictly from the plane identity, never the body.
const AutoApprovalConsume = "auto_approval_consume"

// ApprovalConsumeIn names the approval to spend and the exact effect it must be
// bound to. Org is never an input field: it is carried strictly by the plane.
type ApprovalConsumeIn struct {
	// Approval is the server-issued approval id to consume. When omitted,
	// Operation, Digest, and IdempotencyKey resolve the matching approved record
	// inside the caller's acting organization.
	Approval string `json:"approval,omitempty"`
	// Operation is the exact authorized action (e.g. "solar.lead_to_pto.contract", "flow.run", or "customer.message").
	Operation string `json:"operation" validate:"required"`
	// Target is the exact object/workflow/stage target the approval binds to.
	Target string `json:"target,omitempty"`
	// Digest is the canonical payload_hash / params_digest the approver saw.
	Digest string `json:"digest" validate:"required"`
	// WorkflowID optionally names the workflow id for receipt attribution.
	WorkflowID string `json:"workflowId,omitempty"`
	// OpportunityID optionally names the target opportunity id for receipt attribution.
	OpportunityID string `json:"opportunityId,omitempty"`
	// Stage optionally names the workflow stage being gated.
	Stage string `json:"stage,omitempty"`
	// IdempotencyKey optionally makes retries of the exact same consumption idempotent.
	// An empty key never matches a prior consumption.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	// ConsumerKey is the stage/caller key recorded in consumed_by_key on the receipt.
	ConsumerKey string `json:"consumerKey,omitempty"`
	// Actor is the requesting actor; used as defense-in-depth against self-approval.
	Actor string `json:"actor,omitempty"`
}

// ApprovalConsumeOut is the authoritative server-signed consumption receipt.
type ApprovalConsumeOut struct {
	// Status is "consumed".
	Status string `json:"status"`
	// ReceiptID is the server-minted receipt identifier (rcpt_...).
	ReceiptID string `json:"receipt_id"`
	// ApprovalID is the consumed approval identifier.
	ApprovalID string `json:"approval_id"`
	// OrgID is the validated tenant org that owns the approval.
	OrgID string `json:"org_id"`
	// WorkflowID is the workflow bound to this approval, when set.
	WorkflowID string `json:"workflow_id,omitempty"`
	// Action is the exact authorized operation/action.
	Action string `json:"action"`
	// PayloadHash is the bound canonical digest.
	PayloadHash string `json:"payload_hash"`
	// Principal is the executor that spent the approval: the IAM subject the
	// plane attested on the consuming call, never a value the caller stated.
	Principal string `json:"principal,omitempty"`
	// Actor is the human approver who decided the approval (decidedBy).
	Actor string `json:"actor"`
	// ActorKind is "person".
	ActorKind string `json:"actor_kind"`
	// RequestedBy is the original requester recorded on the approval.
	RequestedBy string `json:"requested_by,omitempty"`
	// ConsumedAt is the server RFC 3339 UTC consumption timestamp.
	ConsumedAt string `json:"consumed_at"`
	// ConsumedByKey is the exact idempotency/stage key that consumed the approval.
	ConsumedByKey string `json:"consumed_by_key"`
	// Signature is the server-computed SHA-256 receipt digest over canonical fields.
	Signature string `json:"signature"`
}
