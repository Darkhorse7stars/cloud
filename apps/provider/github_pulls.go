package provider

// github_pulls.go is the bi-directional pull request surface for connected
// GitHub repositories: listing across the caller's connected repositories or
// within one repository, reading one pull request whole (files, statuses,
// check runs, mergeability), and opening, updating, commenting on and merging
// pull requests through the org's Hanzo Platform GitHub App (or the caller's
// own connected GitHub account).
//
// Security follows github_branches.go and HIP-0527 §2: every repository is
// resolved against the caller's own index (github_index.go), so a repository
// they cannot list is one they cannot read or mutate. Org-installation reads
// and writes require org admin (including audited /v1/iam/assume support
// sessions) and record the Hanzo actor behind each write in the audit trail.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/hanzoai/cloud/sdk"
	"github.com/hanzoai/cloud/sdk/audit"
	"github.com/hanzoai/cloud/sdk/principal"
	"github.com/zap-proto/zip"
)

const (
	defaultPullLimit = 30
	maxPullLimit     = 100
	maxPullListRepos = 20
	perRepoPullLimit = 20
	pullListWorkers  = 6
)

// ── wire types ───────────────────────────────────────────────────────────────

// githubPull is one pull request on a connected GitHub repository.
type githubPull struct {
	// Number is the pull request's repository-local number.
	Number int `json:"number"`
	// Repo is the repository's "owner/name" full name.
	Repo string `json:"repo"`
	// Title is the pull request's title.
	Title string `json:"title"`
	// State is "open", "merged" or "closed".
	State string `json:"state"`
	// Draft is whether the pull request is still a draft.
	Draft bool `json:"draft"`
	// URL is the pull request's GitHub web URL.
	URL string `json:"url"`
	// Head is the head branch ref name.
	Head string `json:"head"`
	// HeadRepo is the head repository's "owner/name" full name (empty if a deleted fork).
	HeadRepo string `json:"headRepo"`
	// Base is the base branch ref name.
	Base string `json:"base"`
	// HeadSHA is the commit SHA the head branch currently points at.
	HeadSHA string `json:"headSha"`
	// Author is the GitHub login of the user who opened the pull request.
	Author string `json:"author"`
	// AuthorAvatar is the avatar URL of the pull request author.
	AuthorAvatar string `json:"authorAvatar"`
	// Body is the pull request's Markdown description.
	Body string `json:"body"`
	// CreatedAt is when the pull request was opened (RFC 3339 UTC).
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is when the pull request was last updated (RFC 3339 UTC).
	UpdatedAt string `json:"updatedAt"`
	// MergedAt is when the pull request was merged (RFC 3339 UTC), empty when unmerged.
	MergedAt string `json:"mergedAt"`
}

// githubPullsIn filters pull requests across the caller's connected repositories.
type githubPullsIn struct {
	// Repo narrows the list to one connected repository ("owner/name"). When
	// empty, lists across up to the 20 most-recently-pushed connected repositories.
	Repo string `json:"repo"`
	// State filters pull requests by GitHub state: "open" (default), "closed" or "all".
	State string `json:"state"`
	// Limit caps how many pull requests are returned: 1 to 100, default 30.
	Limit int `json:"limit"`
}

// githubPullsOut is a list of pull requests from connected GitHub repositories.
type githubPullsOut struct {
	// Pulls is the matching pull requests, most recently updated first. Never null.
	Pulls []githubPull `json:"pulls"`
	// Connected is true when the caller has a connected personal GitHub account
	// or an org admin's organization holds an active GitHub App installation.
	Connected bool `json:"connected"`
	// Total is how many pull requests matched before applying limit.
	Total int `json:"total"`
}

// githubRepoPullsIn names one connected repository and filters its pull requests.
type githubRepoPullsIn struct {
	// Owner is the GitHub account that holds the repository.
	Owner string `json:"owner"`
	// Repo is the repository's name within that account.
	Repo string `json:"repo"`
	// State filters pull requests by GitHub state: "open" (default), "closed" or "all".
	State string `json:"state"`
	// Limit caps how many pull requests are returned: 1 to 100, default 30.
	Limit int `json:"limit"`
}

// githubRepoPullIn addresses one pull request on one connected repository.
type githubRepoPullIn struct {
	// Owner is the GitHub account that holds the repository.
	Owner string `json:"owner"`
	// Repo is the repository's name within that account.
	Repo string `json:"repo"`
	// Number is the pull request number within the repository.
	Number int `json:"number"`
}

// githubPullCheck is one commit status or check run reported on a pull request's head.
type githubPullCheck struct {
	// Name is the status context or check run name.
	Name string `json:"name"`
	// State is "success", "pending" or "failure".
	State string `json:"state"`
}

// githubPullDetailOut is one pull request with its mergeability, diff stats, files and checks.
type githubPullDetailOut struct {
	// Number is the pull request's repository-local number.
	Number int `json:"number"`
	// Repo is the repository's "owner/name" full name.
	Repo string `json:"repo"`
	// Title is the pull request's title.
	Title string `json:"title"`
	// State is "open", "merged" or "closed".
	State string `json:"state"`
	// Draft is whether the pull request is still a draft.
	Draft bool `json:"draft"`
	// URL is the pull request's GitHub web URL.
	URL string `json:"url"`
	// Head is the head branch ref name.
	Head string `json:"head"`
	// HeadRepo is the head repository's "owner/name" full name (empty if a deleted fork).
	HeadRepo string `json:"headRepo"`
	// Base is the base branch ref name.
	Base string `json:"base"`
	// HeadSHA is the commit SHA the head branch currently points at.
	HeadSHA string `json:"headSha"`
	// Author is the GitHub login of the user who opened the pull request.
	Author string `json:"author"`
	// AuthorAvatar is the avatar URL of the pull request author.
	AuthorAvatar string `json:"authorAvatar"`
	// Body is the pull request's Markdown description.
	Body string `json:"body"`
	// CreatedAt is when the pull request was opened (RFC 3339 UTC).
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is when the pull request was last updated (RFC 3339 UTC).
	UpdatedAt string `json:"updatedAt"`
	// MergedAt is when the pull request was merged (RFC 3339 UTC), empty when unmerged.
	MergedAt string `json:"mergedAt"`
	// Mergeable is GitHub's mergeability verdict; null while GitHub is still computing it.
	Mergeable *bool `json:"mergeable"`
	// MergeableState is GitHub's detailed mergeability state ("clean", "dirty", "blocked", "draft", "unstable", "unknown").
	MergeableState string `json:"mergeableState"`
	// Additions is the total added lines across changed files.
	Additions int `json:"additions"`
	// Deletions is the total deleted lines across changed files.
	Deletions int `json:"deletions"`
	// ChangedFiles is the number of files modified by the pull request.
	ChangedFiles int `json:"changedFiles"`
	// Commits is the number of commits in the pull request.
	Commits int `json:"commits"`
	// Comments is the number of conversation comments on the pull request.
	Comments int `json:"comments"`
	// Files is the list of changed file paths (renames include both old and new paths). Never null.
	Files []string `json:"files"`
	// Checks is every commit status and check run reported on the head commit. Never null.
	Checks []githubPullCheck `json:"checks"`
}

// githubPullMergeIn names a pull request to merge and optional merge guards/overrides.
type githubPullMergeIn struct {
	// Owner is the GitHub account that holds the repository.
	Owner string `json:"owner"`
	// Repo is the repository's name within that account.
	Repo string `json:"repo"`
	// Number is the pull request number within the repository.
	Number int `json:"number"`
	// Method is the merge strategy: "" (repository default), "merge", "squash" or "rebase".
	Method string `json:"method"`
	// SHA optionally requires the head commit SHA to match before GitHub merges.
	SHA string `json:"sha"`
	// Title optionally overrides the merge commit title.
	Title string `json:"title"`
	// Message optionally overrides the merge commit body.
	Message string `json:"message"`
}

// githubPullMergeOut is GitHub's confirmation of a merged pull request.
type githubPullMergeOut struct {
	// Merged is true when GitHub merged the pull request.
	Merged bool `json:"merged"`
	// SHA is the commit SHA of the resulting merge commit.
	SHA string `json:"sha"`
	// Message is GitHub's merge confirmation message.
	Message string `json:"message"`
	// Number is the pull request number that was merged.
	Number int `json:"number"`
	// Repo is the repository's "owner/name" full name.
	Repo string `json:"repo"`
	// URL is the pull request's GitHub web URL.
	URL string `json:"url"`
	// Method is the merge method requested (or empty for repository default).
	Method string `json:"method"`
}

// githubPullCreateIn opens a new pull request on a connected GitHub repository.
type githubPullCreateIn struct {
	// Owner is the GitHub account that holds the repository.
	Owner string `json:"owner"`
	// Repo is the repository's name within that account.
	Repo string `json:"repo"`
	// Title is the pull request title (required).
	Title string `json:"title"`
	// Head is the branch containing the changes, e.g. "feat/pulls" or "fork:branch" (required).
	Head string `json:"head"`
	// Base is the target branch to merge into, e.g. "main" (required).
	Base string `json:"base"`
	// Body is the pull request's Markdown description (optional).
	Body string `json:"body"`
	// Draft opens the pull request as a draft when true.
	Draft bool `json:"draft"`
}

// githubPullUpdateIn edits an existing pull request on a connected GitHub repository.
type githubPullUpdateIn struct {
	// Owner is the GitHub account that holds the repository.
	Owner string `json:"owner"`
	// Repo is the repository's name within that account.
	Repo string `json:"repo"`
	// Number is the pull request number within the repository.
	Number int `json:"number"`
	// Title updates the pull request title when non-empty.
	Title string `json:"title"`
	// Body updates the pull request description when present.
	Body *string `json:"body"`
	// State transitions the pull request between "open" and "closed" when non-empty.
	State string `json:"state"`
	// Base retargets the pull request onto another base branch when non-empty.
	Base string `json:"base"`
}

// githubPullCommentIn posts a conversation comment on a pull request.
type githubPullCommentIn struct {
	// Owner is the GitHub account that holds the repository.
	Owner string `json:"owner"`
	// Repo is the repository's name within that account.
	Repo string `json:"repo"`
	// Number is the pull request number within the repository.
	Number int `json:"number"`
	// Body is the Markdown comment text to post (required).
	Body string `json:"body"`
}

// githubPullCommentOut is the comment created on a pull request.
type githubPullCommentOut struct {
	// ID is GitHub's numeric identifier for the created comment.
	ID int64 `json:"id"`
	// URL is the comment's GitHub web URL.
	URL string `json:"url"`
	// Body is the comment text recorded by GitHub.
	Body string `json:"body"`
	// Author is the GitHub login that authored the comment.
	Author string `json:"author"`
	// CreatedAt is when the comment was created (RFC 3339 UTC).
	CreatedAt string `json:"createdAt"`
}

// ── GitHub API decode shapes ─────────────────────────────────────────────────

type githubPullPayload struct {
	Number         int    `json:"number"`
	Title          string `json:"title"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	Draft          bool   `json:"draft"`
	HTMLURL        string `json:"html_url"`
	Body           string `json:"body"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
	MergedAt       string `json:"merged_at"`
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"`
	Additions      int    `json:"additions"`
	Deletions      int    `json:"deletions"`
	ChangedFiles   int    `json:"changed_files"`
	Commits        int    `json:"commits"`
	Comments       int    `json:"comments"`
	Head           struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
	User *struct {
		Login     string `json:"login"`
		AvatarURL string `json:"avatar_url"`
	} `json:"user"`
}

func (p githubPullPayload) toPull(repo string) githubPull {
	if repo == "" && p.Base.Repo != nil {
		repo = p.Base.Repo.FullName
	}
	st := strings.ToLower(strings.TrimSpace(p.State))
	if p.Merged || strings.TrimSpace(p.MergedAt) != "" {
		st = "merged"
	}
	out := githubPull{
		Number:    p.Number,
		Repo:      repo,
		Title:     p.Title,
		State:     st,
		Draft:     p.Draft,
		URL:       p.HTMLURL,
		Head:      p.Head.Ref,
		Base:      p.Base.Ref,
		HeadSHA:   p.Head.SHA,
		Body:      p.Body,
		CreatedAt: p.CreatedAt,
		UpdatedAt: p.UpdatedAt,
		MergedAt:  p.MergedAt,
	}
	if p.Head.Repo != nil {
		out.HeadRepo = p.Head.Repo.FullName
	}
	if p.User != nil {
		out.Author = p.User.Login
		out.AuthorAvatar = p.User.AvatarURL
	}
	return out
}

// ── handlers ─────────────────────────────────────────────────────────────────

// githubPulls lists pull requests across the caller's connected GitHub
// repositories (up to the 20 most-recently-pushed repositories), or narrowed to
// one repository via `repo=owner/name`. When the caller has no connected GitHub
// account or org installation, answers 200 with connected:false and an empty list.
//
// Example: {"state": "open", "limit": 30}
// Response: {"pulls":[{"number":42,"repo":"hanzoai/cloud","title":"Add pull request endpoints","state":"open","draft":false,"url":"https://github.com/hanzoai/cloud/pull/42","head":"feat/pulls","headRepo":"hanzoai/cloud","base":"main","headSha":"9f2c1e7a","author":"zeekay","authorAvatar":"https://avatars.githubusercontent.com/u/1","body":"","createdAt":"2026-11-28T18:00:00Z","updatedAt":"2026-11-28T18:30:00Z","mergedAt":""}],"connected":true,"total":1}
func (o ops) githubPulls(ctx context.Context, in *githubPullsIn) (*githubPullsOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	state, err := normalizePullState(in.State)
	if err != nil {
		return nil, err
	}
	limit := clampPullLimit(in.Limit)

	if repo := strings.TrimSpace(in.Repo); repo != "" {
		owner, name, ok := splitFullName(repo)
		if !ok || !ghName.MatchString(owner) || !ghName.MatchString(name) {
			return nil, zip.ErrBadRequest("repo must be owner/name")
		}
		return o.listRepoPulls(ctx, org, owner, name, state, limit)
	}

	if !githubConfigured() {
		return &githubPullsOut{Pulls: []githubPull{}, Connected: false, Total: 0}, nil
	}
	v, personal, err := pullView(ctx, o.s, org)
	if err != nil {
		return nil, err
	}
	connected := personal || len(v.installs) > 0
	if !connected {
		return &githubPullsOut{Pulls: []githubPull{}, Connected: false, Total: 0}, nil
	}

	// Dedupe by full name (already ordered most-recently-pushed first by sortRepos)
	// and bound fan-out to maxPullListRepos repositories.
	targets := make([]githubRepo, 0, min(len(v.repos), maxPullListRepos))
	seen := make(map[string]bool, maxPullListRepos)
	for _, r := range v.repos {
		key := strings.ToLower(strings.TrimSpace(r.FullName))
		if key == "" || seen[key] {
			continue
		}
		owner, name, ok := splitFullName(r.FullName)
		if !ok || !ghName.MatchString(owner) || !ghName.MatchString(name) {
			continue
		}
		seen[key] = true
		targets = append(targets, r)
		if len(targets) == maxPullListRepos {
			break
		}
	}
	if len(targets) == 0 {
		return &githubPullsOut{Pulls: []githubPull{}, Connected: true, Total: 0}, nil
	}

	var userTok string
	if personal {
		var ok bool
		userTok, _, ok, err = personToken(ctx, o.s, org, factsOf(ctx).user)
		if err != nil {
			return nil, err
		}
		if !ok {
			return &githubPullsOut{Pulls: []githubPull{}, Connected: false, Total: 0}, nil
		}
	}

	results := make([][]githubPull, len(targets))
	errs := make([]error, len(targets))
	sem := make(chan struct{}, pullListWorkers)
	var wg sync.WaitGroup
	for i, r := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, r githubRepo) {
			defer wg.Done()
			defer func() { <-sem }()
			tok := userTok
			if !personal {
				owner, _, _ := splitFullName(r.FullName)
				var terr error
				tok, terr = githubTokenFor(ctx, org, owner)
				if terr != nil {
					errs[i] = terr
					return
				}
			}
			results[i], errs[i] = fetchRepoPulls(ctx, tok, r.FullName, state, perRepoPullLimit)
		}(i, r)
	}
	wg.Wait()

	all := make([]githubPull, 0)
	var (
		failed   int
		firstErr error
		revoked  bool
	)
	for i, r := range targets {
		if errs[i] != nil {
			failed++
			if firstErr == nil {
				firstErr = errs[i]
			}
			if personal && errors.Is(errs[i], errGitHubRevoked) {
				revoked = true
			}
			o.s.Log.Warn("github pulls: repo read skipped", "org", org, "repo", r.FullName, "err", errs[i])
			continue
		}
		all = append(all, results[i]...)
	}
	if revoked {
		forgetPerson(ctx, o.s, org, factsOf(ctx).user)
	}
	if failed == len(targets) {
		if revoked {
			return &githubPullsOut{Pulls: []githubPull{}, Connected: false, Total: 0}, nil
		}
		return nil, zip.Errorf(http.StatusBadGateway, "list pull requests: %v", firstErr)
	}

	slices.SortStableFunc(all, comparePull)
	total := len(all)
	if len(all) > limit {
		all = all[:limit]
	}
	return &githubPullsOut{Pulls: all, Connected: true, Total: total}, nil
}

// githubRepoPulls lists pull requests on one connected GitHub repository, most
// recently updated first. The repository must be in the caller's connected set
// or this answers 404.
//
// Example: {"owner": "hanzoai", "repo": "cloud", "state": "open", "limit": 30}
// Response: {"pulls":[{"number":42,"repo":"hanzoai/cloud","title":"Add pull request endpoints","state":"open","draft":false,"url":"https://github.com/hanzoai/cloud/pull/42","head":"feat/pulls","headRepo":"hanzoai/cloud","base":"main","headSha":"9f2c1e7a","author":"zeekay","authorAvatar":"https://avatars.githubusercontent.com/u/1","body":"","createdAt":"2026-11-28T18:00:00Z","updatedAt":"2026-11-28T18:30:00Z","mergedAt":""}],"connected":true,"total":1}
func (o ops) githubRepoPulls(ctx context.Context, in *githubRepoPullsIn) (*githubPullsOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	owner, name := strings.TrimSpace(in.Owner), strings.TrimSpace(in.Repo)
	if !ghName.MatchString(owner) || !ghName.MatchString(name) {
		return nil, zip.ErrBadRequest("owner and repo must be GitHub names")
	}
	state, err := normalizePullState(in.State)
	if err != nil {
		return nil, err
	}
	return o.listRepoPulls(ctx, org, owner, name, state, clampPullLimit(in.Limit))
}

func (o ops) listRepoPulls(ctx context.Context, org, owner, name, state string, limit int) (*githubPullsOut, error) {
	r, found, personal, err := lookupPullRepo(ctx, o.s, org, owner, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("repository not found")
	}
	tok, err := readToken(ctx, o, org, r, personal)
	if err != nil {
		return nil, err
	}
	pulls, err := fetchRepoPulls(ctx, tok, r.FullName, state, limit)
	if err != nil {
		if personal && errors.Is(err, errGitHubRevoked) {
			forgetPerson(ctx, o.s, org, factsOf(ctx).user)
			return nil, zip.Errorf(http.StatusUnauthorized, "github: personal GitHub token expired or revoked")
		}
		if statusOf(err) == http.StatusNotFound {
			return nil, zip.ErrNotFound("repository not found")
		}
		return nil, zip.Errorf(http.StatusBadGateway, "list pull requests: %v", err)
	}
	if pulls == nil {
		pulls = []githubPull{}
	}
	return &githubPullsOut{Pulls: pulls, Connected: true, Total: len(pulls)}, nil
}

// githubRepoPull reads one pull request on a connected GitHub repository,
// including its changed files, commit statuses, check runs and mergeability.
// The repository must be in the caller's connected set or this answers 404.
//
// Example: {"owner": "hanzoai", "repo": "cloud", "number": 42}
// Response: {"number":42,"repo":"hanzoai/cloud","title":"Add pull request endpoints","state":"open","draft":false,"url":"https://github.com/hanzoai/cloud/pull/42","head":"feat/pulls","headRepo":"hanzoai/cloud","base":"main","headSha":"9f2c1e7a","author":"zeekay","authorAvatar":"https://avatars.githubusercontent.com/u/1","body":"","createdAt":"2026-11-28T18:00:00Z","updatedAt":"2026-11-28T18:30:00Z","mergedAt":"","mergeable":true,"mergeableState":"clean","additions":120,"deletions":4,"changedFiles":2,"commits":1,"comments":0,"files":["apps/provider/github_pulls.go"],"checks":[{"name":"unit","state":"success"}]}
func (o ops) githubRepoPull(ctx context.Context, in *githubRepoPullIn) (*githubPullDetailOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	owner, name := strings.TrimSpace(in.Owner), strings.TrimSpace(in.Repo)
	if !ghName.MatchString(owner) || !ghName.MatchString(name) {
		return nil, zip.ErrBadRequest("owner and repo must be GitHub names")
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	r, found, personal, err := lookupPullRepo(ctx, o.s, org, owner, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("repository not found")
	}
	tok, err := readToken(ctx, o, org, r, personal)
	if err != nil {
		return nil, err
	}

	ro, rn, _ := splitFullName(r.FullName)
	base := repoPath(ro, rn)
	var pr githubPullPayload
	switch code, err := readJSON(ctx, tok, base+"/pulls/"+strconv.Itoa(in.Number), &pr); {
	case err != nil:
		return nil, err
	case code == http.StatusUnauthorized && personal:
		forgetPerson(ctx, o.s, org, factsOf(ctx).user)
		return nil, zip.Errorf(http.StatusUnauthorized, "github: personal GitHub token expired or revoked")
	case code == http.StatusNotFound:
		return nil, zip.ErrNotFound("pull request not found")
	case code != http.StatusOK:
		return nil, zip.Errorf(http.StatusBadGateway, "github: read pull request %d: %d", in.Number, code)
	}

	p := pr.toPull(r.FullName)
	out := &githubPullDetailOut{
		Number:         p.Number,
		Repo:           p.Repo,
		Title:          p.Title,
		State:          p.State,
		Draft:          p.Draft,
		URL:            p.URL,
		Head:           p.Head,
		HeadRepo:       p.HeadRepo,
		Base:           p.Base,
		HeadSHA:        p.HeadSHA,
		Author:         p.Author,
		AuthorAvatar:   p.AuthorAvatar,
		Body:           p.Body,
		CreatedAt:      p.CreatedAt,
		UpdatedAt:      p.UpdatedAt,
		MergedAt:       p.MergedAt,
		Mergeable:      pr.Mergeable,
		MergeableState: pr.MergeableState,
		Additions:      pr.Additions,
		Deletions:      pr.Deletions,
		ChangedFiles:   pr.ChangedFiles,
		Commits:        pr.Commits,
		Comments:       pr.Comments,
		Files:          []string{},
		Checks:         []githubPullCheck{},
	}

	// Files: up to 30 pages of 100 (GitHub's 3,000 file limit), matching github_change.go.
	maxFiles := pr.ChangedFiles
	if maxFiles <= 0 {
		maxFiles = 100
	}
	readCount := 0
	for page := 1; readCount < maxFiles && page <= 30; page++ {
		var files []struct {
			Name string `json:"filename"`
			Was  string `json:"previous_filename"`
		}
		code, ferr := readJSON(ctx, tok, fmt.Sprintf("%s/pulls/%d/files?per_page=100&page=%d", base, in.Number, page), &files)
		if ferr != nil || code != http.StatusOK || len(files) == 0 {
			break
		}
		readCount += len(files)
		for _, f := range files {
			out.Files = append(out.Files, f.Name)
			if f.Was != "" {
				out.Files = append(out.Files, f.Was)
			}
		}
		if len(files) < 100 {
			break
		}
	}

	if pr.Head.SHA != "" {
		var combined struct {
			Statuses []struct {
				Context string `json:"context"`
				State   string `json:"state"`
			} `json:"statuses"`
		}
		if code, serr := readJSON(ctx, tok, base+"/commits/"+url.PathEscape(pr.Head.SHA)+"/status", &combined); serr != nil {
			return nil, serr
		} else if code == http.StatusOK {
			for _, s := range combined.Statuses {
				st := map[string]string{"success": "success", "pending": "pending"}[s.State]
				out.Checks = append(out.Checks, githubPullCheck{Name: s.Context, State: cmp.Or(st, "failure")})
			}
		}

		var runs struct {
			Total int `json:"total_count"`
			Runs  []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"check_runs"`
		}
		if code, cerr := readJSON(ctx, tok, base+"/commits/"+url.PathEscape(pr.Head.SHA)+"/check-runs?per_page=100", &runs); cerr != nil {
			return nil, cerr
		} else if code == http.StatusOK {
			for _, run := range runs.Runs {
				st := "failure"
				switch {
				case run.Status != "completed":
					st = "pending"
				case run.Conclusion == "success" || run.Conclusion == "neutral" || run.Conclusion == "skipped":
					st = "success"
				}
				out.Checks = append(out.Checks, githubPullCheck{Name: run.Name, State: st})
			}
			if runs.Total > len(runs.Runs) {
				out.Checks = append(out.Checks, githubPullCheck{Name: "(checks not read)", State: "pending"})
			}
		}
	}

	return out, nil
}

// githubRepoPullMerge merges one pull request on a connected GitHub repository
// through the org's Hanzo Platform GitHub App installation (requiring org admin,
// including audited /v1/iam/assume support sessions) or through the caller's
// connected personal GitHub account.
//
// Example: {"owner": "hanzoai", "repo": "cloud", "number": 42, "method": "squash", "sha": "9f2c1e7a"}
// Response: {"merged":true,"sha":"a1b2c3d4","message":"Pull Request successfully merged","number":42,"repo":"hanzoai/cloud","url":"https://github.com/hanzoai/cloud/pull/42","method":"squash"}
func (o ops) githubRepoPullMerge(ctx context.Context, in *githubPullMergeIn) (*githubPullMergeOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	owner, name := strings.TrimSpace(in.Owner), strings.TrimSpace(in.Repo)
	if !ghName.MatchString(owner) || !ghName.MatchString(name) {
		return nil, zip.ErrBadRequest("owner and repo must be GitHub names")
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	method := strings.ToLower(strings.TrimSpace(in.Method))
	switch method {
	case "", "merge", "squash", "rebase":
	default:
		return nil, zip.ErrBadRequest("method must be merge, squash or rebase")
	}

	r, tok, personal, err := o.pullWriteTarget(ctx, org, owner, name, "merging pull requests on org repositories requires org admin")
	if err != nil {
		return nil, err
	}

	payload := map[string]string{}
	if method != "" {
		payload["merge_method"] = method
	}
	if sha := strings.TrimSpace(in.SHA); sha != "" {
		payload["sha"] = sha
	}
	if title := strings.TrimSpace(in.Title); title != "" {
		payload["commit_title"] = title
	}
	if msg := strings.TrimSpace(in.Message); msg != "" {
		payload["commit_message"] = msg
	}
	body, _ := json.Marshal(payload)

	ro, rn, _ := splitFullName(r.FullName)
	endpoint := strings.TrimRight(githubAPIBase, "/") + repoPath(ro, rn) + "/pulls/" + strconv.Itoa(in.Number) + "/merge"
	code, raw, _, err := githubCall(ctx, tok, http.MethodPut, endpoint, body)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "github: %v", err)
	}
	var out struct {
		Merged  bool   `json:"merged"`
		SHA     string `json:"sha"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &out)
	if code == http.StatusOK && out.Merged {
		recordPullWrite(ctx, o.s, org, "github.pull.merge", r.FullName, in.Number)
		return &githubPullMergeOut{
			Merged:  true,
			SHA:     out.SHA,
			Message: out.Message,
			Number:  in.Number,
			Repo:    r.FullName,
			URL:     "https://github.com/" + r.FullName + "/pull/" + strconv.Itoa(in.Number),
			Method:  method,
		}, nil
	}
	return nil, o.mapPullWriteError(ctx, org, personal, fmt.Sprintf("merge pull request %d", in.Number), code, raw, "not mergeable")
}

// githubRepoPullCreate opens a new pull request on a connected GitHub repository
// through the org's Hanzo Platform GitHub App installation (requiring org admin,
// including audited /v1/iam/assume support sessions) or through the caller's
// connected personal GitHub account.
//
// Example: {"owner": "hanzoai", "repo": "cloud", "title": "Add pull request endpoints", "head": "feat/pulls", "base": "main", "body": "Implements PR read and write endpoints.", "draft": false}
// Response: {"number":42,"repo":"hanzoai/cloud","title":"Add pull request endpoints","state":"open","draft":false,"url":"https://github.com/hanzoai/cloud/pull/42","head":"feat/pulls","headRepo":"hanzoai/cloud","base":"main","headSha":"9f2c1e7a","author":"hanzo-platform[bot]","authorAvatar":"","body":"Implements PR read and write endpoints.","createdAt":"2026-11-28T18:00:00Z","updatedAt":"2026-11-28T18:00:00Z","mergedAt":""}
func (o ops) githubRepoPullCreate(ctx context.Context, in *githubPullCreateIn) (*githubPull, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	owner, name := strings.TrimSpace(in.Owner), strings.TrimSpace(in.Repo)
	if !ghName.MatchString(owner) || !ghName.MatchString(name) {
		return nil, zip.ErrBadRequest("owner and repo must be GitHub names")
	}
	title := strings.TrimSpace(in.Title)
	head := strings.TrimSpace(in.Head)
	base := strings.TrimSpace(in.Base)
	if title == "" || head == "" || base == "" {
		return nil, zip.ErrBadRequest("title, head and base are required")
	}

	r, tok, personal, err := o.pullWriteTarget(ctx, org, owner, name, "creating pull requests on org repositories requires org admin")
	if err != nil {
		return nil, err
	}

	reqBody := map[string]any{
		"title": title,
		"head":  head,
		"base":  base,
		"draft": in.Draft,
	}
	if in.Body != "" {
		reqBody["body"] = in.Body
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	ro, rn, _ := splitFullName(r.FullName)
	endpoint := strings.TrimRight(githubAPIBase, "/") + repoPath(ro, rn) + "/pulls"
	code, raw, _, err := githubCall(ctx, tok, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "github: %v", err)
	}
	if code == http.StatusCreated || code == http.StatusOK {
		var payload githubPullPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "github: decode pull request: %v", err)
		}
		pr := payload.toPull(r.FullName)
		recordPullWrite(ctx, o.s, org, "github.pull.create", r.FullName, pr.Number)
		mirrorGitHubPull(ctx, o.s, org, rn, r.FullName, pr)
		return &pr, nil
	}
	return nil, o.mapPullWriteError(ctx, org, personal, "create pull request", code, raw, "cannot create pull request")
}

// githubRepoPullUpdate edits an existing pull request (title, body, state or base
// branch) on a connected GitHub repository through the org's Hanzo Platform GitHub
// App installation (requiring org admin, including audited /v1/iam/assume support
// sessions) or through the caller's connected personal GitHub account.
//
// Example: {"owner": "hanzoai", "repo": "cloud", "number": 42, "title": "Refine pull request endpoints", "state": "open"}
// Response: {"number":42,"repo":"hanzoai/cloud","title":"Refine pull request endpoints","state":"open","draft":false,"url":"https://github.com/hanzoai/cloud/pull/42","head":"feat/pulls","headRepo":"hanzoai/cloud","base":"main","headSha":"9f2c1e7a","author":"zeekay","authorAvatar":"","body":"","createdAt":"2026-11-28T18:00:00Z","updatedAt":"2026-11-28T18:35:00Z","mergedAt":""}
func (o ops) githubRepoPullUpdate(ctx context.Context, in *githubPullUpdateIn) (*githubPull, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	owner, name := strings.TrimSpace(in.Owner), strings.TrimSpace(in.Repo)
	if !ghName.MatchString(owner) || !ghName.MatchString(name) {
		return nil, zip.ErrBadRequest("owner and repo must be GitHub names")
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	st := strings.ToLower(strings.TrimSpace(in.State))
	if st != "" && st != "open" && st != "closed" {
		return nil, zip.ErrBadRequest("state must be open or closed")
	}

	patch := map[string]any{}
	if title := strings.TrimSpace(in.Title); title != "" {
		patch["title"] = title
	}
	if in.Body != nil {
		patch["body"] = *in.Body
	}
	if st != "" {
		patch["state"] = st
	}
	if base := strings.TrimSpace(in.Base); base != "" {
		patch["base"] = base
	}
	if len(patch) == 0 {
		return nil, zip.ErrBadRequest("at least one of title, body, state or base is required")
	}

	r, tok, personal, err := o.pullWriteTarget(ctx, org, owner, name, "updating pull requests on org repositories requires org admin")
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	ro, rn, _ := splitFullName(r.FullName)
	endpoint := strings.TrimRight(githubAPIBase, "/") + repoPath(ro, rn) + "/pulls/" + strconv.Itoa(in.Number)
	code, raw, _, err := githubCall(ctx, tok, http.MethodPatch, endpoint, body)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "github: %v", err)
	}
	if code == http.StatusOK {
		var payload githubPullPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "github: decode pull request: %v", err)
		}
		pr := payload.toPull(r.FullName)
		recordPullWrite(ctx, o.s, org, "github.pull.update", r.FullName, pr.Number)
		mirrorGitHubPull(ctx, o.s, org, rn, r.FullName, pr)
		return &pr, nil
	}
	return nil, o.mapPullWriteError(ctx, org, personal, fmt.Sprintf("update pull request %d", in.Number), code, raw, "cannot update pull request")
}

// githubRepoPullComment posts a conversation comment on a pull request on a
// connected GitHub repository through the org's Hanzo Platform GitHub App
// installation (requiring org admin, including audited /v1/iam/assume support
// sessions) or through the caller's connected personal GitHub account.
//
// Example: {"owner": "hanzoai", "repo": "cloud", "number": 42, "body": "LGTM, merging now."}
// Response: {"id":987654321,"url":"https://github.com/hanzoai/cloud/pull/42#issuecomment-987654321","body":"LGTM, merging now.","author":"hanzo-platform[bot]","createdAt":"2026-11-28T18:40:00Z"}
func (o ops) githubRepoPullComment(ctx context.Context, in *githubPullCommentIn) (*githubPullCommentOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	owner, name := strings.TrimSpace(in.Owner), strings.TrimSpace(in.Repo)
	if !ghName.MatchString(owner) || !ghName.MatchString(name) {
		return nil, zip.ErrBadRequest("owner and repo must be GitHub names")
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	commentBody := strings.TrimSpace(in.Body)
	if commentBody == "" {
		return nil, zip.ErrBadRequest("body is required")
	}

	r, tok, personal, err := o.pullWriteTarget(ctx, org, owner, name, "commenting on pull requests on org repositories requires org admin")
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(map[string]string{"body": commentBody})
	if err != nil {
		return nil, err
	}
	ro, rn, _ := splitFullName(r.FullName)
	endpoint := strings.TrimRight(githubAPIBase, "/") + repoPath(ro, rn) + "/issues/" + strconv.Itoa(in.Number) + "/comments"
	code, raw, _, err := githubCall(ctx, tok, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "github: %v", err)
	}
	if code == http.StatusCreated || code == http.StatusOK {
		var payload struct {
			ID        int64  `json:"id"`
			HTMLURL   string `json:"html_url"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
			User      *struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "github: decode pull request comment: %v", err)
		}
		author := ""
		if payload.User != nil {
			author = payload.User.Login
		}
		recordPullWrite(ctx, o.s, org, "github.pull.comment", r.FullName, in.Number)
		return &githubPullCommentOut{
			ID:        payload.ID,
			URL:       payload.HTMLURL,
			Body:      payload.Body,
			Author:    author,
			CreatedAt: payload.CreatedAt,
		}, nil
	}
	return nil, o.mapPullWriteError(ctx, org, personal, fmt.Sprintf("comment on pull request %d", in.Number), code, raw, "cannot comment on pull request")
}

// ── helpers ──────────────────────────────────────────────────────────────────

func normalizePullState(raw string) (string, error) {
	switch s := strings.ToLower(strings.TrimSpace(raw)); s {
	case "", "open":
		return "open", nil
	case "closed", "all":
		return s, nil
	default:
		return "", zip.ErrBadRequest("state must be open, closed or all")
	}
}

func clampPullLimit(limit int) int {
	if limit <= 0 {
		return defaultPullLimit
	}
	return min(limit, maxPullLimit)
}

func comparePull(a, b githubPull) int {
	switch {
	case a.UpdatedAt == b.UpdatedAt:
	case a.UpdatedAt == "":
		return 1
	case b.UpdatedAt == "":
		return -1
	case a.UpdatedAt > b.UpdatedAt:
		return -1
	default:
		return 1
	}
	if c := strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)); c != 0 {
		return c
	}
	return cmp.Compare(b.Number, a.Number)
}

func fetchRepoPulls(ctx context.Context, tok, fullName, state string, perPage int) ([]githubPull, error) {
	owner, name, _ := splitFullName(fullName)
	path := fmt.Sprintf("%s/pulls?state=%s&per_page=%d&sort=updated&direction=desc",
		repoPath(owner, name), url.QueryEscape(state), perPage)
	raw, _, err := read(ctx, func(ctx context.Context, _ int) ([]githubPullPayload, int, error) {
		var list []githubPullPayload
		err := githubGet(ctx, tok, path, &list)
		return list, 0, err
	}, 1)
	if err != nil {
		return nil, err
	}
	out := make([]githubPull, 0, len(raw))
	for _, p := range raw {
		out = append(out, p.toPull(fullName))
	}
	return out, nil
}

// pullView resolves the caller's repository index using the same view as
// githubRepos (HIP-0527 §2: an audited /v1/iam/assume SuperAdmin carries
// orgAdmin(ctx) == true; an un-assumed SuperAdmin does not).
func pullView(ctx context.Context, s *cloud.Service[state], org string) (*indexed, bool, error) {
	return view(ctx, s, org, factsOf(ctx).user, orgAdmin(ctx))
}

func lookupPullRepo(ctx context.Context, s *cloud.Service[state], org, owner, name string) (r githubRepo, found, personal bool, err error) {
	v, personal, err := pullView(ctx, s, org)
	if err != nil {
		return githubRepo{}, false, false, err
	}
	want := strings.ToLower(owner + "/" + name)
	for _, item := range v.repos {
		if strings.ToLower(item.FullName) == want {
			return item, true, personal, nil
		}
	}
	return githubRepo{}, false, personal, nil
}

// pullWriteTarget enforces repository access + org-admin gating and resolves the
// credential for a pull request write.
//
// When the caller has connected their personal GitHub account, the write runs
// with their own token (GitHub enforces their repository permissions) against
// their connected set (404 if ungranted). Otherwise, acting through the org's
// Hanzo Platform GitHub App installation requires orgAdmin (including audited
// /v1/iam/assume support sessions per HIP-0527 §2; 403 before repo lookup so
// non-admins cannot probe org repo existence) and the repository must belong to
// the org's connected set (404 if ungranted).
func (o ops) pullWriteTarget(ctx context.Context, org, owner, name, forbiddenMsg string) (githubRepo, string, bool, error) {
	r, found, personal, err := lookupPullRepo(ctx, o.s, org, owner, name)
	if err != nil {
		return githubRepo{}, "", false, err
	}
	if !personal {
		if !orgAdmin(ctx) {
			return githubRepo{}, "", false, zip.ErrForbidden(forbiddenMsg)
		}
		if !found {
			return githubRepo{}, "", false, zip.ErrNotFound("repository not found")
		}
		ro, _, _ := splitFullName(r.FullName)
		tok, err := githubTokenFor(ctx, org, ro)
		if err != nil {
			return githubRepo{}, "", false, err
		}
		return r, tok, false, nil
	}
	if !found {
		return githubRepo{}, "", true, zip.ErrNotFound("repository not found")
	}
	tok, _, ok, err := personToken(ctx, o.s, org, factsOf(ctx).user)
	if err != nil {
		return githubRepo{}, "", true, err
	}
	if !ok {
		return githubRepo{}, "", true, zip.ErrNotFound("repository not found")
	}
	return r, tok, true, nil
}

func (o ops) mapPullWriteError(ctx context.Context, org string, personal bool, action string, code int, raw []byte, conflictFallback string) error {
	switch code {
	case http.StatusUnauthorized:
		if personal {
			forgetPerson(ctx, o.s, org, factsOf(ctx).user)
			return zip.Errorf(http.StatusUnauthorized, "github: personal GitHub token expired or revoked")
		}
		return zip.Errorf(http.StatusBadGateway, "github: %s: 401 %s", action, truncateBody(raw))
	case http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity:
		return zip.ErrConflict("github: " + githubErrorMessage(raw, conflictFallback))
	case http.StatusNotFound:
		return zip.ErrNotFound("github: " + githubErrorMessage(raw, "pull request not found"))
	case http.StatusForbidden:
		return zip.ErrForbidden("github: " + githubErrorMessage(raw, "forbidden"))
	default:
		return zip.Errorf(http.StatusBadGateway, "github: %s: %d %s", action, code, truncateBody(raw))
	}
}

func githubErrorMessage(raw []byte, fallback string) string {
	var body struct {
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &body) == nil {
		var detail string
		for _, e := range body.Errors {
			if m := strings.TrimSpace(e.Message); m != "" {
				detail = m
				break
			}
		}
		msg := strings.TrimSpace(body.Message)
		switch {
		case msg != "" && detail != "" && !strings.Contains(msg, detail):
			return msg + ": " + detail
		case detail != "":
			return detail
		case msg != "":
			return msg
		}
	}
	return fallback
}

// recordPullWrite keeps the Hanzo actor behind a PR write that GitHub may
// attribute to the App bot. Best-effort: the write already landed on GitHub.
func recordPullWrite(ctx context.Context, s *cloud.Service[state], org, action, repo string, number int) {
	if s == nil {
		return
	}
	user := factsOf(ctx).user
	id := repo + "#" + strconv.Itoa(number)
	if s.State.audit == nil {
		s.Log.Info("github pull: written", "org", org, "user", user, "action", action, "pull", id)
		return
	}
	if _, err := s.State.audit.Append(ctx, audit.Record{
		Actor:    audit.Actor{Org: org, Sub: user},
		Action:   action,
		Resource: audit.Resource{Type: "github_pull", ID: id},
		Auth:     audit.AuthContext{Method: "http"},
		Outcome:  audit.Outcome{Result: "success", Status: http.StatusOK},
	}); err != nil {
		s.Log.Warn("github pull: audit write failed", "org", org, "action", action, "pull", id, "err", err)
	}
}

// mirrorGitHubPull best-effort upserts one pull request into the org's native
// task store (Kind:"pr", Source:"git") so the PRs tab stays in sync across
// outbound API writes and inbound pull_request webhooks.
func mirrorGitHubPull(ctx context.Context, s *cloud.Service[state], org, repo, fullName string, pr githubPull) {
	if pr.Number <= 0 || strings.TrimSpace(fullName) == "" {
		return
	}
	state := "open"
	if pr.State == "closed" || pr.State == "merged" {
		state = "closed"
	}
	_, err := cloud.UpsertIssue(cloud.For(ctx, org), cloud.IssueUpsert{
		Org:         org,
		ProjectKey:  githubTodoProjectKey,
		ProjectName: githubTodoProjectName,
		Repo:        repo,
		ExtRef:      fmt.Sprintf("github:%s#%d", strings.TrimSpace(fullName), pr.Number),
		Kind:        "pr",
		Source:      "git",
		Title:       pr.Title,
		Description: pr.Body,
		State:       state,
		Assignee:    pr.Author,
	})
	if err != nil && !errors.Is(err, cloud.ErrNoPeer) && !errors.Is(err, cloud.ErrIssueSinkUnavailable) && s != nil {
		s.Log.Warn("github pull: mirror upsert failed", "org", org, "repo", fullName, "number", pr.Number, "err", err)
	}
}
