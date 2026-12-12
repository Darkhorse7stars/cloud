package auto

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/once"
	"zap-proto.io/zip"
)

// exposeApprovalConsume publishes the peer-plane approval consumption operation
// so sibling subsystems (such as apps/flow) can atomically spend an approval
// across process boundaries without importing apps/auto.
func exposeApprovalConsume(o ops) {
	cloud.Plane().Post("/auto/approval/consume", o.planeConsumeApproval,
		zip.WithOperationID(client.AutoApprovalConsume),
		zip.WithSummary("Atomically verify and consume one approved HIP-1452 approval record"))
}

// planeConsumeApproval is the internal plane handler for client.AutoApprovalConsume.
// Both tenant and caller subject come strictly from the verified caller context
// (cloud.RequireCaller), never from payload fields or org-only anonymous contexts.
func (o ops) planeConsumeApproval(ctx context.Context, in *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
	org, callerSubject, err := cloud.RequireCaller(ctx)
	if err != nil {
		return nil, err
	}
	if stated := strings.TrimSpace(in.Principal); stated != "" && stated != callerSubject {
		return nil, zip.ErrForbidden("approval_principal_mismatch: payload principal does not match authenticated caller")
	}
	return o.consumeApprovalCore(ctx, org, callerSubject, in)
}

func isMachineActor(actor string) bool {
	a := strings.ToLower(strings.TrimSpace(actor))
	if a == "" {
		return true
	}
	if a == "bot" || a == "agent" || a == "system" || a == "service" || a == "worker" {
		return true
	}
	for _, pfx := range []string{"app:", "bot:", "agent:", "system:", "service:", "worker:", "machine:"} {
		if strings.HasPrefix(a, pfx) {
			return true
		}
	}
	return false
}

func signApprovalReceipt(org string, r *client.ApprovalConsumeOut) string {
	b, _ := json.Marshal(struct {
		Org           string `json:"org"`
		ReceiptID     string `json:"receipt_id"`
		ApprovalID    string `json:"approval_id"`
		WorkflowID    string `json:"workflow_id"`
		Action        string `json:"action"`
		PayloadHash   string `json:"payload_hash"`
		Principal     string `json:"principal"`
		Actor         string `json:"actor"`
		RequestedBy   string `json:"requested_by"`
		ConsumedAt    string `json:"consumed_at"`
		ConsumedByKey string `json:"consumed_by_key"`
	}{
		Org:           org,
		ReceiptID:     r.ReceiptID,
		ApprovalID:    r.ApprovalID,
		WorkflowID:    r.WorkflowID,
		Action:        r.Action,
		PayloadHash:   r.PayloadHash,
		Principal:     r.Principal,
		Actor:         r.Actor,
		RequestedBy:   r.RequestedBy,
		ConsumedAt:    r.ConsumedAt,
		ConsumedByKey: r.ConsumedByKey,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (o ops) consumeApprovalCore(ctx context.Context, org, callerSubject string, in *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
	id := strings.TrimSpace(in.Approval)
	op := strings.TrimSpace(in.Operation)
	target := strings.TrimSpace(in.Target)
	digest := strings.TrimSpace(in.Digest)
	if op == "" || digest == "" {
		return nil, zip.ErrBadRequest("auto: action/operation and payload_hash/digest are required")
	}
	idemKey, err := once.Clean("Idempotency-Key", in.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if id == "" && idemKey == "" {
		return nil, zip.ErrBadRequest("auto: approval id or idempotencyKey is required")
	}
	consumerKey := strings.TrimSpace(in.ConsumerKey)
	if consumerKey == "" {
		consumerKey = idemKey
	}

	st := o.s.State.store
	var a Approval
	if id != "" {
		a, err = st.Approval(ctx, org, id)
	} else {
		a, err = st.ApprovalByDigest(ctx, org, op, target, digest, idemKey)
	}
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrForbidden("approval_unknown: approval does not exist in caller org")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "auto: approval store unavailable: %v", err)
	}

	// Verify scope, target, policy version, and digest bindings first.
	if a.PolicyVersion != approvalPolicyVersion {
		return nil, zip.ErrForbidden("approval_policy_mismatch: approval policy version no longer active")
	}
	if a.Operation != op {
		return nil, zip.ErrForbidden("approval_scope_mismatch: approval action does not match request")
	}
	if target != "" && a.Target != target {
		return nil, zip.ErrForbidden("approval_scope_mismatch: approval target does not match request")
	}
	if !approvalBindsDigest(org, a, digest) {
		return nil, zip.ErrConflict("approval_payload_hash_mismatch: approval payload digest does not match request")
	}

	// Verify human approver and reject self-approval or machine approvers.
	if a.Status == approvalApproved || a.Status == approvalConsumed {
		decider := strings.TrimPrefix(strings.TrimSpace(a.DecidedBy), "human:")
		requester := strings.TrimPrefix(strings.TrimSpace(a.Actor), "human:")
		if isMachineActor(decider) {
			return nil, zip.ErrForbidden("self_or_machine_approval_forbidden: approver must be a human actor")
		}
		if requester == "" || (!strings.HasPrefix(strings.ToLower(requester), "agent:") && isMachineActor(requester)) {
			return nil, zip.ErrForbidden("self_or_machine_approval_forbidden: requester must be a human or named agent actor")
		}
		if strings.EqualFold(decider, requester) {
			return nil, zip.ErrForbidden("self_or_machine_approval_forbidden: requester cannot approve own action")
		}
		if reqActor := strings.TrimPrefix(strings.TrimSpace(in.Actor), "human:"); reqActor != "" && strings.EqualFold(decider, reqActor) {
			return nil, zip.ErrForbidden("self_or_machine_approval_forbidden: approver cannot self-approve execution")
		}
		if callerNorm := strings.TrimPrefix(strings.TrimSpace(callerSubject), "human:"); callerNorm != "" && strings.EqualFold(decider, callerNorm) {
			return nil, zip.ErrForbidden("self_or_machine_approval_forbidden: authenticated executor cannot consume own approval")
		}
	}

	now := time.Now().UTC()
	nowMs := now.UnixMilli()

	// If already consumed: allow idempotent replay ONLY for exact non-empty
	// Idempotency-Key AND matching authenticated subject, org, operation, and digest.
	if a.Status == approvalConsumed || a.ConsumedBy != "" {
		if idemKey != "" && a.ConsumedBy == idemKey && a.ConsumedReceipt != "" {
			var prev client.ApprovalConsumeOut
			if json.Unmarshal([]byte(a.ConsumedReceipt), &prev) == nil && prev.Status == approvalConsumed {
				if prev.Principal == "" || prev.Principal != callerSubject || prev.OrgID != org || prev.Action != op || prev.PayloadHash != a.ParamsDigest {
					return nil, zip.ErrForbidden("approval_replay_principal_mismatch: consumed receipt belongs to a different authenticated caller or execution")
				}
				return &prev, nil
			}
		}
		return nil, zip.ErrConflict("approval_already_consumed: approval is single-use and already spent")
	}

	// Reject non-approved or expired approvals (server stored expires_at is authoritative).
	switch a.Status {
	case approvalDenied:
		return nil, zip.ErrForbidden("approval_rejected: approval was denied")
	case approvalExpired:
		return nil, zip.ErrForbidden("approval_expired: approval has expired")
	case approvalPending:
		return nil, zip.ErrForbidden("approval_not_approved: approval is still pending")
	case approvalApproved:
		if a.ExpiresAt <= nowMs {
			return nil, zip.ErrForbidden("approval_expired: approval has expired")
		}
	default:
		return nil, zip.ErrForbidden("approval_not_approved: approval cannot be consumed")
	}

	receiptID := mint.ID("rcpt")
	storedConsumedBy := idemKey
	if storedConsumedBy == "" {
		// Non-empty sentinel so an unkeyed consumption can NEVER match a subsequent retry.
		storedConsumedBy = "once:" + receiptID
	}
	wfID := strings.TrimSpace(in.WorkflowID)
	if wfID == "" {
		wfID = a.RunID
	}
	consumedByKey := consumerKey
	if consumedByKey == "" {
		consumedByKey = receiptID
	}
	receipt := &client.ApprovalConsumeOut{
		Status:        approvalConsumed,
		ReceiptID:     receiptID,
		ApprovalID:    a.ID,
		OrgID:         org,
		WorkflowID:    wfID,
		Action:        a.Operation,
		PayloadHash:   a.ParamsDigest,
		Principal:     callerSubject,
		Actor:         a.DecidedBy,
		ActorKind:     "person",
		RequestedBy:   a.Actor,
		ConsumedAt:    now.Format(time.RFC3339Nano),
		ConsumedByKey: consumedByKey,
	}
	receipt.Signature = signApprovalReceipt(org, receipt)
	receiptBytes, err := json.Marshal(receipt)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "auto: marshal receipt: %v", err)
	}

	won, err := st.ConsumeApproval(ctx, org, a.ID, op, target, a.ParamsDigest, storedConsumedBy, string(receiptBytes), approvalPolicyVersion, nowMs)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "auto: consume approval: %v", err)
	}
	if won {
		return receipt, nil
	}

	// Lost a concurrent race: re-read authoritative row to distinguish exact same-key
	// idempotent retry from single-use conflict or expiry.
	cur, err := st.Approval(ctx, org, a.ID)
	if err != nil {
		return nil, zip.ErrConflict("approval_already_consumed: approval was consumed concurrently")
	}
	if cur.Status == approvalConsumed || cur.ConsumedBy != "" {
		if idemKey != "" && cur.ConsumedBy == idemKey && cur.ConsumedReceipt != "" {
			var prev client.ApprovalConsumeOut
			if json.Unmarshal([]byte(cur.ConsumedReceipt), &prev) == nil && prev.Status == approvalConsumed {
				if prev.Principal == "" || prev.Principal != callerSubject || prev.OrgID != org || prev.Action != op || prev.PayloadHash != a.ParamsDigest {
					return nil, zip.ErrForbidden("approval_replay_principal_mismatch: consumed receipt belongs to a different authenticated caller or execution")
				}
				return &prev, nil
			}
		}
		return nil, zip.ErrConflict("approval_already_consumed: approval is single-use and already spent")
	}
	if cur.ExpiresAt <= nowMs || cur.Status == approvalExpired {
		return nil, zip.ErrForbidden("approval_expired: approval has expired")
	}
	return nil, zip.ErrConflict("approval_already_consumed: approval could not be consumed")
}
