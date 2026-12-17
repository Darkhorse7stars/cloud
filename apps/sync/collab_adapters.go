package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk/env"
)

// collab_adapters.go implements ONE minimal collabClient interface across all three
// forges — GitHub (REST v3), Hanzo Forge / Gitea (REST v1), and GitLab (REST v4) —
// covering Issues, Pull/Merge Requests, Issue/PR & Review Thread Comments, and
// CI/CD Commit Statuses.

const (
	provForge = "forge"

	defaultGitHubAPIBase = "https://api.github.com"
	defaultGitLabAPIBase = "https://gitlab.com/api/v4"
)

// canonicalCollabProvider folds forge/hanzo-git aliases into one canonical token.
func canonicalCollabProvider(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case provGitHub:
		return provGitHub
	case provGitLab:
		return provGitLab
	case provForge, provNative, "hanzo-forge", "gitea":
		return provForge
	default:
		return strings.ToLower(strings.TrimSpace(p))
	}
}

func collabProviderLabel(p string) string {
	switch canonicalCollabProvider(p) {
	case provGitHub:
		return "GitHub"
	case provGitLab:
		return "GitLab"
	case provForge:
		return "Hanzo Forge"
	default:
		return p
	}
}

func validCollabProvider(p string) bool {
	switch canonicalCollabProvider(p) {
	case provGitHub, provGitLab, provForge:
		return true
	}
	return false
}

// collabRepo addresses one repository on a forge.
type collabRepo struct {
	Owner string
	Repo  string
}

func (r collabRepo) Slug() string {
	if r.Owner == "" {
		return r.Repo
	}
	return r.Owner + "/" + r.Repo
}

// collabIssue is the forge-normalized representation of an issue.
type collabIssue struct {
	ID        string
	Title     string
	Body      string
	State     string // "open" | "closed"
	Author    string
	Labels    []string
	URL       string
	UpdatedAt time.Time
}

// collabPR is the forge-normalized representation of a Pull Request or Merge Request.
type collabPR struct {
	ID         string
	Title      string
	Body       string
	State      string // "open" | "closed" | "merged"
	HeadBranch string
	BaseBranch string
	HeadSHA    string
	Author     string
	URL        string
	UpdatedAt  time.Time
}

// collabComment is the forge-normalized representation of an issue comment, PR
// timeline comment, or PR/MR review discussion thread comment.
type collabComment struct {
	ID         string
	ParentKind string // "issue" | "pr"
	ParentID   string
	ThreadID   string // discussion / review thread identifier (empty for flat comments)
	Path       string // optional diff file path for PR review comments
	Line       int    // optional diff line number for PR review comments
	CommitID   string // optional commit SHA for PR review comments
	Author     string
	Body       string
	URL        string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// collabStatus is the forge-normalized representation of a CI/CD commit status.
type collabStatus struct {
	SHA         string
	Context     string
	State       string // "pending" | "running" | "success" | "failure" | "error" | "canceled"
	Description string
	TargetURL   string
	UpdatedAt   time.Time
}

// collabClient is the single minimal contract every forge adapter implements.
type collabClient interface {
	Provider() string

	ListIssues(ctx context.Context, repo collabRepo) ([]collabIssue, error)
	CreateIssue(ctx context.Context, repo collabRepo, in collabIssue) (collabIssue, error)
	UpdateIssue(ctx context.Context, repo collabRepo, id string, in collabIssue) (collabIssue, error)

	ListPRs(ctx context.Context, repo collabRepo) ([]collabPR, error)
	CreatePR(ctx context.Context, repo collabRepo, in collabPR) (collabPR, error)
	UpdatePR(ctx context.Context, repo collabRepo, id string, in collabPR) (collabPR, error)

	ListComments(ctx context.Context, repo collabRepo, parentKind, parentID string) ([]collabComment, error)
	CreateComment(ctx context.Context, repo collabRepo, in collabComment) (collabComment, error)
	UpdateComment(ctx context.Context, repo collabRepo, parentKind, parentID, commentID, body string) error

	ListCommitStatuses(ctx context.Context, repo collabRepo, sha string) ([]collabStatus, error)
	SetCommitStatus(ctx context.Context, repo collabRepo, st collabStatus) error
}

// ── State normalization across GitHub, Hanzo Forge, and GitLab ───────────────

func normalizeIssueState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "closed":
		return "closed"
	default:
		return "open"
	}
}

func normalizePRState(s string, merged bool) string {
	if merged {
		return "merged"
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "merged":
		return "merged"
	case "closed":
		return "closed"
	default:
		return "open"
	}
}

func normalizeCIState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "success", "passed":
		return "success"
	case "running", "in_progress":
		return "running"
	case "failure", "failed", "warning":
		return "failure"
	case "error":
		return "error"
	case "canceled", "cancelled":
		return "canceled"
	default:
		return "pending"
	}
}

// mapCIStateForProvider maps a normalized CI state to the target forge's wire enum:
// GitHub/Forge map "running" → "pending" and "canceled" → "error";
// GitLab preserves "running"/"canceled" and maps "failure"/"error" → "failed".
func mapCIStateForProvider(provider, state string) string {
	norm := normalizeCIState(state)
	switch canonicalCollabProvider(provider) {
	case provGitLab:
		switch norm {
		case "failure", "error":
			return "failed"
		case "running":
			return "running"
		case "canceled":
			return "canceled"
		case "success":
			return "success"
		default:
			return "pending"
		}
	default: // github & forge
		switch norm {
		case "running":
			return "pending"
		case "canceled":
			return "error"
		case "success", "failure", "error":
			return norm
		default:
			return "pending"
		}
	}
}

// ── Repo & endpoint parsing ──────────────────────────────────────────────────

// parseCollabRepo parses an endpoint locator into a collabRepo plus an optional
// custom API base URL when the locator points at a non-default host (such as a
// self-hosted forge/GitLab instance or an httptest.Server).
func parseCollabRepo(provider, locator string) (collabRepo, string, error) {
	p := canonicalCollabProvider(provider)
	raw := strings.TrimSpace(locator)
	if raw == "" {
		return collabRepo{}, "", fmt.Errorf("empty %s locator", p)
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return collabRepo{}, "", fmt.Errorf("invalid %s locator %q", p, locator)
		}
		path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
		i := strings.LastIndexByte(path, '/')
		if i <= 0 || i == len(path)-1 {
			return collabRepo{}, "", fmt.Errorf("%s locator %q must include owner/repo", p, locator)
		}
		repo := collabRepo{Owner: path[:i], Repo: path[i+1:]}
		host := strings.ToLower(u.Hostname())
		origin := u.Scheme + "://" + u.Host
		var base string
		switch p {
		case provGitHub:
			if host != "github.com" && host != "api.github.com" {
				base = origin
			}
		case provForge:
			if err := forgeNames(repo); err != nil {
				return collabRepo{}, "", err
			}
			// Any other host is not this deployment's forge; the factory refuses it.
			if host != "forge.hanzo.ai" && host != "git.hanzo.ai" {
				base = origin
			}
		case provGitLab:
			if host != "gitlab.com" {
				base = origin + "/api/v4"
			}
		}
		return repo, base, nil
	}
	trimmed := strings.TrimSuffix(strings.Trim(raw, "/"), ".git")
	i := strings.LastIndexByte(trimmed, '/')
	if i <= 0 || i == len(trimmed)-1 {
		return collabRepo{}, "", fmt.Errorf("%s locator %q must be owner/repo or https URL", p, locator)
	}
	repo := collabRepo{Owner: trimmed[:i], Repo: trimmed[i+1:]}
	if p == provForge {
		if err := forgeNames(repo); err != nil {
			return collabRepo{}, "", err
		}
	}
	return repo, "", nil
}

// forgeNames refuses a forge repo whose owner or name is not one path segment
// ([forge.Segment]). The forge collab client writes the forge's URLs itself, so a
// "." or ".." there would address another repository than the locator names.
func forgeNames(repo collabRepo) error {
	for _, name := range []string{repo.Owner, repo.Repo} {
		if err := forge.Segment(name); err != nil {
			return fmt.Errorf("forge locator: %w", err)
		}
	}
	return nil
}

// ── Shared HTTP JSON helper ──────────────────────────────────────────────────

var collabHTTPClient = &http.Client{Timeout: 30 * time.Second}

type collabHTTPError struct {
	StatusCode int
	Method     string
	Path       string
	Body       string
}

func (e *collabHTTPError) Error() string {
	return fmt.Sprintf("collab http %s %s: status %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

func isMergeFallbackStatus(err error) bool {
	var he *collabHTTPError
	if !errors.As(err, &he) {
		return false
	}
	switch he.StatusCode {
	case http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusConflict, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

func doCollabJSON(ctx context.Context, hc *http.Client, method, rawURL string, headers map[string]string, reqBody, out any) error {
	if hc == nil {
		hc = collabHTTPClient
	}
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		path := rawURL
		if u, uerr := url.Parse(rawURL); uerr == nil {
			path = u.Path
		}
		return &collabHTTPError{
			StatusCode: resp.StatusCode,
			Method:     method,
			Path:       path,
			Body:       strings.TrimSpace(string(snippet)),
		}
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// ── GitHub Adapter (api.github.com) ──────────────────────────────────────────

type githubCollabClient struct {
	base  string
	token string
	hc    *http.Client
}

func newGitHubCollabClient(baseURL, token string, hc *http.Client) *githubCollabClient {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		b = strings.TrimRight(env.Or("GITHUB_API_URL", defaultGitHubAPIBase), "/")
	}
	return &githubCollabClient{base: b, token: token, hc: hc}
}

func (c *githubCollabClient) Provider() string { return provGitHub }

func (c *githubCollabClient) headers() map[string]string {
	h := map[string]string{
		"Accept":               "application/vnd.github+json",
		"X-GitHub-Api-Version": "2022-11-28",
	}
	if c.token != "" {
		h["Authorization"] = "Bearer " + c.token
	}
	return h
}

type ghUser struct {
	Login string `json:"login"`
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	User        ghUser    `json:"user"`
	Labels      []ghLabel `json:"labels"`
	HTMLURL     string    `json:"html_url"`
	UpdatedAt   time.Time `json:"updated_at"`
	PullRequest any       `json:"pull_request,omitempty"`
}

type ghPRRef struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

type ghPR struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"`
	Merged    bool       `json:"merged"`
	MergedAt  *time.Time `json:"merged_at"`
	Head      ghPRRef    `json:"head"`
	Base      ghPRRef    `json:"base"`
	User      ghUser     `json:"user"`
	HTMLURL   string     `json:"html_url"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type ghComment struct {
	ID           int64     `json:"id"`
	Body         string    `json:"body"`
	User         ghUser    `json:"user"`
	HTMLURL      string    `json:"html_url"`
	InReplyToID  int64     `json:"in_reply_to_id,omitempty"`
	Path         string    `json:"path,omitempty"`
	Line         int       `json:"line,omitempty"`
	OriginalLine int       `json:"original_line,omitempty"`
	CommitID     string    `json:"commit_id,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type ghStatus struct {
	Context     string    `json:"context"`
	State       string    `json:"state"`
	Description string    `json:"description"`
	TargetURL   string    `json:"target_url"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (c *githubCollabClient) ListIssues(ctx context.Context, repo collabRepo) ([]collabIssue, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues?state=all&per_page=100", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo))
	var raw []ghIssue
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]collabIssue, 0, len(raw))
	for _, it := range raw {
		if it.PullRequest != nil {
			continue // GitHub's /issues endpoint includes PRs
		}
		out = append(out, ghIssueToCollab(it))
	}
	return out, nil
}

func (c *githubCollabClient) CreateIssue(ctx context.Context, repo collabRepo, in collabIssue) (collabIssue, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo))
	payload := map[string]any{"title": in.Title, "body": in.Body}
	if len(in.Labels) > 0 {
		payload["labels"] = in.Labels
	}
	var raw ghIssue
	if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, &raw); err != nil {
		return collabIssue{}, err
	}
	created := ghIssueToCollab(raw)
	if normalizeIssueState(in.State) == "closed" && created.State != "closed" {
		return c.UpdateIssue(ctx, repo, created.ID, in)
	}
	return created, nil
}

func (c *githubCollabClient) UpdateIssue(ctx context.Context, repo collabRepo, id string, in collabIssue) (collabIssue, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%s", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(id))
	payload := map[string]any{
		"title": in.Title,
		"body":  in.Body,
		"state": normalizeIssueState(in.State),
	}
	var raw ghIssue
	if err := doCollabJSON(ctx, c.hc, http.MethodPatch, u, c.headers(), payload, &raw); err != nil {
		return collabIssue{}, err
	}
	return ghIssueToCollab(raw), nil
}

func ghIssueToCollab(it ghIssue) collabIssue {
	labels := make([]string, 0, len(it.Labels))
	for _, l := range it.Labels {
		if l.Name != "" {
			labels = append(labels, l.Name)
		}
	}
	return collabIssue{
		ID:        strconv.Itoa(it.Number),
		Title:     it.Title,
		Body:      it.Body,
		State:     normalizeIssueState(it.State),
		Author:    it.User.Login,
		Labels:    labels,
		URL:       it.HTMLURL,
		UpdatedAt: it.UpdatedAt,
	}
}

func (c *githubCollabClient) ListPRs(ctx context.Context, repo collabRepo) ([]collabPR, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls?state=all&per_page=100", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo))
	var raw []ghPR
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]collabPR, 0, len(raw))
	for _, pr := range raw {
		out = append(out, ghPRToCollab(pr))
	}
	return out, nil
}

func (c *githubCollabClient) CreatePR(ctx context.Context, repo collabRepo, in collabPR) (collabPR, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo))
	payload := map[string]any{
		"title": in.Title,
		"body":  in.Body,
		"head":  in.HeadBranch,
		"base":  in.BaseBranch,
	}
	var raw ghPR
	if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, &raw); err != nil {
		return collabPR{}, err
	}
	created := ghPRToCollab(raw)
	if want := normalizePRState(in.State, false); want != "open" && created.State != want {
		return c.UpdatePR(ctx, repo, created.ID, in)
	}
	return created, nil
}

func (c *githubCollabClient) UpdatePR(ctx context.Context, repo collabRepo, id string, in collabPR) (collabPR, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls/%s", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(id))
	want := normalizePRState(in.State, false)
	payload := map[string]any{"title": in.Title, "body": in.Body}
	if want != "merged" {
		payload["state"] = want
	}
	var raw ghPR
	if err := doCollabJSON(ctx, c.hc, http.MethodPatch, u, c.headers(), payload, &raw); err != nil {
		return collabPR{}, err
	}
	updated := ghPRToCollab(raw)
	if want == "merged" && updated.State != "merged" {
		mergeURL := u + "/merge"
		err := doCollabJSON(ctx, c.hc, http.MethodPut, mergeURL, c.headers(), map[string]any{"merge_method": "merge"}, nil)
		if err == nil {
			updated.State = "merged"
			return updated, nil
		}
		if !isMergeFallbackStatus(err) {
			return collabPR{}, err
		}
		// Mirror branch already merged or non-mergeable: close cleanly instead of failing.
		var closed ghPR
		if err := doCollabJSON(ctx, c.hc, http.MethodPatch, u, c.headers(), map[string]any{"state": "closed"}, &closed); err != nil {
			return collabPR{}, err
		}
		return ghPRToCollab(closed), nil
	}
	return updated, nil
}

func ghPRToCollab(pr ghPR) collabPR {
	merged := pr.Merged || pr.MergedAt != nil
	return collabPR{
		ID:         strconv.Itoa(pr.Number),
		Title:      pr.Title,
		Body:       pr.Body,
		State:      normalizePRState(pr.State, merged),
		HeadBranch: pr.Head.Ref,
		BaseBranch: pr.Base.Ref,
		HeadSHA:    pr.Head.SHA,
		Author:     pr.User.Login,
		URL:        pr.HTMLURL,
		UpdatedAt:  pr.UpdatedAt,
	}
}

func (c *githubCollabClient) ListComments(ctx context.Context, repo collabRepo, parentKind, parentID string) ([]collabComment, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%s/comments?per_page=100", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(parentID))
	var issueComments []ghComment
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &issueComments); err != nil {
		return nil, err
	}
	out := make([]collabComment, 0, len(issueComments))
	for _, cm := range issueComments {
		out = append(out, collabComment{
			ID:         strconv.FormatInt(cm.ID, 10),
			ParentKind: parentKind,
			ParentID:   parentID,
			Author:     cm.User.Login,
			Body:       cm.Body,
			URL:        cm.HTMLURL,
			CreatedAt:  cm.CreatedAt,
			UpdatedAt:  cm.UpdatedAt,
		})
	}
	if parentKind == "pr" {
		ru := fmt.Sprintf("%s/repos/%s/%s/pulls/%s/comments?per_page=100", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(parentID))
		var revComments []ghComment
		if err := doCollabJSON(ctx, c.hc, http.MethodGet, ru, c.headers(), nil, &revComments); err != nil {
			return nil, err
		}
		for _, cm := range revComments {
			threadID := strconv.FormatInt(cm.ID, 10)
			if cm.InReplyToID != 0 {
				threadID = strconv.FormatInt(cm.InReplyToID, 10)
			}
			line := cm.Line
			if line == 0 {
				line = cm.OriginalLine
			}
			out = append(out, collabComment{
				ID:         "review:" + strconv.FormatInt(cm.ID, 10),
				ParentKind: parentKind,
				ParentID:   parentID,
				ThreadID:   threadID,
				Path:       cm.Path,
				Line:       line,
				CommitID:   cm.CommitID,
				Author:     cm.User.Login,
				Body:       cm.Body,
				URL:        cm.HTMLURL,
				CreatedAt:  cm.CreatedAt,
				UpdatedAt:  cm.UpdatedAt,
			})
		}
	}
	return out, nil
}

func (c *githubCollabClient) CreateComment(ctx context.Context, repo collabRepo, in collabComment) (collabComment, error) {
	if in.ParentKind == "pr" && in.ThreadID != "" {
		rawThread := strings.TrimPrefix(in.ThreadID, "review:")
		u := fmt.Sprintf("%s/repos/%s/%s/pulls/%s/comments/%s/replies",
			c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo),
			url.PathEscape(in.ParentID), url.PathEscape(rawThread))
		var raw ghComment
		if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), map[string]any{"body": in.Body}, &raw); err != nil {
			return collabComment{}, err
		}
		return collabComment{
			ID:         "review:" + strconv.FormatInt(raw.ID, 10),
			ParentKind: in.ParentKind,
			ParentID:   in.ParentID,
			ThreadID:   rawThread,
			Author:     raw.User.Login,
			Body:       raw.Body,
			URL:        raw.HTMLURL,
			CreatedAt:  raw.CreatedAt,
			UpdatedAt:  raw.UpdatedAt,
		}, nil
	}
	if in.ParentKind == "pr" && in.Path != "" && in.CommitID != "" {
		u := fmt.Sprintf("%s/repos/%s/%s/pulls/%s/comments",
			c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(in.ParentID))
		payload := map[string]any{
			"body":      in.Body,
			"commit_id": in.CommitID,
			"path":      in.Path,
		}
		if in.Line > 0 {
			payload["line"] = in.Line
		}
		var raw ghComment
		if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, &raw); err != nil {
			return collabComment{}, err
		}
		tid := strconv.FormatInt(raw.ID, 10)
		return collabComment{
			ID:         "review:" + tid,
			ParentKind: in.ParentKind,
			ParentID:   in.ParentID,
			ThreadID:   tid,
			Path:       in.Path,
			Line:       in.Line,
			CommitID:   in.CommitID,
			Author:     raw.User.Login,
			Body:       raw.Body,
			URL:        raw.HTMLURL,
			CreatedAt:  raw.CreatedAt,
			UpdatedAt:  raw.UpdatedAt,
		}, nil
	}
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%s/comments",
		c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(in.ParentID))
	var raw ghComment
	if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), map[string]any{"body": in.Body}, &raw); err != nil {
		return collabComment{}, err
	}
	return collabComment{
		ID:         strconv.FormatInt(raw.ID, 10),
		ParentKind: in.ParentKind,
		ParentID:   in.ParentID,
		Author:     raw.User.Login,
		Body:       raw.Body,
		URL:        raw.HTMLURL,
		CreatedAt:  raw.CreatedAt,
		UpdatedAt:  raw.UpdatedAt,
	}, nil
}

func (c *githubCollabClient) UpdateComment(ctx context.Context, repo collabRepo, _, _, commentID, body string) error {
	var u string
	if rawID, ok := strings.CutPrefix(commentID, "review:"); ok {
		u = fmt.Sprintf("%s/repos/%s/%s/pulls/comments/%s", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(rawID))
	} else {
		u = fmt.Sprintf("%s/repos/%s/%s/issues/comments/%s", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(commentID))
	}
	return doCollabJSON(ctx, c.hc, http.MethodPatch, u, c.headers(), map[string]any{"body": body}, nil)
}

func (c *githubCollabClient) ListCommitStatuses(ctx context.Context, repo collabRepo, sha string) ([]collabStatus, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/commits/%s/status", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(sha))
	var combined struct {
		Statuses []ghStatus `json:"statuses"`
	}
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &combined); err != nil {
		return nil, err
	}
	out := make([]collabStatus, 0, len(combined.Statuses))
	for _, st := range combined.Statuses {
		out = append(out, collabStatus{
			SHA:         sha,
			Context:     st.Context,
			State:       normalizeCIState(st.State),
			Description: st.Description,
			TargetURL:   st.TargetURL,
			UpdatedAt:   st.UpdatedAt,
		})
	}
	return out, nil
}

func (c *githubCollabClient) SetCommitStatus(ctx context.Context, repo collabRepo, st collabStatus) error {
	u := fmt.Sprintf("%s/repos/%s/%s/statuses/%s", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(st.SHA))
	payload := map[string]any{
		"state":       mapCIStateForProvider(provGitHub, st.State),
		"context":     st.Context,
		"description": st.Description,
		"target_url":  st.TargetURL,
	}
	return doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, nil)
}

// ── Hanzo Forge Adapter (<forge>/v1) ────────────────────────────────────────

// forgeCollabClient speaks the forge's REST API at base (<origin>/v1) with auth,
// the Authorization value of the deployment's own forge client ([platformForge]).
type forgeCollabClient struct {
	base string
	auth string
	hc   *http.Client
}

func newForgeCollabClient(base, auth string, hc *http.Client) *forgeCollabClient {
	return &forgeCollabClient{base: strings.TrimRight(strings.TrimSpace(base), "/"), auth: auth, hc: hc}
}

func (c *forgeCollabClient) Provider() string { return provForge }

func (c *forgeCollabClient) headers() map[string]string {
	return map[string]string{"Authorization": c.auth}
}

type giteaUser struct {
	Login    string `json:"login"`
	Username string `json:"username"`
}

func (u giteaUser) name() string {
	if u.Login != "" {
		return u.Login
	}
	return u.Username
}

type giteaIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	User        giteaUser `json:"user"`
	Labels      []ghLabel `json:"labels"`
	HTMLURL     string    `json:"html_url"`
	UpdatedAt   time.Time `json:"updated_at"`
	PullRequest any       `json:"pull_request,omitempty"`
}

type giteaPR struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"`
	Merged    bool       `json:"merged"`
	MergedAt  *time.Time `json:"merged_at"`
	Head      ghPRRef    `json:"head"`
	Base      ghPRRef    `json:"base"`
	User      giteaUser  `json:"user"`
	HTMLURL   string     `json:"html_url"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type giteaComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	User      giteaUser `json:"user"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type giteaStatus struct {
	Context     string    `json:"context"`
	Status      string    `json:"status"`
	State       string    `json:"state"`
	Description string    `json:"description"`
	TargetURL   string    `json:"target_url"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (c *forgeCollabClient) ListIssues(ctx context.Context, repo collabRepo) ([]collabIssue, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues?state=all&type=issues&limit=50", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo))
	var raw []giteaIssue
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]collabIssue, 0, len(raw))
	for _, it := range raw {
		if it.PullRequest != nil {
			continue
		}
		out = append(out, giteaIssueToCollab(it))
	}
	return out, nil
}

func (c *forgeCollabClient) CreateIssue(ctx context.Context, repo collabRepo, in collabIssue) (collabIssue, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo))
	payload := map[string]any{"title": in.Title, "body": in.Body}
	var raw giteaIssue
	if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, &raw); err != nil {
		return collabIssue{}, err
	}
	created := giteaIssueToCollab(raw)
	if normalizeIssueState(in.State) == "closed" && created.State != "closed" {
		return c.UpdateIssue(ctx, repo, created.ID, in)
	}
	return created, nil
}

func (c *forgeCollabClient) UpdateIssue(ctx context.Context, repo collabRepo, id string, in collabIssue) (collabIssue, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%s", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(id))
	payload := map[string]any{
		"title": in.Title,
		"body":  in.Body,
		"state": normalizeIssueState(in.State),
	}
	var raw giteaIssue
	if err := doCollabJSON(ctx, c.hc, http.MethodPatch, u, c.headers(), payload, &raw); err != nil {
		return collabIssue{}, err
	}
	return giteaIssueToCollab(raw), nil
}

func giteaIssueToCollab(it giteaIssue) collabIssue {
	labels := make([]string, 0, len(it.Labels))
	for _, l := range it.Labels {
		if l.Name != "" {
			labels = append(labels, l.Name)
		}
	}
	return collabIssue{
		ID:        strconv.Itoa(it.Number),
		Title:     it.Title,
		Body:      it.Body,
		State:     normalizeIssueState(it.State),
		Author:    it.User.name(),
		Labels:    labels,
		URL:       it.HTMLURL,
		UpdatedAt: it.UpdatedAt,
	}
}

func (c *forgeCollabClient) ListPRs(ctx context.Context, repo collabRepo) ([]collabPR, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls?state=all&limit=50", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo))
	var raw []giteaPR
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]collabPR, 0, len(raw))
	for _, pr := range raw {
		out = append(out, giteaPRToCollab(pr))
	}
	return out, nil
}

func (c *forgeCollabClient) CreatePR(ctx context.Context, repo collabRepo, in collabPR) (collabPR, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo))
	payload := map[string]any{
		"title": in.Title,
		"body":  in.Body,
		"head":  in.HeadBranch,
		"base":  in.BaseBranch,
	}
	var raw giteaPR
	if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, &raw); err != nil {
		return collabPR{}, err
	}
	created := giteaPRToCollab(raw)
	if want := normalizePRState(in.State, false); want != "open" && created.State != want {
		return c.UpdatePR(ctx, repo, created.ID, in)
	}
	return created, nil
}

func (c *forgeCollabClient) UpdatePR(ctx context.Context, repo collabRepo, id string, in collabPR) (collabPR, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls/%s", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(id))
	want := normalizePRState(in.State, false)
	payload := map[string]any{"title": in.Title, "body": in.Body}
	if want != "merged" {
		payload["state"] = want
	}
	var raw giteaPR
	if err := doCollabJSON(ctx, c.hc, http.MethodPatch, u, c.headers(), payload, &raw); err != nil {
		return collabPR{}, err
	}
	updated := giteaPRToCollab(raw)
	if want == "merged" && updated.State != "merged" {
		err := doCollabJSON(ctx, c.hc, http.MethodPost, u+"/merge", c.headers(), map[string]any{"Do": "merge"}, nil)
		if err == nil {
			updated.State = "merged"
			return updated, nil
		}
		if !isMergeFallbackStatus(err) {
			return collabPR{}, err
		}
		var closed giteaPR
		if err := doCollabJSON(ctx, c.hc, http.MethodPatch, u, c.headers(), map[string]any{"state": "closed"}, &closed); err != nil {
			return collabPR{}, err
		}
		return giteaPRToCollab(closed), nil
	}
	return updated, nil
}

func giteaPRToCollab(pr giteaPR) collabPR {
	merged := pr.Merged || pr.MergedAt != nil
	return collabPR{
		ID:         strconv.Itoa(pr.Number),
		Title:      pr.Title,
		Body:       pr.Body,
		State:      normalizePRState(pr.State, merged),
		HeadBranch: pr.Head.Ref,
		BaseBranch: pr.Base.Ref,
		HeadSHA:    pr.Head.SHA,
		Author:     pr.User.name(),
		URL:        pr.HTMLURL,
		UpdatedAt:  pr.UpdatedAt,
	}
}

func (c *forgeCollabClient) ListComments(ctx context.Context, repo collabRepo, parentKind, parentID string) ([]collabComment, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%s/comments", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(parentID))
	var raw []giteaComment
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]collabComment, 0, len(raw))
	for _, cm := range raw {
		out = append(out, collabComment{
			ID:         strconv.FormatInt(cm.ID, 10),
			ParentKind: parentKind,
			ParentID:   parentID,
			Author:     cm.User.name(),
			Body:       cm.Body,
			URL:        cm.HTMLURL,
			CreatedAt:  cm.CreatedAt,
			UpdatedAt:  cm.UpdatedAt,
		})
	}
	return out, nil
}

func (c *forgeCollabClient) CreateComment(ctx context.Context, repo collabRepo, in collabComment) (collabComment, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%s/comments", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(in.ParentID))
	var raw giteaComment
	if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), map[string]any{"body": in.Body}, &raw); err != nil {
		return collabComment{}, err
	}
	return collabComment{
		ID:         strconv.FormatInt(raw.ID, 10),
		ParentKind: in.ParentKind,
		ParentID:   in.ParentID,
		Author:     raw.User.name(),
		Body:       raw.Body,
		URL:        raw.HTMLURL,
		CreatedAt:  raw.CreatedAt,
		UpdatedAt:  raw.UpdatedAt,
	}, nil
}

func (c *forgeCollabClient) UpdateComment(ctx context.Context, repo collabRepo, _, _, commentID, body string) error {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/comments/%s", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(commentID))
	return doCollabJSON(ctx, c.hc, http.MethodPatch, u, c.headers(), map[string]any{"body": body}, nil)
}

func (c *forgeCollabClient) ListCommitStatuses(ctx context.Context, repo collabRepo, sha string) ([]collabStatus, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/commits/%s/statuses", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(sha))
	var raw []giteaStatus
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &raw); err != nil {
		return nil, err
	}
	// Gitea returns statuses newest-first; keep the latest status per context.
	seen := map[string]bool{}
	out := make([]collabStatus, 0, len(raw))
	for _, st := range raw {
		if seen[st.Context] {
			continue
		}
		seen[st.Context] = true
		state := st.Status
		if state == "" {
			state = st.State
		}
		out = append(out, collabStatus{
			SHA:         sha,
			Context:     st.Context,
			State:       normalizeCIState(state),
			Description: st.Description,
			TargetURL:   st.TargetURL,
			UpdatedAt:   st.UpdatedAt,
		})
	}
	return out, nil
}

func (c *forgeCollabClient) SetCommitStatus(ctx context.Context, repo collabRepo, st collabStatus) error {
	u := fmt.Sprintf("%s/repos/%s/%s/statuses/%s", c.base, url.PathEscape(repo.Owner), url.PathEscape(repo.Repo), url.PathEscape(st.SHA))
	payload := map[string]any{
		"state":       mapCIStateForProvider(provForge, st.State),
		"context":     st.Context,
		"description": st.Description,
		"target_url":  st.TargetURL,
	}
	return doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, nil)
}

// ── GitLab Adapter (gitlab.com/api/v4) ───────────────────────────────────────

type gitlabCollabClient struct {
	base  string
	token string
	hc    *http.Client
}

func newGitLabCollabClient(baseURL, token string, hc *http.Client) *gitlabCollabClient {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		if v := env.Or("GITLAB_API_URL", ""); v != "" {
			b = strings.TrimRight(v, "/")
		} else if v := env.Or("GITLAB_URL", ""); v != "" {
			b = strings.TrimRight(v, "/") + "/api/v4"
		} else {
			b = defaultGitLabAPIBase
		}
	}
	if !strings.HasSuffix(b, "/api/v4") {
		b += "/api/v4"
	}
	return &gitlabCollabClient{base: b, token: token, hc: hc}
}

func (c *gitlabCollabClient) Provider() string { return provGitLab }

func (c *gitlabCollabClient) headers() map[string]string {
	h := map[string]string{}
	if c.token != "" {
		h["Authorization"] = "Bearer " + c.token
	}
	return h
}

func gitlabProjectID(repo collabRepo) string {
	return url.PathEscape(repo.Slug())
}

type glAuthor struct {
	Username string `json:"username"`
}

type glIssue struct {
	IID         int       `json:"iid"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	State       string    `json:"state"`
	Author      glAuthor  `json:"author"`
	Labels      []string  `json:"labels"`
	WebURL      string    `json:"web_url"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type glMR struct {
	IID          int       `json:"iid"`
	Title        string    `json:"title"`
	Description  string    `json:"description"`
	State        string    `json:"state"`
	SourceBranch string    `json:"source_branch"`
	TargetBranch string    `json:"target_branch"`
	SHA          string    `json:"sha"`
	Author       glAuthor  `json:"author"`
	WebURL       string    `json:"web_url"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type glNotePosition struct {
	NewPath string `json:"new_path"`
	NewLine int    `json:"new_line"`
	HeadSHA string `json:"head_sha"`
}

type glNote struct {
	ID        int64           `json:"id"`
	Body      string          `json:"body"`
	Author    glAuthor        `json:"author"`
	System    bool            `json:"system"`
	Position  *glNotePosition `json:"position,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type glDiscussion struct {
	ID    string   `json:"id"`
	Notes []glNote `json:"notes"`
}

type glStatus struct {
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Description string    `json:"description"`
	TargetURL   string    `json:"target_url"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (c *gitlabCollabClient) ListIssues(ctx context.Context, repo collabRepo) ([]collabIssue, error) {
	u := fmt.Sprintf("%s/projects/%s/issues?scope=all&per_page=100", c.base, gitlabProjectID(repo))
	var raw []glIssue
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]collabIssue, 0, len(raw))
	for _, it := range raw {
		out = append(out, glIssueToCollab(it))
	}
	return out, nil
}

func (c *gitlabCollabClient) CreateIssue(ctx context.Context, repo collabRepo, in collabIssue) (collabIssue, error) {
	u := fmt.Sprintf("%s/projects/%s/issues", c.base, gitlabProjectID(repo))
	payload := map[string]any{"title": in.Title, "description": in.Body}
	if len(in.Labels) > 0 {
		payload["labels"] = strings.Join(in.Labels, ",")
	}
	var raw glIssue
	if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, &raw); err != nil {
		return collabIssue{}, err
	}
	created := glIssueToCollab(raw)
	if normalizeIssueState(in.State) == "closed" && created.State != "closed" {
		return c.UpdateIssue(ctx, repo, created.ID, in)
	}
	return created, nil
}

func (c *gitlabCollabClient) UpdateIssue(ctx context.Context, repo collabRepo, id string, in collabIssue) (collabIssue, error) {
	u := fmt.Sprintf("%s/projects/%s/issues/%s", c.base, gitlabProjectID(repo), url.PathEscape(id))
	stateEv := "reopen"
	if normalizeIssueState(in.State) == "closed" {
		stateEv = "close"
	}
	payload := map[string]any{
		"title":       in.Title,
		"description": in.Body,
		"state_event": stateEv,
	}
	var raw glIssue
	if err := doCollabJSON(ctx, c.hc, http.MethodPut, u, c.headers(), payload, &raw); err != nil {
		return collabIssue{}, err
	}
	return glIssueToCollab(raw), nil
}

func glIssueToCollab(it glIssue) collabIssue {
	return collabIssue{
		ID:        strconv.Itoa(it.IID),
		Title:     it.Title,
		Body:      it.Description,
		State:     normalizeIssueState(it.State),
		Author:    it.Author.Username,
		Labels:    it.Labels,
		URL:       it.WebURL,
		UpdatedAt: it.UpdatedAt,
	}
}

func (c *gitlabCollabClient) ListPRs(ctx context.Context, repo collabRepo) ([]collabPR, error) {
	u := fmt.Sprintf("%s/projects/%s/merge_requests?scope=all&per_page=100", c.base, gitlabProjectID(repo))
	var raw []glMR
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]collabPR, 0, len(raw))
	for _, mr := range raw {
		out = append(out, glMRToCollab(mr))
	}
	return out, nil
}

func (c *gitlabCollabClient) CreatePR(ctx context.Context, repo collabRepo, in collabPR) (collabPR, error) {
	u := fmt.Sprintf("%s/projects/%s/merge_requests", c.base, gitlabProjectID(repo))
	payload := map[string]any{
		"title":         in.Title,
		"description":   in.Body,
		"source_branch": in.HeadBranch,
		"target_branch": in.BaseBranch,
	}
	var raw glMR
	if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, &raw); err != nil {
		return collabPR{}, err
	}
	created := glMRToCollab(raw)
	if want := normalizePRState(in.State, false); want != "open" && created.State != want {
		return c.UpdatePR(ctx, repo, created.ID, in)
	}
	return created, nil
}

func (c *gitlabCollabClient) UpdatePR(ctx context.Context, repo collabRepo, id string, in collabPR) (collabPR, error) {
	u := fmt.Sprintf("%s/projects/%s/merge_requests/%s", c.base, gitlabProjectID(repo), url.PathEscape(id))
	want := normalizePRState(in.State, false)
	payload := map[string]any{
		"title":       in.Title,
		"description": in.Body,
	}
	switch want {
	case "closed":
		payload["state_event"] = "close"
	case "open":
		payload["state_event"] = "reopen"
	}
	var raw glMR
	if err := doCollabJSON(ctx, c.hc, http.MethodPut, u, c.headers(), payload, &raw); err != nil {
		return collabPR{}, err
	}
	updated := glMRToCollab(raw)
	if want == "merged" && updated.State != "merged" {
		var merged glMR
		err := doCollabJSON(ctx, c.hc, http.MethodPut, u+"/merge", c.headers(), map[string]any{}, &merged)
		if err == nil {
			if merged.IID != 0 {
				return glMRToCollab(merged), nil
			}
			updated.State = "merged"
			return updated, nil
		}
		if !isMergeFallbackStatus(err) {
			return collabPR{}, err
		}
		var closed glMR
		if err := doCollabJSON(ctx, c.hc, http.MethodPut, u, c.headers(), map[string]any{"state_event": "close"}, &closed); err != nil {
			return collabPR{}, err
		}
		return glMRToCollab(closed), nil
	}
	return updated, nil
}

func glMRToCollab(mr glMR) collabPR {
	return collabPR{
		ID:         strconv.Itoa(mr.IID),
		Title:      mr.Title,
		Body:       mr.Description,
		State:      normalizePRState(mr.State, mr.State == "merged"),
		HeadBranch: mr.SourceBranch,
		BaseBranch: mr.TargetBranch,
		HeadSHA:    mr.SHA,
		Author:     mr.Author.Username,
		URL:        mr.WebURL,
		UpdatedAt:  mr.UpdatedAt,
	}
}

func (c *gitlabCollabClient) ListComments(ctx context.Context, repo collabRepo, parentKind, parentID string) ([]collabComment, error) {
	if parentKind == "pr" {
		u := fmt.Sprintf("%s/projects/%s/merge_requests/%s/discussions?per_page=100", c.base, gitlabProjectID(repo), url.PathEscape(parentID))
		var discs []glDiscussion
		if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &discs); err != nil {
			return nil, err
		}
		var out []collabComment
		for _, d := range discs {
			for _, n := range d.Notes {
				if n.System {
					continue
				}
				cm := collabComment{
					ID:         strconv.FormatInt(n.ID, 10),
					ParentKind: parentKind,
					ParentID:   parentID,
					ThreadID:   d.ID,
					Author:     n.Author.Username,
					Body:       n.Body,
					CreatedAt:  n.CreatedAt,
					UpdatedAt:  n.UpdatedAt,
				}
				if n.Position != nil {
					cm.Path = n.Position.NewPath
					cm.Line = n.Position.NewLine
					cm.CommitID = n.Position.HeadSHA
				}
				out = append(out, cm)
			}
		}
		return out, nil
	}
	u := fmt.Sprintf("%s/projects/%s/issues/%s/notes?per_page=100", c.base, gitlabProjectID(repo), url.PathEscape(parentID))
	var notes []glNote
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &notes); err != nil {
		return nil, err
	}
	out := make([]collabComment, 0, len(notes))
	for _, n := range notes {
		if n.System {
			continue
		}
		out = append(out, collabComment{
			ID:         strconv.FormatInt(n.ID, 10),
			ParentKind: parentKind,
			ParentID:   parentID,
			Author:     n.Author.Username,
			Body:       n.Body,
			CreatedAt:  n.CreatedAt,
			UpdatedAt:  n.UpdatedAt,
		})
	}
	return out, nil
}

func (c *gitlabCollabClient) CreateComment(ctx context.Context, repo collabRepo, in collabComment) (collabComment, error) {
	if in.ParentKind == "pr" {
		if in.ThreadID != "" {
			u := fmt.Sprintf("%s/projects/%s/merge_requests/%s/discussions/%s/notes",
				c.base, gitlabProjectID(repo), url.PathEscape(in.ParentID), url.PathEscape(in.ThreadID))
			var n glNote
			if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), map[string]any{"body": in.Body}, &n); err != nil {
				return collabComment{}, err
			}
			return collabComment{
				ID:         strconv.FormatInt(n.ID, 10),
				ParentKind: in.ParentKind,
				ParentID:   in.ParentID,
				ThreadID:   in.ThreadID,
				Author:     n.Author.Username,
				Body:       n.Body,
				CreatedAt:  n.CreatedAt,
				UpdatedAt:  n.UpdatedAt,
			}, nil
		}
		u := fmt.Sprintf("%s/projects/%s/merge_requests/%s/discussions",
			c.base, gitlabProjectID(repo), url.PathEscape(in.ParentID))
		var d glDiscussion
		if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), map[string]any{"body": in.Body}, &d); err != nil {
			return collabComment{}, err
		}
		out := collabComment{
			ParentKind: in.ParentKind,
			ParentID:   in.ParentID,
			ThreadID:   d.ID,
			Body:       in.Body,
		}
		if len(d.Notes) > 0 {
			n := d.Notes[0]
			out.ID = strconv.FormatInt(n.ID, 10)
			out.Author = n.Author.Username
			out.Body = n.Body
			out.CreatedAt = n.CreatedAt
			out.UpdatedAt = n.UpdatedAt
		}
		return out, nil
	}
	u := fmt.Sprintf("%s/projects/%s/issues/%s/notes", c.base, gitlabProjectID(repo), url.PathEscape(in.ParentID))
	var n glNote
	if err := doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), map[string]any{"body": in.Body}, &n); err != nil {
		return collabComment{}, err
	}
	return collabComment{
		ID:         strconv.FormatInt(n.ID, 10),
		ParentKind: in.ParentKind,
		ParentID:   in.ParentID,
		Author:     n.Author.Username,
		Body:       n.Body,
		CreatedAt:  n.CreatedAt,
		UpdatedAt:  n.UpdatedAt,
	}, nil
}

func (c *gitlabCollabClient) UpdateComment(ctx context.Context, repo collabRepo, parentKind, parentID, commentID, body string) error {
	resource := "issues"
	if parentKind == "pr" {
		resource = "merge_requests"
	}
	u := fmt.Sprintf("%s/projects/%s/%s/%s/notes/%s",
		c.base, gitlabProjectID(repo), resource, url.PathEscape(parentID), url.PathEscape(commentID))
	return doCollabJSON(ctx, c.hc, http.MethodPut, u, c.headers(), map[string]any{"body": body}, nil)
}

func (c *gitlabCollabClient) ListCommitStatuses(ctx context.Context, repo collabRepo, sha string) ([]collabStatus, error) {
	u := fmt.Sprintf("%s/projects/%s/repository/commits/%s/statuses?per_page=100", c.base, gitlabProjectID(repo), url.PathEscape(sha))
	var raw []glStatus
	if err := doCollabJSON(ctx, c.hc, http.MethodGet, u, c.headers(), nil, &raw); err != nil {
		return nil, err
	}
	// Keep the latest status per check name.
	latest := make(map[string]collabStatus, len(raw))
	order := make([]string, 0, len(raw))
	for _, st := range raw {
		cs := collabStatus{
			SHA:         sha,
			Context:     st.Name,
			State:       normalizeCIState(st.Status),
			Description: st.Description,
			TargetURL:   st.TargetURL,
			UpdatedAt:   st.UpdatedAt,
		}
		if prev, ok := latest[st.Name]; !ok {
			order = append(order, st.Name)
			latest[st.Name] = cs
		} else if !st.UpdatedAt.Before(prev.UpdatedAt) {
			latest[st.Name] = cs
		}
	}
	out := make([]collabStatus, 0, len(order))
	for _, name := range order {
		out = append(out, latest[name])
	}
	return out, nil
}

func (c *gitlabCollabClient) SetCommitStatus(ctx context.Context, repo collabRepo, st collabStatus) error {
	u := fmt.Sprintf("%s/projects/%s/statuses/%s", c.base, gitlabProjectID(repo), url.PathEscape(st.SHA))
	payload := map[string]any{
		"state":       mapCIStateForProvider(provGitLab, st.State),
		"name":        st.Context,
		"description": st.Description,
		"target_url":  st.TargetURL,
	}
	return doCollabJSON(ctx, c.hc, http.MethodPost, u, c.headers(), payload, nil)
}

// ── Default client factory ───────────────────────────────────────────────────

// Why a collab endpoint is refused, in words a sync row may show ([refusal]).
var (
	errLocator   = errors.New("the locator is not owner/repo or an https URL of one")
	errHost      = errors.New("the locator names a host other than this deployment's forge")
	errNamespace = errors.New("the forge namespace is not the org's")
	errProvider  = errors.New("the provider is not github, gitlab or forge")
)

// refusal is what a sync row says about err: one of a fixed set of sentences.
// The row is read by every member of the org, and err can carry the
// deployment's internals (a KMS path, the IAM URL, a cluster address), so it is
// never stored. The log keeps err whole.
func refusal(err error) string {
	switch {
	case errors.Is(err, forge.ErrBadName):
		return "the locator's owner or repository is not one path segment"
	case errors.Is(err, errNoWorkspace):
		return "the org has no workspace on the forge yet"
	case errors.Is(err, forge.ErrNoToken):
		return "the deployment holds no credential for its forge"
	}
	for _, known := range []error{errLocator, errHost, errNamespace, errProvider} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "the endpoint could not be reached"
}

// platformForge is the deployment's own forge client, for a collab endpoint on
// repo, once repo is found to sit in a namespace org owns: its workspace
// ([workspaceOf]) or an estate account the closed table gives it
// ([forge.AccountOrg]).
//
// The client calls as the deployment's IAM workload identity ([forge.Source]),
// which may write anywhere on the forge, so the namespace check is what keeps an
// org's sync inside its own repositories. A locator is the tenant's to write;
// the namespace it may reach is not.
func platformForge(ctx context.Context, org string, repo collabRepo) (*forge.Client, error) {
	s := mounted.Load()
	if s == nil {
		return nil, errors.New("sync: not mounted")
	}
	c, ws, err := forgeAt(ctx, s, org, false)
	if err != nil {
		return nil, err
	}
	if o, err := forge.AccountOrg(repo.Owner); fold(repo.Owner) != fold(ws) && (err != nil || o != fold(org)) {
		return nil, fmt.Errorf("sync: forge namespace %q is not %s's: %w", repo.Owner, org, errNamespace)
	}
	if c.Authorization() == "" {
		return nil, forge.ErrNoToken
	}
	return c, nil
}

// collabClientFactory builds a forge client + repo coordinate for one endpoint.
type collabClientFactory func(ctx context.Context, org string, ep Endpoint, ev Event) (collabClient, collabRepo, error)

func defaultCollabClient(ctx context.Context, org string, ep Endpoint, ev Event) (collabClient, collabRepo, error) {
	prov := canonicalCollabProvider(ep.Provider)
	repo, customBase, err := parseCollabRepo(prov, ep.Locator)
	if err != nil {
		return nil, collabRepo{}, fmt.Errorf("%w: %w", errLocator, err)
	}
	tok := ""
	if strings.TrimSpace(ev.Token) != "" && canonicalCollabProvider(ev.Provider) == prov {
		tok = strings.TrimSpace(ev.Token)
	}
	switch prov {
	case provGitHub:
		if tok == "" {
			if minted, err := gitToken(ctx, provGitHub, org, ep.Locator, "", true); err == nil && minted != "" {
				tok = minted
			} else {
				tok = strings.TrimSpace(env.Or("GITHUB_TOKEN", ""))
			}
		}
		return newGitHubCollabClient(customBase, tok, collabHTTPClient), repo, nil
	case provForge:
		if customBase != "" {
			return nil, collabRepo{}, fmt.Errorf("sync: a forge endpoint names this deployment's forge, not %s: %w", customBase, errHost)
		}
		c, err := platformForge(ctx, org, repo)
		if err != nil {
			return nil, collabRepo{}, err
		}
		return newForgeCollabClient(c.Origin()+forge.API, c.Authorization(), collabHTTPClient), repo, nil
	case provGitLab:
		if tok == "" {
			tok = strings.TrimSpace(env.Or("GITLAB_TOKEN", ""))
		}
		return newGitLabCollabClient(customBase, tok, collabHTTPClient), repo, nil
	default:
		return nil, collabRepo{}, fmt.Errorf("%w: %q", errProvider, ep.Provider)
	}
}
