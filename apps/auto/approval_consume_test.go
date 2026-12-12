package auto

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
)

func TestAutoApprovalConsumePeerPlane(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	svc := &cloud.Service[state]{State: state{store: store}}
	o := ops{s: svc}
	ctxAcme := cloud.ForCaller(context.Background(), "solar-acme", "u-acme")
	ctxBeta := cloud.ForCaller(context.Background(), "solar-beta", "u-beta")

	seed := func(org, id, op, target, actor, decidedBy, digest, status string, expiresAt int64) {
		t.Helper()
		a, err := store.RequestApproval(context.Background(), Approval{
			ID:            id,
			Org:           org,
			RunID:         "run-" + id,
			Step:          "gate",
			Operation:     op,
			Actor:         actor,
			Target:        target,
			ParamsDigest:  digest,
			Params:        "{}",
			PolicyVersion: approvalPolicyVersion,
			Approver:      "org:admin",
			Reason:        "solar gate",
			Created:       time.Now().Add(-time.Minute).UnixMilli(),
			ExpiresAt:     expiresAt,
		})
		if err != nil {
			t.Fatalf("RequestApproval(%s): %v", id, err)
		}
		if status != approvalPending {
			ok, err := store.DecideApproval(context.Background(), a, status, decidedBy, "", time.Now().UnixMilli(), approvalPolicyVersion, digest)
			if err != nil || !ok {
				t.Fatalf("DecideApproval(%s): ok=%v err=%v", id, ok, err)
			}
		}
	}

	soon := time.Now().Add(time.Hour).UnixMilli()

	t.Run("atomic consume, same-key replay, and new-key conflict", func(t *testing.T) {
		seed("solar-acme", "appr-plane-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract/objects/opportunities/opp-1",
			"rep@acme.test", "owner@acme.test", "sha256-ctr-1", approvalApproved, soon)

		in := &client.ApprovalConsumeIn{
			Approval:       "appr-plane-1",
			Operation:      "solar.lead_to_pto.contract",
			Target:         "flows/wf-1/stages/contract/objects/opportunities/opp-1",
			Digest:         "sha256-ctr-1",
			IdempotencyKey: "stage-ctr-1",
			ConsumerKey:    "stage-ctr-1",
		}
		r1, err := o.planeConsumeApproval(ctxAcme, in)
		if err != nil {
			t.Fatalf("first consume: %v", err)
		}
		if r1.Status != "consumed" || r1.ReceiptID == "" || r1.Signature == "" {
			t.Fatalf("unexpected receipt: %+v", r1)
		}
		// Exact same key replays same receipt.
		r2, err := o.planeConsumeApproval(ctxAcme, in)
		if err != nil || r2.ReceiptID != r1.ReceiptID {
			t.Fatalf("same-key replay = (%+v, %v), want %s", r2, err, r1.ReceiptID)
		}
		// New key -> 409 Conflict.
		in2 := *in
		in2.IdempotencyKey = "stage-ctr-2"
		in2.ConsumerKey = "stage-ctr-2"
		if _, err := o.planeConsumeApproval(ctxAcme, &in2); statusOf(err) != http.StatusConflict {
			t.Fatalf("new-key reuse status = %d (%v), want 409", statusOf(err), err)
		}
		// Empty key -> 409 Conflict (never wildcard).
		inEmpty := *in
		inEmpty.IdempotencyKey = ""
		inEmpty.ConsumerKey = ""
		if _, err := o.planeConsumeApproval(ctxAcme, &inEmpty); statusOf(err) != http.StatusConflict {
			t.Fatalf("empty-key reuse status = %d (%v), want 409", statusOf(err), err)
		}
	})

	t.Run("16x concurrent distinct keys yields exact 1 winner", func(t *testing.T) {
		seed("solar-acme", "appr-race-1", "solar.lead_to_pto.pto", "flows/wf-1/stages/pto/objects/opportunities/opp-1",
			"rep@acme.test", "owner@acme.test", "sha256-pto-race", approvalApproved, soon)

		var wins, conflicts atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, err := o.planeConsumeApproval(ctxAcme, &client.ApprovalConsumeIn{
					Approval:       "appr-race-1",
					Operation:      "solar.lead_to_pto.pto",
					Target:         "flows/wf-1/stages/pto/objects/opportunities/opp-1",
					Digest:         "sha256-pto-race",
					IdempotencyKey: "race-" + string(rune('a'+idx)),
					ConsumerKey:    "race-" + string(rune('a'+idx)),
				})
				if err == nil {
					wins.Add(1)
				} else if statusOf(err) == http.StatusConflict {
					conflicts.Add(1)
				} else {
					t.Errorf("unexpected race error: %v", err)
				}
			}(i)
		}
		wg.Wait()
		if wins.Load() != 1 || conflicts.Load() != 15 {
			t.Fatalf("wins=%d conflicts=%d, want 1/15", wins.Load(), conflicts.Load())
		}
	})

	t.Run("cross-tenant, expired, self-approved, and machine-approved refused", func(t *testing.T) {
		seed("solar-acme", "appr-sec-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract",
			"rep@acme.test", "owner@acme.test", "sha256-sec-1", approvalApproved, soon)
		if _, err := o.planeConsumeApproval(ctxBeta, &client.ApprovalConsumeIn{
			Approval: "appr-sec-1", Operation: "solar.lead_to_pto.contract", Target: "flows/wf-1/stages/contract", Digest: "sha256-sec-1",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("cross-tenant status = %d (%v), want 403", statusOf(err), err)
		}

		seed("solar-acme", "appr-exp-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract",
			"rep@acme.test", "owner@acme.test", "sha256-exp-1", approvalApproved, soon)
		if _, err := store.db.ExecContext(context.Background(), `UPDATE automations_approvals SET expires_at=$1 WHERE id=$2`, time.Now().Add(-time.Second).UnixMilli(), "appr-exp-1"); err != nil {
			t.Fatalf("backdate expires_at: %v", err)
		}
		if _, err := o.planeConsumeApproval(ctxAcme, &client.ApprovalConsumeIn{
			Approval: "appr-exp-1", Operation: "solar.lead_to_pto.contract", Target: "flows/wf-1/stages/contract", Digest: "sha256-exp-1",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("expired status = %d (%v), want 403", statusOf(err), err)
		}

		seed("solar-acme", "appr-self-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract",
			"owner@acme.test", "owner@acme.test", "sha256-self-1", approvalApproved, soon)
		if _, err := o.planeConsumeApproval(ctxAcme, &client.ApprovalConsumeIn{
			Approval: "appr-self-1", Operation: "solar.lead_to_pto.contract", Target: "flows/wf-1/stages/contract", Digest: "sha256-self-1",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("self-approved status = %d (%v), want 403", statusOf(err), err)
		}

		seed("solar-acme", "appr-bot-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract",
			"rep@acme.test", "agent:solar-bot", "sha256-bot-1", approvalApproved, soon)
		if _, err := o.planeConsumeApproval(ctxAcme, &client.ApprovalConsumeIn{
			Approval: "appr-bot-1", Operation: "solar.lead_to_pto.contract", Target: "flows/wf-1/stages/contract", Digest: "sha256-bot-1",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("machine-approved status = %d (%v), want 403", statusOf(err), err)
		}
	})
}

func TestAutoApprovalConsume_CustomerMessageInboxAndDigestBound(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	svc := &cloud.Service[state]{State: state{store: store}}
	o := ops{s: svc}
	ctxCarbon := cloud.ForCaller(context.Background(), "carbon", "u-carbon")
	ctxOther := cloud.ForCaller(context.Background(), "other-store", "u-other-store")

	if got, err := validateDecisionScope(ScopeCustomerMessage); err != nil || got != ScopeCustomerMessage {
		t.Fatalf("validateDecisionScope(%q) = (%q, %v), want admitted", ScopeCustomerMessage, got, err)
	}

	createInboxDecision := func(org, cardID, apprID, actor, decidedBy, msgDigest, status string, expiresAt int64) {
		t.Helper()
		cont := ContinuationPayload{
			Action:      ScopeCustomerMessage,
			Environment: "sandbox",
			Metadata:    map[string]string{"digest": msgDigest},
		}
		paramsJSON, err := canonicalContinuationJSON(cont)
		if err != nil {
			t.Fatalf("canonicalContinuationJSON: %v", err)
		}
		taskID := "task-" + cardID
		target := inboxApprovalTarget(taskID, cardID)
		now := time.Now().Add(-time.Minute).UnixMilli()
		card := inboxCardRow{
			ID:        cardID,
			Org:       org,
			Type:      CardTypeDecision,
			Title:     "Approve order email",
			TaskID:    taskID,
			Scope:     ScopeCustomerMessage,
			Status:    CardStatusNeedsYou,
			CreatedAt: now,
			UpdatedAt: now,
		}
		appr := &Approval{
			ID:            apprID,
			Org:           org,
			RunID:         taskID,
			Step:          cardID,
			Operation:     ScopeCustomerMessage,
			Actor:         actor,
			Target:        target,
			ParamsDigest:  approvalDigest(org, ScopeCustomerMessage, actor, target, paramsJSON),
			Params:        paramsJSON,
			PolicyVersion: approvalPolicyVersion,
			Approver:      "org:admin",
			Reason:        "customer order confirmation",
			Status:        approvalPending,
			Created:       now,
			ExpiresAt:     expiresAt,
		}
		contRow := &taskContinuationRow{
			Org:              org,
			CardID:           cardID,
			TaskID:           taskID,
			Scope:            ScopeCustomerMessage,
			Status:           TaskStatusPaused,
			ContinuationJSON: paramsJSON,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if _, err := store.CreateInboxCard(context.Background(), card, appr, contRow); err != nil {
			t.Fatalf("CreateInboxCard(%s): %v", cardID, err)
		}
		if status == approvalApproved {
			ok, err := store.ClaimDecisionApproval(context.Background(), org, cardID, *appr, decidedBy, "approved", time.Now().UnixMilli(), approvalPolicyVersion, appr.ParamsDigest)
			if err != nil || !ok {
				t.Fatalf("ClaimDecisionApproval(%s): ok=%v err=%v", cardID, ok, err)
			}
		}
	}

	soon := time.Now().Add(time.Hour).UnixMilli()

	t.Run("inbox decision card consume, sync, same-key replay, new-key 409, cross-org 403, forged digest 403", func(t *testing.T) {
		const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		createInboxDecision("carbon", "card_cm_1", "appr_cm_1", "human:ops@carbon.ie", "owner@carbon.ie", digest, approvalApproved, soon)

		// Cross-org cannot see or consume carbon's approval.
		if _, err := o.planeConsumeApproval(ctxOther, &client.ApprovalConsumeIn{
			Operation: ScopeCustomerMessage, Digest: digest, IdempotencyKey: "ord_1:confirmation",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("cross-org status = %d (%v), want 403", statusOf(err), err)
		}

		// Forged digest cannot match carbon's approval.
		if _, err := o.planeConsumeApproval(ctxCarbon, &client.ApprovalConsumeIn{
			Operation: ScopeCustomerMessage, Digest: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", IdempotencyKey: "ord_1:confirmation",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("forged digest status = %d (%v), want 403", statusOf(err), err)
		}

		// Valid digest-bound consume succeeds once and syncs Inbox card + continuation.
		r1, err := o.planeConsumeApproval(ctxCarbon, &client.ApprovalConsumeIn{
			Operation: ScopeCustomerMessage, Digest: digest, IdempotencyKey: "ord_1:confirmation", ConsumerKey: "ord_1:confirmation",
		})
		if err != nil {
			t.Fatalf("valid consume: %v", err)
		}
		if r1.Status != approvalConsumed || r1.ApprovalID != "appr_cm_1" || r1.OrgID != "carbon" || r1.Signature == "" {
			t.Fatalf("unexpected receipt: %+v", r1)
		}
		row, err := store.Approval(context.Background(), "carbon", "appr_cm_1")
		if err != nil || row.Status != approvalConsumed {
			t.Fatalf("approval row = (%+v, %v), want consumed", row, err)
		}
		card, err := store.GetInboxCard(context.Background(), "carbon", "card_cm_1")
		if err != nil || card.Resolution != approvalConsumed {
			t.Fatalf("inbox card resolution = (%q, %v), want consumed", card.Resolution, err)
		}

		// Exact same idempotency key replays safely (crash recovery).
		r2, err := o.planeConsumeApproval(ctxCarbon, &client.ApprovalConsumeIn{
			Operation: ScopeCustomerMessage, Digest: digest, IdempotencyKey: "ord_1:confirmation", ConsumerKey: "ord_1:confirmation",
		})
		if err != nil || r2.ReceiptID != r1.ReceiptID {
			t.Fatalf("same-key retry = (%+v, %v), want %s", r2, err, r1.ReceiptID)
		}

		// Replay under a different message key is refused 409 Conflict.
		if _, err := o.planeConsumeApproval(ctxCarbon, &client.ApprovalConsumeIn{
			Operation: ScopeCustomerMessage, Digest: digest, IdempotencyKey: "ord_2:confirmation", ConsumerKey: "ord_2:confirmation",
		}); statusOf(err) != http.StatusConflict {
			t.Fatalf("new-key replay status = %d (%v), want 409", statusOf(err), err)
		}
	})

	t.Run("self-approved with human prefix, machine approver, and expired refused", func(t *testing.T) {
		const dSelf = "1111111111111111111111111111111111111111111111111111111111111111"
		createInboxDecision("carbon", "card_cm_self", "appr_cm_self", "human:owner@carbon.ie", "owner@carbon.ie", dSelf, approvalApproved, soon)
		if _, err := o.planeConsumeApproval(ctxCarbon, &client.ApprovalConsumeIn{
			Operation: ScopeCustomerMessage, Digest: dSelf, IdempotencyKey: "ord_self:confirmation",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("self-approved human: prefix status = %d (%v), want 403", statusOf(err), err)
		}

		const dBot = "2222222222222222222222222222222222222222222222222222222222222222"
		createInboxDecision("carbon", "card_cm_bot", "appr_cm_bot", "agent:commerce", "agent:bot", dBot, approvalApproved, soon)
		if _, err := o.planeConsumeApproval(ctxCarbon, &client.ApprovalConsumeIn{
			Operation: ScopeCustomerMessage, Digest: dBot, IdempotencyKey: "ord_bot:confirmation",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("machine approver status = %d (%v), want 403", statusOf(err), err)
		}

		const dExp = "3333333333333333333333333333333333333333333333333333333333333333"
		createInboxDecision("carbon", "card_cm_exp", "appr_cm_exp", "human:ops@carbon.ie", "owner@carbon.ie", dExp, approvalApproved, soon)
		if _, err := store.db.ExecContext(context.Background(), `UPDATE automations_approvals SET expires_at=$1 WHERE id=$2`, time.Now().Add(-time.Second).UnixMilli(), "appr_cm_exp"); err != nil {
			t.Fatalf("backdate expires_at: %v", err)
		}
		if _, err := o.planeConsumeApproval(ctxCarbon, &client.ApprovalConsumeIn{
			Operation: ScopeCustomerMessage, Digest: dExp, IdempotencyKey: "ord_exp:confirmation",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("expired status = %d (%v), want 403", statusOf(err), err)
		}
	})

	t.Run("16x concurrent distinct keys on customer.message yields exact 1 winner", func(t *testing.T) {
		const dRace = "4444444444444444444444444444444444444444444444444444444444444444"
		createInboxDecision("carbon", "card_cm_race", "appr_cm_race", "agent:commerce", "owner@carbon.ie", dRace, approvalApproved, soon)

		var wins, conflicts atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, err := o.planeConsumeApproval(ctxCarbon, &client.ApprovalConsumeIn{
					Operation:      ScopeCustomerMessage,
					Digest:         dRace,
					IdempotencyKey: "ord_race_" + string(rune('a'+idx)) + ":confirmation",
				})
				if err == nil {
					wins.Add(1)
				} else if statusOf(err) == http.StatusConflict {
					conflicts.Add(1)
				} else {
					t.Errorf("unexpected race error: %v", err)
				}
			}(i)
		}
		wg.Wait()
		if wins.Load() != 1 || conflicts.Load() != 15 {
			t.Fatalf("wins=%d conflicts=%d, want 1/15", wins.Load(), conflicts.Load())
		}
	})
}


func TestAutoApprovalConsumeRequiresVerifiedCallerAndBindsReplay(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	svc := &cloud.Service[state]{State: state{store: store}}
	o := ops{s: svc}
	soon := time.Now().Add(time.Hour).UnixMilli()
	a, err := store.RequestApproval(context.Background(), Approval{
		ID:            "appr-iam-1",
		Org:           "solar-acme",
		RunID:         "run-iam-1",
		Step:          "gate",
		Operation:     "solar.lead_to_pto.contract",
		Actor:         "rep@acme.test",
		Target:        "flows/wf-1/stages/contract",
		ParamsDigest:  "sha256-iam-1",
		Params:        "{}",
		PolicyVersion: approvalPolicyVersion,
		Approver:      "org:admin",
		Reason:        "iam gate",
		Created:       time.Now().Add(-time.Minute).UnixMilli(),
		ExpiresAt:     soon,
	})
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}
	if ok, err := store.DecideApproval(context.Background(), a, approvalApproved, "owner@acme.test", "", time.Now().UnixMilli(), approvalPolicyVersion, "sha256-iam-1"); err != nil || !ok {
		t.Fatalf("DecideApproval: ok=%v err=%v", ok, err)
	}

	in := &client.ApprovalConsumeIn{
		Approval:       "appr-iam-1",
		Operation:      "solar.lead_to_pto.contract",
		Target:         "flows/wf-1/stages/contract",
		Digest:         "sha256-iam-1",
		IdempotencyKey: "idem-iam-1",
		ConsumerKey:    "idem-iam-1",
	}

	// 1. Org-only context with NO authenticated subject MUST fail 401.
	if _, err := o.planeConsumeApproval(cloud.For(context.Background(), "solar-acme"), in); statusOf(err) != http.StatusUnauthorized {
		t.Fatalf("org-only plane consume = %v, want 401", err)
	}

	// 2. Spoofed payload Principal conflicting with authenticated caller MUST fail 403.
	spoof := *in
	spoof.Principal = "u-spoofed"
	if _, err := o.planeConsumeApproval(cloud.ForCaller(context.Background(), "solar-acme", "u-alice"), &spoof); statusOf(err) != http.StatusForbidden {
		t.Fatalf("spoofed principal = %v, want 403", err)
	}

	// 3. Approver attempting to consume own approval as authenticated caller MUST fail 403.
	if _, err := o.planeConsumeApproval(cloud.ForCaller(context.Background(), "solar-acme", "owner@acme.test"), in); statusOf(err) != http.StatusForbidden {
		t.Fatalf("self-approving executor = %v, want 403", err)
	}

	// 4. Legitimate authenticated caller consumes and receives receipt stamped with u-alice.
	r1, err := o.planeConsumeApproval(cloud.ForCaller(context.Background(), "solar-acme", "u-alice"), in)
	if err != nil {
		t.Fatalf("legitimate consume: %v", err)
	}
	if r1.Principal != "u-alice" {
		t.Fatalf("receipt.Principal = %q, want u-alice", r1.Principal)
	}

	// 5. Same authenticated caller replaying same Idempotency-Key succeeds.
	r2, err := o.planeConsumeApproval(cloud.ForCaller(context.Background(), "solar-acme", "u-alice"), in)
	if err != nil || r2.ReceiptID != r1.ReceiptID {
		t.Fatalf("same-subject replay = (%+v, %v), want %s", r2, err, r1.ReceiptID)
	}

	// 6. Different authenticated caller in SAME org replaying same Idempotency-Key MUST fail 403.
	if _, err := o.planeConsumeApproval(cloud.ForCaller(context.Background(), "solar-acme", "u-bob"), in); statusOf(err) != http.StatusForbidden {
		t.Fatalf("cross-subject replay = %v, want 403", err)
	}
}
