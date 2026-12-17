package auto

// inbox.go — Unified Inbox attention cards, Home Pulse summary, and the scoped
// sandbox-to-Factory approval loop (HIP-1452, hanzo-inc/app#650).
//
// Extending apps/auto rather than introducing a second approval or job backend:
//   - Every decision card is backed by a row in automations_approvals (the one
//     authoritative HIP-1452 approval table), bound to (org, scope, actor,
//     target, canonical continuation params, digest, expiry, policy version).
//   - Creating a decision card for a task durably pauses the task in
//     automations_task_continuations with its continuation payload so pause
//     state survives store reload and process restart.
//   - Approving checks signed human principal + org-admin authority + exact
//     scope match + digest + expiry + policy version, atomically transitions the
//     approval once (idempotent on duplicate/concurrent clicks), resumes the
//     task exactly once, dispatches one scoped sandbox Factory build, and posts
//     a read card carrying the Factory build receipt back into Inbox.
//   - Denying transitions the approval to denied and leaves the task held with
//     zero Factory builds dispatched.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/client"
	platformpeer "hanzo.ai/cloud/client/platform"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// Card types for the unified Inbox attention stream.
const (
	CardTypeDecision = "decision"
	CardTypeTodo     = "todo"
	CardTypeRead     = "read"
)

// Card lifecycle statuses rendered by Home and Inbox.
const (
	CardStatusNeedsYou = "needs_you"
	CardStatusHeld     = "held"
	CardStatusAnswered = "answered"
)

// Durable task continuation statuses for paused/resumed work.
const (
	TaskStatusPaused     = "paused"
	TaskStatusResuming   = "resuming"
	TaskStatusResumed    = "resumed"
	TaskStatusDispatched = "dispatched"
	TaskStatusHeld       = "held"
	TaskStatusCompleted  = "completed"
	TaskStatusFailed     = "failed"
)

// Explicit, non-wildcard, non-production-deploy decision scopes admitted by
// the Inbox decision gate.
const (
	// ScopeFactoryBuildSandbox is the exact authorized action for dispatching one
	// sandbox Factory build (never a wildcard and never a production deployment).
	ScopeFactoryBuildSandbox = "factory.build.sandbox"
	// ScopeMailSend is the exact authorized action for policy-gated outbound email
	// approvals from apps/mail.
	ScopeMailSend = "mail.send"
	// ScopeMarketsPacketPublishExternal is the exact authorized action for scoped
	// external research packet distribution approvals from apps/markets.
	ScopeMarketsPacketPublishExternal = "markets.packet.publish_external"
	// ScopeCustomerMessage is the exact authorized action for human-approved
	// outbound customer order emails (confirmation, tracking) from apps/commerce.
	ScopeCustomerMessage = "customer.message"
	// ScopeSocialPost is the exact authorized action for human-approved social
	// posts published to connected org channels via apps/social or apps/provider.
	ScopeSocialPost = "social.post"
	// ScopeCampaignSend is the exact authorized action for human-approved email
	// and lifecycle marketing campaign dispatches.
	ScopeCampaignSend = "campaign.send"
	// ScopeOutreachSend is the exact authorized action for human-approved paced
	// outbound DM / creator / partner outreach batches.
	ScopeOutreachSend = "outreach.send"
	// ScopeCreditGrant is the exact authorized action for human-approved customer
	// or cohort credit grants (creator welcome, intern starter, founder comps).
	ScopeCreditGrant = "credit.grant"
)

// exactScopeRE restricts decision scopes to explicit dotted identifiers like
// "factory.build.sandbox" (lowercase alphanumerics, dots, underscores, hyphens;
// minimum two dot-separated segments, zero wildcards or whitespace).
var exactScopeRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z][a-z0-9_-]*)+$`)

// forbiddenScopeTokens are action/environment segments that may NEVER be
// authorized through an Inbox sandbox decision card without a separate
// production deployment / privileged authorization flow.
var forbiddenScopeTokens = []string{
	"prod", "production", "deploy", "deployment", "release", "publish", "promote", "rollback",
}

// allowedDecisionScopes is the closed set of exact action scopes that the
// Inbox decision executor admits today.
var allowedDecisionScopes = map[string]bool{
	ScopeFactoryBuildSandbox:          true,
	ScopeMailSend:                     true,
	ScopeMarketsPacketPublishExternal: true,
	ScopeCustomerMessage:              true,
	ScopeSocialPost:                   true,
	ScopeCampaignSend:                 true,
	ScopeOutreachSend:                 true,
	ScopeCreditGrant:                  true,
}

// EvidenceItem is one structured proof artifact attached to an Inbox card
// (test report, commit link, diffstat, artifact digest, or Factory build receipt).
type EvidenceItem struct {
	// Kind classifies the evidence item: test_report, diff, commit, artifact, link, or build_receipt.
	Kind string `json:"kind"`
	// Label is the short human-readable title rendered on the card.
	Label string `json:"label"`
	// URL is an ACL-protected deep link or artifact reference.
	URL string `json:"url,omitempty"`
	// Ref names a git commit SHA, branch, test suite, or external record id.
	Ref string `json:"ref,omitempty"`
	// Digest is the content hash (e.g. sha256:...) pinning the evidence revision.
	Digest string `json:"digest,omitempty"`
	// Summary is one concise sentence summarizing the evidence outcome.
	Summary string `json:"summary,omitempty"`
	// Command is the exact command executed to produce this evidence (e.g. test command).
	Command string `json:"command,omitempty"`
	// Passed records a boolean check outcome when the evidence is a verification run.
	Passed *bool `json:"passed,omitempty"`
	// Metadata carries optional structured key/value details (counts, duration, limitations).
	Metadata map[string]string `json:"metadata,omitempty"`
}

// ContinuationPayload is the durable execution state stored when a task pauses
// on a decision card. It survives store reload and process restart and is hashed
// into the authoritative approval record's ParamsDigest.
type ContinuationPayload struct {
	// Action is the exact scoped action to execute on resume (must equal the card's scope).
	Action string `json:"action"`
	// Environment names the target execution environment; must be "sandbox" for sandbox builds.
	Environment string `json:"environment,omitempty"`
	// Deploy is rejected if true on sandbox build continuations (fail-closed guard).
	Deploy bool `json:"deploy,omitempty"`
	// Repo is the repository clone URL or slug to build in Factory.
	Repo string `json:"repo,omitempty"`
	// SHA is the exact git commit SHA pinned for the Factory build.
	SHA string `json:"sha,omitempty"`
	// Branch is the git branch name when building a branch ref.
	Branch string `json:"branch,omitempty"`
	// Ref is the optional git ref to check out.
	Ref string `json:"ref,omitempty"`
	// Image is the output sandbox container image reference to build.
	Image string `json:"image,omitempty"`
	// Dockerfile is the optional Dockerfile path inside Repo.
	Dockerfile string `json:"dockerfile,omitempty"`
	// Context is the optional build context directory inside Repo.
	Context string `json:"context,omitempty"`
	// DockerTarget is the optional multi-stage build target.
	DockerTarget string `json:"dockerTarget,omitempty"`
	// Args are optional build arguments passed to Factory.
	Args map[string]string `json:"args,omitempty"`
	// Platforms are optional target <os>/<arch> build platforms.
	Platforms []string `json:"platforms,omitempty"`
	// ResumeToken is an opaque task-owned continuation cursor restored on resume.
	ResumeToken string `json:"resumeToken,omitempty"`
	// Metadata holds additional bounded continuation metadata.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// FactoryBuildRequest is the exact scoped sandbox build request handed to the
// Factory build executor once a decision approval commits.
type FactoryBuildRequest struct {
	// Org is the validated tenant organization owning the build.
	Org string `json:"org"`
	// TaskID is the paused task being resumed.
	TaskID string `json:"taskId"`
	// SessionID is the originating agent session, if any.
	SessionID string `json:"sessionId,omitempty"`
	// WorkflowRunID is the originating durable workflow run, if any.
	WorkflowRunID string `json:"workflowRunId,omitempty"`
	// CardID is the decision card authorizing this build.
	CardID string `json:"cardId"`
	// ApprovalID is the authoritative automations_approvals record ID.
	ApprovalID string `json:"approvalId"`
	// IdempotencyKey deterministically identifies this one approved build dispatch.
	IdempotencyKey string `json:"idempotencyKey"`
	// Scope is the exact authorized action (must be factory.build.sandbox).
	Scope string `json:"scope"`
	// Repo is the repository to build.
	Repo string `json:"repo"`
	// SHA is the commit SHA to build.
	SHA string `json:"sha"`
	// Branch is the optional branch name.
	Branch string `json:"branch,omitempty"`
	// Ref is the optional git ref.
	Ref string `json:"ref,omitempty"`
	// Image is the sandbox output image reference.
	Image string `json:"image"`
	// Dockerfile is the optional Dockerfile path.
	Dockerfile string `json:"dockerfile,omitempty"`
	// Context is the optional build context path.
	Context string `json:"context,omitempty"`
	// DockerTarget is the optional multi-stage build target.
	DockerTarget string `json:"dockerTarget,omitempty"`
	// Args are optional build arguments.
	Args map[string]string `json:"args,omitempty"`
	// Platforms are optional target platforms.
	Platforms []string `json:"platforms,omitempty"`
}

// FactoryBuildReceipt is the durable build receipt returned by Factory and
// recorded on both the approved decision card and the emitted read receipt card.
type FactoryBuildReceipt struct {
	// BuildJobID is Factory's unique build job identifier.
	BuildJobID string `json:"buildJobId"`
	// Status is the Factory build state (e.g. queued, succeeded).
	Status string `json:"status"`
	// RunnerPool is the runner pool that accepted the sandbox build.
	RunnerPool string `json:"runnerPool,omitempty"`
	// Image is the built sandbox image reference.
	Image string `json:"image,omitempty"`
	// Digest is the built image or artifact content digest when available.
	Digest string `json:"digest,omitempty"`
	// Repo is the repository that was built.
	Repo string `json:"repo,omitempty"`
	// SHA is the commit SHA that was built.
	SHA string `json:"sha,omitempty"`
	// Scope is the exact scope under which this build executed.
	Scope string `json:"scope"`
	// ApprovalID is the authoritative approval record that authorized the build.
	ApprovalID string `json:"approvalId"`
	// IdempotencyKey is the deterministic idempotency key for this dispatch.
	IdempotencyKey string `json:"idempotencyKey"`
	// DispatchedAt is when Factory accepted the build, RFC 3339 UTC.
	DispatchedAt string `json:"dispatchedAt"`
	// ArtifactURL is the link to the build artifact or manifest when available.
	ArtifactURL string `json:"artifactUrl,omitempty"`
	// LogsURL is the link to the build logs endpoint (/v1/build/{id}/logs).
	LogsURL string `json:"logsUrl,omitempty"`
}

// FactoryBuildExecutor dispatches a single scoped sandbox Factory build.
// Production defaults to calling apps/platform's PlatformBuild over the peer
// plane (defaultFactoryBuildExecutor).
type FactoryBuildExecutor func(ctx context.Context, req FactoryBuildRequest) (FactoryBuildReceipt, error)

var (
	factoryExecMu sync.RWMutex
	factoryExec   FactoryBuildExecutor = defaultFactoryBuildExecutor
)

// SetFactoryBuildExecutor overrides the Factory build executor for tests or
// custom host wiring and returns a restore function. Passing nil restores the
// production peer-plane executor.
func SetFactoryBuildExecutor(fn FactoryBuildExecutor) func() {
	factoryExecMu.Lock()
	prev := factoryExec
	if fn == nil {
		factoryExec = defaultFactoryBuildExecutor
	} else {
		factoryExec = fn
	}
	factoryExecMu.Unlock()
	return func() {
		factoryExecMu.Lock()
		factoryExec = prev
		factoryExecMu.Unlock()
	}
}

func currentFactoryBuildExecutor() FactoryBuildExecutor {
	factoryExecMu.RLock()
	fn := factoryExec
	factoryExecMu.RUnlock()
	if fn == nil {
		return defaultFactoryBuildExecutor
	}
	return fn
}

// defaultFactoryBuildExecutor invokes apps/platform's native Factory build
// endpoint over the internal peer plane, failing closed on any scope mismatch.
func defaultFactoryBuildExecutor(ctx context.Context, req FactoryBuildRequest) (FactoryBuildReceipt, error) {
	if req.Scope != ScopeFactoryBuildSandbox {
		return FactoryBuildReceipt{}, zip.ErrForbidden(fmt.Sprintf("factory executor refused out-of-scope action %q (only %q is permitted)", req.Scope, ScopeFactoryBuildSandbox))
	}
	if strings.TrimSpace(req.Repo) == "" || strings.TrimSpace(req.Image) == "" {
		return FactoryBuildReceipt{}, zip.ErrBadRequest("factory build requires repo and image")
	}
	var args []client.Field
	if len(req.Args) > 0 {
		keys := make([]string, 0, len(req.Args))
		for k := range req.Args {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, client.Field{Name: k, Value: req.Args[k]})
		}
	}
	in := &client.BuildIn{
		Repo:         req.Repo,
		SHA:          req.SHA,
		Image:        req.Image,
		Branch:       req.Branch,
		Ref:          req.Ref,
		Dockerfile:   req.Dockerfile,
		Context:      req.Context,
		DockerTarget: req.DockerTarget,
		Args:         args,
		Platforms:    req.Platforms,
	}
	bctx, cancel := context.WithTimeout(cloud.For(ctx, req.Org), 30*time.Second)
	defer cancel()
	queued, err := platformpeer.PlatformBuild(bctx, in)
	if err != nil {
		return FactoryBuildReceipt{}, fmt.Errorf("factory build dispatch failed: %w", err)
	}
	if queued == nil || strings.TrimSpace(queued.BuildJobID) == "" {
		return FactoryBuildReceipt{}, errors.New("factory build returned empty receipt")
	}
	img := queued.Image
	if img == "" {
		img = req.Image
	}
	return FactoryBuildReceipt{
		BuildJobID:     queued.BuildJobID,
		Status:         queued.Status,
		RunnerPool:     queued.RunnerPool,
		Image:          img,
		Repo:           req.Repo,
		SHA:            req.SHA,
		Scope:          req.Scope,
		ApprovalID:     req.ApprovalID,
		IdempotencyKey: req.IdempotencyKey,
		DispatchedAt:   time.Now().UTC().Format(time.RFC3339),
		LogsURL:        "/v1/build/" + queued.BuildJobID + "/logs",
	}, nil
}

// InboxCard is one unified attention item in Home and Inbox: a blocking
// decision (backed by automations_approvals), a human to-do, or a read update.
type InboxCard struct {
	// ID is the card's stable identifier (card_...).
	ID string `json:"id"`
	// Type is the card kind: decision, todo, or read.
	Type string `json:"type"`
	// Title is the short headline rendered in the Inbox list.
	Title string `json:"title"`
	// Summary explains what happened or what is being asked.
	Summary string `json:"summary,omitempty"`
	// Agent names the originating agent (e.g. "hanzo-dev") or human provenance ("human:<sub|name>").
	Agent string `json:"agent"`
	// Org is the validated organization owning this card.
	Org string `json:"org"`
	// Workspace is the optional project or workspace scope inside Org.
	Workspace string `json:"workspace,omitempty"`
	// SessionID links back to the originating agent session.
	SessionID string `json:"sessionId,omitempty"`
	// TaskID links back to the task or work item.
	TaskID string `json:"taskId,omitempty"`
	// WorkflowRunID links back to the durable workflow run.
	WorkflowRunID string `json:"workflowRunId,omitempty"`
	// ApprovalID links a decision card to its authoritative automations_approvals row.
	ApprovalID string `json:"approvalId,omitempty"`
	// Evidence lists proof artifacts (test reports, diffs, commits, build receipts).
	Evidence []EvidenceItem `json:"evidence"`
	// RecommendedAction is the concise recommended next step for the human reviewer.
	RecommendedAction string `json:"recommendedAction,omitempty"`
	// Why explains the rationale or risk behind the recommendation.
	Why string `json:"why,omitempty"`
	// Scope is the exact authorized action for a decision card (e.g. "factory.build.sandbox").
	Scope string `json:"scope,omitempty"`
	// Status is the card's attention state: needs_you, held, or answered.
	Status string `json:"status"`
	// Resolution records the terminal outcome: approved, denied, expired, or completed.
	Resolution string `json:"resolution,omitempty"`
	// ParamsDigest is the SHA-256 digest binding a decision card to its exact scope and continuation payload.
	ParamsDigest string `json:"paramsDigest,omitempty"`
	// PolicyVersion is the approval policy version active when this decision was created.
	PolicyVersion int64 `json:"policyVersion,omitempty"`
	// ExpiresAt is when an open decision expires, RFC 3339 UTC.
	ExpiresAt string `json:"expiresAt,omitempty"`
	// DecidedBy is the signed human principal who approved or denied this decision.
	DecidedBy string `json:"decidedBy,omitempty"`
	// DecidedAt is when the decision was recorded, RFC 3339 UTC.
	DecidedAt string `json:"decidedAt,omitempty"`
	// ReadAt is when a read card was marked read, RFC 3339 UTC (distinct from approval).
	ReadAt string `json:"readAt,omitempty"`
	// ReceiptCardID links an approved decision card to the read card holding its Factory build receipt.
	ReceiptCardID string `json:"receiptCardId,omitempty"`
	// BuildReceipt holds the Factory build receipt once dispatched.
	BuildReceipt *FactoryBuildReceipt `json:"buildReceipt,omitempty"`
	// CreatedAt is when the card was created, RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is when the card last changed, RFC 3339 UTC.
	UpdatedAt string `json:"updatedAt"`
}

// TaskContinuationView is the durable pause/resume state for a task gated by a
// decision card.
type TaskContinuationView struct {
	// TaskID is the task identifier.
	TaskID string `json:"taskId"`
	// Org is the validated organization owning this task.
	Org string `json:"org"`
	// Workspace is the optional project/workspace scope.
	Workspace string `json:"workspace,omitempty"`
	// SessionID is the originating session identifier.
	SessionID string `json:"sessionId,omitempty"`
	// WorkflowRunID is the originating durable workflow run identifier.
	WorkflowRunID string `json:"workflowRunId,omitempty"`
	// CardID is the decision card that paused this task.
	CardID string `json:"cardId"`
	// ApprovalID is the authoritative approval record ID.
	ApprovalID string `json:"approvalId"`
	// Scope is the exact authorized action bound to this continuation.
	Scope string `json:"scope"`
	// Status is paused, resuming, resumed, held, completed, or failed.
	Status string `json:"status"`
	// Continuation is the persisted continuation payload restored on resume.
	Continuation ContinuationPayload `json:"continuation"`
	// BuildReceipt holds the Factory build receipt when dispatched.
	BuildReceipt *FactoryBuildReceipt `json:"buildReceipt,omitempty"`
	// Error records any honest execution failure message.
	Error string `json:"error,omitempty"`
	// ResumedAt is when the task resumed after approval, RFC 3339 UTC.
	ResumedAt string `json:"resumedAt,omitempty"`
	// CreatedAt is when the task paused, RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is when the continuation last changed, RFC 3339 UTC.
	UpdatedAt string `json:"updatedAt"`
}

// HomeCounts holds the three real top-level Pulse counters on Home.
type HomeCounts struct {
	// NeedsYou is the count of open items requiring human attention (pending decisions and active todos).
	NeedsYou int `json:"needsYou"`
	// Working is the count of active in-flight tasks, paused/resuming continuations, and running jobs.
	Working int `json:"working"`
	// Completed is the count of finished tasks, answered decisions with receipts, and succeeded jobs.
	Completed int `json:"completed"`
}

// ActivityItem is one recent event in the Home Activity summary ("What is happening?").
type ActivityItem struct {
	// ID is the source record id (card, continuation, run, or job id).
	ID string `json:"id"`
	// Kind classifies the activity: decision, task, build, or job.
	Kind string `json:"kind"`
	// Org is the organization this activity belongs to.
	Org string `json:"org"`
	// Title is a short description of the activity.
	Title string `json:"title"`
	// Status is the current state of the activity.
	Status string `json:"status"`
	// Agent names the agent or principal involved.
	Agent string `json:"agent,omitempty"`
	// TaskID links to the task when present.
	TaskID string `json:"taskId,omitempty"`
	// SessionID links to the session when present.
	SessionID string `json:"sessionId,omitempty"`
	// UpdatedAt is when this activity last changed, RFC 3339 UTC.
	UpdatedAt string `json:"updatedAt"`
}

// ActivitySummary summarizes live and recent work ("What is happening?").
type ActivitySummary struct {
	// TotalActive is the count of active working items across authorized orgs.
	TotalActive int `json:"totalActive"`
	// Recent lists the most recent activity items, newest first.
	Recent []ActivityItem `json:"recent"`
}

// BriefingSummary summarizes evidence and unread updates ("What should I know?").
type BriefingSummary struct {
	// UnreadReads is the count of unread read cards.
	UnreadReads int `json:"unreadReads"`
	// PendingDecisions is the count of open decision cards waiting on approval.
	PendingDecisions int `json:"pendingDecisions"`
	// HeldTasks is the count of tasks currently held after denial.
	HeldTasks int `json:"heldTasks"`
	// Highlights lists the most recent read cards carrying evidence or receipts.
	Highlights []InboxCard `json:"highlights"`
}

// ScheduleItem represents one enabled scheduled automation or upcoming background job.
type ScheduleItem struct {
	// ID is the automation flow or scheduled job identifier.
	ID string `json:"id"`
	// Org is the organization owning the schedule.
	Org string `json:"org"`
	// Title is the automation or job display name.
	Title string `json:"title"`
	// Status is the schedule or job status (e.g. ENABLED, scheduled, running).
	Status string `json:"status"`
	// Product names the product surface (workflow, dev, chat, studio).
	Product string `json:"product,omitempty"`
	// UpdatedAt is when the schedule or job last changed, RFC 3339 UTC.
	UpdatedAt string `json:"updatedAt"`
}

// ScheduleSummary summarizes upcoming and active scheduled work ("What is coming?").
type ScheduleSummary struct {
	// EnabledAutomations is the count of enabled scheduled automations across authorized orgs.
	EnabledAutomations int `json:"enabledAutomations"`
	// ScheduledJobs is the count of queued/scheduled background jobs.
	ScheduledJobs int `json:"scheduledJobs"`
	// Items lists the active schedules and upcoming jobs.
	Items []ScheduleItem `json:"items"`
}

// HomeSummary is the complete Home Pulse payload scoped to the authenticated
// principal's authorized organizations and optional workspace filter.
type HomeSummary struct {
	// Counts are the real Needs You, Working, and Completed counters.
	Counts HomeCounts `json:"counts"`
	// Orgs lists the authorized organizations aggregated into this summary.
	Orgs []string `json:"orgs"`
	// Workspace is the active workspace/project filter when narrowed.
	Workspace string `json:"workspace,omitempty"`
	// Inbox is the prioritized attention stream (blocking decisions first, then todos, then reads).
	Inbox []InboxCard `json:"inbox"`
	// Activity summarizes what is currently happening across authorized orgs.
	Activity ActivitySummary `json:"activity"`
	// Briefing summarizes unread evidence, pending decisions, and held tasks.
	Briefing BriefingSummary `json:"briefing"`
	// Schedule summarizes enabled automations and upcoming scheduled jobs.
	Schedule ScheduleSummary `json:"schedule"`
	// GeneratedAt is when this snapshot was computed, RFC 3339 UTC.
	GeneratedAt string `json:"generatedAt"`
}

// validateCardType validates that kind is decision, todo, or read.
func validateCardType(kind string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case CardTypeDecision, CardTypeTodo, CardTypeRead:
		return k, nil
	default:
		return "", zip.ErrBadRequest("card type must be decision, todo, or read")
	}
}

// validateCardStatus validates an optional status filter.
func validateCardStatus(status string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(status))
	switch s {
	case "", CardStatusNeedsYou, CardStatusHeld, CardStatusAnswered:
		return s, nil
	default:
		return "", zip.ErrBadRequest("status must be needs_you, held, or answered")
	}
}

// isForbiddenProdOrDeployScope reports whether a scope attempts a production
// or deployment action that must never be authorized via a sandbox decision card.
func isForbiddenProdOrDeployScope(scope string) bool {
	s := strings.ToLower(strings.TrimSpace(scope))
	if s == "" {
		return false
	}
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == '.' || r == '_' || r == '-' || r == ':' || r == '/'
	})
	for _, p := range parts {
		for _, bad := range forbiddenScopeTokens {
			if p == bad {
				return true
			}
		}
	}
	return false
}

// validateDecisionScope enforces that a decision card names an exact,
// non-wildcard, non-production-deploy authorized action.
func validateDecisionScope(scope string) (string, error) {
	s := strings.TrimSpace(scope)
	if s == "" {
		return "", zip.ErrBadRequest("decision card requires an exact scope (e.g. factory.build.sandbox)")
	}
	if strings.ContainsAny(s, "*?, \t\r\n") {
		return "", zip.ErrBadRequest("scope must be an exact action identifier, never a wildcard")
	}
	if !allowedDecisionScopes[s] && isForbiddenProdOrDeployScope(s) {
		return "", zip.ErrForbidden(fmt.Sprintf("scope %q is forbidden on sandbox approvals: production deploys require separate authorization", s))
	}
	if !exactScopeRE.MatchString(s) {
		return "", zip.ErrBadRequest(fmt.Sprintf("invalid scope %q: must be a lowercase dotted action identifier", s))
	}
	if !allowedDecisionScopes[s] {
		return "", zip.ErrForbidden(fmt.Sprintf("scope %q is not an authorized inbox decision scope", s))
	}
	return s, nil
}

// validateContinuationScope enforces that a continuation payload never smuggles
// an out-of-scope, production, or deployment action beneath a sandbox approval.
func validateContinuationScope(scope string, cont *ContinuationPayload) error {
	if cont == nil {
		return zip.ErrBadRequest("decision card requires a durable continuation payload")
	}
	if cont.Deploy {
		return zip.ErrForbidden("sandbox decision continuation cannot enable deploy: production deploys require separate authorization")
	}
	if env := strings.ToLower(strings.TrimSpace(cont.Environment)); env != "" && env != "sandbox" {
		return zip.ErrForbidden(fmt.Sprintf("sandbox decision continuation cannot target environment %q", cont.Environment))
	}
	act := strings.TrimSpace(cont.Action)
	if act == "" {
		cont.Action = scope
		act = scope
	}
	if !allowedDecisionScopes[act] && isForbiddenProdOrDeployScope(act) {
		return zip.ErrForbidden(fmt.Sprintf("continuation action %q is forbidden on sandbox approvals", act))
	}
	if act != scope {
		return zip.ErrForbidden(fmt.Sprintf("continuation action %q does not match decision scope %q", act, scope))
	}
	if scope == ScopeFactoryBuildSandbox {
		if strings.TrimSpace(cont.Repo) == "" {
			return zip.ErrBadRequest("factory.build.sandbox continuation requires repo")
		}
		if strings.TrimSpace(cont.Image) == "" {
			return zip.ErrBadRequest("factory.build.sandbox continuation requires image")
		}
	}
	return nil
}

// inboxApprovalTarget returns the canonical approval target string for a
// decision card bound to a task.
func inboxApprovalTarget(taskID, cardID string) string {
	return "inbox/tasks/" + taskID + "/cards/" + cardID
}

// canonicalContinuationJSON serializes a ContinuationPayload deterministically
// for digest computation and durable storage.
func canonicalContinuationJSON(cont ContinuationPayload) (string, error) {
	b, err := json.Marshal(cont)
	if err != nil {
		return "", fmt.Errorf("marshal continuation: %w", err)
	}
	return string(b), nil
}

// cardPriority assigns deterministic Inbox ordering: blocking decisions first,
// then active todos, then reads.
func cardPriority(cardType, status string) int {
	switch {
	case cardType == CardTypeDecision && status == CardStatusNeedsYou:
		return 300
	case cardType == CardTypeTodo && status == CardStatusNeedsYou:
		return 200
	case cardType == CardTypeDecision && status == CardStatusHeld:
		return 150
	case cardType == CardTypeRead && status == CardStatusNeedsYou:
		return 100
	default:
		return 50
	}
}

func formatMillisRFC3339(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func inboxIdempotencyKey(org, cardID, approvalID string) string {
	return fmt.Sprintf("inbox:%s:%s:%s", org, cardID, approvalID)
}

// exposeInbox publishes the internal plane operation for deduplicated,
// org-scoped Inbox to-do self-healing cards (such as missing provider
// credentials). It creates no public ingest endpoint; org authority comes
// strictly from cloud.Tenant(ctx).
func exposeInbox(o ops) {
	cloud.Plane().Post("/auto/inbox/todo/sync", o.planeSyncInboxTodo,
		zip.WithOperationID(client.AutoInboxTodoSync),
		zip.WithSummary("Upsert or auto-resolve one deduplicated org-scoped Inbox to-do card"))
}

// ProviderCredentialTodo constructs a canonical deduplicated Inbox to-do card
// payload for a missing or newly-configured required provider integration.
func ProviderCredentialTodo(providerID, subsystem, summary, why string, resolved bool) client.InboxTodoSyncIn {
	prov := strings.ToLower(strings.TrimSpace(providerID))
	sub := strings.ToLower(strings.TrimSpace(subsystem))
	if sub == "" {
		sub = "default"
	}
	action := "hanzo provider connect " + prov
	title := fmt.Sprintf("Connect %s integration", prov)
	if prov != "" {
		title = fmt.Sprintf("Connect %s%s integration", strings.ToUpper(prov[:1]), prov[1:])
	}
	return client.InboxTodoSyncIn{
		DedupeKey: fmt.Sprintf("provider-cred:%s:%s", prov, sub),
		Scope:     fmt.Sprintf("provider.connect.%s", prov),
		Action:    action,
		Title:     title,
		Summary:   strings.TrimSpace(summary),
		Why:       strings.TrimSpace(why),
		Agent:     sub,
		Resolved:  resolved,
	}
}

// planeSyncInboxTodo handles internal peer calls to upsert or auto-resolve one
// deduplicated, org- and scope-bound Inbox to-do card.
func (o ops) planeSyncInboxTodo(ctx context.Context, in *client.InboxTodoSyncIn) (*client.InboxTodoSyncOut, error) {
	org, ok := cloud.Tenant(ctx)
	if !ok {
		return nil, zip.ErrForbidden("inbox todo sync: no org on the call")
	}
	if in == nil {
		return nil, zip.ErrBadRequest("inbox todo sync: empty body")
	}
	req := *in
	req.DedupeKey = strings.TrimSpace(req.DedupeKey)
	req.Scope = strings.TrimSpace(req.Scope)
	req.Action = strings.TrimSpace(req.Action)
	req.Title = strings.TrimSpace(req.Title)
	req.Summary = strings.TrimSpace(req.Summary)
	req.Why = strings.TrimSpace(req.Why)
	req.Agent = strings.TrimSpace(req.Agent)
	req.Workspace = strings.TrimSpace(req.Workspace)

	if req.DedupeKey == "" || len(req.DedupeKey) > maxField {
		return nil, zip.ErrBadRequest("inbox todo sync requires a bounded dedupeKey")
	}
	if req.Scope == "" || !exactScopeRE.MatchString(req.Scope) {
		return nil, zip.ErrBadRequest("inbox todo sync requires an exact dotted scope (e.g. provider.connect.cloudflare)")
	}
	if !req.Resolved {
		if req.Title == "" || len(req.Title) > maxField {
			return nil, zip.ErrBadRequest("inbox todo sync requires a bounded title when opening a to-do card")
		}
		if req.Action == "" || len(req.Action) > maxField {
			return nil, zip.ErrBadRequest("inbox todo sync requires a bounded action when opening a to-do card")
		}
	}
	if len(req.Summary) > maxField || len(req.Why) > maxField || len(req.Agent) > maxField || len(req.Workspace) > maxField {
		return nil, zip.ErrBadRequest("inbox todo sync field exceeds maximum length")
	}
	out, err := o.s.State.store.SyncTodoCard(ctx, org, req)
	if err != nil {
		return nil, zip.Errorf(500, "inbox todo sync: %v", err)
	}
	return &out, nil
}
