package provider

// github_grant.go mints the one credential this process hands out: a token that
// reaches ONE repository, so a coding run can clone it, push its branch and
// propose it on GitHub, where the repository lives.
//
// The App key never leaves. What leaves is scoped three ways, and each is
// GitHub's to enforce rather than ours: the installation is one the caller's
// org connected, the token names one repository, and it carries two
// permissions. The caller revokes it when its run ends; GitHub expires it
// within the hour if nothing does.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// grantPerms is everything a run's token may do: write the branch, and open the
// pull request that proposes it. Not workflows, so a run cannot change the CI
// that would judge it; not administration, so it cannot lift a branch rule.
var grantPerms = map[string]string{"contents": "write", "pull_requests": "write"}

// readPerms is a plan run's token: it reads the repository's contents and can
// write nothing, not a branch and not a pull request.
var readPerms = map[string]string{"contents": "read"}

// permsFor is the permission set a mint asks for.
func permsFor(read bool) map[string]string {
	if read {
		return readPerms
	}
	return grantPerms
}

// ghName is GitHub's shape for an account or repository name. The owner is
// compared and the repository travels in a JSON body, so this refuses garbage
// early rather than guarding a path.
var ghName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// ghRepo is the shape of a repository name, which unlike an account's may begin
// with one dot (.github, .profile) but is never "." or "..", so the name cannot
// stand for a directory.
var ghRepo = regexp.MustCompile(`^(?:[A-Za-z0-9][A-Za-z0-9._-]{0,99}|\.[A-Za-z0-9_-][A-Za-z0-9._-]{0,98})$`)

// exposeGrant publishes the mint on the internal plane. Mount calls it.
func exposeGrant() {
	cloud.Plane().Post("/integrations/github/grant", planeGitHubGrant,
		zip.WithOperationID(client.IntegrationsGitHubGrant),
		zip.WithSummary("Mint a GitHub token for one repository of an account the org connected"))
}

// planeGitHubGrant mints for the CALLER'S OWN org, read from the peer context
// and never from an argument: the org decides which installations exist to mint
// on, so an org a caller could name is another tenant's repositories.
//
// The repository is resolved to where it lives NOW before anything is minted,
// and the answer names it. A transferred repository keeps answering at its old
// name through a redirect, but an installation token names repositories of its
// own account, so a token asked for at the old name reaches nothing.
func planeGitHubGrant(ctx context.Context, in *client.GitHubGrantIn) (*client.GitHubGrant, error) {
	org := cloud.Who(ctx).Org
	if org == "" {
		return nil, zip.ErrForbidden("github grant: no org on the call")
	}
	if in == nil || !ghName.MatchString(in.Owner) || !ghRepo.MatchString(in.Repo) {
		return nil, zip.ErrBadRequest("github grant: owner and repo are required")
	}
	if mounted == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "github grant: integrations is not serving")
	}
	owner, repo, _, conn, err := canonicalConn(ctx, org, in.Owner, in.Repo)
	if err != nil {
		return nil, zip.ErrForbidden(err.Error())
	}
	if strings.TrimSpace(conn.ExternalID) == "" {
		conn, err = githubConnection(org, owner)
		if err != nil {
			return nil, zip.ErrForbidden(err.Error())
		}
	}
	id, err := strconv.ParseInt(strings.TrimSpace(conn.ExternalID), 10, 64)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "github grant: invalid installation id")
	}
	tok, err := ghApp.grant(ctx, id, owner, repo, permsFor(in.Read))
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "%v", err)
	}
	return &client.GitHubGrant{Token: tok, Owner: owner, Repo: repo}, nil
}

// canonical is where owner/repo lives now, as GitHub names it, and its default
// branch: a transferred or renamed repository answers its old name with a
// redirect to its id, and the repository there carries its full name.
//
// It is asked with the org's own installations, the named owner's first, until
// one can see it: a private repository answers only to the installation that
// holds it, which after a transfer is not the one its old name suggests.
func canonical(ctx context.Context, org, owner, repo string) (string, string, string, error) {
	o, n, branch, _, err := canonicalConn(ctx, org, owner, repo)
	return o, n, branch, err
}

func canonicalConn(ctx context.Context, org, owner, repo string) (string, string, string, Connection, error) {
	conns := Connections(org, "github")
	if len(conns) == 0 {
		return "", "", "", Connection{}, fmt.Errorf("github grant: org %q has no GitHub App installation connected for %s/%s", org, owner, repo)
	}
	sort.SliceStable(conns, func(i, j int) bool {
		return strings.EqualFold(conns[i].Label, owner) && !strings.EqualFold(conns[j].Label, owner)
	})
	u := strings.TrimRight(githubAPIBase, "/") + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	// why records what each installation answered, so a refusal names its cause:
	// an installation that cannot mint a token at all (the App's key or id on
	// this host, or a stale installation id) is a different fix from one that
	// cannot see the repository (hanzo-inc/cloud#1232).
	var why []string
	for _, conn := range conns {
		label := strings.TrimSpace(conn.Label)
		id, err := strconv.ParseInt(strings.TrimSpace(conn.ExternalID), 10, 64)
		if err != nil {
			why = append(why, fmt.Sprintf("%s: installation id %q is not a number", label, conn.ExternalID))
			continue
		}
		tok, err := ghApp.installationToken(ctx, id)
		if err != nil {
			why = append(why, fmt.Sprintf("%s (installation %d): no installation token: %v", label, id, err))
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", "", "", Connection{}, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, err := githubHTTP.Do(req) // follows the redirect, and keeps the header on the same host
		if err != nil {
			why = append(why, fmt.Sprintf("%s (installation %d): GitHub unreachable: %v", label, id, err))
			continue
		}
		var r struct {
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		}
		ok := resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r) == nil
		_ = resp.Body.Close()
		if o, n, found := strings.Cut(r.FullName, "/"); ok && found && ghName.MatchString(o) && ghRepo.MatchString(n) {
			return o, n, r.DefaultBranch, conn, nil
		}
		why = append(why, fmt.Sprintf("%s (installation %d): GitHub answered HTTP %d for the repository", label, id, resp.StatusCode))
	}
	names := make([]string, 0, len(conns))
	for _, c := range conns {
		if s := strings.TrimSpace(c.Label); s != "" {
			names = append(names, s)
		}
	}
	if len(names) > 0 {
		return "", "", "", Connection{}, fmt.Errorf("github grant: none of org %q's connected GitHub installations (%s) can access %s/%s; install the GitHub App on %q (%s)", org, strings.Join(names, ", "), owner, repo, owner, strings.Join(why, "; "))
	}
	return "", "", "", Connection{}, fmt.Errorf("github grant: none of this org's GitHub connections can see %s/%s (%s)", owner, repo, strings.Join(why, "; "))
}

// grant mints a token for owner/repo on installation id, carrying grantPerms.
//
// NEVER CACHED. installationToken shares one token across a burst; this one is
// a run's, and the run revokes it — a shared one would be revoked under its
// neighbours.
//
// GitHub's ANSWER is checked, not just its status. A connection resolved by the
// single-account fallback can be the wrong account, and a same-named repository
// there would come back as a token for somebody else's code. A token that does
// not reach exactly owner/repo with exactly grantPerms never leaves this process.
func (g *ghAppState) grant(ctx context.Context, id int64, owner, repo string, perms map[string]string) (string, error) {
	tr, err := g.transport()
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]any{"repositories": []string{repo}, "permissions": perms})
	if err != nil {
		return "", err
	}
	u := fmt.Sprintf("%s/app/installations/%d/access_tokens", strings.TrimRight(githubAPIBase, "/"), id)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: tr, Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("github grant: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated {
		return "", refused(owner, resp.StatusCode, b)
	}
	var out struct {
		Token        string            `json:"token"`
		Permissions  map[string]string `json:"permissions"`
		Repositories []struct {
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.Token == "" {
		return "", fmt.Errorf("github grant: no token in the answer")
	}
	if len(out.Repositories) != 1 || !strings.EqualFold(out.Repositories[0].FullName, owner+"/"+repo) {
		return "", fmt.Errorf("github grant: this org's GitHub connection does not reach %s/%s; connect %s", owner, repo, owner)
	}
	for p, level := range out.Permissions {
		if want, ok := perms[p]; (ok && level == want) || (p == "metadata" && level == "read") {
			continue // GitHub adds metadata:read to every token
		}
		return "", fmt.Errorf("github grant: GitHub answered %s:%s, which was not asked for", p, level)
	}
	for p, want := range perms {
		if out.Permissions[p] != want {
			return "", fmt.Errorf("github grant: GitHub did not grant %s:%s", p, want)
		}
	}
	return out.Token, nil
}

// refused turns GitHub's refusal into what a person does next. A 422 naming
// permissions is the App lacking one on the account, which is an owner's
// approval to give and never something to work around.
func refused(owner string, status int, body []byte) error {
	var e struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &e)
	if status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(e.Message), "permission") {
		return fmt.Errorf("github grant: the App lacks contents:write or pull_requests:write on %s; an owner of %s must approve them", owner, owner)
	}
	return fmt.Errorf("github grant: %d %s", status, truncateBody(body))
}
