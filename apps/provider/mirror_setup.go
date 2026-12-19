package provider

// mirror_setup.go provides the single unified endpoint (POST /v1/provider/mirrors/setup)
// for creating and linking GitHub and/or GitLab mirrors for any Hanzo Factory
// repository in one call, reporting per-provider outcomes so partial success
// (for example GitHub linked while GitLab still needs OAuth connect) is preserved.

import (
	"cmp"
	"context"
	"strings"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// mirrorTargetSpec configures one outbound mirror provider target (GitHub or GitLab).
type mirrorTargetSpec struct {
	// Enabled activates creation and outbound mirror linking for this provider.
	Enabled bool `json:"enabled"`
	// Owner is the target GitHub organization login. Omit to create under the
	// caller's connected personal GitHub account.
	Owner string `json:"owner,omitempty"`
	// Group is the target GitLab group or subgroup path. Omit to create under
	// the connected GitLab user's personal namespace.
	Group string `json:"group,omitempty"`
	// Name overrides the repository or project name on this provider; defaults
	// to the Factory repository name.
	Name string `json:"name,omitempty"`
	// Private overrides the top-level private visibility flag for this provider
	// when explicitly supplied.
	Private *bool `json:"private,omitempty"`
	// SyncWebhook registers an event-driven GitLab push/tag webhook back to
	// https://git.hanzo.ai/v1/sync when true.
	SyncWebhook bool `json:"sync_webhook,omitempty"`
}

// mirrorSetupReq requests one-click creation and linking of GitHub and/or GitLab
// mirrors for a Hanzo Factory repository.
type mirrorSetupReq struct {
	// Repo is the Factory repository name, either bare ("cloud") or
	// owner-qualified ("hanzoai/cloud"). Required.
	Repo string `json:"repo"`
	// Description is an optional short description applied to created targets.
	Description string `json:"description,omitempty"`
	// Private sets the default visibility for created targets (false = public).
	Private bool `json:"private,omitempty"`
	// GitHub configures the GitHub mirror target when enabled is true.
	GitHub *mirrorTargetSpec `json:"github,omitempty"`
	// GitLab configures the GitLab mirror target when enabled is true.
	GitLab *mirrorTargetSpec `json:"gitlab,omitempty"`
}

// mirrorTargetResult is the per-provider outcome of mirror setup.
type mirrorTargetResult struct {
	// OK reports whether the target repository or project was created or
	// resolved idempotently on the provider.
	OK bool `json:"ok"`
	// ID is the numeric provider project identifier when reported (GitLab).
	ID int64 `json:"id,omitempty"`
	// FullName is the target's "owner/repo" or "group/project" path.
	FullName string `json:"full_name,omitempty"`
	// HTMLURL is the target repository or project page URL.
	HTMLURL string `json:"html_url,omitempty"`
	// CloneURL is the HTTPS git remote URL registered as an outbound mirror.
	CloneURL string `json:"clone_url,omitempty"`
	// DefaultBranch is the target's default branch.
	DefaultBranch string `json:"default_branch,omitempty"`
	// Private is the target's effective visibility flag.
	Private bool `json:"private,omitempty"`
	// Existing reports that the target already existed and was reused idempotently.
	Existing bool `json:"existing,omitempty"`
	// Linked reports whether the target's clone URL was registered as an
	// outbound mirror on the Factory repository.
	Linked bool `json:"linked,omitempty"`
	// WebhookConfigured reports whether the event-driven sync webhook back to
	// Factory is configured (GitLab).
	WebhookConfigured bool `json:"webhook_configured,omitempty"`
	// Error carries an actionable error message when OK is false.
	Error string `json:"error,omitempty"`
}

// mirrorSetupOut reports the structured per-provider results of unified mirror setup.
type mirrorSetupOut struct {
	// Repo is the normalized Factory repository name linked to the mirrors.
	Repo string `json:"repo"`
	// GitHub is the GitHub mirror outcome when github.enabled was true.
	GitHub *mirrorTargetResult `json:"github,omitempty"`
	// GitLab is the GitLab mirror outcome when gitlab.enabled was true.
	GitLab *mirrorTargetResult `json:"gitlab,omitempty"`
}

// mirrorSetup creates (or idempotently resolves) and links GitHub and/or GitLab
// outbound mirrors for a Hanzo Factory repository in one call.
//
// At least one of github.enabled or gitlab.enabled must be true. Each enabled
// provider is invoked independently with link_repo set to the Factory
// repository, and per-provider outcomes are returned so partial success (for
// example GitHub created and linked while GitLab requires OAuth connect) is
// clearly reported without losing the successful mirror.
//
// Example: {"repo":"hanzoai/cloud","description":"Hanzo Cloud","private":false,"github":{"enabled":true,"owner":"hanzoai"},"gitlab":{"enabled":true,"group":"hanzoai","sync_webhook":true}}
// Response: {"repo":"cloud","github":{"ok":true,"full_name":"hanzoai/cloud","html_url":"https://github.com/hanzoai/cloud","clone_url":"https://github.com/hanzoai/cloud.git","default_branch":"main","linked":true},"gitlab":{"ok":true,"id":12345,"full_name":"hanzoai/cloud","html_url":"https://gitlab.com/hanzoai/cloud","clone_url":"https://gitlab.com/hanzoai/cloud.git","default_branch":"main","linked":true,"webhook_configured":true}}
func (o ops) mirrorSetup(ctx context.Context, in *mirrorSetupReq) (*mirrorSetupOut, error) {
	if _, err := principal.Acting(ctx); err != nil {
		return nil, err
	}
	_, repoName, ok := parseFactoryRepo(in.Repo)
	if !ok {
		return nil, zip.ErrBadRequest("repo must be a valid Factory repository name")
	}
	wantGH := in.GitHub != nil && in.GitHub.Enabled
	wantGL := in.GitLab != nil && in.GitLab.Enabled
	if !wantGH && !wantGL {
		return nil, zip.ErrBadRequest("at least one mirror target (github or gitlab) must be enabled")
	}

	out := &mirrorSetupOut{Repo: repoName}

	if wantGH {
		priv := in.Private
		if in.GitHub.Private != nil {
			priv = *in.GitHub.Private
		}
		targetName := cmp.Or(strings.TrimSpace(in.GitHub.Name), repoName)
		ghOut, ghErr := o.githubCreateRepo(ctx, &githubCreateRepoReq{
			Name:        targetName,
			Description: in.Description,
			Private:     priv,
			Org:         strings.TrimSpace(in.GitHub.Owner),
			LinkRepo:    repoName,
		})
		if ghErr != nil {
			out.GitHub = &mirrorTargetResult{OK: false, Error: mirrorErrMessage(ghErr)}
		} else {
			out.GitHub = &mirrorTargetResult{
				OK:            true,
				FullName:      ghOut.FullName,
				HTMLURL:       ghOut.HTMLURL,
				CloneURL:      ghOut.CloneURL,
				DefaultBranch: ghOut.DefaultBranch,
				Private:       ghOut.Private,
				Existing:      ghOut.Existing,
				Linked:        ghOut.Linked,
			}
		}
	}

	if wantGL {
		priv := in.Private
		if in.GitLab.Private != nil {
			priv = *in.GitLab.Private
		}
		targetName := cmp.Or(strings.TrimSpace(in.GitLab.Name), repoName)
		glOut, glErr := o.gitlabCreateProject(ctx, &gitlabCreateProjectReq{
			Name:        targetName,
			Description: in.Description,
			Private:     priv,
			Group:       strings.TrimSpace(in.GitLab.Group),
			LinkRepo:    repoName,
			SyncWebhook: in.GitLab.SyncWebhook,
		})
		if glErr != nil {
			out.GitLab = &mirrorTargetResult{OK: false, Error: mirrorErrMessage(glErr)}
		} else {
			out.GitLab = &mirrorTargetResult{
				OK:                true,
				ID:                glOut.ID,
				FullName:          glOut.FullName,
				HTMLURL:           glOut.HTMLURL,
				CloneURL:          glOut.CloneURL,
				DefaultBranch:     glOut.DefaultBranch,
				Private:           glOut.Private,
				Existing:          glOut.Existing,
				Linked:            glOut.Linked,
				WebhookConfigured: glOut.WebhookConfigured,
			}
		}
	}

	return out, nil
}

func mirrorErrMessage(err error) string {
	if he, ok := httpErr(err); ok && strings.TrimSpace(he.Msg) != "" {
		return he.Msg
	}
	return err.Error()
}
