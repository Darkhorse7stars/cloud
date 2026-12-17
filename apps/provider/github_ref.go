package provider

// github_ref.go answers whether a ref of a GitHub repository is one its
// maintainers publish from, and which commit it names.
//
// A build that is handed a credential runs the Dockerfile at the ref it was
// asked for, so the ref decides whose code holds the credential. The default
// branch and a protected branch are written by the repository's own
// maintainers; a pull request's ref, an unprotected branch and a commit only a
// fork holds are written by whoever opened them. A tag is written by anyone who
// may push, so a tag is judged by the commit it names: trusted when one of those
// branches contains it. The answer is GitHub's, read with the App's own
// installation on the repository, so it is the same for every caller and nothing
// a caller says moves it.
//
// The answer names the commit the ref resolved to when it was asked. A ref is a
// name that moves; a build that trusts it builds that commit, so a branch pushed
// or a tag moved after the answer changes nothing the build runs.

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// maxProtected bounds how many protected branches a commit is looked for on. A
// repository publishes from a handful; the bound keeps one question from
// becoming a hundred GitHub calls.
const maxProtected = 10

// maxPeel bounds how many annotated tags are peeled to reach a commit: a tag of
// a tag is legal git, an unbounded chain of them is a loop of GitHub calls.
const maxPeel = 4

// fullSHA is a whole commit id. An abbreviated one names nothing GitHub can
// compare, and a build refuses it before asking.
var fullSHA = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// refName is a ref as a build takes it: git's own shape, alnum-led so it can
// never read as a flag, with no "..".
var refName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`)

// exposeRef publishes the ref check on the internal plane. Mount calls it.
func exposeRef() {
	cloud.Plane().Post("/integrations/github/ref", planeGitHubRef,
		zip.WithOperationID(client.IntegrationsGitHubRef),
		zip.WithSummary("Whether a ref of a GitHub repository is one it publishes from"))
}

// planeGitHubRef answers whether ref is the repository's default branch, a
// protected branch, or a tag or a full commit one of those branches contains,
// and the commit it names. It reads with the App's installation on the
// repository, never the caller's.
func planeGitHubRef(ctx context.Context, in *client.GitHubRefIn) (*client.GitHubRef, error) {
	if cloud.Who(ctx).Org == "" {
		return nil, zip.ErrForbidden("github ref: no org on the call")
	}
	if in == nil || !ghName.MatchString(in.Owner) || !ghName.MatchString(in.Repo) || !refName.MatchString(in.Ref) || strings.Contains(in.Ref, "..") {
		return nil, zip.ErrBadRequest("github ref: owner, repo and a ref are required")
	}
	if !githubConfigured() {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "github ref: github integration is not configured on this deployment")
	}
	id, err := ghApp.installationOf(ctx, in.Owner, in.Repo)
	if err != nil {
		return nil, zip.ErrForbidden("github ref: " + err.Error())
	}
	tok, err := ghApp.installationToken(ctx, id)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "github ref: %v", err)
	}
	kind, commit, err := trustedRef(ctx, tok, in.Owner, in.Repo, in.Ref)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "github ref: %v", err)
	}
	if kind == "" || !fullSHA.MatchString(commit) {
		return &client.GitHubRef{}, nil
	}
	return &client.GitHubRef{Trusted: true, Kind: kind, Commit: strings.ToLower(commit)}, nil
}

// trustedRef names why ref is one owner/repo publishes from and the commit it
// names now, or "" when it is not. An error is GitHub not answering, which is
// never read as trusted.
//
// A bare name is judged the way buildkit resolves it: as refs/<name> first,
// then as a branch, then as a tag. So a name under pull/ — which resolves to a
// pull request — is refused outright, and a name that is a branch is judged as
// that branch even when a tag carries the same name.
func trustedRef(ctx context.Context, tok, owner, repo, ref string) (kind, commit string, err error) {
	base := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := githubGet(ctx, tok, base, &r); err != nil {
		return "", "", err
	}
	switch {
	case fullSHA.MatchString(ref):
		return contained(ctx, tok, base, r.DefaultBranch, strings.ToLower(ref))
	case strings.HasPrefix(ref, "refs/heads/"):
		kind, commit, _, err := branch(ctx, tok, base, r.DefaultBranch, strings.TrimPrefix(ref, "refs/heads/"))
		return kind, commit, err
	case strings.HasPrefix(ref, "refs/tags/"):
		return tagKind(ctx, tok, base, r.DefaultBranch, strings.TrimPrefix(ref, "refs/tags/"))
	case strings.HasPrefix(ref, "refs/"):
		return "", "", nil // refs/pull/* and every ref outside heads and tags
	}
	switch first, _, _ := strings.Cut(ref, "/"); first {
	case "pull", "heads", "tags", "remotes":
		return "", "", nil // a bare name buildkit would resolve as refs/<name>
	}
	kind, commit, found, err := branch(ctx, tok, base, r.DefaultBranch, ref)
	if err != nil || found {
		return kind, commit, err
	}
	return tagKind(ctx, tok, base, r.DefaultBranch, ref)
}

// branch reads one branch: found is whether it exists, kind is "default" or
// "protected" when it is one of those, and commit is its head.
func branch(ctx context.Context, tok, base, def, name string) (kind, commit string, found bool, err error) {
	var b struct {
		Protected bool `json:"protected"`
		Commit    struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	err = githubGet(ctx, tok, base+"/branches/"+segments(name), &b)
	switch {
	case statusOf(err) == http.StatusNotFound:
		return "", "", false, nil
	case err != nil:
		return "", "", false, err
	case !fullSHA.MatchString(b.Commit.SHA):
		return "", "", true, nil // a head GitHub did not name is no commit to build
	case name == def && def != "":
		return "default", b.Commit.SHA, true, nil
	case b.Protected:
		return "protected", b.Commit.SHA, true, nil
	}
	return "", "", true, nil
}

// tagKind is "tag" and the commit it names when the repository carries that tag
// and the default branch or a protected branch contains the commit. Anyone who
// may push may tag any commit, a fork's included, so the name proves nothing and
// the commit is judged as a commit is. An annotated tag is peeled to its commit.
func tagKind(ctx context.Context, tok, base, def, name string) (string, string, error) {
	var t struct {
		Object struct {
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"object"`
	}
	err := githubGet(ctx, tok, base+"/git/ref/tags/"+segments(name), &t)
	switch {
	case statusOf(err) == http.StatusNotFound:
		return "", "", nil
	case err != nil:
		return "", "", err
	}
	for i := 0; t.Object.Type == "tag" && i < maxPeel; i++ {
		if !fullSHA.MatchString(t.Object.SHA) {
			return "", "", nil
		}
		if err := githubGet(ctx, tok, base+"/git/tags/"+t.Object.SHA, &t); err != nil {
			if statusOf(err) == http.StatusNotFound {
				return "", "", nil
			}
			return "", "", err
		}
	}
	if t.Object.Type != "commit" || !fullSHA.MatchString(t.Object.SHA) {
		return "", "", nil
	}
	kind, commit, err := contained(ctx, tok, base, def, strings.ToLower(t.Object.SHA))
	if kind == "" || err != nil {
		return "", "", err
	}
	return "tag", commit, nil
}

// contained is "commit" and sha when sha is on the default branch or on one of
// the repository's protected branches, which a commit from a fork or a pull
// request is not until a maintainer merges it.
func contained(ctx context.Context, tok, base, def, sha string) (string, string, error) {
	branches := []string{def}
	var prot []struct {
		Name string `json:"name"`
	}
	if err := githubGet(ctx, tok, base+"/branches?protected=true&per_page="+strconv.Itoa(maxProtected), &prot); err != nil {
		return "", "", err
	}
	for _, p := range prot {
		if p.Name != def {
			branches = append(branches, p.Name)
		}
	}
	for _, b := range branches {
		if b == "" {
			continue
		}
		var c struct {
			Status string `json:"status"`
		}
		err := githubGet(ctx, tok, base+"/compare/"+segments(b)+"..."+sha, &c)
		switch {
		case statusOf(err) == http.StatusNotFound:
			continue
		case err != nil:
			return "", "", err
		case c.Status == "identical" || c.Status == "behind":
			return "commit", sha, nil
		}
	}
	return "", "", nil
}
