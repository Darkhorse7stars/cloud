package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"zap-proto.io/zip"
)

func postGitLab(t *testing.T, app *zip.App, event, token, uuid string, body []byte) *http.Response {
	t.Helper()
	rq := httptest.NewRequest(http.MethodPost, gitlabWebhookPath, bytes.NewReader(body))
	rq.Header.Set("Content-Type", "application/json")
	if event != "" {
		rq.Header.Set("X-Gitlab-Event", event)
	}
	if token != "" {
		rq.Header.Set("X-Gitlab-Token", token)
	}
	if uuid != "" {
		rq.Header.Set("X-Gitlab-Event-UUID", uuid)
	}
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("gitlab webhook %s: %v", event, err)
	}
	return resp
}

func TestGitLabWebhookFailClosedAuth(t *testing.T) {
	t.Setenv(gitlabWebhookSecretEnv, "")
	app := newApp(t, newKMS(t))

	payload := []byte(`{"object_kind":"push","ref":"refs/heads/main","after":"abc123","user_username":"alice","project":{"id":1,"name":"cloud","namespace":"hanzoai","path_with_namespace":"hanzoai/cloud"}}`)

	// Unconfigured secret must fail closed with 401.
	for _, tok := range []string{"", "any-token"} {
		resp := postGitLab(t, app, "Push Hook", tok, "u-0", payload)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unconfigured secret token=%q: status = %d, want 401", tok, resp.StatusCode)
		}
	}

	// Configure env secret; wrong/missing token still 401, matching token 200.
	t.Setenv(gitlabWebhookSecretEnv, "gl-env-secret")
	for _, tok := range []string{"", "wrong-secret"} {
		resp := postGitLab(t, app, "Push Hook", tok, "u-1", payload)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("bad token=%q: status = %d, want 401", tok, resp.StatusCode)
		}
	}
	resp := postGitLab(t, app, "Push Hook", "gl-env-secret", "u-2", payload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid env token: status = %d, want 200", resp.StatusCode)
	}
}

func TestGitLabWebhookKMSSecretAndTriggers(t *testing.T) {
	t.Setenv(gitlabWebhookSecretEnv, "")
	kc := newKMS(t)
	app := newApp(t, kc)

	// Bind external namespace "acme-gl" -> org "acme" and seal per-org KMS webhook secret.
	ctx := context.Background()
	if err := mounted.State.store.Upsert(ctx, Connection{Org: "acme", Provider: "gitlab", ExternalID: "acme-gl"}); err != nil {
		t.Fatalf("upsert gitlab conn: %v", err)
	}
	if err := kmsPut(mounted, kmsPath("acme", "gitlab"), gitlabWebhookSecret, []byte("gl-org-kms-secret")); err != nil {
		t.Fatalf("kmsPut: %v", err)
	}

	orig := fireAutomation
	t.Cleanup(func() { fireAutomation = orig })
	type trig struct {
		org, source, name, dedupe string
		payload                   map[string]any
	}
	var mu sync.Mutex
	var fired []trig
	SetAutomationTrigger(func(_ context.Context, org, source, name, dedupe string, _ int, payload map[string]any) (int, error) {
		mu.Lock()
		fired = append(fired, trig{org, source, name, dedupe, payload})
		mu.Unlock()
		return 1, nil
	})

	cases := []struct {
		event    string
		uuid     string
		wantName string
		body     map[string]any
	}{
		{
			event: "Merge Request Hook", uuid: "gl-mr-1", wantName: "merge_request.open",
			body: map[string]any{
				"object_kind": "merge_request",
				"user":        map[string]any{"username": "alice"},
				"project":     map[string]any{"id": 42, "name": "core", "namespace": "acme-gl", "path_with_namespace": "acme-gl/core"},
				"object_attributes": map[string]any{
					"iid": 15, "action": "open", "title": "Add GitLab webhook", "state": "opened",
					"source_branch": "feat/gl", "target_branch": "main", "url": "https://gitlab.com/acme-gl/core/-/merge_requests/15",
				},
			},
		},
		{
			event: "Issue Hook", uuid: "gl-iss-1", wantName: "issue.open",
			body: map[string]any{
				"object_kind": "issue",
				"user":        map[string]any{"username": "alice"},
				"project":     map[string]any{"id": 42, "name": "core", "namespace": "acme-gl", "path_with_namespace": "acme-gl/core"},
				"object_attributes": map[string]any{
					"iid": 22, "action": "open", "title": "Mirror drift", "state": "opened",
					"url": "https://gitlab.com/acme-gl/core/-/issues/22",
				},
			},
		},
		{
			event: "Note Hook", uuid: "gl-note-1", wantName: "note.merge_request",
			body: map[string]any{
				"object_kind":   "note",
				"user":          map[string]any{"username": "bob"},
				"project":       map[string]any{"id": 42, "name": "core", "namespace": "acme-gl", "path_with_namespace": "acme-gl/core"},
				"merge_request": map[string]any{"iid": 15, "title": "Add GitLab webhook", "state": "opened"},
				"object_attributes": map[string]any{
					"id": 777, "note": "Ship it", "noteable_type": "MergeRequest",
					"url": "https://gitlab.com/acme-gl/core/-/merge_requests/15#note_777",
				},
			},
		},
		{
			event: "Push Hook", uuid: "gl-push-1", wantName: "push",
			body: map[string]any{
				"object_kind":   "push",
				"ref":           "refs/heads/main",
				"before":        "1111",
				"after":         "2222",
				"user_username": "alice",
				"project":       map[string]any{"id": 42, "name": "core", "namespace": "acme-gl", "path_with_namespace": "acme-gl/core"},
			},
		},
	}

	for _, tc := range cases {
		raw, _ := json.Marshal(tc.body)
		resp := postGitLab(t, app, tc.event, "gl-org-kms-secret", tc.uuid, raw)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", tc.event, resp.StatusCode)
		}
	}

	// Bot actors (GitLab project token bot, [bot] suffix, and hanzo-actions) must not fire automations.
	for _, bot := range []string{"project_42_bot_abcdef123456", "renovate[bot]", "hanzo-actions"} {
		raw, _ := json.Marshal(map[string]any{
			"object_kind":   "push",
			"ref":           "refs/heads/main",
			"after":         "3333",
			"user_username": bot,
			"project":       map[string]any{"id": 42, "name": "core", "namespace": "acme-gl", "path_with_namespace": "acme-gl/core"},
		})
		resp := postGitLab(t, app, "Push Hook", "gl-org-kms-secret", "bot-"+bot, raw)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("bot %s: status = %d, want 200", bot, resp.StatusCode)
		}
	}

	// Unsupported event answers benign 200 and fires nothing.
	wikiRaw, _ := json.Marshal(map[string]any{
		"object_kind": "wiki_page",
		"user":        map[string]any{"username": "alice"},
		"project":     map[string]any{"id": 42, "name": "core", "namespace": "acme-gl", "path_with_namespace": "acme-gl/core"},
	})
	resp := postGitLab(t, app, "Wiki Page Hook", "gl-org-kms-secret", "wiki-1", wikiRaw)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("wiki hook: status = %d, want 200", resp.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(fired) != len(cases) {
		t.Fatalf("fired %d triggers (%+v), want %d", len(fired), fired, len(cases))
	}
	for i, tc := range cases {
		f := fired[i]
		if f.org != "acme" || f.source != "gitlab" || f.name != tc.wantName || f.dedupe != tc.uuid {
			t.Fatalf("trigger[%d] = %+v, want org=acme source=gitlab name=%s dedupe=%s", i, f, tc.wantName, tc.uuid)
		}
	}
	if isPull, _ := fired[2].payload["is_pull"].(bool); !isPull {
		t.Fatalf("merge_request note is_pull = %v, want true", fired[2].payload["is_pull"])
	}
}
