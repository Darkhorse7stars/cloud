package provider

// github_pr_loop.go implements a bounded PR Self-Management state machine for
// pull requests managed by Hanzo coding runs.
//
// Invariants:
//   - Wait for settled CI checks (skipping self-checks such as the App's own
//     status/check runs) before acting on CI results.
//   - Auto-dispatch at most maxCIRetries (3) bounded fix runs on failing CI for
//     a PR; once exhausted, transition to PRStateEscalated and stop retrying.
//   - Aggregate authorized inline review comments holistically into ONE single
//     revision pass instead of spawning a separate run per comment.
//   - Strictly enforce the `do-not-merge` hold label (and Draft status) before
//     allowing any auto-merge.
//   - Reject untrusted drive-by review comments (fail-closed on author_association).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/client"
	agentspeer "hanzo.ai/cloud/client/agent"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/plane"
	"zap-proto.io/zip"
)

const (
	// maxCIRetries hard-caps automatic CI-fix coding dispatches per PR so a
	// stubborn failure can never spin into an unbounded retry loop.
	maxCIRetries = 3

	// doNotMergeLabel is the canonical label that blocks auto-merge on a PR.
	doNotMergeLabel = "do-not-merge"

	// maxTrackedPRLoops bounds the in-memory PR state table so long-running
	// provider processes cannot grow unboundedly.
	maxTrackedPRLoops = 1024

	// prLoopBudget bounds one background self-management dispatch.
	prLoopBudget = 2 * time.Minute
)

// PRLoopState is the discrete state of a self-managed pull request.
type PRLoopState string

const (
	PRStateIdle           PRLoopState = "idle"
	PRStateWaitingCI      PRLoopState = "waiting_ci"
	PRStateFixingCI       PRLoopState = "fixing_ci"
	PRStateRevisingReview PRLoopState = "revising_review"
	PRStateHeld           PRLoopState = "held"
	PRStateReadyToMerge   PRLoopState = "ready_to_merge"
	PRStateMerged         PRLoopState = "merged"
	PRStateEscalated      PRLoopState = "escalated"
)

// PRLoopActionKind classifies the transition decision emitted by PRLoopManager.Evaluate.
type PRLoopActionKind string

const (
	PRLoopNoop         PRLoopActionKind = "noop"
	PRLoopWaitCI       PRLoopActionKind = "wait_ci"
	PRLoopFixCI        PRLoopActionKind = "fix_ci"
	PRLoopReviseReview PRLoopActionKind = "revise_review"
	PRLoopHold         PRLoopActionKind = "hold"
	PRLoopMerge        PRLoopActionKind = "merge"
	PRLoopEscalate     PRLoopActionKind = "escalate"
)

// CheckStatus represents a single GitHub check run or commit status on a PR head.
type CheckStatus struct {
	Name       string `json:"name"`
	Status     string `json:"status"`     // queued, in_progress, completed
	Conclusion string `json:"conclusion"` // success, failure, timed_out, cancelled, neutral, skipped, action_required
	DetailsURL string `json:"details_url,omitempty"`
	AppSlug    string `json:"app_slug,omitempty"`
}

// ReviewFeedback represents one authorized inline PR review comment buffered
// for holistic aggregation into a single revision pass.
type ReviewFeedback struct {
	ID                int64     `json:"id"`
	Author            string    `json:"author"`
	AuthorAssociation string    `json:"author_association"`
	Path              string    `json:"path"`
	Line              int       `json:"line"`
	DiffHunk          string    `json:"diff_hunk,omitempty"`
	Body              string    `json:"body"`
	CreatedAt         time.Time `json:"created_at"`
}

// PRSnapshot is the current observed state of a pull request fed into the state machine.
type PRSnapshot struct {
	Org          string
	RepoFullName string
	Number       int
	HeadRef      string
	HeadSHA      string
	BaseRef      string
	Title        string
	Labels       []string
	Draft        bool
	Checks       []CheckStatus
}

// PRLoopAction is the deterministic decision produced by evaluating a PRSnapshot.
type PRLoopAction struct {
	Kind           PRLoopActionKind
	State          PRLoopState
	Attempt        int
	Reason         string
	Prompt         string
	FailingChecks  []CheckStatus
	ReviewComments []ReviewFeedback
}

// PRLoopRecord holds per-PR state inside PRLoopManager.
type PRLoopRecord struct {
	Key            string
	Org            string
	RepoFullName   string
	Number         int
	State          PRLoopState
	LastHeadSHA    string
	LastEvaluated  string // headSHA already acted on for CI/review dispatch
	CIRetries      int
	RevisionPasses int
	Labels         []string
	Draft          bool
	HeadRef        string
	BaseRef        string
	Title          string
	PendingReviews []ReviewFeedback
	SeenReviewIDs  map[int64]bool
	UpdatedAt      time.Time
}

// PRLoopManager owns bounded, concurrency-safe state transitions for self-managed PRs.
type PRLoopManager struct {
	mu          sync.Mutex
	records     map[string]*PRLoopRecord
	maxRetries  int
	selfChecks  []string
	maxTracked  int
	now         func() time.Time
}

// NewPRLoopManager constructs a PRLoopManager with safe bounded defaults.
func NewPRLoopManager(selfChecks ...string) *PRLoopManager {
	return &PRLoopManager{
		records:    make(map[string]*PRLoopRecord),
		maxRetries: maxCIRetries,
		selfChecks: append([]string(nil), selfChecks...),
		maxTracked: maxTrackedPRLoops,
		now:        time.Now,
	}
}

// defaultPRLoop is the package-level PR self-management state machine wired into
// GitHub webhooks.
var defaultPRLoop = NewPRLoopManager("hanzo-pr-loop", "hanzo-agent", "hanzo")

func prLoopKey(org, repoFullName string, number int) string {
	return strings.ToLower(strings.TrimSpace(org)) + ":" +
		strings.ToLower(strings.TrimSpace(repoFullName)) + "#" +
		strconv.Itoa(number)
}

func (m *PRLoopManager) getOrCreateLocked(org, repoFullName string, number int) *PRLoopRecord {
	key := prLoopKey(org, repoFullName, number)
	if rec, ok := m.records[key]; ok {
		return rec
	}
	if m.maxTracked > 0 && len(m.records) >= m.maxTracked {
		m.evictOldestLocked()
	}
	rec := &PRLoopRecord{
		Key:           key,
		Org:           org,
		RepoFullName:  repoFullName,
		Number:        number,
		State:         PRStateIdle,
		SeenReviewIDs: make(map[int64]bool),
		UpdatedAt:     m.now(),
	}
	m.records[key] = rec
	return rec
}

func (m *PRLoopManager) evictOldestLocked() {
	var oldestKey string
	var oldestTime time.Time
	for k, r := range m.records {
		if oldestKey == "" || r.UpdatedAt.Before(oldestTime) {
			oldestKey = k
			oldestTime = r.UpdatedAt
		}
	}
	if oldestKey != "" {
		delete(m.records, oldestKey)
	}
}

// Snapshot returns a copy of the tracked PRLoopRecord if present.
func (m *PRLoopManager) Snapshot(org, repoFullName string, number int) (PRLoopRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[prLoopKey(org, repoFullName, number)]
	if !ok {
		return PRLoopRecord{}, false
	}
	cp := *rec
	cp.Labels = append([]string(nil), rec.Labels...)
	cp.PendingReviews = append([]ReviewFeedback(nil), rec.PendingReviews...)
	cp.SeenReviewIDs = nil
	return cp, true
}

// UpdateMetadata records PR labels, draft state, title, and head/base refs from
// pull_request webhook events without resetting CI retry counts.
func (m *PRLoopManager) UpdateMetadata(snap PRSnapshot) {
	if snap.Number <= 0 || strings.TrimSpace(snap.RepoFullName) == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.getOrCreateLocked(snap.Org, snap.RepoFullName, snap.Number)
	if snap.HeadSHA != "" && snap.HeadSHA != rec.LastHeadSHA {
		rec.LastHeadSHA = snap.HeadSHA
		if rec.State == PRStateFixingCI || rec.State == PRStateRevisingReview || rec.State == PRStateHeld || rec.State == PRStateReadyToMerge {
			rec.State = PRStateWaitingCI
		}
	}
	if snap.HeadRef != "" {
		rec.HeadRef = snap.HeadRef
	}
	if snap.BaseRef != "" {
		rec.BaseRef = snap.BaseRef
	}
	if snap.Title != "" {
		rec.Title = snap.Title
	}
	if snap.Labels != nil {
		rec.Labels = append([]string(nil), snap.Labels...)
	}
	rec.Draft = snap.Draft
	rec.UpdatedAt = m.now()
}

// MarkMerged transitions a PR to terminal PRStateMerged and clears pending reviews.
func (m *PRLoopManager) MarkMerged(org, repoFullName string, number int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.records[prLoopKey(org, repoFullName, number)]; ok {
		rec.State = PRStateMerged
		rec.PendingReviews = nil
		rec.UpdatedAt = m.now()
	}
}

// ResetPR removes a closed PR's state from the manager.
func (m *PRLoopManager) ResetPR(org, repoFullName string, number int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.records, prLoopKey(org, repoFullName, number))
}

// RecordReviewComment buffers an inline PR review comment for holistic
// aggregation into a single revision pass. Only authorized repo collaborators /
// org members are accepted; untrusted drive-by comments and duplicates return false.
func (m *PRLoopManager) RecordReviewComment(org, repoFullName string, number int, fb ReviewFeedback) bool {
	if number <= 0 || strings.TrimSpace(repoFullName) == "" || strings.TrimSpace(fb.Body) == "" {
		return false
	}
	if !isTrustedAuthorAssociation(fb.AuthorAssociation) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.getOrCreateLocked(org, repoFullName, number)
	if rec.State == PRStateMerged {
		return false
	}
	if fb.ID != 0 && rec.SeenReviewIDs[fb.ID] {
		return false
	}
	if fb.ID != 0 {
		rec.SeenReviewIDs[fb.ID] = true
	}
	if fb.CreatedAt.IsZero() {
		fb.CreatedAt = m.now()
	}
	rec.PendingReviews = append(rec.PendingReviews, fb)
	rec.UpdatedAt = m.now()
	return true
}

// Evaluate advances the PR Self-Management state machine for snap and returns
// the next bounded action to execute.
func (m *PRLoopManager) Evaluate(snap PRSnapshot) PRLoopAction {
	if snap.Number <= 0 || strings.TrimSpace(snap.RepoFullName) == "" {
		return PRLoopAction{Kind: PRLoopNoop, State: PRStateIdle, Reason: "invalid pull request snapshot"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	rec := m.getOrCreateLocked(snap.Org, snap.RepoFullName, snap.Number)
	if rec.State == PRStateMerged {
		return PRLoopAction{Kind: PRLoopNoop, State: PRStateMerged, Reason: "pull request already merged"}
	}
	if rec.State == PRStateEscalated {
		return PRLoopAction{
			Kind:    PRLoopNoop,
			State:   PRStateEscalated,
			Attempt: rec.CIRetries,
			Reason:  fmt.Sprintf("CI retry limit (%d) already reached; awaiting human intervention", m.maxRetries),
		}
	}

	if snap.HeadRef != "" {
		rec.HeadRef = snap.HeadRef
	}
	if snap.BaseRef != "" {
		rec.BaseRef = snap.BaseRef
	}
	if snap.Title != "" {
		rec.Title = snap.Title
	}
	if snap.Labels != nil {
		rec.Labels = append([]string(nil), snap.Labels...)
	}
	rec.Draft = snap.Draft
	if snap.HeadSHA != "" && snap.HeadSHA != rec.LastHeadSHA {
		rec.LastHeadSHA = snap.HeadSHA
		rec.LastEvaluated = ""
		if rec.State == PRStateFixingCI || rec.State == PRStateRevisingReview {
			rec.State = PRStateWaitingCI
		}
	}
	rec.UpdatedAt = m.now()

	// 1. Filter out self-checks so the PR loop never waits on or trips over itself.
	externalChecks := make([]CheckStatus, 0, len(snap.Checks))
	for _, chk := range snap.Checks {
		if m.isSelfCheck(chk) {
			continue
		}
		externalChecks = append(externalChecks, chk)
	}

	// 2. Wait for settled CI checks before dispatching any fix or merge.
	if len(externalChecks) == 0 {
		rec.State = PRStateWaitingCI
		return PRLoopAction{Kind: PRLoopWaitCI, State: PRStateWaitingCI, Reason: "waiting for CI checks to report"}
	}
	var failing []CheckStatus
	for _, chk := range externalChecks {
		if !isCheckSettled(chk) {
			rec.State = PRStateWaitingCI
			return PRLoopAction{
				Kind:   PRLoopWaitCI,
				State:  PRStateWaitingCI,
				Reason: fmt.Sprintf("waiting for check %q (%s) to settle", chk.Name, chk.Status),
			}
		}
		if isCheckFailed(chk) {
			failing = append(failing, chk)
		}
	}

	// 3. Handle failing CI with hard bounded retries (maxCIRetries = 3).
	if len(failing) > 0 {
		if snap.HeadSHA != "" && rec.LastEvaluated == snap.HeadSHA && rec.State == PRStateFixingCI {
			return PRLoopAction{
				Kind:    PRLoopNoop,
				State:   PRStateFixingCI,
				Attempt: rec.CIRetries,
				Reason:  "CI fix run already dispatched for head " + snap.HeadSHA,
			}
		}
		if rec.CIRetries >= m.maxRetries {
			rec.State = PRStateEscalated
			return PRLoopAction{
				Kind:          PRLoopEscalate,
				State:         PRStateEscalated,
				Attempt:       rec.CIRetries,
				FailingChecks: failing,
				Reason:        fmt.Sprintf("reached maximum CI auto-fix retries (%d/%d)", rec.CIRetries, m.maxRetries),
			}
		}
		rec.CIRetries++
		rec.State = PRStateFixingCI
		rec.LastEvaluated = snap.HeadSHA
		reviews := drainReviews(rec)
		return PRLoopAction{
			Kind:           PRLoopFixCI,
			State:          PRStateFixingCI,
			Attempt:        rec.CIRetries,
			FailingChecks:  failing,
			ReviewComments: reviews,
			Reason:         fmt.Sprintf("dispatching CI fix attempt %d/%d for %d failing check(s)", rec.CIRetries, m.maxRetries, len(failing)),
			Prompt:         buildCIFixPrompt(snap, failing, reviews, rec.CIRetries, m.maxRetries),
		}
	}

	// 4. All non-self CI checks settled green. Aggregate any buffered review
	// comments holistically into ONE single revision pass.
	if len(rec.PendingReviews) > 0 {
		reviews := drainReviews(rec)
		rec.RevisionPasses++
		rec.State = PRStateRevisingReview
		rec.LastEvaluated = snap.HeadSHA
		return PRLoopAction{
			Kind:           PRLoopReviseReview,
			State:          PRStateRevisingReview,
			Attempt:        rec.RevisionPasses,
			ReviewComments: reviews,
			Reason:         fmt.Sprintf("aggregating %d review comment(s) into a single revision pass", len(reviews)),
			Prompt:         buildReviewRevisionPrompt(snap, reviews),
		}
	}

	// 5. Respect `do-not-merge` hold label (and Draft status) before auto-merge.
	if rec.Draft {
		rec.State = PRStateHeld
		return PRLoopAction{
			Kind:   PRLoopHold,
			State:  PRStateHeld,
			Reason: "pull request is in draft state; auto-merge held",
		}
	}
	if hasHoldLabel(rec.Labels) {
		rec.State = PRStateHeld
		return PRLoopAction{
			Kind:   PRLoopHold,
			State:  PRStateHeld,
			Reason: "pull request carries hold label (" + doNotMergeLabel + "); auto-merge held",
		}
	}

	// 6. Settled green CI, zero pending reviews, no hold label -> eligible for merge.
	rec.State = PRStateReadyToMerge
	return PRLoopAction{
		Kind:   PRLoopMerge,
		State:  PRStateReadyToMerge,
		Reason: "all non-self CI checks passed, reviews addressed, and no hold label present",
	}
}

func drainReviews(rec *PRLoopRecord) []ReviewFeedback {
	if len(rec.PendingReviews) == 0 {
		return nil
	}
	out := append([]ReviewFeedback(nil), rec.PendingReviews...)
	rec.PendingReviews = nil
	return out
}

func (m *PRLoopManager) isSelfCheck(chk CheckStatus) bool {
	slug := strings.TrimSpace(env.Or(githubAppSlugEnv, ""))
	if slug != "" && (strings.EqualFold(chk.AppSlug, slug) || strings.EqualFold(chk.Name, slug)) {
		return true
	}
	nameLow := strings.ToLower(strings.TrimSpace(chk.Name))
	appLow := strings.ToLower(strings.TrimSpace(chk.AppSlug))
	for _, sc := range m.selfChecks {
		scLow := strings.ToLower(strings.TrimSpace(sc))
		if scLow == "" {
			continue
		}
		if nameLow == scLow || appLow == scLow || strings.HasPrefix(nameLow, scLow+"/") || strings.HasPrefix(nameLow, scLow+":") {
			return true
		}
	}
	return false
}

func isCheckSettled(chk CheckStatus) bool {
	status := strings.ToLower(strings.TrimSpace(chk.Status))
	if status == "" {
		// Commit status API uses conclusion-like states directly.
		c := strings.ToLower(strings.TrimSpace(chk.Conclusion))
		return c != "" && c != "pending" && c != "queued" && c != "in_progress"
	}
	return status == "completed"
}

func isCheckFailed(chk CheckStatus) bool {
	switch strings.ToLower(strings.TrimSpace(chk.Conclusion)) {
	case "success", "neutral", "skipped":
		return false
	default:
		return true
	}
}

// hasHoldLabel reports whether labels contains the `do-not-merge` hold label
// (case-insensitive, matching hyphenated or spaced forms).
func hasHoldLabel(labels []string) bool {
	for _, raw := range labels {
		norm := strings.ToLower(strings.TrimSpace(raw))
		if norm == doNotMergeLabel || norm == "do not merge" || norm == "donotmerge" {
			return true
		}
	}
	return false
}

func buildCIFixPrompt(snap PRSnapshot, failing []CheckStatus, reviews []ReviewFeedback, attempt, maxAttempts int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Fix failing CI checks on PR #%d (%s) in %s (attempt %d/%d).\n",
		snap.Number, strings.TrimSpace(snap.Title), snap.RepoFullName, attempt, maxAttempts)
	if snap.HeadRef != "" {
		fmt.Fprintf(&b, "Branch: %s (HEAD %s)\n", snap.HeadRef, snap.HeadSHA)
	}
	b.WriteString("\nFailing checks:\n")
	for _, chk := range failing {
		fmt.Fprintf(&b, "- %s: %s", chk.Name, chk.Conclusion)
		if chk.DetailsURL != "" {
			fmt.Fprintf(&b, " (%s)", chk.DetailsURL)
		}
		b.WriteByte('\n')
	}
	if len(reviews) > 0 {
		b.WriteString("\nAlso address these pending review comments holistically in the same pass:\n")
		writeReviewList(&b, reviews)
	}
	b.WriteString("\nReproduce the failures locally, fix the root causes, run tests, and commit clean atomic changes to the PR branch.")
	return b.String()
}

func buildReviewRevisionPrompt(snap PRSnapshot, reviews []ReviewFeedback) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Address all %d review comment(s) on PR #%d (%s) in %s in a single holistic revision pass.\n",
		len(reviews), snap.Number, strings.TrimSpace(snap.Title), snap.RepoFullName)
	if snap.HeadRef != "" {
		fmt.Fprintf(&b, "Branch: %s (HEAD %s)\n", snap.HeadRef, snap.HeadSHA)
	}
	b.WriteString("\nReview feedback:\n")
	writeReviewList(&b, reviews)
	b.WriteString("\nApply coherent edits covering every item above, verify tests pass, and commit cleanly to the PR branch.")
	return b.String()
}

func writeReviewList(b *strings.Builder, reviews []ReviewFeedback) {
	for i, rv := range reviews {
		loc := rv.Path
		if rv.Line > 0 {
			loc = fmt.Sprintf("%s:%d", rv.Path, rv.Line)
		}
		fmt.Fprintf(b, "%d. [%s] @%s: %s\n", i+1, loc, rv.Author, strings.TrimSpace(rv.Body))
	}
}

// prLoopDispatchFn dispatches a coding run for a PR self-management action.
// Replaceable in tests.
var prLoopDispatchFn = func(ctx context.Context, s *cloud.Service[state], org string, in client.CodingStartIn) error {
	link, linked, err := getUserLink(s, org, "github", defaultSubjectKey)
	if err != nil || !linked || link.Subject == "" {
		return fmt.Errorf("no default github subject linked for org %s", org)
	}
	as := zip.WithCaller(ctx, zip.Caller{Org: org, User: link.Subject})
	_, err = plane.Call[client.CodingStartIn, client.CodingStarted](as, agentspeer.App, client.AgentsCodingStart, &in)
	return err
}

// prLoopMergeFn merges a PR when the state machine reaches PRLoopMerge.
// Replaceable in tests; defaults to a safe no-op unless explicitly configured
// so unconfigured deployments never merge unexpectedly.
var prLoopMergeFn func(ctx context.Context, s *cloud.Service[state], snap PRSnapshot) error

// ExecuteAction carries out the decision returned by PRLoopManager.Evaluate.
func (m *PRLoopManager) ExecuteAction(ctx context.Context, s *cloud.Service[state], snap PRSnapshot, action PRLoopAction) error {
	switch action.Kind {
	case PRLoopFixCI, PRLoopReviseReview:
		in := client.CodingStartIn{
			Repo:   issueRepo(snap.Org, snap.RepoFullName),
			Prompt: action.Prompt,
			Base:   snap.HeadRef,
			Branch: snap.HeadRef,
			Issue:  client.Issue(strconv.Itoa(snap.Number)),
		}
		return prLoopDispatchFn(ctx, s, snap.Org, in)
	case PRLoopMerge:
		// Defense-in-depth: re-verify hold label and draft guard right before merge.
		if snap.Draft || hasHoldLabel(snap.Labels) {
			return nil
		}
		if prLoopMergeFn == nil {
			return nil
		}
		if err := prLoopMergeFn(ctx, s, snap); err != nil {
			return err
		}
		m.MarkMerged(snap.Org, snap.RepoFullName, snap.Number)
		return nil
	case PRLoopEscalate:
		ref := snap.RepoFullName + "#" + strconv.Itoa(snap.Number)
		msg := fmt.Sprintf("Automatic CI fix cap reached (%d/%d attempts). Pausing auto-retries for human review.", action.Attempt, m.maxRetries)
		_, err := githubIssueComment(ctx, snap.Org, ref, msg)
		return err
	default:
		return nil
	}
}

// githubCheckEvent is the union subset of GitHub `check_suite`, `check_run`,
// and `status` webhook payloads used to drive the PR Self-Management loop.
type githubCheckEvent struct {
	Action string `json:"action"`
	// check_suite payload
	CheckSuite *struct {
		HeadBranch   string `json:"head_branch"`
		HeadSHA      string `json:"head_sha"`
		Status       string `json:"status"`
		Conclusion   string `json:"conclusion"`
		App          struct {
			Slug string `json:"slug"`
		} `json:"app"`
		PullRequests []struct {
			Number int `json:"number"`
			Head   struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		} `json:"pull_requests"`
	} `json:"check_suite"`
	// check_run payload
	CheckRun *struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		DetailsURL string `json:"details_url"`
		App        struct {
			Slug string `json:"slug"`
		} `json:"app"`
		PullRequests []struct {
			Number int `json:"number"`
			Head   struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		} `json:"pull_requests"`
	} `json:"check_run"`
	Repository struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
	} `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
}

// handleGitHubCheckEvent processes verified `check_suite` and `check_run`
// webhooks for PRs tracked by the PR Self-Management loop.
func handleGitHubCheckEvent(s *cloud.Service[state], c *zip.Ctx, event string, body []byte) error {
	var ev githubCheckEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid check payload")
	}
	if ev.Installation.ID == 0 || ev.Repository.FullName == "" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": event})
	}
	org, ok := OrgForExternalID("github", strconv.FormatInt(ev.Installation.ID, 10))
	if !ok {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "unknown installation"})
	}
	if ev.Action != "completed" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": event + " " + ev.Action})
	}
	type prTarget struct {
		number  int
		headRef string
		headSHA string
		baseRef string
	}
	var targets []prTarget
	var checks []CheckStatus
	switch {
	case ev.CheckSuite != nil:
		for _, pr := range ev.CheckSuite.PullRequests {
			targets = append(targets, prTarget{
				number:  pr.Number,
				headRef: pr.Head.Ref,
				headSHA: firstNonEmpty(pr.Head.SHA, ev.CheckSuite.HeadSHA),
				baseRef: pr.Base.Ref,
			})
		}
		checks = append(checks, CheckStatus{
			Name:       firstNonEmpty(ev.CheckSuite.App.Slug, "check_suite"),
			Status:     ev.CheckSuite.Status,
			Conclusion: ev.CheckSuite.Conclusion,
			AppSlug:    ev.CheckSuite.App.Slug,
		})
	case ev.CheckRun != nil:
		for _, pr := range ev.CheckRun.PullRequests {
			targets = append(targets, prTarget{
				number:  pr.Number,
				headRef: pr.Head.Ref,
				headSHA: firstNonEmpty(pr.Head.SHA, ev.CheckRun.HeadSHA),
				baseRef: pr.Base.Ref,
			})
		}
		checks = append(checks, CheckStatus{
			Name:       ev.CheckRun.Name,
			Status:     ev.CheckRun.Status,
			Conclusion: ev.CheckRun.Conclusion,
			DetailsURL: ev.CheckRun.DetailsURL,
			AppSlug:    ev.CheckRun.App.Slug,
		})
	}
	if len(targets) == 0 {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "no pull request"})
	}
	evaluated := 0
	for _, tgt := range targets {
		rec, tracked := defaultPRLoop.Snapshot(org, ev.Repository.FullName, tgt.number)
		if !tracked {
			continue
		}
		evaluated++
		snap := PRSnapshot{
			Org:          org,
			RepoFullName: ev.Repository.FullName,
			Number:       tgt.number,
			HeadRef:      firstNonEmpty(tgt.headRef, rec.HeadRef),
			HeadSHA:      firstNonEmpty(tgt.headSHA, rec.LastHeadSHA),
			BaseRef:      firstNonEmpty(tgt.baseRef, rec.BaseRef),
			Title:        rec.Title,
			Labels:       slices.Clone(rec.Labels),
			Draft:        rec.Draft,
			Checks:       checks,
		}
		action := defaultPRLoop.Evaluate(snap)
		if action.Kind == PRLoopFixCI || action.Kind == PRLoopReviseReview || action.Kind == PRLoopMerge || action.Kind == PRLoopEscalate {
			go func(sn PRSnapshot, act PRLoopAction) {
				ctx, cancel := context.WithTimeout(cloud.For(context.Background(), sn.Org), prLoopBudget)
				defer cancel()
				if err := defaultPRLoop.ExecuteAction(ctx, s, sn, act); err != nil {
					s.Log.Warn("github pr loop: action failed",
						"org", sn.Org, "repo", sn.RepoFullName, "pr", sn.Number, "action", act.Kind, "err", err)
				}
			}(snap, action)
		}
	}
	return c.JSON(http.StatusOK, map[string]any{"evaluated": evaluated})
}
