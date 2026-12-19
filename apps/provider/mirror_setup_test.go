package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
)

func TestMirrorSetupBothGitHubAndGitLab(t *testing.T) {
	rw, app := withRepoWriteHub(t)
	gitlabConfiguredEnv(t)
	t.Setenv(gitSyncSecretEnv, "mirror-sync-secret")
	gl := newGitLabWriteMock(t)
	gl.groups["hanzoai"] = gitlabGroupPayload{ID: 801, FullPath: "hanzoai"}

	// Connect alice's GitHub + acme's GitLab.
	connectAs(t, app, "acme", "alice", "octo-alice")
	connectGitLab(t, app, "acme")

	var mirrored []*client.MirrorIn
	prevMirror := linkGitMirror
	linkGitMirror = func(_ context.Context, in *client.MirrorIn) (*client.Mirrored, error) {
		cp := *in
		mirrored = append(mirrored, &cp)
		return &client.Mirrored{Repo: in.Repo}, nil
	}
	t.Cleanup(func() { linkGitMirror = prevMirror })

	ghPrivate := true
	res := asPerson(t, app, http.MethodPost, "/v1/provider/mirrors/setup", "acme", "alice", false, map[string]any{
		"repo":        "hanzoai/cloud",
		"description": "Hanzo Cloud",
		"private":     false,
		"github": map[string]any{
			"enabled": true,
			"owner":   "hanzoai",
			"private": ghPrivate,
		},
		"gitlab": map[string]any{
			"enabled":      true,
			"group":        "hanzoai",
			"sync_webhook": true,
		},
	})
	if res.Code != http.StatusOK {
		t.Fatalf("both-enabled mirror setup want 200, got %d (%s)", res.Code, res.Body)
	}
	var out mirrorSetupOut
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Repo != "cloud" {
		t.Fatalf("repo = %q, want cloud", out.Repo)
	}
	if out.GitHub == nil || !out.GitHub.OK || out.GitHub.FullName != "hanzoai/cloud" ||
		out.GitHub.CloneURL != "https://github.com/hanzoai/cloud.git" || !out.GitHub.Private || !out.GitHub.Linked || out.GitHub.Error != "" {
		t.Fatalf("unexpected github result: %+v", out.GitHub)
	}
	if out.GitLab == nil || !out.GitLab.OK || out.GitLab.FullName != "hanzoai/cloud" ||
		out.GitLab.CloneURL != "https://gitlab.com/hanzoai/cloud.git" || out.GitLab.Private || !out.GitLab.Linked || !out.GitLab.WebhookConfigured || out.GitLab.Error != "" {
		t.Fatalf("unexpected gitlab result: %+v", out.GitLab)
	}
	if rw.lastCreateEp != "/orgs/hanzoai/repos" {
		t.Fatalf("github create endpoint = %q, want /orgs/hanzoai/repos", rw.lastCreateEp)
	}
	if len(mirrored) != 2 || mirrored[0].Repo != "cloud" || mirrored[1].Repo != "cloud" {
		t.Fatalf("expected 2 mirror links for repo=cloud, got %+v", mirrored)
	}
}

func TestMirrorSetupGitHubOnlyAndGitLabOnly(t *testing.T) {
	_, app := withRepoWriteHub(t)
	gitlabConfiguredEnv(t)
	t.Setenv(gitSyncSecretEnv, "")
	t.Setenv(syncSecretEnv, "")
	_ = newGitLabWriteMock(t)

	connectAs(t, app, "acme", "alice", "octo-alice")
	connectGitLab(t, app, "acme")

	prevMirror := linkGitMirror
	linkGitMirror = func(_ context.Context, in *client.MirrorIn) (*client.Mirrored, error) {
		return &client.Mirrored{Repo: in.Repo}, nil
	}
	t.Cleanup(func() { linkGitMirror = prevMirror })

	// GitHub-only with custom target name.
	resGH := asPerson(t, app, http.MethodPost, "/v1/provider/mirrors/setup", "acme", "alice", false, map[string]any{
		"repo":   "engine",
		"github": map[string]any{"enabled": true, "name": "engine-mirror"},
		"gitlab": map[string]any{"enabled": false},
	})
	if resGH.Code != http.StatusOK {
		t.Fatalf("github-only want 200, got %d (%s)", resGH.Code, resGH.Body)
	}
	var outGH mirrorSetupOut
	_ = json.Unmarshal(resGH.Body, &outGH)
	if outGH.GitHub == nil || !outGH.GitHub.OK || outGH.GitHub.FullName != "octo-alice/engine-mirror" || !outGH.GitHub.Linked {
		t.Fatalf("github-only result = %+v", outGH.GitHub)
	}
	if outGH.GitLab != nil {
		t.Fatalf("github-only must omit gitlab result, got %+v", outGH.GitLab)
	}

	// GitLab-only with custom target name.
	resGL := asPerson(t, app, http.MethodPost, "/v1/provider/mirrors/setup", "acme", "alice", false, map[string]any{
		"repo":   "engine",
		"gitlab": map[string]any{"enabled": true, "name": "engine-gl", "sync_webhook": true},
	})
	if resGL.Code != http.StatusOK {
		t.Fatalf("gitlab-only want 200, got %d (%s)", resGL.Code, resGL.Body)
	}
	var outGL mirrorSetupOut
	_ = json.Unmarshal(resGL.Body, &outGL)
	if outGL.GitHub != nil {
		t.Fatalf("gitlab-only must omit github result, got %+v", outGL.GitHub)
	}
	if outGL.GitLab == nil || !outGL.GitLab.OK || outGL.GitLab.FullName != "acme-dev/engine-gl" || !outGL.GitLab.Linked || !outGL.GitLab.WebhookConfigured {
		t.Fatalf("gitlab-only result = %+v", outGL.GitLab)
	}
}

func TestMirrorSetupPartialFailurePreservesSuccess(t *testing.T) {
	_, app := withRepoWriteHub(t)
	gitlabConfiguredEnv(t)
	_ = newGitLabWriteMock(t)

	// Connect ONLY GitHub (GitLab is intentionally NOT connected).
	connectAs(t, app, "acme", "alice", "octo-alice")

	var mirrored []*client.MirrorIn
	prevMirror := linkGitMirror
	linkGitMirror = func(_ context.Context, in *client.MirrorIn) (*client.Mirrored, error) {
		cp := *in
		mirrored = append(mirrored, &cp)
		return &client.Mirrored{Repo: in.Repo}, nil
	}
	t.Cleanup(func() { linkGitMirror = prevMirror })

	res := asPerson(t, app, http.MethodPost, "/v1/provider/mirrors/setup", "acme", "alice", false, map[string]any{
		"repo":   "widget",
		"github": map[string]any{"enabled": true},
		"gitlab": map[string]any{"enabled": true, "group": "hanzoai"},
	})
	if res.Code != http.StatusOK {
		t.Fatalf("partial success want 200, got %d (%s)", res.Code, res.Body)
	}
	var out mirrorSetupOut
	_ = json.Unmarshal(res.Body, &out)
	if out.GitHub == nil || !out.GitHub.OK || !out.GitHub.Linked || out.GitHub.FullName != "octo-alice/widget" {
		t.Fatalf("github should succeed and link: %+v", out.GitHub)
	}
	if out.GitLab == nil || out.GitLab.OK || !strings.Contains(out.GitLab.Error, "/v1/provider/gitlab/connect") {
		t.Fatalf("gitlab should report actionable connect error: %+v", out.GitLab)
	}
	if len(mirrored) != 1 || mirrored[0].URL != "https://github.com/octo-alice/widget.git" {
		t.Fatalf("expected GitHub mirror link preserved, got %+v", mirrored)
	}
}

func TestMirrorSetupValidationAndAuth(t *testing.T) {
	_, app := withRepoWriteHub(t)

	// Unauthenticated → 401.
	if r := req(t, app, http.MethodPost, "/v1/provider/mirrors/setup", "", map[string]any{
		"repo":   "cloud",
		"github": map[string]any{"enabled": true},
	}); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated want 401, got %d (%s)", r.Code, r.Body)
	}

	// Neither provider enabled → 400.
	if r := asPerson(t, app, http.MethodPost, "/v1/provider/mirrors/setup", "acme", "alice", false, map[string]any{
		"repo": "cloud",
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("neither enabled (nil) want 400, got %d (%s)", r.Code, r.Body)
	}
	if r := asPerson(t, app, http.MethodPost, "/v1/provider/mirrors/setup", "acme", "alice", false, map[string]any{
		"repo":   "cloud",
		"github": map[string]any{"enabled": false},
		"gitlab": map[string]any{"enabled": false},
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("neither enabled (false) want 400, got %d (%s)", r.Code, r.Body)
	}

	// Invalid repo names → 400.
	for _, bad := range []string{"", "../evil", "a/b/c", "/repo", "owner/"} {
		if r := asPerson(t, app, http.MethodPost, "/v1/provider/mirrors/setup", "acme", "alice", false, map[string]any{
			"repo":   bad,
			"github": map[string]any{"enabled": true},
		}); r.Code != http.StatusBadRequest {
			t.Fatalf("repo=%q want 400, got %d (%s)", bad, r.Code, r.Body)
		}
	}
}
