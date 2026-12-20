package provider

// github_thread.go is what happens to an issue, said where it was asked for.
//
// An issue filed from a chat thread is bound to that thread: its board row names
// the thread as its room (apps/task). Every event GitHub sends about it after
// that — a comment, a close, an assignment, a pull request that closes it — is
// one line in the thread, so the people who asked hear how it went without
// watching GitHub. An issue labelled `agent` is handed to the coding agent.
//
// THE APP'S OWN WRITES ARE NEVER SAID AGAIN. An issue filed, commented on or
// assigned from a thread comes back as an event signed by the App's bot, and the
// thread that asked already has the answer; saying it twice is the first half of
// a loop. A run the thread started posts its own progress, so the pull request
// it opens is not announced either — its merge, by a person, is.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	agentspeer "hanzo.ai/cloud/client/agent"
	toolpeer "hanzo.ai/cloud/client/tool"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/plane"
	ansi "hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

const (
	// threadBudget bounds telling one event, from the mirror to the message.
	threadBudget = 20 * time.Second
	// handBudget bounds admitting a run, which resolves a credential and opens a
	// session before it answers.
	handBudget = 2 * time.Minute
	// agentLabel hands an issue to the coding agent. A GitHub App cannot be an
	// assignee, so the handing is a label — one anyone who can triage the
	// repository can put on, from GitHub or from a chat thread alike.
	agentLabel = "agent"
	// maxLine bounds one quoted value in a line.
	maxLine = 300
	// maxCloses bounds the issues one pull request is told to.
	maxCloses = 10
)

// self reports whether an event is the App's own write coming back. With the
// App's slug unset every bot is taken for it, which can only drop a line.
func self(a githubActor) bool {
	if a.Type != "Bot" {
		return false
	}
	slug := env.Or(githubAppSlugEnv, "")
	return slug == "" || strings.EqualFold(a.Login, slug+"[bot]")
}

// follow tells the issue's thread what one event did, and hands an issue
// labelled `agent` to the coding agent. Best-effort: the delivery answered for
// the mirror, and a thread that cannot hear costs a line.
func follow(s *cloud.Service[state], org string, ev githubIssueEvent, room string) {
	if self(ev.Sender) {
		return
	}
	if ev.Action == "labeled" && strings.EqualFold(ev.Label.Name, agentLabel) && !strings.EqualFold(ev.Issue.State, "closed") {
		hand(s, org, ev, room)
		return
	}
	if line := heard(ev); line != "" {
		ctx, cancel := context.WithTimeout(cloud.For(context.Background(), org), threadBudget)
		defer cancel()
		tell(ctx, s, org, room, line)
	}
}

// heard is the line an issue's thread hears for one event, "" for an event it
// does not. Pure, so what a thread will say is checkable without a Slack.
func heard(ev githubIssueEvent) string {
	ref := "`" + esc(ev.Repository.FullName+"#"+strconv.Itoa(ev.Issue.Number)) + "`"
	who := "*" + esc(ev.Sender.Login) + "*"
	switch {
	case ev.Comment.ID != 0:
		if ev.Action != "created" {
			return ""
		}
		return ":speech_balloon: " + who + " on " + ref + ": " + esc(ev.Comment.Body)
	case ev.Action == "closed":
		return ":white_check_mark: " + ref + " closed by " + who
	case ev.Action == "reopened":
		return ":leftwards_arrow_with_hook: " + ref + " reopened by " + who
	case ev.Action == "assigned":
		return ":bust_in_silhouette: " + ref + " assigned to *" + esc(ev.Assignee.Login) + "* by " + who
	case ev.Action == "unassigned":
		return ":bust_in_silhouette: " + ref + " no longer assigned to *" + esc(ev.Assignee.Login) + "*"
	}
	return ""
}

// hand starts the coding run an issue labelled `agent` asks for, as the person
// who labelled it: their linked Hanzo account, or the org's default subject for
// someone who is not linked, which is who a comment addressed to the App runs
// as too. Labelling takes triage rights on the repository, so an outsider
// cannot spend the org's runs. The run narrates in the issue's thread, or the
// org's issue channel when it has none (apps/coding), and a run that does not
// start says why on the issue, where the person who labelled it is looking.
func hand(s *cloud.Service[state], org string, ev githubIssueEvent, room string) {
	ctx, cancel := context.WithTimeout(cloud.For(context.Background(), org), handBudget)
	defer cancel()
	ref := ev.Repository.FullName + "#" + strconv.Itoa(ev.Issue.Number)
	link, say, _ := channelIdentity(s, org, "github",
		strconv.FormatInt(ev.Installation.ID, 10), strconv.FormatInt(ev.Sender.ID, 10))
	why := ""
	if say != "" || link.Subject == "" {
		why = ev.Sender.Login + " has no Hanzo account linked to their GitHub"
	} else {
		to, _ := client.ReplyTo(room)
		in := client.Work(issueRepo(org, ev.Repository.FullName), ev.Issue.Number, ev.Issue.Title, ev.Issue.Body, to)
		as := zip.WithCaller(ctx, zip.Caller{Org: org, User: link.Subject})
		if _, err := plane.Call[client.CodingStartIn, client.CodingStarted](as, agentspeer.App, client.AgentsCodingStart, &in); err != nil {
			why = err.Error()
		}
	}
	if why == "" {
		return
	}
	s.Log.Warn("github: an issue handed to the agent did not start a run", "org", org, "issue", ref, "why", why)
	tell(ctx, s, org, room, ":x: `"+esc(ref)+"` was handed to the agent, but no run started: "+esc(why))
	if _, err := githubIssueComment(ctx, org, ref, "The agent did not start: "+ansi.Plain(why)); err != nil {
		s.Log.Warn("github: could not say on the issue why no run started", "org", org, "issue", ref, "err", err)
	}
}

// issueRepo is how a run names the repository a GitHub issue is on. The estate
// reaches it through the forge, where it is mirrored under the bare name, as it
// always has. Every other org names it by GitHub's own address: a bare
// `owner/name` spelled like the org's workspace on the forge is the workspace's
// (forge.GitHub), and the issue is on GitHub whatever the workspace holds.
func issueRepo(org, full string) string {
	if _, err := forge.Owner(org); err == nil {
		return full
	}
	return "github.com/" + full
}

// tell posts one line in the thread a room names. A room that is not a Slack
// thread — a team room, or none — hears nothing from here.
func tell(ctx context.Context, s *cloud.Service[state], org, room, line string) {
	to, ok := client.ReplyTo(room)
	if !ok || to.Provider != "slack" {
		return
	}
	if _, err := SendSlackAt(ctx, org, to.Channel, to.Thread, "", line, client.Controls{}, client.Question{}); err != nil {
		s.Log.Warn("github: the issue's thread did not hear it", "org", org, "err", err)
	}
}

// esc makes GitHub's text safe to put in a Slack line: one line of it, bounded,
// with the three characters mrkdwn reads as markup written as text, and the
// Markdown link the edge would otherwise turn into one broken apart. Everything
// here was typed on GitHub by whoever could comment, so none of it may become a
// link under the App's name or a page to the whole workspace.
func esc(s string) string {
	s = strings.Join(strings.Fields(ansi.Plain(s)), " ")
	if len(s) > maxLine {
		s = strings.ToValidUTF8(s[:maxLine], "") + "…"
	}
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return strings.ReplaceAll(s, "](", "] (")
}

// ── pull requests ─────────────────────────────────────────────────────────────

// githubPullEvent is the slice of GitHub's `pull_request` payload a thread hears.
type githubPullEvent struct {
	Action string `json:"action"`
	Pull   struct {
		gatePull
		Body    string `json:"body"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
		Merged  bool   `json:"merged"`
		Draft   bool   `json:"draft"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
		User *struct {
			Login string `json:"login"`
		} `json:"user"`
	} `json:"pull_request"`
	Repository struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
	} `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Sender githubActor `json:"sender"`
}

// closing is GitHub's own closing keywords, naming an issue on the same
// repository: the words that make a merge close it.
var closing = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s*:?\s+#(\d+)\b`)

// closes is the issues a pull request's text closes, in order, each once.
func closes(text string) []int {
	var out []int
	for _, m := range closing.FindAllStringSubmatch(text, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil || n <= 0 || slices.Contains(out, n) {
			continue
		}
		if out = append(out, n); len(out) == maxCloses {
			break
		}
	}
	return out
}

// handleGitHubPullEvent has the forge judge a pull request that opened or moved
// (gate.go), and tells the threads of the issues it closes that it was opened or
// merged. Answered at once and told off the delivery, for the reason follow is;
// anything it does not act on is a benign 200.
func handleGitHubPullEvent(s *cloud.Service[state], c *zip.Ctx, body []byte) error {
	var ev githubPullEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid pull request payload")
	}
	if ev.Action != "opened" && ev.Action != "edited" && ev.Action != "reopened" && ev.Action != "synchronize" && ev.Action != "closed" && ev.Action != "labeled" && ev.Action != "unlabeled" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "pull request " + ev.Action})
	}
	if ev.Installation.ID == 0 || ev.Repository.FullName == "" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "pull request"})
	}
	org, ok := OrgForExternalID("github", strconv.FormatInt(ev.Installation.ID, 10))
	if !ok {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "unknown installation"})
	}
	// Best-effort mirror the pull request into the org's native task store
	// (Kind:"pr", Source:"git") so PRs stay bi-directionally tracked alongside issues.
	if ev.Pull.Number > 0 {
		prState := strings.ToLower(strings.TrimSpace(ev.Pull.State))
		if ev.Action == "closed" || ev.Pull.Merged {
			prState = "closed"
		} else if prState == "" {
			prState = "open"
		}
		author := ""
		if ev.Pull.User != nil {
			author = ev.Pull.User.Login
		}
		if author == "" {
			author = ev.Sender.Login
		}
		mctx, mcancel := context.WithTimeout(context.Background(), threadBudget)
		mirrorGitHubPull(mctx, s, org, ev.Repository.Name, ev.Repository.FullName, githubPull{
			Number: ev.Pull.Number,
			Repo:   ev.Repository.FullName,
			Title:  ev.Pull.Title,
			Body:   ev.Pull.Body,
			State:  prState,
			Author: author,
		})
		mcancel()
	}
	// Whoever opened it, the App included: sync PR lifecycle (open/edit/label/
	// reopen/sync/close/merge) to Factory with strict loop & privacy guards.
	if ev.Pull.Number > 0 {
		prLabels := make([]string, 0, len(ev.Pull.Labels))
		for _, l := range ev.Pull.Labels {
			prLabels = append(prLabels, l.Name)
		}
		switch {
		case ev.Action == "closed" && ev.Pull.Merged:
			defaultPRLoop.MarkMerged(org, ev.Repository.FullName, ev.Pull.Number)
		case ev.Action == "closed":
			defaultPRLoop.ResetPR(org, ev.Repository.FullName, ev.Pull.Number)
		default:
			defaultPRLoop.UpdateMetadata(PRSnapshot{
				Org:          org,
				RepoFullName: ev.Repository.FullName,
				Number:       ev.Pull.Number,
				HeadRef:      ev.Pull.Head.Ref,
				HeadSHA:      ev.Pull.Head.SHA,
				BaseRef:      ev.Pull.Base.Ref,
				Title:        ev.Pull.Title,
				Labels:       prLabels,
				Draft:        ev.Pull.Draft,
			})
		}
	}
	if owner, repo, _ := strings.Cut(ev.Repository.FullName, "/"); owner != "" && repo != "" {
		labels := make([]string, 0, len(ev.Pull.Labels))
		for _, l := range ev.Pull.Labels {
			labels = append(labels, l.Name)
		}
		gp := ghPullSync{
			Number:      int64(ev.Pull.Number),
			Title:       ev.Pull.Title,
			Body:        ev.Pull.Body,
			State:       ev.Pull.State,
			Merged:      ev.Pull.Merged,
			Head:        ev.Pull.Head.Ref,
			HeadSHA:     ev.Pull.Head.SHA,
			Base:        ev.Pull.Base.Ref,
			Labels:      labels,
			RepoPrivate: ev.Repository.Private,
			Action:      ev.Action,
		}
		if ev.Pull.Head.Repo != nil {
			gp.HeadRepo = ev.Pull.Head.Repo.FullName
		}
		syncRun(s, owner, "syncing github pull request to factory", func(ctx context.Context) error {
			return syncGitHubPullToFactory(ctx, s, owner, repo, gp)
		})
	}
	// Fire subscribed automation flows for human-authored pull_request events;
	// bot/App-authored writes never re-fire automations (loop guard).
	if !self(ev.Sender) && !isBotActor(ev.Sender.Login) {
		dedupe := firstNonEmpty(c.Header("X-GitHub-Delivery"),
			"pull_request:"+ev.Repository.FullName+"#"+strconv.Itoa(ev.Pull.Number)+":"+ev.Action)
		fireTrigger(c.Context(), org, "github", triggerName("pull_request", ev.Action), dedupe, 0, map[string]any{
			"repo": ev.Repository.Name, "full_name": ev.Repository.FullName,
			"action": ev.Action, "number": ev.Pull.Number, "title": ev.Pull.Title,
			"state": ev.Pull.State, "merged": ev.Pull.Merged, "draft": ev.Pull.Draft,
			"html_url": ev.Pull.HTMLURL, "head": ev.Pull.Head.Ref, "base": ev.Pull.Base.Ref,
			"sender": ev.Sender.Login,
		})
	}
	if ev.Action == "edited" || ev.Action == "labeled" || ev.Action == "unlabeled" {
		return c.JSON(http.StatusOK, map[string]any{"mirrored": ev.Pull.Number > 0, "action": ev.Action})
	}
	if self(ev.Sender) || (ev.Action == "closed" && !ev.Pull.Merged) {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "pull request"})
	}
	var activatedSkills []string
	if ev.Action == "opened" || ev.Action == "reopened" || ev.Action == "synchronize" {
		// The tool plane is its own process: it switches the skills on, and this one asks.
		if out, err := toolpeer.ToolsReview(cloud.For(c.Context(), org), &client.ReviewIn{Project: ev.Repository.Name}); err != nil {
			s.Log.Warn("github: a pull request's review skills were not switched on", "org", org, "repo", ev.Repository.FullName, "err", err)
		} else {
			activatedSkills = out.Activated
		}
	}
	nums := closes(ev.Pull.Title + "\n" + ev.Pull.Body)
	if len(nums) > 0 && (ev.Action == "opened" || (ev.Action == "closed" && ev.Pull.Merged)) {
		go pulled(s, org, ev, nums)
	}
	return c.JSON(http.StatusOK, map[string]any{"closes": len(nums), "activatedSkills": activatedSkills})
}

// pulled tells each issue's thread about the pull request. The issue is read
// and mirrored again, because the event names only its number and the mirror
// is where its thread is written down.
func pulled(s *cloud.Service[state], org string, ev githubPullEvent, nums []int) {
	ctx, cancel := context.WithTimeout(cloud.For(context.Background(), org), threadBudget)
	defer cancel()
	owner, _, _ := strings.Cut(ev.Repository.FullName, "/")
	tok, err := InstallationToken(ctx, org, owner)
	if err != nil {
		s.Log.Warn("github: a pull request's issues were not told", "org", org, "repo", ev.Repository.FullName, "err", err)
		return
	}
	verb := "opened"
	if ev.Action == "closed" {
		verb = "merged"
	}
	for _, n := range nums {
		var is githubIssue
		if err := githubGet(ctx, tok, "/repos/"+ev.Repository.FullName+"/issues/"+strconv.Itoa(n), &is); err != nil || is.PullRequest != nil {
			continue
		}
		res, err := mirrorGitHubIssue(ctx, org, ev.Repository.Name, ev.Repository.FullName, is, "")
		if err != nil || res.Channel == "" {
			continue
		}
		tell(ctx, s, org, res.Channel, ":twisted_rightwards_arrows: *"+esc(ev.Sender.Login)+"* "+verb+" a pull request that closes `"+
			esc(ev.Repository.FullName+"#"+strconv.Itoa(n))+"`: "+esc(ev.Pull.Title)+" "+esc(ev.Pull.HTMLURL))
	}
}

// ── @hanzo mention dispatch & PR review comments ─────────────────────────────

// githubReviewCommentEvent is the slice of GitHub's `pull_request_review_comment`
// webhook payload needed for @hanzo mention dispatch and holistic review aggregation.
type githubReviewCommentEvent struct {
	Action  string `json:"action"`
	Comment struct {
		ID                int64       `json:"id"`
		Body              string      `json:"body"`
		Path              string      `json:"path"`
		Line              int         `json:"line"`
		OriginalLine      int         `json:"original_line"`
		DiffHunk          string      `json:"diff_hunk"`
		CommitID          string      `json:"commit_id"`
		AuthorAssociation string      `json:"author_association"`
		User              githubActor `json:"user"`
	} `json:"comment"`
	PullRequest struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		Head   struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	} `json:"pull_request"`
	Repository struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
	} `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Sender githubActor `json:"sender"`
}

// fencedCodeRE strips markdown fenced code blocks and inline code spans before
// scanning for `@hanzo` mentions so documentation snippets cannot trigger runs.
var (
	fencedCodeRE = regexp.MustCompile("(?s)```.*?```")
	inlineCodeRE = regexp.MustCompile("`[^`]*`")
)

// parseHanzoMention extracts the instruction text when body mentions `@hanzo`
// (or `@<GITHUB_APP_SLUG>` when configured) outside code blocks as a whole word.
func parseHanzoMention(body string) (string, bool) {
	cleaned := fencedCodeRE.ReplaceAllString(body, "")
	cleaned = inlineCodeRE.ReplaceAllString(cleaned, "")
	handles := []string{"@hanzo"}
	if slug := strings.TrimSpace(env.Or(githubAppSlugEnv, "")); slug != "" && !strings.EqualFold(slug, "hanzo") {
		handles = append(handles, "@"+slug)
	}
	for _, h := range handles {
		if text, ok := stripMention(cleaned, h); ok {
			return text, true
		}
	}
	return "", false
}

// isTrustedAuthorAssociation reports whether GitHub's signed author_association
// proves the commenter is a repository owner, organization member, or invited
// repository collaborator. Untrusted drive-by associations (NONE, FIRST_TIMER,
// FIRST_TIME_CONTRIBUTOR, CONTRIBUTOR, MANNEQUIN, empty) return false.
func isTrustedAuthorAssociation(assoc string) bool {
	switch strings.ToUpper(strings.TrimSpace(assoc)) {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	default:
		return false
	}
}

// isUntrustedAuthorAssociation reports whether GitHub explicitly classified
// the commenter as a non-collaborator / external drive-by user.
func isUntrustedAuthorAssociation(assoc string) bool {
	switch strings.ToUpper(strings.TrimSpace(assoc)) {
	case "NONE", "FIRST_TIMER", "FIRST_TIME_CONTRIBUTOR", "CONTRIBUTOR", "MANNEQUIN":
		return true
	default:
		return false
	}
}

// collaboratorPermCheck verifies repo collaborator write/maintain/admin
// permission via GitHub REST API when author_association is omitted.
// Replaceable in tests; fail-closed on any error.
var collaboratorPermCheck = func(ctx context.Context, org, repoFullName, login string) (bool, error) {
	owner, repo, ok := strings.Cut(strings.TrimSpace(repoFullName), "/")
	if !ok || owner == "" || repo == "" || strings.TrimSpace(login) == "" {
		return false, nil
	}
	tok, err := InstallationToken(ctx, org, owner)
	if err != nil {
		return false, err
	}
	var resp struct {
		Permission string `json:"permission"`
	}
	path := fmt.Sprintf("/repos/%s/%s/collaborators/%s/permission",
		url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(login))
	if err := githubGet(ctx, tok, path, &resp); err != nil {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(resp.Permission)) {
	case "admin", "maintain", "write":
		return true, nil
	default:
		return false, nil
	}
}

// isAuthorizedGitHubCommenter strictly gates coding-run dispatch to verified
// repository collaborators or org members. Fail-closed: bots, explicitly
// untrusted associations, and failed permission lookups are always denied.
func isAuthorizedGitHubCommenter(ctx context.Context, org, repoFullName string, actor githubActor, authorAssociation string) bool {
	if actor.Type == "Bot" || self(actor) || isBotActor(actor.Login) {
		return false
	}
	if strings.TrimSpace(actor.Login) == "" {
		return false
	}
	if isTrustedAuthorAssociation(authorAssociation) {
		return true
	}
	if isUntrustedAuthorAssociation(authorAssociation) {
		return false
	}
	// author_association omitted -> fail-closed live collaborator check.
	ok, err := collaboratorPermCheck(ctx, org, repoFullName, actor.Login)
	return err == nil && ok
}

// mentionCodingDispatchFn launches a coding run triggered by an authorized
// `@hanzo` GitHub comment. Replaceable in tests.
var mentionCodingDispatchFn = func(ctx context.Context, s *cloud.Service[state], org string, installationID, actorID int64, in client.CodingStartIn) error {
	link, say, _ := channelIdentity(s, org, "github",
		strconv.FormatInt(installationID, 10), strconv.FormatInt(actorID, 10))
	if say != "" || link.Subject == "" {
		return fmt.Errorf("commenter has no linked Hanzo account")
	}
	as := zip.WithCaller(ctx, zip.Caller{Org: org, User: link.Subject})
	_, err := plane.Call[client.CodingStartIn, client.CodingStarted](as, agentspeer.App, client.AgentsCodingStart, &in)
	return err
}

func dispatchPRCommentMention(ctx context.Context, s *cloud.Service[state], org string, ev githubIssueEvent) (bool, map[string]any) {
	if ev.Action != "created" || ev.Comment.ID == 0 {
		return false, nil
	}
	actor := githubActor{ID: ev.Comment.User.ID, Login: ev.Comment.User.Login, Type: ev.Comment.User.Type}
	if actor.Login == "" {
		actor = ev.Sender
	}
	instruction, ok := parseHanzoMention(ev.Comment.Body)
	if !ok {
		return false, nil
	}
	if !isAuthorizedGitHubCommenter(ctx, org, ev.Repository.FullName, actor, ev.Comment.AuthorAssociation) {
		s.Log.Warn("github: rejected unauthorized @hanzo PR comment dispatch",
			"org", org, "repo", ev.Repository.FullName, "pr", ev.Issue.Number,
			"actor", actor.Login, "association", ev.Comment.AuthorAssociation)
		return true, map[string]any{"ignored": "unauthorized commenter"}
	}
	prompt := fmt.Sprintf("PR #%d (%s) in %s — @%s requested:\n\n%s",
		ev.Issue.Number, strings.TrimSpace(ev.Issue.Title), ev.Repository.FullName, actor.Login,
		firstNonEmpty(instruction, ev.Issue.Title))
	in := client.CodingStartIn{
		Repo:   issueRepo(org, ev.Repository.FullName),
		Prompt: prompt,
		Issue:  client.Issue(strconv.Itoa(ev.Issue.Number)),
	}
	go func() {
		dctx, cancel := context.WithTimeout(cloud.For(context.Background(), org), handBudget)
		defer cancel()
		if err := mentionCodingDispatchFn(dctx, s, org, ev.Installation.ID, actor.ID, in); err != nil {
			s.Log.Warn("github: @hanzo PR comment dispatch failed",
				"org", org, "repo", ev.Repository.FullName, "pr", ev.Issue.Number, "err", err)
		}
	}()
	return true, map[string]any{"dispatched": true, "pr": ev.Issue.Number, "actor": actor.Login}
}

func dispatchIssueCommentMention(ctx context.Context, s *cloud.Service[state], org string, ev githubIssueEvent, room string) (bool, map[string]any) {
	if ev.Action != "created" || ev.Comment.ID == 0 {
		return false, nil
	}
	actor := githubActor{ID: ev.Comment.User.ID, Login: ev.Comment.User.Login, Type: ev.Comment.User.Type}
	if actor.Login == "" {
		actor = ev.Sender
	}
	instruction, ok := parseHanzoMention(ev.Comment.Body)
	if !ok {
		return false, nil
	}
	if !isAuthorizedGitHubCommenter(ctx, org, ev.Repository.FullName, actor, ev.Comment.AuthorAssociation) {
		s.Log.Warn("github: rejected unauthorized @hanzo issue comment dispatch",
			"org", org, "repo", ev.Repository.FullName, "issue", ev.Issue.Number,
			"actor", actor.Login, "association", ev.Comment.AuthorAssociation)
		return true, map[string]any{"ignored": "unauthorized commenter"}
	}
	to, _ := client.ReplyTo(room)
	prompt := fmt.Sprintf("Issue #%d (%s) in %s — @%s requested:\n\n%s",
		ev.Issue.Number, strings.TrimSpace(ev.Issue.Title), ev.Repository.FullName, actor.Login,
		firstNonEmpty(instruction, ev.Issue.Title))
	in := client.CodingStartIn{
		Repo:   issueRepo(org, ev.Repository.FullName),
		Prompt: prompt,
		Issue:  client.Issue(strconv.Itoa(ev.Issue.Number)),
		Reply:  to,
	}
	go func() {
		dctx, cancel := context.WithTimeout(cloud.For(context.Background(), org), handBudget)
		defer cancel()
		if err := mentionCodingDispatchFn(dctx, s, org, ev.Installation.ID, actor.ID, in); err != nil {
			s.Log.Warn("github: @hanzo issue comment dispatch failed",
				"org", org, "repo", ev.Repository.FullName, "issue", ev.Issue.Number, "err", err)
		}
	}()
	return true, map[string]any{"dispatched": true, "issue": ev.Issue.Number, "actor": actor.Login}
}

// handleGitHubReviewCommentEvent processes verified `pull_request_review_comment`
// webhooks:
//  1. If the comment mentions `@hanzo`, enforces strict collaborator/org
//     authorization and dispatches a coding run scoped to the PR branch, file,
//     line, and diff hunk.
//  2. Otherwise, if from an authorized collaborator, buffers the review comment
//     in defaultPRLoop for holistic aggregation into a single revision pass.
func handleGitHubReviewCommentEvent(s *cloud.Service[state], c *zip.Ctx, body []byte) error {
	var ev githubReviewCommentEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid review comment payload")
	}
	if ev.Action != "created" || ev.Comment.ID == 0 || ev.PullRequest.Number <= 0 || ev.Repository.FullName == "" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "review comment"})
	}
	if ev.Installation.ID == 0 {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "no installation"})
	}
	org, ok := OrgForExternalID("github", strconv.FormatInt(ev.Installation.ID, 10))
	if !ok {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "unknown installation"})
	}
	actor := ev.Comment.User
	if actor.Login == "" {
		actor = ev.Sender
	}
	if actor.Type == "Bot" || self(actor) || isBotActor(actor.Login) {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "bot commenter"})
	}
	line := ev.Comment.Line
	if line == 0 {
		line = ev.Comment.OriginalLine
	}

	if instruction, mentioned := parseHanzoMention(ev.Comment.Body); mentioned {
		if !isAuthorizedGitHubCommenter(c.Context(), org, ev.Repository.FullName, actor, ev.Comment.AuthorAssociation) {
			s.Log.Warn("github: rejected unauthorized @hanzo review comment dispatch",
				"org", org, "repo", ev.Repository.FullName, "pr", ev.PullRequest.Number,
				"actor", actor.Login, "association", ev.Comment.AuthorAssociation)
			return c.JSON(http.StatusOK, map[string]any{"ignored": "unauthorized commenter"})
		}
		var b strings.Builder
		fmt.Fprintf(&b, "PR #%d (%s) review comment by @%s on %s",
			ev.PullRequest.Number, strings.TrimSpace(ev.PullRequest.Title), actor.Login, ev.Comment.Path)
		if line > 0 {
			fmt.Fprintf(&b, ":%d", line)
		}
		b.WriteString(":\n\n")
		b.WriteString(firstNonEmpty(instruction, ev.Comment.Body))
		if dh := strings.TrimSpace(ev.Comment.DiffHunk); dh != "" {
			b.WriteString("\n\nDiff context:\n```diff\n")
			b.WriteString(dh)
			b.WriteString("\n```")
		}
		in := client.CodingStartIn{
			Repo:   issueRepo(org, ev.Repository.FullName),
			Prompt: b.String(),
			Base:   ev.PullRequest.Head.Ref,
			Branch: ev.PullRequest.Head.Ref,
			Issue:  client.Issue(strconv.Itoa(ev.PullRequest.Number)),
		}
		go func() {
			dctx, cancel := context.WithTimeout(cloud.For(context.Background(), org), handBudget)
			defer cancel()
			if err := mentionCodingDispatchFn(dctx, s, org, ev.Installation.ID, actor.ID, in); err != nil {
				s.Log.Warn("github: @hanzo review comment dispatch failed",
					"org", org, "repo", ev.Repository.FullName, "pr", ev.PullRequest.Number, "err", err)
			}
		}()
		return c.JSON(http.StatusOK, map[string]any{
			"dispatched": true,
			"pr":         ev.PullRequest.Number,
			"path":       ev.Comment.Path,
			"line":       line,
			"actor":      actor.Login,
		})
	}

	// Non-@hanzo review comments from authorized collaborators are buffered for
	// holistic aggregation by the PR Self-Management loop.
	buffered := defaultPRLoop.RecordReviewComment(org, ev.Repository.FullName, ev.PullRequest.Number, ReviewFeedback{
		ID:                ev.Comment.ID,
		Author:            actor.Login,
		AuthorAssociation: ev.Comment.AuthorAssociation,
		Path:              ev.Comment.Path,
		Line:              line,
		DiffHunk:          ev.Comment.DiffHunk,
		Body:              ev.Comment.Body,
	})
	return c.JSON(http.StatusOK, map[string]any{"buffered": buffered, "pr": ev.PullRequest.Number})
}
