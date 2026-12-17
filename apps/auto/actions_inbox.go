package auto

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
)

// actions_inbox.go registers the native "inbox" connector so flows and MCP
// agents can enqueue human-in-the-loop approvals (HIP-1452) and status/todo
// cards directly into the caller org's Hanzo Inbox without an external HTTP hop.
//
// Every decision card writes an authoritative row in automations_approvals and
// a paused automations_task_continuations row, bound by canonical SHA-256
// ParamsDigest and validated against allowedDecisionScopes (never wildcards,
// never prod deploys). Approval still requires a signed human org-admin who is
// not the requester.
func init() {
	provider.RegisterActions("inbox", "Hanzo Inbox", map[string]*provider.Action{
		"request_approval": {
			Name:        "request_approval",
			DisplayName: "Request Inbox Approval",
			Description: "Enqueue a human-in-the-loop decision card into Hanzo Inbox (HIP-1452) with an exact allowed scope (e.g. social.post, campaign.send, outreach.send, credit.grant, mail.send).",
			Props: []provider.PropSpec{
				{Name: "title", Type: "string", Required: true, Description: "Short headline shown in Inbox."},
				{Name: "scope", Type: "string", Required: true, Description: "Exact authorized action scope (e.g. social.post, campaign.send, outreach.send, credit.grant, mail.send)."},
				{Name: "summary", Type: "string", Description: "Context or drafted content preview for the human reviewer."},
				{Name: "why", Type: "string", Description: "Rationale or risk summary for approval."},
				{Name: "recommendedAction", Type: "string", Description: "Recommended human action."},
				{Name: "taskId", Type: "string", Description: "Task ID to pause until approval (auto-minted if empty)."},
				{Name: "approver", Type: "string", Description: "Optional specific org-admin user ID."},
				{Name: "workspace", Type: "string", Description: "Optional workspace or project scope."},
				{Name: "agent", Type: "string", Description: "Originating agent or workflow identifier."},
				{Name: "ttlSeconds", Type: "number", Description: "Expiry TTL in seconds (default 86400, max 604800)."},
				{Name: "metadata", Type: "object", Description: "Bounded key/value metadata bound into the approval digest."},
			},
			Run: runInboxRequestApproval,
		},
		"notify": {
			Name:        "notify",
			DisplayName: "Create Inbox Card",
			Description: "Post a read or todo card into the org's Hanzo Inbox for audit receipts, milestone alerts, or manual follow-up.",
			Props: []provider.PropSpec{
				{Name: "title", Type: "string", Required: true, Description: "Short headline shown in Inbox."},
				{Name: "type", Type: "string", Description: "Card type: read (default) or todo."},
				{Name: "summary", Type: "string", Description: "Body summary shown on the card."},
				{Name: "why", Type: "string", Description: "Why this card was created."},
				{Name: "recommendedAction", Type: "string", Description: "Suggested follow-up action for a todo card."},
				{Name: "workspace", Type: "string", Description: "Optional workspace or project scope."},
				{Name: "agent", Type: "string", Description: "Originating agent or workflow identifier."},
			},
			Run: runInboxNotify,
		},
	}, nil)
}

func runInboxRequestApproval(ctx context.Context, rc provider.RunContext) (any, error) {
	if mounted == nil || mounted.State.store == nil {
		return nil, ErrNotMounted
	}
	org := strings.TrimSpace(rc.Org)
	if org == "" {
		return nil, fmt.Errorf("inbox request_approval: org is required")
	}
	title := strInput(rc.Input, "title")
	if title == "" {
		return nil, fmt.Errorf("inbox request_approval: title is required")
	}
	if len(title) > maxField {
		return nil, fmt.Errorf("inbox request_approval: title exceeds %d bytes", maxField)
	}
	scope, err := validateDecisionScope(strInput(rc.Input, "scope"))
	if err != nil {
		return nil, fmt.Errorf("inbox request_approval: %w", err)
	}
	summary := strInput(rc.Input, "summary")
	if len(summary) > maxField*4 {
		return nil, fmt.Errorf("inbox request_approval: summary exceeds maximum length")
	}
	taskID := strInput(rc.Input, "taskId")
	if taskID == "" {
		taskID = mint.ID("task")
	}
	agentName := strInput(rc.Input, "agent")
	if agentName == "" {
		agentName = "hanzo-flow"
	}
	owner, _ := principal.SubjectFrom(ctx)
	owner = strings.TrimSpace(owner)
	actor := "agent:" + agentName
	if owner != "" {
		actor = owner
	}

	meta := map[string]string{}
	if rawMeta, ok := rc.Input["metadata"].(map[string]any); ok {
		for k, v := range rawMeta {
			ks := strings.TrimSpace(k)
			if ks == "" {
				continue
			}
			switch tv := v.(type) {
			case string:
				meta[ks] = tv
			default:
				if b, merr := json.Marshal(tv); merr == nil {
					meta[ks] = string(b)
				}
			}
		}
	}
	contPayload := ContinuationPayload{
		Action:      scope,
		Environment: "sandbox",
		Repo:        strInput(rc.Input, "repo"),
		Image:       strInput(rc.Input, "image"),
		ResumeToken: strInput(rc.Input, "resumeToken"),
		Metadata:    meta,
	}
	if err := validateContinuationScope(scope, &contPayload); err != nil {
		return nil, fmt.Errorf("inbox request_approval: %w", err)
	}
	paramsJSON, err := canonicalContinuationJSON(contPayload)
	if err != nil {
		return nil, fmt.Errorf("inbox request_approval: %w", err)
	}

	ttl := defaultApprovalTTL
	if secs := int64(numInput(rc.Input, "ttlSeconds")); secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > maxApprovalTTL {
			d = maxApprovalTTL
		}
		ttl = d
	}

	now := time.Now().UnixMilli()
	cardID := mint.ID("card")
	runID := strInput(rc.Input, "workflowRunId")
	approvalRunID := runID
	if approvalRunID == "" {
		approvalRunID = taskID
	}
	why := strInput(rc.Input, "why")
	recAction := strInput(rc.Input, "recommendedAction")
	ws := strInput(rc.Input, "workspace")
	if ws == "" {
		ws = "default"
	}

	target := inboxApprovalTarget(taskID, cardID)
	digest := approvalDigest(org, scope, actor, target, paramsJSON)

	card := inboxCardRow{
		ID:                cardID,
		Org:               org,
		Workspace:         ws,
		Owner:             owner,
		Type:              CardTypeDecision,
		Title:             title,
		Summary:           summary,
		Agent:             agentName,
		TaskID:            taskID,
		WorkflowRunID:     runID,
		EvidenceJSON:      "[]",
		RecommendedAction: recAction,
		Why:               why,
		Scope:             scope,
		Status:            CardStatusNeedsYou,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	appr := &Approval{
		ID:            mint.ID("appr"),
		Org:           org,
		RunID:         approvalRunID,
		Step:          cardID,
		Operation:     scope,
		Actor:         actor,
		Target:        target,
		ParamsDigest:  digest,
		Params:        paramsJSON,
		PolicyVersion: approvalPolicyVersion,
		Approver:      strInput(rc.Input, "approver"),
		Reason:        clip(why),
		Status:        approvalPending,
		Created:       now,
		ExpiresAt:     now + ttl.Milliseconds(),
	}
	cont := &taskContinuationRow{
		Org:              org,
		CardID:           cardID,
		TaskID:           taskID,
		Workspace:        ws,
		Owner:            owner,
		WorkflowRunID:    runID,
		Scope:            scope,
		Status:           TaskStatusPaused,
		ContinuationJSON: paramsJSON,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	created, err := mounted.State.store.CreateInboxCard(ctx, card, appr, cont)
	if err != nil {
		return nil, fmt.Errorf("inbox request_approval: %w", err)
	}
	auditInbox(mounted, ctx, org, "inbox.decision.queued", created.ID, "ok", 201)
	return map[string]any{
		"cardId":        created.ID,
		"approvalId":    appr.ID,
		"taskId":        taskID,
		"org":           org,
		"scope":         scope,
		"status":        CardStatusNeedsYou,
		"paramsDigest":  digest,
		"policyVersion": approvalPolicyVersion,
		"expiresAt":     formatMillisRFC3339(appr.ExpiresAt),
	}, nil
}

func runInboxNotify(ctx context.Context, rc provider.RunContext) (any, error) {
	if mounted == nil || mounted.State.store == nil {
		return nil, ErrNotMounted
	}
	org := strings.TrimSpace(rc.Org)
	if org == "" {
		return nil, fmt.Errorf("inbox notify: org is required")
	}
	title := strInput(rc.Input, "title")
	if title == "" {
		return nil, fmt.Errorf("inbox notify: title is required")
	}
	if len(title) > maxField {
		return nil, fmt.Errorf("inbox notify: title exceeds %d bytes", maxField)
	}
	cardType := strings.ToLower(strInput(rc.Input, "type"))
	if cardType == "" {
		cardType = CardTypeRead
	}
	if cardType != CardTypeRead && cardType != CardTypeTodo {
		return nil, fmt.Errorf("inbox notify: type must be read or todo (use request_approval for decisions)")
	}
	summary := strInput(rc.Input, "summary")
	if len(summary) > maxField*4 {
		return nil, fmt.Errorf("inbox notify: summary exceeds maximum length")
	}
	agentName := strInput(rc.Input, "agent")
	if agentName == "" {
		agentName = "hanzo-flow"
	}
	ws := strInput(rc.Input, "workspace")
	if ws == "" {
		ws = "default"
	}
	owner, _ := principal.SubjectFrom(ctx)
	now := time.Now().UnixMilli()
	card := inboxCardRow{
		ID:                mint.ID("card"),
		Org:               org,
		Workspace:         ws,
		Owner:             strings.TrimSpace(owner),
		Type:              cardType,
		Title:             title,
		Summary:           summary,
		Agent:             agentName,
		EvidenceJSON:      "[]",
		RecommendedAction: strInput(rc.Input, "recommendedAction"),
		Why:               strInput(rc.Input, "why"),
		Status:            CardStatusNeedsYou,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	created, err := mounted.State.store.CreateInboxCard(ctx, card, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("inbox notify: %w", err)
	}
	auditInbox(mounted, ctx, org, "inbox.card.created", created.ID, "ok", 201)
	return map[string]any{
		"cardId": created.ID,
		"org":    org,
		"type":   cardType,
		"status": created.Status,
	}, nil
}
