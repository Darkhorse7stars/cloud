package auto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/mint"
)

// BusinessFlowSpec defines one canonical Hanzo business automation workflow
// (Operations, Engineering/Factory, Sales/CRM/Support, Finance/Executive).
// Every seeded flow starts DISABLED (paused/draft) with Permissions="ask"
// (read-only plan mode) and routes all human approvals, outbound drafts,
// rollbacks, and escalations into the native Hanzo Inbox human queue
// (POST /v1/inbox/requests, reviewed in GET /v1/inbox/overview).
type BusinessFlowSpec struct {
	Key           string
	Folder        string // ops | eng | sales | fin
	Name          string
	Description   string
	Schedule      Schedule
	Event         *OutcomeTrigger
	Instructions  string
	InboxPriority string // low | normal | high | urgent
	InboxAction   string // human review action label queued into /v1/inbox/requests
	Replaces      string // legacy systemd/cron/manual process replaced, if any
	Tags          []string
}

type businessFlowMetadata struct {
	Catalog         string                 `json:"catalog"`
	Key             string                 `json:"key"`
	Category        string                 `json:"category"`
	Description     string                 `json:"description"`
	PausedByDefault bool                   `json:"paused_by_default"`
	Replaces        string                 `json:"replaces,omitempty"`
	Tags            []string               `json:"tags,omitempty"`
	HumanQueue      businessHumanQueueMeta `json:"human_queue"`
}

type businessHumanQueueMeta struct {
	Enabled         bool     `json:"enabled"`
	Service         string   `json:"service"`
	RequestsPath    string   `json:"requests_path"`
	OverviewPath    string   `json:"overview_path"`
	AutoInboxPath   string   `json:"auto_inbox_path"`
	ApprovalActions []string `json:"approval_actions"`
	DefaultPriority string   `json:"default_priority"`
	Action          string   `json:"action"`
}

const inboxQueueProtocol = `
HUMAN QUEUE PROTOCOL (MANDATORY — HANZO INBOX):
- NEVER send external emails/messages, mutate production deployments/rollbacks, close/comment on external PRs/issues, change IAM roles, or alter billing/credits autonomously.
- Queue every proposed action, draft reply, rollback plan, or escalation into the native Hanzo Inbox human queue via POST /v1/inbox/requests (and linked approval record visible in GET /v1/inbox/overview) so an authorized hanzo org admin can 1-click Approve, Edit & Revise (POST /v1/inbox/approvals/:id/revise), or Reject:
  {
    "title": "<concise action headline>",
    "summary": "<impact, evidence, exact draft or plan, and verification criteria>",
    "priority": "<urgent|high|normal|low>",
    "command": "<exact draft payload, rollback steps, or command to execute on approval>",
    "source_device_name": "hanzo-flow"
  }
- Redact all tokens, passwords, private keys, cookies, and raw PII from summaries and logs.`

var businessFlowCatalog = []BusinessFlowSpec{
	// ── Operations & Infrastructure (hanzo-ops-*) ───────────────────────────
	{
		Key:           "hanzo-ops-synthetic-qualify",
		Folder:        "ops",
		Name:          "Synthetic Production Qualification",
		Description:   "Hourly end-to-end production qualification across api.hanzo.ai, hanzo.id, hanzo.app, factory.hanzo.ai, status.hanzo.ai, and /v1/models with agentic triage and Hanzo Inbox escalation on regression.",
		Schedule:      Schedule{Kind: KindHourly, At: "00:05", TZ: "UTC"},
		InboxPriority: "urgent",
		InboxAction:   "triage_production_regression",
		Replaces:      "host systemd synthetic-qualify timer",
		Tags:          []string{"ops", "sre", "synthetic", "qualification", "inbox"},
		Instructions: strings.TrimSpace(`
Run an hourly end-to-end synthetic production qualification across Hanzo's public control plane and data plane.

CHECKS TO EXECUTE (read-only):
1. Verify HTTP status, TLS validity, and response latency (< 2s p95 target) for:
   - https://api.hanzo.ai/v1/platform/health (and /healthz)
   - https://api.hanzo.ai/v1/models (verify non-empty model catalog including Zen/Enso/Kai entries)
   - https://hanzo.id (IAM OIDC discovery endpoint /.well-known/openid-configuration)
   - https://hanzo.app (200 OK, non-empty HTML shell, no 5xx edge errors)
   - https://factory.hanzo.ai (200 OK, runner/API health)
   - https://status.hanzo.ai (200 OK, check active incident banners)
2. Compare against the previous hourly baseline for regressions in HTTP status, error rate, missing models, or >2x latency spikes.
3. On ANY failure or regression:
   - Perform agentic triage: correlate recent deployments, pod restarts, ingress/edge status, and error signatures.
   - Draft a crisp incident summary with probable root cause, affected customer surfaces, and a concrete rollback or mitigation plan.
   - Queue the triage & proposed mitigation into Hanzo Inbox (POST /v1/inbox/requests, priority="urgent") and prepare a matching ops Slack alert draft for approval.
4. When all checks pass: record a concise one-line green qualification receipt with per-endpoint latencies.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-ops-backup-health-digest",
		Folder:        "ops",
		Name:          "Daily Backup & Replication Health Digest",
		Description:   "Daily morning audit of sql-backup, base-backup, S3 cold archive freshness, and PostgreSQL 18 replication lag with Hanzo Inbox escalation on any RPO/RTO risk.",
		Schedule:      Schedule{Kind: KindDaily, At: "07:00", TZ: "America/Los_Angeles"},
		InboxPriority: "urgent",
		InboxAction:   "remediate_backup_or_replication_lag",
		Replaces:      "host systemd backup-health cron",
		Tags:          []string{"ops", "backups", "postgres", "s3", "dr", "inbox"},
		Instructions: strings.TrimSpace(`
Audit backup freshness, archive integrity, and database replication health across the Hanzo fleet and produce the morning DR digest.

CHECKS TO EXECUTE (read-only):
1. SQL backups (sql-backup): verify latest PostgreSQL 18 logical + WAL archive timestamps (< 24h for full/base backup, < 15m for continuous WAL archiving), non-zero size, and exit status.
2. Hanzo Base backups (base-backup): verify latest snapshot timestamp, object count, and checksum verification status.
3. S3 off-site archive: verify latest synced objects in the backup bucket and confirm retention lifecycle rules are intact.
4. PostgreSQL 18 replication lag: check primary-to-replica WAL byte lag, replay delay (alert threshold > 60s), and replication slot retention (flag inactive slots holding excessive WAL).
5. Output a structured morning digest table: Service | Last Backup (UTC) | Size | Integrity | Lag | Status.
6. If ANY backup is older than 24h, failed verification, or replication lag exceeds 60s:
   - Queue an urgent remediation item into Hanzo Inbox (POST /v1/inbox/requests, priority="urgent") containing the exact failing component, root-cause hypothesis, and safe recovery runbook for admin approval.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-ops-incident-triage",
		Folder:        "ops",
		Name:          "Incident Triage & Rollback Planner",
		Description:   "Alert-triggered incident triage agent that gathers health/log/deploy context, drafts root cause and rollback steps, and queues into Hanzo Inbox for 1-click human approval.",
		Event:         &OutcomeTrigger{Source: "alertmanager", Name: "incident.fired"},
		InboxPriority: "urgent",
		InboxAction:   "approve_incident_rollback_plan",
		Replaces:      "manual pager triage runbook",
		Tags:          []string{"ops", "incident", "triage", "rollback", "inbox"},
		Instructions: strings.TrimSpace(`
An operational alert or incident webhook has fired (see trigger evidence payload). Perform rapid read-only incident triage and prepare a human-approved mitigation/rollback plan.

STEPS:
1. Extract alert name, severity, affected service/cluster/namespace, error signature, and start timestamp from the trigger evidence.
2. Gather corroborating read-only telemetry:
   - Recent deployment revisions and git commits merged in the last 6 hours for the affected service.
   - Pod/container restart counts, OOMKills, CrashLoopBackOff events, and recent error log lines (redacting secrets/PII).
   - Downstream dependency health (Postgres 18, IAM hanzo.id, KMS, S3, ingress).
3. Synthesize a structured Incident Triage Brief:
   - Severity (SEV1–SEV3) & customer blast radius
   - Top 2 ranked root-cause hypotheses with supporting evidence
   - Exact reversible rollback plan (pinned previous image digest / K8s revision) and post-rollback verification checks
   - Suggested status-page / ops-channel update text
4. Queue the rollback plan and ops-channel post directly into Hanzo Inbox via POST /v1/inbox/requests (priority="urgent") so an on-call admin can 1-click Approve, Edit & Revise, or Reject. NEVER execute a rollback or external status update without Inbox approval.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-ops-security-posture-audit",
		Folder:        "ops",
		Name:          "Daily Security & IAM Posture Audit",
		Description:   "Daily security and IAM hygiene audit covering SuperAdmin/org role mutations, failed auth spikes, expiring TLS certs/KMS keys, and secret-hygiene drift.",
		Schedule:      Schedule{Kind: KindDaily, At: "08:00", TZ: "America/Los_Angeles"},
		InboxPriority: "high",
		InboxAction:   "review_security_posture_finding",
		Replaces:      "ad-hoc security audit scripts",
		Tags:          []string{"ops", "security", "iam", "kms", "tls", "inbox"},
		Instructions: strings.TrimSpace(`
Run the daily Hanzo security & IAM posture audit (read-only) and report any hygiene drift or anomalies.

AUDIT SCOPE:
1. IAM & RBAC (hanzo.id):
   - Verify SuperAdmin predicate integrity (owner == "admin" in reserved org only; no unexpected privilege promotions from brand orgs).
   - List any admin/owner role grants, new OAuth apps, or new service tokens created in the last 24h.
2. Authentication anomalies:
   - Flag failed sign-in spikes, credential-stuffing patterns, unusual geo/ASN bursts, or repeated 401/403 surges against /v1/iam/*, /v1/kms/*, and /v1/admin/*.
3. Certificates & keys:
   - Check TLS certificates across *.hanzo.ai, hanzo.id, and hanzo.app for expiry within 21 days.
   - Check KMS rotation schedules and expiring API/webhook signing keys (report key IDs/paths only — NEVER secret values).
4. Produce a concise daily Security Posture Digest (Green / Amber / Red per domain).
5. For every Amber or Red finding: queue an actionable remediation request into Hanzo Inbox (POST /v1/inbox/requests, priority="high" or "urgent") with evidence and recommended containment steps for admin approval.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-ops-cost-capacity-watchdog",
		Folder:        "ops",
		Name:          "Cost, Disk & Capacity Watchdog",
		Description:   "Daily disk (<85% guard), compute capacity, and LLM/API spend anomaly watchdog across cluster nodes and inference gateways with Hanzo Inbox approval for remediation.",
		Schedule:      Schedule{Kind: KindDaily, At: "08:30", TZ: "America/Los_Angeles"},
		InboxPriority: "high",
		InboxAction:   "approve_capacity_or_budget_action",
		Replaces:      "host disk-check and spend cron scripts",
		Tags:          []string{"ops", "finops", "capacity", "disk", "llm-spend", "inbox"},
		Instructions: strings.TrimSpace(`
Monitor infrastructure capacity, root disk utilization, and AI/compute spend anomalies across the Hanzo fleet.

CHECKS TO EXECUTE (read-only):
1. Disk utilization guard (strict < 85% root disk policy):
   - Inspect root and data volume usage across cluster nodes, build runners, and database volumes; flag any volume >= 75% (warning) or >= 85% (critical), identifying top growth directories (logs, build cache, container layers, WAL).
2. Compute & runner capacity:
   - Check node CPU/memory saturation, pending pods, and Factory CI runner queue wait times over the last 24h.
3. LLM & cloud spend anomalies:
   - Compare trailing 24h inference token spend (api.hanzo.ai / local router vs upstream providers) and AWS/infrastructure daily burn against the 7-day rolling mean; flag >30% daily spikes or runaway org/key consumption.
4. Produce a clean Capacity & Cost Watchdog Digest with top 5 spend/disk drivers.
5. For any disk >= 80%, runaway spend anomaly, or recommended prune/scale/rate-limit action:
   - Queue the exact cleanup/scaling/budget-cap proposal into Hanzo Inbox (POST /v1/inbox/requests, priority="high", or "urgent" if disk >= 85%) for admin approval before execution.
` + inboxQueueProtocol),
	},

	// ── Engineering & Factory (hanzo-eng-*) ─────────────────────────────────
	{
		Key:           "hanzo-eng-release-launch-pipeline",
		Folder:        "eng",
		Name:          "Release & Launch Communications Pipeline",
		Description:   "Triggered on new Factory/GitHub release tags to draft release notes, changelog, docs diffs, and announcement copy queued into Hanzo Inbox for Antje & engineering review.",
		Event:         &OutcomeTrigger{Source: "github", Name: "release.published"},
		InboxPriority: "high",
		InboxAction:   "approve_release_notes_and_launch_copy",
		Tags:          []string{"eng", "release", "changelog", "docs", "launch", "inbox"},
		Instructions: strings.TrimSpace(`
A new release tag has been published (see trigger evidence payload with repository, tag, commit range, and release metadata). Prepare the full release launch package for human review.

STEPS:
1. Inspect commits and merged PRs between the previous semver tag and the new tag (group by Features, Fixes, Performance, Security, Breaking Changes).
2. Verify all public API references adhere to canonical /v1/<svc> naming (HIP-0119/HIP-0128) and zero internal hostnames, private IPs, or secrets appear anywhere in the draft.
3. Draft four crisp, publication-ready artifacts:
   a) Engineering Release Notes & CHANGELOG.md entry (concise, evidence-backed, linked to PRs).
   b) Docs update checklist / suggested diff for hanzoai/docs.
   c) Developer Email / Product Update draft (subject line + Feynman-clear body).
   d) Social launch handoff pack for Antje (short X/LinkedIn announcement bullets + key proof metrics).
4. Queue the release package into Hanzo Inbox via POST /v1/inbox/requests (priority="high", title="Release Launch Review: <repo> <tag>") so Antje and engineering leads can 1-click Approve, Edit & Revise, or Reject before publishing.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-eng-pr-triage-reviewer",
		Folder:        "eng",
		Name:          "PR Triage, Security & Reviewer Router",
		Description:   "Webhook-triggered PR triage agent classifying blast radius, flagging security/IAM/licensing/HIP-0119 issues, recommending reviewers, and queueing high-risk PRs into Hanzo Inbox.",
		Event:         &OutcomeTrigger{Source: "github", Name: "pull_request.opened"},
		InboxPriority: "normal",
		InboxAction:   "review_high_risk_pr",
		Tags:          []string{"eng", "pr", "code-review", "security", "iam", "inbox"},
		Instructions: strings.TrimSpace(`
A new pull request has been opened (see trigger evidence payload with repo, PR number, author, changed files, and diff summary). Triage the PR and prepare a focused senior-engineer review brief.

TRIAGE CHECKLIST:
1. Classify scope & blast radius (Low / Medium / High / Critical) based on touched subsystems, public API contracts, DB migrations, and auth boundaries.
2. Run mandatory Hanzo guardrail checks on the diff:
   - IAM & Auth: SuperAdmin predicate integrity (owner == "admin" in reserved org), no bespoke auth/OTP/middleware, no hardcoded credentials or static secrets.
   - API Namespace (HIP-0119 / HIP-0128): canonical /v1/<svc> paths only; flag any /api/*, /__local/*, /__cloud/*, or flat /v1/models|chat/completions drift.
   - Licensing & IP: flag unexpected license changes, Eco -> BSD-3 flips, or non-approved vendored dependencies.
   - Tests & Verification: verify risky logic ships with unit/race tests and no skipped tests or test-only env backdoors.
3. Identify the best 1–2 code owners/reviewers from git history.
4. Output a concise review brief. If risk is High or Critical (or ANY security/IAM/license guardrail triggers):
   - Queue a review decision card into Hanzo Inbox (POST /v1/inbox/requests, priority="high") with the PR link, flagged findings, and recommended reviewer/comment draft for approval before posting.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-eng-stale-pr-issue-sweeper",
		Folder:        "eng",
		Name:          "Weekly Stale PR & Issue Sweeper",
		Description:   "Weekly sweep of PRs and issues inactive >14 days across active Hanzo repositories, drafting polite nudge/close actions queued into Hanzo Inbox for maintainer approval.",
		Schedule:      Schedule{Kind: KindWeekly, Day: "mon", At: "09:30", TZ: "America/Los_Angeles"},
		InboxPriority: "normal",
		InboxAction:   "approve_stale_pr_issue_batch",
		Tags:          []string{"eng", "hygiene", "prs", "issues", "weekly", "inbox"},
		Instructions: strings.TrimSpace(`
Sweep active Hanzo repositories for stale open pull requests and issues (no activity for > 14 days) and prepare a clean maintainer triage batch.

STEPS:
1. List open PRs and issues inactive for > 14 days (excluding items labeled "pinned", "roadmap", "security", or "keep-open").
2. Bucket each item into:
   - Ready to merge / needs quick re-review (CI green, waiting on reviewer)
   - Needs author rebase or response (CI failing or requested changes unanswered > 14d)
   - Superseded or obsolete (candidate for polite close)
3. Draft concise, respectful comment templates for each recommended nudge or close action (never abrupt or robotic).
4. Queue the consolidated weekly sweep batch into Hanzo Inbox via POST /v1/inbox/requests (priority="normal", title="Weekly Stale PR & Issue Sweep (<N> items)") listing every proposed comment/close for maintainer 1-click Approve, Edit & Revise, or Reject. NEVER comment on or close any PR/issue autonomously.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-eng-nightly-eval-digest",
		Folder:        "eng",
		Name:          "Nightly Model Eval & CI Pass-Rate Digest",
		Description:   "Daily digest of Zen, Kai, Enso, and Jin benchmark evaluations plus Factory CI pass rates and flaky-test detection, queueing regressions into Hanzo Inbox.",
		Schedule:      Schedule{Kind: KindDaily, At: "07:30", TZ: "America/Los_Angeles"},
		InboxPriority: "high",
		InboxAction:   "investigate_eval_or_ci_regression",
		Tags:          []string{"eng", "evals", "zen", "kai", "enso", "jin", "ci", "inbox"},
		Instructions: strings.TrimSpace(`
Compile the daily Hanzo model evaluation and Factory CI reliability digest for the engineering team.

METRICS TO COLLECT (read-only):
1. Model Evals (Zen, Kai, Enso, Jin):
   - Latest benchmark pass rates, accuracy/calibration scores, latency (TTFT / tok/s), and error rates vs 7-day baseline.
   - Highlight any benchmark regression > 2% or latency degradation > 20%.
2. Factory CI & Build Fleet:
   - Trailing 24h pipeline pass rate across core repos (cloud, app, llm, mcp, universe).
   - Top 5 slowest or flakiest test suites and runner queue anomalies.
3. Produce a one-screen Engineering Morning Digest with clear deltas and direct links to failing runs.
4. If ANY model eval regressed > 2%, Kai decision calibration drifted, or core CI pass rate dropped below 90%:
   - Queue a regression investigation item into Hanzo Inbox (POST /v1/inbox/requests, priority="high") with suspected commit/model-weight diff and proposed owner for human approval.
` + inboxQueueProtocol),
	},

	// ── Sales, CRM & Customer Support (hanzo-sales-*) ───────────────────────
	{
		Key:           "hanzo-sales-inbound-lead-enrichment",
		Folder:        "sales",
		Name:          "Inbound Lead Enrichment & ICP Outreach Drafter",
		Description:   "Triggered on new enterprise, waitlist, or contact leads to enrich company/use-case, score ICP fit, prepare CRM record updates, and queue tailored outreach into Hanzo Inbox.",
		Event:         &OutcomeTrigger{Source: "crm", Name: "lead.created"},
		InboxPriority: "high",
		InboxAction:   "approve_lead_crm_and_outreach",
		Tags:          []string{"sales", "crm", "leads", "icp", "outreach", "inbox"},
		Instructions: strings.TrimSpace(`
A new inbound enterprise, waitlist, or contact lead has arrived (see trigger evidence payload). Enrich the lead, score ICP fit, and draft personalized outreach for human review.

STEPS:
1. Research public company context (industry, team size, funding/stage, engineering stack, AI/cloud workloads, and stated use case from the submission).
2. Score ICP Fit (0–100) across: Technical Fit (AI/API/agentic workloads), Urgency/Intent, Budget/Scale Potential, and Ecosystem Alignment. Assign tier: Tier 1 (>=80, Priority AE), Tier 2 (50–79, Founder/SE), Tier 3 (<50, Self-serve nurture).
3. Prepare structured CRM upsert fields (company, domain, ICP score, tier, use-case summary, recommended Hanzo products: Cloud API, Zen/Kai/Enso, Flow, Dev, KMS/IAM).
4. Draft a crisp, non-salesy, technically grounded personalized outreach email (<= 150 words) referencing their exact use case and offering a concrete next step.
5. Queue the enriched CRM card + outreach email draft into Hanzo Inbox via POST /v1/inbox/requests (priority="high" for Tier 1, "normal" for Tier 2/3) for 1-click Approve, Edit & Revise, or Reject before any email is sent.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-sales-demo-followup-sequence",
		Folder:        "sales",
		Name:          "Post-Demo Recap & Follow-Up Drafter",
		Description:   "Triggered after customer demos to synthesize transcript/notes into a tailored recap email, technical follow-up links, and next-step CRM tasks queued into Hanzo Inbox.",
		Event:         &OutcomeTrigger{Source: "meetings", Name: "demo.completed"},
		InboxPriority: "high",
		InboxAction:   "approve_demo_followup_email",
		Tags:          []string{"sales", "demo", "followup", "crm", "inbox"},
		Instructions: strings.TrimSpace(`
A sales or solutions engineering demo has completed (see trigger evidence payload with attendees, account, transcript, and notes). Prepare the complete post-demo follow-up pack.

STEPS:
1. Extract key customer goals, technical requirements, objections/questions raised, security/compliance asks, and agreed timeline.
2. Map each technical question to accurate Hanzo documentation links (https://docs.hanzo.ai, API /v1/* quickstarts, SDKs, IAM/KMS architecture, pricing/credits).
3. Draft:
   a) Personalized recap email (concise bullet summary of what they saw, direct answers to open questions, links, and proposed next meeting/pilot milestone).
   b) Internal CRM call summary + structured next-step tasks with owners and due dates.
4. Queue the recap email and CRM next-step tasks into Hanzo Inbox via POST /v1/inbox/requests (priority="high", title="Demo Follow-Up Draft: <account>") for the rep to Approve, Edit & Revise, or Reject before sending.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-sales-support-ticket-triage",
		Folder:        "sales",
		Name:          "Support Ticket Triage & Grounded Reply Drafter",
		Description:   "Triggered on new support tickets/emails to classify urgency and category, search Hanzo docs and known issues, and queue a grounded reply draft into Hanzo Inbox.",
		Event:         &OutcomeTrigger{Source: "support", Name: "ticket.created"},
		InboxPriority: "high",
		InboxAction:   "approve_support_ticket_reply",
		Tags:          []string{"support", "triage", "customer-success", "inbox"},
		Instructions: strings.TrimSpace(`
A new customer support ticket or inbound support email has arrived (see trigger evidence payload). Classify urgency, diagnose against docs/status, and draft a helpful reply for human review.

STEPS:
1. Classify the ticket:
   - Priority: P0 (production outage / security / billing lock), P1 (broken core API/auth workflow), P2 (bug with workaround / integration question), P3 (feature request / general inquiry).
   - Category: Auth/IAM, API/Models, Billing/Credits, Flow/Automations, Dev/Factory, Security, Other.
2. Check current platform status (status.hanzo.ai), relevant documentation (docs.hanzo.ai), and recent known issues/releases to ensure the answer is grounded and accurate (never guess undocumented behavior).
3. Draft a clear, empathetic, Feynman-clear response with exact working commands/links (canonical /v1/* endpoints only) and clear next steps if additional diagnostics are needed.
4. Queue the triage classification and reply draft into Hanzo Inbox via POST /v1/inbox/requests (priority="urgent" for P0, "high" for P1, "normal" for P2/P3) so support/engineering can 1-click Approve, Edit & Revise, or Reject before sending.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-sales-usage-upgrade-nudge",
		Folder:        "sales",
		Name:          "Daily Usage Quota & Upgrade Nudge Drafter",
		Description:   "Daily check on active orgs surpassing 80% of free or plan quota to draft helpful upgrade/credit-pack outreach queued into Hanzo Inbox for approval.",
		Schedule:      Schedule{Kind: KindDaily, At: "10:00", TZ: "America/Los_Angeles"},
		InboxPriority: "normal",
		InboxAction:   "approve_usage_upgrade_outreach",
		Tags:          []string{"sales", "growth", "usage", "plg", "billing", "inbox"},
		Instructions: strings.TrimSpace(`
Identify active customer organizations approaching their usage or credit limits and draft helpful, non-intrusive upgrade/credit outreach for human review.

STEPS:
1. Query org usage and credit utilization (read-only) for organizations exceeding 80% of their free tier, monthly plan quota, or prepaid credit balance in the last 24h (excluding orgs already contacted in the past 7 days or internal test orgs).
2. For each qualifying org, summarize:
   - Org slug, current plan, % quota/credits used, primary active products (AI inference, Flow runs, Dev, Base), and estimated days until exhaustion.
3. Draft a concise, helpful email tailored to their actual usage pattern (explaining how to avoid interruption, link to billing/credits top-up, and offer of a quick architecture check for high-growth teams).
4. Queue each outreach draft (or a grouped daily review batch) into Hanzo Inbox via POST /v1/inbox/requests (priority="normal", or "high" for orgs >95% quota with active production traffic) for 1-click Approve, Edit & Revise, or Reject before any email is sent.
` + inboxQueueProtocol),
	},

	// ── Finance, Billing & Executive (hanzo-fin-*) ──────────────────────────
	{
		Key:           "hanzo-fin-failed-payment-dunning",
		Folder:        "fin",
		Name:          "Failed Payment Dunning & Enterprise Escalation",
		Description:   "Triggered on payment failure events to prepare a paced 3-step dunning sequence (Day 0/3/7) and enterprise account alerts queued into Hanzo Inbox for finance approval.",
		Event:         &OutcomeTrigger{Source: "billing", Name: "payment.failed"},
		InboxPriority: "high",
		InboxAction:   "approve_dunning_and_account_alert",
		Tags:          []string{"fin", "billing", "dunning", "revenue", "inbox"},
		Instructions: strings.TrimSpace(`
A customer payment or invoice charge has failed (see trigger evidence payload with org, invoice ID, amount, failure code, attempt count, and plan tier). Prepare paced dunning communications and account escalations for human approval.

STEPS:
1. Inspect account context (read-only): plan tier, monthly spend/ARR, tenure, prior payment history, and failure reason (expired card, insufficient funds, bank decline, 3DS required).
2. Draft the appropriate step in a respectful 3-step dunning sequence:
   - Attempt 1 (Day 0): Friendly heads-up with direct billing portal update link and zero threat language.
   - Attempt 2 (Day 3): Clear reminder noting invoice due date and offering invoice/ACH/wire alternative.
   - Attempt 3 (Day 7): Final pre-suspension notice with grace-period deadline and direct contact for billing support.
3. For Enterprise / high-MRR accounts (>= $500/mo): also draft an internal account-owner Slack escalation alert so CSM/finance can reach out personally.
4. Queue the dunning email draft (and enterprise escalation if applicable) into Hanzo Inbox via POST /v1/inbox/requests (priority="urgent" for Enterprise accounts, "high" for standard paid accounts) for finance admin 1-click Approve, Edit & Revise, or Reject. NEVER send dunning emails or suspend accounts autonomously.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-fin-daily-revenue-credit-digest",
		Folder:        "fin",
		Name:          "Daily Revenue, Credits & Spend Digest",
		Description:   "Daily financial pulse summarizing MRR movement, new signups, credit grants/burn, compute/inference COGS, and billing anomalies with Hanzo Inbox escalation.",
		Schedule:      Schedule{Kind: KindDaily, At: "08:00", TZ: "America/Los_Angeles"},
		InboxPriority: "high",
		InboxAction:   "review_billing_or_credit_anomaly",
		Tags:          []string{"fin", "revenue", "mrr", "credits", "ledger", "inbox"},
		Instructions: strings.TrimSpace(`
Compile the daily Hanzo revenue, credits, and gross-margin pulse report from billing and ledger telemetry (read-only).

METRICS TO REPORT:
1. Revenue & MRR: new paid subscriptions, upgrades, contractions/churn, one-time credit top-ups, and trailing 24h vs 7-day average net collections.
2. Signups & Activation: new IAM orgs/users created in the last 24h and % activating an API key, Flow, or Dev session.
3. Credit Ledger Integrity: total promotional/grant credits issued, total metered debits by product (ai, automations, dev, base), and check for any negative-balance drift or anomalous burn (>3x normal rate).
4. Compute & Inference COGS: estimated gross margin across local GPU fleet vs upstream inference providers.
5. Produce a concise one-screen Daily Finance Digest.
6. If ANY billing anomaly is detected (payment failure spike, suspicious credit burn/abuse, >25% single-day revenue drop, or ledger discrepancy):
   - Queue a Finance Review item into Hanzo Inbox (POST /v1/inbox/requests, priority="high") with affected org IDs (no raw card/PII), dollar impact, and recommended action for finance admin approval.
` + inboxQueueProtocol),
	},
	{
		Key:           "hanzo-fin-weekly-exec-board-brief",
		Folder:        "fin",
		Name:          "Weekly Executive & Board KPI Brief",
		Description:   "Weekly executive brief synthesizing revenue, growth, shipping velocity, and reliability KPIs, queued into Hanzo Inbox for leadership review and distribution.",
		Schedule:      Schedule{Kind: KindWeekly, Day: "fri", At: "16:00", TZ: "America/Los_Angeles"},
		InboxPriority: "normal",
		InboxAction:   "approve_weekly_exec_brief",
		Tags:          []string{"fin", "exec", "board", "kpi", "weekly", "inbox"},
		Instructions: strings.TrimSpace(`
Synthesize the Weekly Hanzo Executive & Board KPI Brief covering the trailing 7 days (Monday–Friday).

SECTIONS (Result-first, one screen, numbers over prose):
1. Revenue & Runway Pulse: net new MRR, total active paid orgs, credit top-ups, gross margin trend, and top 3 enterprise pipeline movements.
2. Growth & Activation: weekly new signups, WAU/active orgs, top growing products (API, Flow, Dev, Zen/Kai/Enso).
3. Shipping Velocity: top 5 shipped launches/PRs across cloud, app, models, and docs; major upcoming milestones next week.
4. Reliability & Security: synthetic qualification uptime %, P0/P1 incidents (with MTTR), backup/DR health, and open security posture items.
5. Top 3 Leadership Decisions Needed Next Week (each with clear options and owner).
6. Queue the finalized Weekly Executive Brief into Hanzo Inbox via POST /v1/inbox/requests (priority="normal", title="Weekly Executive Brief — Week of <YYYY-MM-DD>") for leadership 1-click Approve, Edit & Revise, or Reject before external/investor distribution.
` + inboxQueueProtocol),
	},
}

// BusinessFlows returns a copy of the canonical Hanzo business automation flow
// specifications (ops, eng, sales, fin). All specs default to disabled/paused
// and route human approvals through Hanzo Inbox (/v1/inbox/requests).
func BusinessFlows() []BusinessFlowSpec {
	out := make([]BusinessFlowSpec, len(businessFlowCatalog))
	for i, s := range businessFlowCatalog {
		if s.Event != nil {
			ev := *s.Event
			s.Event = &ev
		}
		s.Tags = slices.Clone(s.Tags)
		out[i] = s
	}
	return out
}

// Definition converts a BusinessFlowSpec into a validated apps/auto automation
// definition. It always defaults to Permissions=PermissionAsk (read-only plan
// mode) and Source="workflow".
func (s BusinessFlowSpec) Definition() (definition, error) {
	d := definition{
		Name:         s.Name,
		Instructions: s.Instructions,
		Permissions:  PermissionAsk,
		Notify:       true,
		Source:       "workflow",
		Schedule:     s.Schedule,
	}
	if s.Event != nil {
		ev := *s.Event
		d.Event = &ev
		d.Schedule = Schedule{}
	}
	if err := d.check(); err != nil {
		return definition{}, fmt.Errorf("business flow %q invalid definition: %w", s.Key, err)
	}
	return d, nil
}

// Metadata encodes the structured non-secret metadata stored on the Flow row,
// including the native Hanzo Inbox human-queue binding.
func (s BusinessFlowSpec) Metadata() json.RawMessage {
	priority := s.InboxPriority
	if priority == "" {
		priority = "high"
	}
	b, _ := json.Marshal(businessFlowMetadata{
		Catalog:         "hanzo-business",
		Key:             s.Key,
		Category:        s.Folder,
		Description:     s.Description,
		PausedByDefault: true,
		Replaces:        s.Replaces,
		Tags:            s.Tags,
		HumanQueue: businessHumanQueueMeta{
			Enabled:         true,
			Service:         "inbox",
			RequestsPath:    "/v1/inbox/requests",
			OverviewPath:    "/v1/inbox/overview",
			AutoInboxPath:   "/v1/auto/inbox",
			ApprovalActions: []string{"approve", "revise", "reject"},
			DefaultPriority: priority,
			Action:          s.InboxAction,
		},
	})
	return json.RawMessage(b)
}

// BuildFlow constructs a validated, DISABLED (paused/draft) Flow and its
// initial FlowVersion ready for persistence in Store. It verifies round-trip
// fidelity against definitionOf so every built workflow is guaranteed editable
// and runnable through /v1/auto/automations once an org admin enables it.
func (s BusinessFlowSpec) BuildFlow(org string, now int64) (Flow, FlowVersion, error) {
	if strings.TrimSpace(s.Key) == "" {
		return Flow{}, FlowVersion{}, errors.New("business flow key is required")
	}
	if strings.TrimSpace(org) == "" {
		return Flow{}, FlowVersion{}, errors.New("business flow org is required")
	}
	d, err := s.Definition()
	if err != nil {
		return Flow{}, FlowVersion{}, err
	}
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	f := Flow{
		ID:         s.Key,
		Org:        org,
		ExternalID: s.Key,
		FolderID:   s.Folder,
		Status:     FlowDisabled, // SAFETY: always seeded disabled/paused
		Metadata:   s.Metadata(),
		Created:    now,
		Updated:    now,
	}
	v := FlowVersion{
		ID:            mint.ID("ver"),
		Org:           org,
		FlowID:        f.ID,
		DisplayName:   d.Name,
		Trigger:       d.trigger(),
		Valid:         true,
		State:         VersionDraft,
		SchemaVersion: LatestFlowSchemaVersion,
		Created:       now,
		Updated:       now,
	}
	if _, ok := definitionOf(&v); !ok {
		return Flow{}, FlowVersion{}, fmt.Errorf("business flow %q failed definitionOf round-trip validation", s.Key)
	}
	if cron, polling := pollingCron(v, nil); polling {
		if err := checkCron(cron); err != nil {
			return Flow{}, FlowVersion{}, fmt.Errorf("business flow %q invalid cron %q: %w", s.Key, cron, err)
		}
	}
	return f, v, nil
}

// SeedBusinessFlows idempotently seeds all canonical Hanzo business automation
// flows into st for org, owned by owner. Every seeded flow is strictly DISABLED
// (paused/draft) with zero armed schedules or webhook subscriptions so nothing
// executes until an org admin reviews and explicitly enables it. Existing flows
// with the same ID are left untouched to preserve admin edits.
func SeedBusinessFlows(ctx context.Context, st *Store, org string, owner Person) (int, error) {
	if st == nil {
		return 0, errors.New("seed business flows: nil store")
	}
	if strings.TrimSpace(org) == "" {
		return 0, errors.New("seed business flows: org is required")
	}
	if strings.TrimSpace(owner.Sub) == "" {
		return 0, errors.New("seed business flows: owner subject is required")
	}
	seeded := 0
	now := time.Now().UnixMilli()
	for i, spec := range businessFlowCatalog {
		if _, err := st.GetFlow(ctx, org, spec.Key); err == nil {
			continue // already present — preserve admin customizations
		} else if !errors.Is(err, errNotFound) {
			return seeded, fmt.Errorf("check flow %q: %w", spec.Key, err)
		}
		f, v, err := spec.BuildFlow(org, now+int64(i))
		if err != nil {
			return seeded, err
		}
		if _, err := st.CreateAutomationFlow(ctx, f, maxAutomations); err != nil {
			return seeded, fmt.Errorf("create flow %q: %w", spec.Key, err)
		}
		if err := st.SetFlowOwner(ctx, org, f.ID, owner); err != nil {
			_, _ = st.DeleteFlow(context.WithoutCancel(ctx), org, f.ID)
			return seeded, fmt.Errorf("set owner for %q: %w", spec.Key, err)
		}
		if _, err := st.CreateVersion(ctx, v); err != nil {
			_, _ = st.DeleteFlow(context.WithoutCancel(ctx), org, f.ID)
			return seeded, fmt.Errorf("create version for %q: %w", spec.Key, err)
		}
		seeded++
	}
	return seeded, nil
}
