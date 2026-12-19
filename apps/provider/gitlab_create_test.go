package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/client"
)

// gitlabWriteMock stands in for gitlab.com for OAuth + project creation, group
// lookup, existing project lookup, and project webhooks.
type gitlabWriteMock struct {
	mu           sync.Mutex
	groups       map[string]gitlabGroupPayload   // lower(full_path) -> group
	projects     map[string]gitlabProjectPayload // lower(path_with_namespace) -> project
	projectsByID map[int64]gitlabProjectPayload
	hooks        map[int64][]gitlabHookPayload
	hookTokens   map[int64][]string // recorded tokens per project (never returned by GET, matching real GitLab)
	nextProjID   int64
	nextHookID   int64
	postHooks    int
	putHooks     int
	rejectAuth   bool
	lastCreate   map[string]any
}

func newGitLabWriteMock(t *testing.T) *gitlabWriteMock {
	t.Helper()
	m := &gitlabWriteMock{
		groups:       map[string]gitlabGroupPayload{},
		projects:     map[string]gitlabProjectPayload{},
		projectsByID: map[int64]gitlabProjectPayload{},
		hooks:        map[int64][]gitlabHookPayload{},
		hookTokens:   map[int64][]string{},
		nextProjID:   1000,
		nextHookID:   500,
	}
	srv := httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(srv.Close)
	prev := gitlabBase
	gitlabBase = srv.URL
	t.Cleanup(func() { gitlabBase = prev })
	return m
}

func (m *gitlabWriteMock) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Use EscapedPath so URL-encoded group/project paths (%2F) are handled identically to GitLab.
	ep := r.URL.EscapedPath()

	if ep == "/oauth/token" {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "glpat.write-secret",
			"refresh_token": "glpat.refresh-secret",
			"scope":         "openid profile email api read_api read_repository write_repository",
			"token_type":    "Bearer",
		})
		return
	}
	if ep == "/api/v4/user" {
		if r.Header.Get("Authorization") != "Bearer glpat.write-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "username": "acme-dev"})
		return
	}

	m.mu.Lock()
	rejected := m.rejectAuth
	m.mu.Unlock()
	if rejected || r.Header.Get("Authorization") != "Bearer glpat.write-secret" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"401 Unauthorized"}`))
		return
	}

	// GET /api/v4/groups/{escapedPath}
	if r.Method == http.MethodGet && strings.HasPrefix(ep, "/api/v4/groups/") {
		rawGroup := strings.TrimPrefix(ep, "/api/v4/groups/")
		groupPath, err := url.PathUnescape(rawGroup)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		grp, ok := m.groups[strings.ToLower(groupPath)]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"404 Group Not Found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(grp)
		return
	}

	// POST /api/v4/projects
	if r.Method == http.MethodPost && ep == "/api/v4/projects" {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		name, _ := body["name"].(string)
		pathSlug, _ := body["path"].(string)
		if pathSlug == "" {
			pathSlug = name
		}
		vis, _ := body["visibility"].(string)
		if vis == "" {
			vis = "private"
		}
		var nsID int64
		if v, ok := body["namespace_id"].(float64); ok {
			nsID = int64(v)
		}

		m.mu.Lock()
		m.lastCreate = body
		nsPath := "acme-dev"
		if nsID > 0 {
			for _, g := range m.groups {
				if g.ID == nsID {
					nsPath = g.FullPath
					break
				}
			}
		}
		full := nsPath + "/" + pathSlug
		key := strings.ToLower(full)
		if _, exists := m.projects[key]; exists {
			m.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":{"name":["has already been taken"],"path":["has already been taken"]}}`))
			return
		}
		m.nextProjID++
		p := gitlabProjectPayload{
			ID:                m.nextProjID,
			PathWithNamespace: full,
			WebURL:            "https://gitlab.com/" + full,
			HTTPURLToRepo:     "https://gitlab.com/" + full + ".git",
			DefaultBranch:     "main",
			Visibility:        vis,
		}
		m.projects[key] = p
		m.projectsByID[p.ID] = p
		m.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(p)
		return
	}

	// /api/v4/projects/{id}/hooks[/{hookID}]
	if strings.HasPrefix(ep, "/api/v4/projects/") && strings.Contains(ep, "/hooks") {
		rest := strings.TrimPrefix(ep, "/api/v4/projects/")
		idPart, after, _ := strings.Cut(rest, "/hooks")
		projID, err := strconv.ParseInt(idPart, 10, 64)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch {
		case r.Method == http.MethodGet && after == "":
			m.mu.Lock()
			list := append([]gitlabHookPayload(nil), m.hooks[projID]...)
			m.mu.Unlock()
			if list == nil {
				list = []gitlabHookPayload{}
			}
			_ = json.NewEncoder(w).Encode(list)
			return
		case r.Method == http.MethodPost && after == "":
			raw, _ := io.ReadAll(r.Body)
			var in struct {
				URL                   string `json:"url"`
				PushEvents            bool   `json:"push_events"`
				TagPushEvents         bool   `json:"tag_push_events"`
				EnableSSLVerification bool   `json:"enable_ssl_verification"`
				Token                 string `json:"token"`
			}
			_ = json.Unmarshal(raw, &in)
			m.mu.Lock()
			m.nextHookID++
			m.postHooks++
			h := gitlabHookPayload{
				ID:                    m.nextHookID,
				URL:                   in.URL,
				PushEvents:            in.PushEvents,
				TagPushEvents:         in.TagPushEvents,
				EnableSSLVerification: in.EnableSSLVerification,
			}
			m.hooks[projID] = append(m.hooks[projID], h)
			m.hookTokens[projID] = append(m.hookTokens[projID], in.Token)
			m.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(h)
			return
		case r.Method == http.MethodPut && strings.HasPrefix(after, "/"):
			hookID, herr := strconv.ParseInt(strings.TrimPrefix(after, "/"), 10, 64)
			if herr != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var in struct {
				URL                   string `json:"url"`
				PushEvents            bool   `json:"push_events"`
				TagPushEvents         bool   `json:"tag_push_events"`
				EnableSSLVerification bool   `json:"enable_ssl_verification"`
				Token                 string `json:"token"`
			}
			_ = json.Unmarshal(raw, &in)
			m.mu.Lock()
			m.putHooks++
			for i := range m.hooks[projID] {
				if m.hooks[projID][i].ID == hookID {
					m.hooks[projID][i].URL = in.URL
					m.hooks[projID][i].PushEvents = in.PushEvents
					m.hooks[projID][i].TagPushEvents = in.TagPushEvents
					m.hooks[projID][i].EnableSSLVerification = in.EnableSSLVerification
					m.hookTokens[projID] = append(m.hookTokens[projID], in.Token)
					updated := m.hooks[projID][i]
					m.mu.Unlock()
					_ = json.NewEncoder(w).Encode(updated)
					return
				}
			}
			m.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}

	// GET /api/v4/projects/{escapedFullPath}
	if r.Method == http.MethodGet && strings.HasPrefix(ep, "/api/v4/projects/") {
		rawPath := strings.TrimPrefix(ep, "/api/v4/projects/")
		fullPath, err := url.PathUnescape(rawPath)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		p, ok := m.projects[strings.ToLower(fullPath)]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"404 Project Not Found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(p)
		return
	}

	w.WriteHeader(http.StatusNotFound)
}

func TestGitLabCreateProjectPersonalAndIdempotent(t *testing.T) {
	gitlabConfiguredEnv(t)
	t.Setenv(gitSyncSecretEnv, "")
	t.Setenv(syncSecretEnv, "")
	m := newGitLabWriteMock(t)
	app := newApp(t, newKMS(t))

	// Unauthenticated → 401.
	if r := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "", map[string]any{"name": "starter"}); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated want 401, got %d (%s)", r.Code, r.Body)
	}

	// Unconnected org → 412 with clear connect guidance.
	res := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{"name": "starter"})
	if res.Code != http.StatusPreconditionFailed || !strings.Contains(string(res.Body), "/v1/provider/gitlab/connect") {
		t.Fatalf("unconnected want 412 with connect hint, got %d (%s)", res.Code, res.Body)
	}

	connectGitLab(t, app, "acme")

	// Capture outbound mirror registrations.
	var mirrored []*client.MirrorIn
	prevMirror := linkGitMirror
	linkGitMirror = func(_ context.Context, in *client.MirrorIn) (*client.Mirrored, error) {
		cp := *in
		mirrored = append(mirrored, &cp)
		return &client.Mirrored{Repo: in.Repo}, nil
	}
	t.Cleanup(func() { linkGitMirror = prevMirror })

	// Create personal project with private=true and link_repo.
	res = req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{
		"name":        "starter",
		"description": "My starter",
		"private":     true,
		"link_repo":   "starter-local",
	})
	if res.Code != http.StatusCreated {
		t.Fatalf("personal create want 201, got %d (%s)", res.Code, res.Body)
	}
	if strings.Contains(string(res.Body), "glpat.") {
		t.Fatalf("credential leaked into response: %s", res.Body)
	}
	var out gitlabCreateProjectOut
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.ID == 0 || out.FullName != "acme-dev/starter" ||
		out.HTMLURL != "https://gitlab.com/acme-dev/starter" ||
		out.CloneURL != "https://gitlab.com/acme-dev/starter.git" ||
		out.DefaultBranch != "main" || !out.Private || out.Existing || !out.Linked || out.WebhookConfigured {
		t.Fatalf("unexpected create output: %+v", out)
	}
	if len(mirrored) != 1 || mirrored[0].Repo != "starter-local" || mirrored[0].URL != out.CloneURL || !mirrored[0].Enabled {
		t.Fatalf("mirror calls = %+v", mirrored)
	}
	if m.lastCreate["visibility"] != "private" {
		t.Fatalf("visibility = %v, want private", m.lastCreate["visibility"])
	}

	// Re-creating the same project triggers GitLab 400 "has already been taken" → idempotent GET returns existing:true.
	res = req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{
		"name":     "starter",
		"linkRepo": "acme/starter-camel",
	})
	if res.Code != http.StatusCreated {
		t.Fatalf("idempotent create want 201, got %d (%s)", res.Code, res.Body)
	}
	var again gitlabCreateProjectOut
	if err := json.Unmarshal(res.Body, &again); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !again.Existing || again.ID != out.ID || again.FullName != "acme-dev/starter" || !again.Linked {
		t.Fatalf("idempotent output want existing=true, got %+v", again)
	}
	if len(mirrored) != 2 || mirrored[1].Repo != "starter-camel" {
		t.Fatalf("camelCase linkRepo not normalized/honored: %+v", mirrored)
	}

	// Org isolation: beta cannot use acme's GitLab token.
	if r := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "beta", map[string]any{"name": "other"}); r.Code != http.StatusPreconditionFailed {
		t.Fatalf("other org want 412, got %d (%s)", r.Code, r.Body)
	}
}

func TestGitLabCreateProjectGroupAndSyncWebhookIdempotency(t *testing.T) {
	gitlabConfiguredEnv(t)
	t.Setenv(gitSyncSecretEnv, "super-sync-secret")
	m := newGitLabWriteMock(t)
	m.groups["hanzoai"] = gitlabGroupPayload{ID: 777, FullPath: "hanzoai"}
	m.groups["hanzoai/sub"] = gitlabGroupPayload{ID: 778, FullPath: "hanzoai/sub"}
	app := newApp(t, newKMS(t))
	connectGitLab(t, app, "acme")

	var mirrored []*client.MirrorIn
	prevMirror := linkGitMirror
	linkGitMirror = func(_ context.Context, in *client.MirrorIn) (*client.Mirrored, error) {
		cp := *in
		mirrored = append(mirrored, &cp)
		return &client.Mirrored{Repo: in.Repo}, nil
	}
	t.Cleanup(func() { linkGitMirror = prevMirror })

	// Create public project under group "hanzoai" with link_repo (auto-configures sync webhook via GIT_SYNC_SECRET).
	res := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{
		"name":      "cloud",
		"group":     "hanzoai",
		"link_repo": "cloud",
	})
	if res.Code != http.StatusCreated {
		t.Fatalf("group create want 201, got %d (%s)", res.Code, res.Body)
	}
	if strings.Contains(string(res.Body), "super-sync-secret") {
		t.Fatalf("sync secret leaked into response: %s", res.Body)
	}
	var out gitlabCreateProjectOut
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.FullName != "hanzoai/cloud" || out.Private || out.Existing || !out.Linked || !out.WebhookConfigured {
		t.Fatalf("unexpected group create output: %+v", out)
	}
	if m.lastCreate["namespace_id"] != float64(777) || m.lastCreate["visibility"] != "public" {
		t.Fatalf("create body = %+v", m.lastCreate)
	}
	if m.postHooks != 1 || len(m.hooks[out.ID]) != 1 {
		t.Fatalf("expected 1 webhook created, postHooks=%d hooks=%+v", m.postHooks, m.hooks[out.ID])
	}
	h := m.hooks[out.ID][0]
	if h.URL != gitlabSyncWebhookURL || !h.PushEvents || !h.TagPushEvents || !h.EnableSSLVerification {
		t.Fatalf("unexpected webhook config: %+v", h)
	}
	if len(m.hookTokens[out.ID]) != 1 || m.hookTokens[out.ID][0] != "super-sync-secret" {
		t.Fatalf("webhook token = %+v, want [super-sync-secret]", m.hookTokens[out.ID])
	}

	// Second call is idempotent on both project AND webhook (no second POST /hooks).
	res2 := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{
		"name":         "cloud",
		"group":        "hanzoai",
		"link_repo":    "cloud",
		"sync_webhook": true,
	})
	if res2.Code != http.StatusCreated {
		t.Fatalf("idempotent group create want 201, got %d (%s)", res2.Code, res2.Body)
	}
	var out2 gitlabCreateProjectOut
	_ = json.Unmarshal(res2.Body, &out2)
	if !out2.Existing || !out2.WebhookConfigured || m.postHooks != 1 || m.putHooks != 0 {
		t.Fatalf("webhook should be idempotent: out2=%+v postHooks=%d putHooks=%d", out2, m.postHooks, m.putHooks)
	}

	// If existing hook lacks tag_push_events, ensureGitLabSyncWebhook updates it via PUT.
	m.mu.Lock()
	m.hooks[out.ID][0].TagPushEvents = false
	m.mu.Unlock()
	res3 := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{
		"name":         "cloud",
		"group":        "hanzoai",
		"sync_webhook": true,
	})
	if res3.Code != http.StatusCreated {
		t.Fatalf("webhook repair want 201, got %d (%s)", res3.Code, res3.Body)
	}
	if m.putHooks != 1 || !m.hooks[out.ID][0].TagPushEvents {
		t.Fatalf("expected PUT repair of webhook: putHooks=%d hook=%+v", m.putHooks, m.hooks[out.ID][0])
	}

	// Nested subgroup path works too.
	resSub := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{
		"name":  "nested-app",
		"group": "hanzoai/sub",
	})
	if resSub.Code != http.StatusCreated {
		t.Fatalf("subgroup create want 201, got %d (%s)", resSub.Code, resSub.Body)
	}
	var outSub gitlabCreateProjectOut
	_ = json.Unmarshal(resSub.Body, &outSub)
	if outSub.FullName != "hanzoai/sub/nested-app" {
		t.Fatalf("subgroup full_name = %q, want hanzoai/sub/nested-app", outSub.FullName)
	}

	// Unknown group → 404.
	if r := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{
		"name": "x", "group": "does-not-exist",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("missing group want 404, got %d (%s)", r.Code, r.Body)
	}
}

func TestGitLabCreateProjectValidationAndRevokedToken(t *testing.T) {
	gitlabConfiguredEnv(t)
	m := newGitLabWriteMock(t)
	app := newApp(t, newKMS(t))
	connectGitLab(t, app, "acme")

	// Invalid names → 400.
	for _, bad := range []string{"", "../evil", "a/b", "-leading", "has space"} {
		if r := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{"name": bad}); r.Code != http.StatusBadRequest {
			t.Fatalf("name=%q want 400, got %d (%s)", bad, r.Code, r.Body)
		}
	}
	// Invalid groups → 400.
	for _, bad := range []string{"../evil", "/leading", "trailing/", "a//b", "has space"} {
		if r := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{"name": "ok", "group": bad}); r.Code != http.StatusBadRequest {
			t.Fatalf("group=%q want 400, got %d (%s)", bad, r.Code, r.Body)
		}
	}
	// Invalid link_repo → 400.
	for _, bad := range []string{"../evil", "a/b/c", "/repo", "owner/"} {
		if r := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{"name": "ok", "link_repo": bad}); r.Code != http.StatusBadRequest {
			t.Fatalf("link_repo=%q want 400, got %d (%s)", bad, r.Code, r.Body)
		}
	}

	// Revoked GitLab token → 412 with reconnect hint.
	m.mu.Lock()
	m.rejectAuth = true
	m.mu.Unlock()
	res := req(t, app, http.MethodPost, "/v1/provider/gitlab/projects", "acme", map[string]any{"name": "ok"})
	if res.Code != http.StatusPreconditionFailed || !strings.Contains(string(res.Body), "/v1/provider/gitlab/connect") {
		t.Fatalf("revoked token want 412 with reconnect hint, got %d (%s)", res.Code, res.Body)
	}
}
