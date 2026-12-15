package git

// home_rpc.go — internal plane op that moves a repository held in git's own
// store into the caller org's platform-made code workspace on the forge.
//
// When a non-estate org pushed code directly to Hanzo Git
// (/v1/git/<org>/<repo>.git or POST /v1/git/repos/<repo>/push), the repository
// sits in git's own store while coding runs resolve against the org's made
// workspace on the forge. On a coding miss in a made workspace, apps/coding
// asks git over the plane to home that repository once so subsequent runs
// clone, branch, propose and publish from the forge natively.

import (
	"cmp"
	"context"
	"strings"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// exposeHome publishes GitHome on the internal plane. Called from Mount.
func exposeHome() {
	cloud.Plane().Post("/git/home", planeHome,
		zip.WithOperationID(client.GitHome),
		zip.WithSummary("Move a native repository into the caller org's made forge workspace"))
}

// planeHome moves a repository held in git's own store into the caller org's
// made workspace on the forge. Estate namespaces are refused here (those
// require an org admin on POST /v1/git/repos/:name/home); only platform-made
// workspaces are eligible, and a repository already linked to that workspace is
// returned idempotently so concurrent runs do not race.
func planeHome(ctx context.Context, in *client.HomeIn) (*client.HomeOut, error) {
	who := cloud.Who(ctx)
	if who.Org == "" {
		return nil, zip.ErrForbidden("git home: org required")
	}
	if _, err := forge.Owner(who.Org); err == nil {
		return nil, zip.ErrForbidden("git home: estate namespaces require an org admin")
	}
	s := mounted.Load()
	if s == nil {
		return nil, zip.Errorf(503, "git not mounted")
	}
	ws, err := madeWorkspace(who.Org, false)
	if err != nil {
		return nil, zip.Errorf(502, "git home: read workspace: %v", err)
	}
	if !ws.Made || ws.Owner == "" {
		return nil, zip.ErrConflict("git home: org has no made workspace")
	}
	name := normalizeName(in.Repo)
	if name == "" || !nameRE.MatchString(name) {
		return nil, zip.ErrBadRequest("invalid repo name")
	}
	store, err := storeFor(s, who.Org)
	if err != nil {
		return nil, internalErr(err)
	}
	r, err := store.Get(ctx, who.Org, who.Project, name)
	if err != nil {
		return nil, zip.ErrNotFound("repo not found")
	}
	if r.Origin != "" {
		if k, ok := linkOf(r); ok && k.Provider == "forge" && strings.EqualFold(k.Owner, ws.Owner) {
			return &client.HomeOut{
				Repo:     k.Name,
				Branch:   cmp.Or(r.DefaultBranch, defaultBranchName),
				CloneURL: k.CloneURL,
			}, nil
		}
		return nil, zip.ErrConflict("this repository is linked to " + r.Origin)
	}
	moved, branch, err := coreHome(s, ctx, who.Org, who.Project, name, who.User)
	if err != nil {
		return nil, err
	}
	return &client.HomeOut{
		Repo:     moved.Name,
		Branch:   branch,
		CloneURL: moved.Origin,
	}, nil
}
