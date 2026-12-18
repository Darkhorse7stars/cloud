package flow

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// TestUnifiedDAGMarketingSocialEmailInboxSteps verifies that visual hanzo.flow/v1
// workflows can invoke native /v1/email, /v1/social, /v1/inbox, /v1/campaign,
// /v1/content, and /v1/marketing endpoints with server-derived X-Org-Id while
// still strictly refusing privileged /v1/admin, /v1/kms, and /v1/iam endpoints.
func TestUnifiedDAGMarketingSocialEmailInboxSteps(t *testing.T) {
	app := harness(t)

	var mu sync.Mutex
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = r.Header.Get("X-Org-Id")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/content/generate":
			_, _ = w.Write([]byte(`{"name":"draft_1","text":"Hanzo AI ships Zen + Kai."}`))
		case "/v1/inbox/approvals":
			_, _ = w.Write([]byte(`{"id":"appr_1","status":"pending","scope":"social.post"}`))
		case "/v1/social/posts":
			_, _ = w.Write([]byte(`{"id":"post_1","status":"draft","channel":"x"}`))
		case "/v1/email":
			_, _ = w.Write([]byte(`{"id":"msg_1","status":"queued"}`))
		case "/v1/marketing/campaigns":
			_, _ = w.Write([]byte(`{"id":"camp_1","status":"draft"}`))
		case "/v1/campaign":
			_, _ = w.Write([]byte(`{"id":"c_1","status":"draft"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HANZO_API_URL", srv.URL)

	graph := map[string]any{
		"schema": "hanzo.flow/v1",
		"nodes": []any{
			map[string]any{"id": "n_trig", "type": "trigger", "data": map[string]any{"defaults": map[string]any{"channel": "x"}}},
			map[string]any{"id": "n_content", "type": "content", "data": map[string]any{"doctype": "SocialPost", "brief": "Launch update"}},
			map[string]any{"id": "n_inbox", "type": "inbox", "data": map[string]any{"endpoint": "/v1/inbox/approvals", "body": map[string]any{"kind": "social.post", "title": "Approve X post"}}},
			map[string]any{"id": "n_social", "type": "social", "data": map[string]any{"channel": "{{n_trig.channel}}", "status": "draft", "content": "{{n_content.text}}"}},
			map[string]any{"id": "n_email", "type": "email", "data": map[string]any{"to": []any{"team@hanzo.ai"}, "subject": "Digest", "text": "{{n_content.text}}"}},
			map[string]any{"id": "n_mkt", "type": "marketing", "data": map[string]any{"name": "Launch"}},
			map[string]any{"id": "n_camp", "type": "campaign", "data": map[string]any{"name": "Launch"}},
			map[string]any{"id": "n_out", "type": "output", "data": map[string]any{"template": "queued:{{n_inbox.data.id}}:{{n_social.data.id}}"}},
		},
		"edges": []any{
			map[string]any{"source": "n_trig", "target": "n_content"},
			map[string]any{"source": "n_content", "target": "n_inbox"},
			map[string]any{"source": "n_inbox", "target": "n_social"},
			map[string]any{"source": "n_social", "target": "n_email"},
			map[string]any{"source": "n_email", "target": "n_mkt"},
			map[string]any{"source": "n_mkt", "target": "n_camp"},
			map[string]any{"source": "n_camp", "target": "n_out"},
		},
	}

	wfID := createUnifiedWorkflow(t, app, "a", "hanzo", "hdr.a.sig", "hanzo-mkt-smoke", graph)
	st, body := doWithAuth(t, app, http.MethodPost, "/v1/flows/runs", "a", "hanzo", "hdr.a.sig", `{"workflow":"`+wfID+`"}`)
	if st != http.StatusOK {
		t.Fatalf("marketing DAG run = %d body=%s", st, body)
	}
	var res dagRunResponse
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.Status != "completed" || res.Summary != "queued:appr_1:post_1" {
		t.Fatalf("unexpected result: status=%s summary=%q", res.Status, res.Summary)
	}

	mu.Lock()
	for _, p := range []string{"/v1/content/generate", "/v1/inbox/approvals", "/v1/social/posts", "/v1/email", "/v1/marketing/campaigns", "/v1/campaign"} {
		if seen[p] != "hanzo" {
			t.Errorf("path %s saw X-Org-Id=%q, want hanzo", p, seen[p])
		}
	}
	mu.Unlock()

	// Privileged planes remain strictly forbidden from arbitrary flow action steps.
	for _, forbidden := range []string{"/v1/admin/grants", "/v1/kms/secrets", "/v1/iam/users"} {
		badGraph := map[string]any{
			"schema": "hanzo.flow/v1",
			"nodes":  []any{map[string]any{"id": "bad", "type": "action", "data": map[string]any{"endpoint": forbidden}}},
			"edges":  []any{},
		}
		badID := createUnifiedWorkflow(t, app, "a", "hanzo", "hdr.a.sig", "bad-priv", badGraph)
		bst, _ := doWithAuth(t, app, http.MethodPost, "/v1/flows/runs", "a", "hanzo", "hdr.a.sig", `{"workflow":"`+badID+`"}`)
		if bst != http.StatusBadRequest {
			t.Errorf("forbidden path %s returned %d, want 400", forbidden, bst)
		}
	}
}
