package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/env"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// github_issues.go mirrors GitHub issues into the native todo (cloud.UpsertIssue):
// the App webhook keeps them LIVE (`issues` / `issue_comment` events), and the
// backfill endpoint seeds the EXISTING issues across an org's granted repos. Both
// build the SAME cloud.IssueUpsert and go through the ONE todo sink — no second
// path, no todo import (the todo_client inversion).

// The todo team every mirrored GitHub issue files under (repo is the per-issue
// discriminator within it).
const (
	githubTodoProjectKey  = "GH"
	githubTodoProjectName = "GitHub"
)

// githubIssueEvent is the slice of GitHub's `issues` / `issue_comment` webhook
// payloads we mirror — both carry issue + repository + installation.
type githubIssueEvent struct {
	Action string      `json:"action"`
	Issue  githubIssue `json:"issue"`
	// Sender is who did it. The App's own writes come back signed by its bot,
	// and are never said again where they came from (github_thread.go).
	Sender githubActor `json:"sender"`
	// Label is the label an `issues` labeled event added.
	Label struct {
		Name string `json:"name"`
	} `json:"label"`
	// Assignee is who an assigned or unassigned event is about.
	Assignee githubActor `json:"assignee"`
	// Comment is set on `issue_comment` events: the body a turn reads and the
	// account that wrote it. A Bot never addresses the agent.
	Comment struct {
		ID                int64  `json:"id"`
		Body              string `json:"body"`
		AuthorAssociation string `json:"author_association"`
		User              struct {
			ID    int64  `json:"id"`
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"user"`
	} `json:"comment"`
	Repository struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
	} `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
}

// githubActor is a GitHub account as an event names it.
type githubActor struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

// githubIssue is the issue object, shared by the webhook payload and the REST list.
type githubIssue struct {
	Number   int    `json:"number"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	State    string `json:"state"`
	HTMLURL  string `json:"html_url"`
	Assignee *struct {
		Login string `json:"login"`
	} `json:"assignee"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	// PullRequest is set when the REST /issues endpoint returns a PR (it mixes both
	// in); a real `issues` webhook never sets it. We SKIP these — a PR is not an issue.
	PullRequest *json.RawMessage `json:"pull_request,omitempty"`
	// RepositoryURL is the API address of the repository the issue is on, as
	// GitHub names it now — which is the spelling a mirror row is keyed by.
	RepositoryURL string `json:"repository_url"`
}

// assigneeOf resolves the single assignee, preferring the (deprecated) `assignee`
// then the first of `assignees`.
func assigneeOf(is githubIssue) string {
	if is.Assignee != nil && is.Assignee.Login != "" {
		return is.Assignee.Login
	}
	for _, a := range is.Assignees {
		if a.Login != "" {
			return a.Login
		}
	}
	return ""
}

// mirrorGitHubIssue upserts one GitHub issue into org's todo via the client,
// returning what the upsert did. The ExtRef ("github:owner/repo#N") anchors
// idempotency across webhook redeliveries and backfill re-runs. room binds the
// row to the conversation the issue was asked for in, once; "" leaves it be.
func mirrorGitHubIssue(ctx context.Context, org, repo, fullName string, is githubIssue, room string) (cloud.IssueUpsertResult, error) {
	labels := make([]string, 0, len(is.Labels))
	for _, l := range is.Labels {
		if n := strings.TrimSpace(l.Name); n != "" {
			labels = append(labels, n)
		}
	}
	return cloud.UpsertIssue(ctx, cloud.IssueUpsert{
		Org:         org,
		ProjectKey:  githubTodoProjectKey,
		ProjectName: githubTodoProjectName,
		Repo:        repo,
		ExtRef:      fmt.Sprintf("github:%s#%d", strings.TrimSpace(fullName), is.Number),
		Kind:        "issue",
		Source:      "git",
		Title:       is.Title,
		Description: is.Body,
		State:       is.State,
		Assignee:    assigneeOf(is),
		Labels:      labels,
		Channel:     room,
	})
}

// handleGitHubIssueEvent processes a verified `issues` / `issue_comment` webhook: it
// resolves the org from the SIGNED installation id and mirrors the parent issue (a
// comment carries the issue's current state, so both events re-sync the one row). It
// ALWAYS answers a benign 200 for a no-op (PR, no installation, unknown org) so
// GitHub does not retry-storm; only a sink failure is a 502.
func handleGitHubIssueEvent(s *cloud.Service[state], c *zip.Ctx, body []byte) error {
	var ev githubIssueEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid issue payload")
	}
	if ev.Issue.PullRequest != nil {
		// PR conversation comments still sync GitHub -> Factory and fire
		// automations even though PRs are not mirrored into the native todo as issues.
		if ev.Comment.ID != 0 && ev.Installation.ID != 0 && ev.Repository.FullName != "" {
			if org, ok := OrgForExternalID("github", strconv.FormatInt(ev.Installation.ID, 10)); ok {
				if owner, repo, _ := strings.Cut(ev.Repository.FullName, "/"); owner != "" && repo != "" {
					syncRun(s, owner, "syncing github pull request comment to factory", func(ctx context.Context) error {
						return syncGitHubIssueToFactory(ctx, s, owner, repo, ev)
					})
				}
				if !self(ev.Sender) && !isBotActor(ev.Sender.Login) {
					dedupe := firstNonEmpty(c.Header("X-GitHub-Delivery"),
						fmt.Sprintf("issue_comment:%s#%d:%d:%s", ev.Repository.FullName, ev.Issue.Number, ev.Comment.ID, ev.Action))
					fireTrigger(c.Context(), org, "github", triggerName("issue_comment", ev.Action), dedupe, 0, map[string]any{
						"repo": ev.Repository.Name, "full_name": ev.Repository.FullName,
						"action": ev.Action, "number": ev.Issue.Number, "is_pull": true,
						"comment_id": ev.Comment.ID, "comment_body": ev.Comment.Body,
						"sender": ev.Sender.Login,
					})
				}
				// @hanzo mention on a PR conversation comment: strictly gated by
				// repository collaborator/org authorization before dispatching a run.
				if handled, status := dispatchPRCommentMention(c.Context(), s, org, ev); handled {
					return c.JSON(http.StatusOK, status)
				}
			}
		}
		return c.JSON(http.StatusOK, map[string]any{"ignored": "pull request"})
	}
	if ev.Installation.ID == 0 {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "no installation"})
	}
	if ev.Issue.Number == 0 || ev.Repository.FullName == "" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "no issue"})
	}
	org, ok := OrgForExternalID("github", strconv.FormatInt(ev.Installation.ID, 10))
	if !ok {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "unknown installation"})
	}
	// ON A CONTEXT THAT STATES THE ORG. GitHub's POST is a request with no Hanzo
	// identity behind it, and a caller stated on a request is read as that
	// request's empty headers — so the mirror, the thread and the run each ride a
	// context of their own, detached from the delivery.
	ctx, cancel := context.WithTimeout(cloud.For(context.Background(), org), threadBudget)
	defer cancel()
	res, err := mirrorGitHubIssue(ctx, org, ev.Repository.Name, ev.Repository.FullName, ev.Issue, "")
	if err != nil {
		return zip.Errorf(http.StatusBadGateway, "mirror issue: %v", err)
	}
	created := res.Created
	// What happened, said where the issue was asked for — and an issue handed to
	// the agent, handed (github_thread.go). Off the delivery: GitHub waits ten
	// seconds for an answer, and a run's admission alone can take longer.
	go follow(s, org, ev, res.Channel)
	// Bidirectional issue/comment sync to Factory (forge_sync.go), off the
	// delivery so Factory latency never blocks GitHub's webhook timeout.
	if owner, repo, _ := strings.Cut(ev.Repository.FullName, "/"); owner != "" && repo != "" {
		syncRun(s, owner, "syncing github issue to factory", func(ctx context.Context) error {
			return syncGitHubIssueToFactory(ctx, s, owner, repo, ev)
		})
	}
	// Fire subscribed automation flows for human-authored issue/comment events;
	// bot/App-authored writes never re-fire automations (loop guard).
	if !self(ev.Sender) && !isBotActor(ev.Sender.Login) {
		evKind := "issues"
		dedupeFallback := fmt.Sprintf("issues:%s#%d:%s", ev.Repository.FullName, ev.Issue.Number, ev.Action)
		payload := map[string]any{
			"repo": ev.Repository.Name, "full_name": ev.Repository.FullName,
			"action": ev.Action, "number": ev.Issue.Number,
			"title": ev.Issue.Title, "state": ev.Issue.State,
			"sender": ev.Sender.Login,
		}
		if ev.Comment.ID != 0 {
			evKind = "issue_comment"
			dedupeFallback = fmt.Sprintf("issue_comment:%s#%d:%d:%s", ev.Repository.FullName, ev.Issue.Number, ev.Comment.ID, ev.Action)
			payload["comment_id"] = ev.Comment.ID
			payload["comment_body"] = ev.Comment.Body
		}
		dedupe := firstNonEmpty(c.Header("X-GitHub-Delivery"), dedupeFallback)
		fireTrigger(c.Context(), org, "github", triggerName(evKind, ev.Action), dedupe, 0, payload)
	}
	// A comment mentioning `@hanzo` on an issue dispatches a coding run only when
	// the commenter is an authorized repo collaborator/org member (fail-closed).
	if handled, status := dispatchIssueCommentMention(c.Context(), s, org, ev, res.Channel); handled {
		status["mirrored"] = true
		status["created"] = created
		status["action"] = ev.Action
		return c.JSON(http.StatusOK, status)
	}
	// A comment that addresses the App is a turn: the issue is the room, the
	// commenter the sender, the installation the account (github.go in transport).
	if in, ok := githubMentionInbound(ev); ok {
		if !emitIngress(c.Context(), s, org, in, "") {
			return zip.Errorf(http.StatusTooManyRequests, "github comment not taken; please redeliver")
		}
		return c.JSON(http.StatusOK, map[string]any{"mirrored": true, "created": created, "turn": true, "action": ev.Action})
	}
	return c.JSON(http.StatusOK, map[string]any{"mirrored": true, "created": created, "action": ev.Action})
}

// ── backfill: seed existing issues ───────────────────────────────────────────

// installationIssues lists a repo's issues (state open|closed|all), following
// pagination and SKIPPING pull requests (GitHub's /issues endpoint mixes them in).
func installationIssues(ctx context.Context, token, fullName, state string) ([]githubIssue, error) {
	const perPage = 100
	const maxPages = 50 // 5k issues/repo ceiling
	var all []githubIssue
	for page := 1; page <= maxPages; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/issues?state=%s&per_page=%d&page=%d",
			strings.TrimRight(githubAPIBase, "/"), fullName, state, perPage, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, err := githubHTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("github call: %w", err)
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("github http %d: %s", resp.StatusCode, truncateBody(b))
		}
		var page1 []githubIssue
		if err := json.Unmarshal(b, &page1); err != nil {
			return nil, fmt.Errorf("github decode: %w", err)
		}
		for _, is := range page1 {
			if is.PullRequest == nil {
				all = append(all, is)
			}
		}
		if len(page1) < perPage {
			break
		}
	}
	return all, nil
}

// githubBackfillResult is the count the operator asked for.
type githubBackfillResult struct {
	// Repos is how many granted repos were walked (archived/disabled are skipped).
	Repos int `json:"repos"`
	// Issues is how many upstream issues were seen.
	Issues int `json:"issues"`
	// Created is how many native issues this pass created.
	Created int `json:"created"`
	// Updated is how many existing native issues this pass refreshed.
	Updated int `json:"updated"`
	// Failed is how many repos or issues errored; the pass continues past each.
	Failed int `json:"failed"`
	// Truncated is set when the time budget or the issue cap stopped the pass early.
	// Re-run to continue — the mirror is idempotent by ExtRef, so nothing duplicates.
	Truncated bool `json:"truncated,omitempty"`
}

// githubBackfillIn selects which upstream issues to mirror.
type githubBackfillIn struct {
	// State is the GitHub issue state to walk: "open" (the default), "closed" or
	// "all". Anything else is a 400.
	State string `json:"state"`
	// Repo narrows the pass to ONE granted repository, named `owner/name` or
	// bare `name` (case-insensitive). Empty walks every granted repository. A
	// project page syncs its own issues with this; the org-wide pass stays the
	// default. A name the connection does not grant is a 404, never a silent
	// empty pass that reads as "this repository has no issues".
	Repo string `json:"repo,omitempty"`
}

// backfillWants reports whether the pass asked for in `repo` covers r: every
// repository when it is empty, else the one whose full or bare name it is.
func backfillWants(r githubRepo, repo string) bool {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return true
	}
	if strings.Contains(repo, "/") {
		return strings.EqualFold(r.FullName, repo)
	}
	return strings.EqualFold(r.Name, repo)
}

const (
	backfillBudget    = 4 * time.Minute
	backfillMaxIssues = 5000
)

// githubIssuesBackfill seeds the native todo with the EXISTING issues across the
// org's granted repos (default state=open); the webhook keeps them live thereafter.
// Org-scoped by the validated principal — a caller only ever backfills its OWN org.
// Synchronous + bounded (a total time budget and an issue cap) so it returns the
// counts directly; idempotent by ExtRef, so a re-run continues where a truncated
// pass left off and never duplicates.
//
// Example: {"state":"all","repo":"acme/api"}
// Response: {"repos":12,"issues":430,"created":410,"updated":20,"failed":0}
func (o ops) githubIssuesBackfill(ctx context.Context, in *githubBackfillIn) (*githubBackfillResult, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	issueState := strings.ToLower(strings.TrimSpace(in.State))
	switch issueState {
	case "", "open":
		issueState = "open"
	case "closed", "all":
	default:
		return nil, zip.ErrBadRequest("state must be open|closed|all")
	}
	repos, _, err := reachableRepos(ctx, org)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Repo) != "" {
		wanted := repos[:0:0]
		for _, r := range repos {
			if backfillWants(r, in.Repo) {
				wanted = append(wanted, r)
			}
		}
		if len(wanted) == 0 {
			return nil, zip.Errorf(http.StatusNotFound, "the GitHub connection does not grant %s", strings.TrimSpace(in.Repo))
		}
		repos = wanted
	}
	ctx, cancel := context.WithTimeout(ctx, backfillBudget)
	defer cancel()

	var out githubBackfillResult
	for _, r := range repos {
		if r.Archived || r.Disabled {
			continue // un-fetchable — skip, never fabricate a mirror
		}
		if ctx.Err() != nil || out.Issues >= backfillMaxIssues {
			out.Truncated = true
			break
		}
		out.Repos++
		// The token must come from the account that owns this repo — one account's
		// token grants nothing on another's. Minting is cached per installation, so
		// resolving per repo costs a map lookup, not an API call.
		owner, _, _ := splitFullName(r.FullName)
		tok, terr := InstallationToken(ctx, org, owner)
		if terr != nil {
			out.Failed++
			o.s.Log.Warn("github backfill: token", "org", org, "repo", r.Name, "err", terr)
			continue
		}
		issues, ierr := installationIssues(ctx, tok, r.FullName, issueState)
		if ierr != nil {
			out.Failed++
			o.s.Log.Warn("github backfill: list issues", "org", org, "repo", r.Name, "err", ierr)
			continue
		}
		for _, is := range issues {
			if out.Issues >= backfillMaxIssues {
				out.Truncated = true
				break
			}
			out.Issues++
			res, uerr := mirrorGitHubIssue(ctx, org, r.Name, r.FullName, is, "")
			created := res.Created
			if uerr != nil {
				out.Failed++
				o.s.Log.Warn("github backfill: mirror", "org", org, "repo", r.Name, "num", is.Number, "err", uerr)
				continue
			}
			if created {
				out.Created++
			} else {
				out.Updated++
			}
		}
	}
	o.s.Log.Info("github issues backfill", "org", org, "repos", out.Repos, "issues", out.Issues,
		"created", out.Created, "updated", out.Updated, "failed", out.Failed, "truncated", out.Truncated)
	return &out, nil
}

// githubMentionInbound turns a created issue comment that addresses the App —
// `@<app slug>` as a whole word — into the normalized inbound. A comment by a
// Bot account is never a turn, which is also what keeps the App's own replies
// from re-entering.
func githubMentionInbound(ev githubIssueEvent) (Inbound, bool) {
	if ev.Action != "created" || ev.Comment.ID == 0 || ev.Comment.User.Type == "Bot" {
		return Inbound{}, false
	}
	slug := env.Or(githubAppSlugEnv, "")
	if slug == "" {
		return Inbound{}, false
	}
	text, ok := stripMention(ev.Comment.Body, "@"+slug)
	if !ok {
		return Inbound{}, false
	}
	return Inbound{
		Provider: "github", ExternalID: strconv.FormatInt(ev.Installation.ID, 10),
		User:    strconv.FormatInt(ev.Comment.User.ID, 10),
		Channel: strings.TrimSpace(ev.Repository.FullName) + "#" + strconv.Itoa(ev.Issue.Number),
		Text:    text, DedupeKey: "issue_comment:" + strconv.FormatInt(ev.Comment.ID, 10),
	}, true
}

// githubIssueComment posts one comment on "owner/repo#N" through the org's
// installation for that owner and returns the comment id.
func githubIssueComment(ctx context.Context, org, room, text string) (string, error) {
	fullName, num, ok := strings.Cut(room, "#")
	owner, repo, ok2 := strings.Cut(fullName, "/")
	n, err := strconv.Atoi(num)
	if !ok || !ok2 || err != nil || n <= 0 || owner == "" || repo == "" {
		return "", fmt.Errorf("integrations: github room %q is not owner/repo#N", room)
	}
	tok, err := InstallationToken(ctx, org, owner)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]string{"body": text})
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", strings.TrimRight(githubAPIBase, "/"), owner, repo, n)
	code, raw, _, err := githubCall(ctx, tok, http.MethodPost, endpoint, body)
	if err != nil {
		return "", err
	}
	if code/100 != 2 {
		return "", fmt.Errorf("github http %d: %s", code, truncateBody(raw))
	}
	var out struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(raw, &out)
	return strconv.FormatInt(out.ID, 10), nil
}
