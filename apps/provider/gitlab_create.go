package provider

// gitlab_create.go creates a new project on GitLab under either the connected
// GitLab user namespace (POST /api/v4/projects) or a GitLab group namespace
// (resolving namespace_id via GET /api/v4/groups/{group}), with idempotent 400
// recovery, optional outbound mirror linking back to a Hanzo Git repository,
// and optional event-driven sync webhook registration.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	gitSyncSecretEnv     = "GIT_SYNC_SECRET"
	syncSecretEnv        = "SYNC_SECRET"
	gitlabSyncWebhookURL = "https://git.hanzo.ai/v1/sync"
)

// gitlabCreateProjectReq describes the GitLab project to create.
type gitlabCreateProjectReq struct {
	// Name is the project slug and name to create on GitLab. Required.
	Name string `json:"name"`
	// Description is an optional short description shown on GitLab.
	Description string `json:"description,omitempty"`
	// Private creates a private project when true; defaults to false (public).
	Private bool `json:"private,omitempty"`
	// Group is an optional GitLab group or subgroup path (for example "hanzoai",
	// "luxfi", "zooai", or "zap-proto"). Omit to create in the connected user's
	// personal namespace.
	Group string `json:"group,omitempty"`
	// LinkRepo is an optional Hanzo Git repository name in the caller's org;
	// when set, the GitLab project's HTTPS clone URL is registered as an
	// outbound mirror target on that Hanzo Git repository.
	LinkRepo string `json:"link_repo,omitempty"`
	// LinkRepoCamel is an optional camelCase alias for link_repo.
	LinkRepoCamel string `json:"linkRepo,omitempty"`
	// SyncWebhook registers an idempotent GitLab push/tag webhook pointing to
	// https://git.hanzo.ai/v1/sync when true. Also enabled automatically when
	// link_repo is set and GIT_SYNC_SECRET (or SYNC_SECRET) is configured.
	SyncWebhook bool `json:"sync_webhook,omitempty"`
}

// gitlabCreateProjectOut is the GitLab project that was created or already existed.
type gitlabCreateProjectOut struct {
	// ID is the numeric GitLab project identifier.
	ID int64 `json:"id"`
	// FullName is the project's "namespace/project" path on GitLab (path_with_namespace).
	FullName string `json:"full_name"`
	// HTMLURL is the project's page on GitLab (web_url).
	HTMLURL string `json:"html_url"`
	// CloneURL is the project's HTTPS git remote (http_url_to_repo).
	CloneURL string `json:"clone_url"`
	// DefaultBranch is the project's default branch (for example "main").
	DefaultBranch string `json:"default_branch"`
	// Private is true when the project visibility is not "public".
	Private bool `json:"private"`
	// Existing reports that a project with this path already existed in the
	// target namespace and was returned idempotently rather than newly created.
	Existing bool `json:"existing"`
	// Linked reports whether the project's clone URL was registered as an
	// outbound mirror target on the requested Hanzo Git repository.
	Linked bool `json:"linked,omitempty"`
	// WebhookConfigured reports whether the event-driven sync webhook back to
	// Factory was verified or created on the GitLab project.
	WebhookConfigured bool `json:"webhook_configured,omitempty"`
}

type gitlabProjectPayload struct {
	ID                int64  `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
	WebURL            string `json:"web_url"`
	HTTPURLToRepo     string `json:"http_url_to_repo"`
	DefaultBranch     string `json:"default_branch"`
	Visibility        string `json:"visibility"`
}

type gitlabGroupPayload struct {
	ID       int64  `json:"id"`
	FullPath string `json:"full_path"`
}

type gitlabHookPayload struct {
	ID                    int64  `json:"id"`
	URL                   string `json:"url"`
	PushEvents            bool   `json:"push_events"`
	TagPushEvents         bool   `json:"tag_push_events"`
	EnableSSLVerification bool   `json:"enable_ssl_verification"`
}

// gitlabCreateProject creates a project on GitLab under the org's connected
// GitLab personal namespace (when group is omitted) or under a GitLab group
// (when group is set).
//
// The credential is read from the org's KMS-custodied GitLab OAuth token
// (/v1/provider/gitlab/connect) and is never echoed in responses or logs. If a
// project with the same path already exists in the target namespace (HTTP 400
// "has already been taken"), the existing project is fetched and returned
// idempotently with existing:true. When link_repo is set, the project's HTTPS
// clone URL is registered as an outbound mirror target on that Hanzo Git
// repository; when sync_webhook is true (or link_repo is set with a configured
// sync secret), a GitLab push/tag webhook to https://git.hanzo.ai/v1/sync is
// ensured idempotently.
//
// Example: {"name":"my-app","description":"Starter app","private":false,"group":"hanzoai","link_repo":"my-app","sync_webhook":true}
// Response: {"id":12345,"full_name":"hanzoai/my-app","html_url":"https://gitlab.com/hanzoai/my-app","clone_url":"https://gitlab.com/hanzoai/my-app.git","default_branch":"main","private":false,"existing":false,"linked":true,"webhook_configured":true}
func (o ops) gitlabCreateProject(ctx context.Context, in *gitlabCreateProjectReq) (*gitlabCreateProjectOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if !validRepoName(name) {
		return nil, zip.ErrBadRequest("name must be a valid GitLab project name")
	}
	group := strings.TrimSpace(in.Group)
	if group != "" && !validGitLabGroup(group) {
		return nil, zip.ErrBadRequest("group must be a valid GitLab group path")
	}
	rawLink := cmp.Or(strings.TrimSpace(in.LinkRepo), strings.TrimSpace(in.LinkRepoCamel))
	var linkRepo string
	if rawLink != "" {
		_, parsedRepo, ok := parseFactoryRepo(rawLink)
		if !ok {
			return nil, zip.ErrBadRequest("link_repo must be a valid repository name")
		}
		linkRepo = parsedRepo
	}

	s := o.s
	conns, err := s.State.store.ListFor(ctx, org, "gitlab")
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup: %v", err)
	}
	if len(conns) == 0 {
		if !gitlabConfigured() {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "gitlab integration is not configured on this deployment")
		}
		return nil, zip.Errorf(http.StatusPreconditionFailed,
			"Connect your GitLab account (/v1/provider/gitlab/connect) to create GitLab projects")
	}
	if !kmsReady(s) {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "%s", errCredentialStore)
	}
	tokBytes, err := tokenFor(s, ctx, org, "gitlab", accessSecret)
	tok := strings.TrimSpace(string(tokBytes))
	if err != nil || tok == "" {
		return nil, zip.Errorf(http.StatusPreconditionFailed,
			"Connect your GitLab account (/v1/provider/gitlab/connect) to create GitLab projects")
	}
	accountLabel := strings.TrimSpace(conns[0].AccountLabel)

	base := strings.TrimRight(gitlabBase, "/")
	var (
		namespaceID   int64
		groupFullPath string
	)
	if group != "" {
		gEndpoint := base + "/api/v4/groups/" + url.PathEscape(group)
		gcode, graw, gerr := gitlabCall(ctx, tok, http.MethodGet, gEndpoint, nil)
		if gerr != nil {
			return nil, gerr
		}
		if gcode == http.StatusNotFound {
			return nil, zip.Errorf(http.StatusNotFound, "gitlab group %q not found", group)
		}
		if gcode < 200 || gcode > 299 {
			return nil, gitlabAPIError(gcode, graw)
		}
		var grp gitlabGroupPayload
		if jerr := json.Unmarshal(graw, &grp); jerr != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "gitlab decode group: %v", jerr)
		}
		if grp.ID <= 0 {
			return nil, zip.Errorf(http.StatusBadGateway, "gitlab group %q returned no namespace id", group)
		}
		namespaceID = grp.ID
		groupFullPath = cmp.Or(strings.TrimSpace(grp.FullPath), group)
	}

	visibility := "public"
	if in.Private {
		visibility = "private"
	}
	reqBody := map[string]any{
		"name":       name,
		"path":       name,
		"visibility": visibility,
	}
	if desc := strings.TrimSpace(in.Description); desc != "" {
		reqBody["description"] = desc
	}
	if namespaceID > 0 {
		reqBody["namespace_id"] = namespaceID
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	createEndpoint := base + "/api/v4/projects"
	code, raw, err := gitlabCall(ctx, tok, http.MethodPost, createEndpoint, body)
	if err != nil {
		return nil, err
	}

	var (
		got      gitlabProjectPayload
		existing bool
	)
	switch {
	case code >= 200 && code <= 299:
		if jerr := json.Unmarshal(raw, &got); jerr != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "gitlab create project decode: %v", jerr)
		}
	case code == http.StatusBadRequest && isGitLabAlreadyTakenErr(raw):
		nsPath := groupFullPath
		if nsPath == "" {
			nsPath = accountLabel
		}
		if nsPath == "" {
			_, nsPath = gitlabAccount(ctx, tok)
		}
		if nsPath == "" {
			return nil, gitlabAPIError(code, raw)
		}
		fullPath := nsPath + "/" + name
		getEndpoint := base + "/api/v4/projects/" + url.PathEscape(fullPath)
		gcode, graw, gerr := gitlabCall(ctx, tok, http.MethodGet, getEndpoint, nil)
		if gerr != nil {
			return nil, gerr
		}
		if gcode < 200 || gcode > 299 {
			return nil, gitlabAPIError(gcode, graw)
		}
		if jerr := json.Unmarshal(graw, &got); jerr != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "gitlab get existing project decode: %v", jerr)
		}
		existing = true
	default:
		return nil, gitlabAPIError(code, raw)
	}

	isPrivate := in.Private
	if vis := strings.TrimSpace(got.Visibility); vis != "" {
		isPrivate = vis != "public"
	}
	out := &gitlabCreateProjectOut{
		ID:            got.ID,
		FullName:      got.PathWithNamespace,
		HTMLURL:       got.WebURL,
		CloneURL:      got.HTTPURLToRepo,
		DefaultBranch: branchOr(got.DefaultBranch, "main"),
		Private:       isPrivate,
		Existing:      existing,
	}

	if linkRepo != "" && strings.TrimSpace(out.CloneURL) != "" {
		mctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, merr := linkGitMirror(mctx, &client.MirrorIn{
			Repo:    linkRepo,
			URL:     out.CloneURL,
			Enabled: true,
		})
		cancel()
		if merr != nil {
			s.Log.Warn("gitlab create project: register outbound mirror failed",
				"org", org, "repo", linkRepo, "clone_url", out.CloneURL, "err", merr)
		} else {
			out.Linked = true
		}
	}

	syncSecret := resolveSyncSecret()
	wantWebhook := in.SyncWebhook || (linkRepo != "" && syncSecret != "")
	if wantWebhook && got.ID > 0 {
		if werr := ensureGitLabSyncWebhook(ctx, tok, got.ID, gitlabSyncWebhookURL, syncSecret); werr != nil {
			s.Log.Warn("gitlab create project: sync webhook setup failed",
				"org", org, "project_id", got.ID, "full_name", out.FullName, "err", werr)
		} else {
			out.WebhookConfigured = true
		}
	}

	return out, nil
}

// resolveSyncSecret returns the configured Factory git sync webhook token,
// checking GIT_SYNC_SECRET first and falling back to SYNC_SECRET.
func resolveSyncSecret() string {
	return cmp.Or(strings.TrimSpace(env.Or(gitSyncSecretEnv, "")), strings.TrimSpace(env.Or(syncSecretEnv, "")))
}

// validGitLabGroup validates a GitLab group or subgroup path ("hanzoai" or
// "hanzoai/sub"). Every slash-delimited segment must satisfy validRepoName so
// traversal, query injection, and control characters cannot reach the GitLab URL.
func validGitLabGroup(s string) bool {
	if s == "" || len(s) > 255 || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") {
		return false
	}
	parts := strings.Split(s, "/")
	if len(parts) > 10 {
		return false
	}
	for _, p := range parts {
		if !validRepoName(p) {
			return false
		}
	}
	return true
}

// parseFactoryRepo validates a Factory repository identifier in either bare
// ("cloud") or owner-qualified ("hanzoai/cloud") form, stripping an optional
// trailing ".git" suffix, and returns the optional owner and short repo name.
func parseFactoryRepo(raw string) (owner, repo string, ok bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, ".git")
	if s == "" {
		return "", "", false
	}
	if !strings.Contains(s, "/") {
		if !validRepoName(s) {
			return "", "", false
		}
		return "", s, true
	}
	left, right, _ := strings.Cut(s, "/")
	if strings.Contains(right, "/") || !validRepoName(left) || !validRepoName(right) {
		return "", "", false
	}
	return left, right, true
}

// ensureGitLabSyncWebhook idempotently ensures a GitLab project webhook pointing
// to hookURL for push and tag-push events with SSL verification enabled.
func ensureGitLabSyncWebhook(ctx context.Context, tok string, projectID int64, hookURL, secret string) error {
	base := strings.TrimRight(gitlabBase, "/")
	hooksBase := base + "/api/v4/projects/" + strconv.FormatInt(projectID, 10) + "/hooks"
	wantURL := strings.TrimRight(hookURL, "/")

	code, raw, err := gitlabCall(ctx, tok, http.MethodGet, hooksBase+"?per_page=100", nil)
	if err != nil {
		return err
	}
	if code < 200 || code > 299 {
		return gitlabAPIError(code, raw)
	}
	var existing []gitlabHookPayload
	if jerr := json.Unmarshal(raw, &existing); jerr != nil {
		return fmt.Errorf("gitlab decode hooks: %w", jerr)
	}
	for _, h := range existing {
		if strings.TrimRight(strings.TrimSpace(h.URL), "/") != wantURL {
			continue
		}
		if h.PushEvents && h.TagPushEvents && h.EnableSSLVerification {
			return nil
		}
		payload, merr := marshalGitLabHook(hookURL, secret)
		if merr != nil {
			return merr
		}
		ucode, uraw, uerr := gitlabCall(ctx, tok, http.MethodPut, hooksBase+"/"+strconv.FormatInt(h.ID, 10), payload)
		if uerr != nil {
			return uerr
		}
		if ucode < 200 || ucode > 299 {
			return gitlabAPIError(ucode, uraw)
		}
		return nil
	}

	payload, err := marshalGitLabHook(hookURL, secret)
	if err != nil {
		return err
	}
	ccode, craw, cerr := gitlabCall(ctx, tok, http.MethodPost, hooksBase, payload)
	if cerr != nil {
		return cerr
	}
	if ccode < 200 || ccode > 299 {
		return gitlabAPIError(ccode, craw)
	}
	return nil
}

func marshalGitLabHook(hookURL, secret string) ([]byte, error) {
	body := map[string]any{
		"url":                     hookURL,
		"push_events":             true,
		"tag_push_events":         true,
		"enable_ssl_verification": true,
	}
	if secret != "" {
		body["token"] = secret
	}
	return json.Marshal(body)
}

// gitlabCall executes an authenticated JSON request against the configured
// GitLab API base, bounding the response body read.
func gitlabCall(ctx context.Context, tok, method, endpoint string, body []byte) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, r)
	if err != nil {
		return 0, nil, zip.Errorf(http.StatusInternalServerError, "gitlab request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := gitlabHTTP.Do(req)
	if err != nil {
		return 0, nil, zip.Errorf(http.StatusBadGateway, "gitlab call: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, zip.Errorf(http.StatusBadGateway, "gitlab read: %v", err)
	}
	return resp.StatusCode, raw, nil
}

// isGitLabAlreadyTakenErr reports whether a GitLab 400 response indicates that
// a project with the requested name or path already exists in the namespace.
func isGitLabAlreadyTakenErr(body []byte) bool {
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "has already been taken") || strings.Contains(lower, "already exists")
}

// gitlabAPIError maps a non-2xx GitLab API response to an HTTP error without
// exposing any request credentials.
func gitlabAPIError(status int, body []byte) error {
	switch status {
	case http.StatusUnauthorized:
		return zip.Errorf(http.StatusPreconditionFailed,
			"GitLab rejected the credential — reconnect GitLab (/v1/provider/gitlab/connect)")
	case http.StatusForbidden:
		return zip.Errorf(http.StatusForbidden, "gitlab refused the project request: %s", truncateBody(body))
	case http.StatusNotFound:
		return zip.Errorf(http.StatusNotFound, "gitlab project not found: %s", truncateBody(body))
	case http.StatusTooManyRequests:
		return zip.Errorf(http.StatusTooManyRequests, "gitlab rate limit reached; retry shortly")
	case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
		return zip.Errorf(status, "gitlab rejected the project request: %s", truncateBody(body))
	default:
		return zip.Errorf(http.StatusBadGateway, "gitlab http %d: %s", status, truncateBody(body))
	}
}
