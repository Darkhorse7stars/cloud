package provider

import (
	"cmp"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"zap-proto.io/zip"
)

// gitlab_webhook.go is GitLab's delivery address: /v1/provider/gitlab/webhook.
// PUBLIC at the JWT layer (GitLab has no Hanzo session) — auth is the secret
// token GitLab sends in `X-Gitlab-Token`, verified fail-closed in constant time
// against the organization's KMS secret (with deployment-level
// GITLAB_WEBHOOK_SECRET fallback for group/system hooks).
//
// Verified Merge Request, Issue, Note, and Push hooks are handed to the
// automations engine as verified `gitlab` triggers (with bot-actor loop guard)
// so unified 3-forge (Factory + GitHub + GitLab) triage flows can act on them.

const (
	gitlabWebhookLeaf      = "/gitlab/webhook"
	gitlabWebhookPath      = "/v1/provider" + gitlabWebhookLeaf
	gitlabWebhookSecret    = "webhook_secret"
	gitlabWebhookSecretEnv = "GITLAB_WEBHOOK_SECRET"
	gitlabMaxWebhookBody   = 8 << 20
)

type gitlabWebhookEvent struct {
	ObjectKind   string `json:"object_kind"`
	EventType    string `json:"event_type"`
	EventName    string `json:"event_name"`
	Ref          string `json:"ref"`
	Before       string `json:"before"`
	After        string `json:"after"`
	UserUsername string `json:"user_username"`
	UserName     string `json:"user_name"`
	User         *struct {
		Username string `json:"username"`
		Name     string `json:"name"`
	} `json:"user"`
	Project struct {
		ID                int64  `json:"id"`
		Name              string `json:"name"`
		Namespace         string `json:"namespace"`
		PathWithNamespace string `json:"path_with_namespace"`
		WebURL            string `json:"web_url"`
	} `json:"project"`
	ObjectAttributes struct {
		ID           int64  `json:"id"`
		IID          int64  `json:"iid"`
		Action       string `json:"action"`
		Title        string `json:"title"`
		State        string `json:"state"`
		Note         string `json:"note"`
		NoteableType string `json:"noteable_type"`
		URL          string `json:"url"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
	} `json:"object_attributes"`
	MergeRequest *struct {
		IID   int64  `json:"iid"`
		Title string `json:"title"`
		State string `json:"state"`
		URL   string `json:"url"`
	} `json:"merge_request"`
	Issue *struct {
		IID   int64  `json:"iid"`
		Title string `json:"title"`
		State string `json:"state"`
		URL   string `json:"url"`
	} `json:"issue"`
}

func (ev gitlabWebhookEvent) actor() string {
	if ev.User != nil {
		if u := strings.TrimSpace(cmp.Or(ev.User.Username, ev.User.Name)); u != "" {
			return u
		}
	}
	return strings.TrimSpace(cmp.Or(ev.UserUsername, ev.UserName))
}

func isGitLabBotActor(login string) bool {
	if isBotActor(login) {
		return true
	}
	l := strings.ToLower(strings.TrimSpace(login))
	return (strings.HasPrefix(l, "project_") || strings.HasPrefix(l, "group_")) && strings.Contains(l, "_bot_")
}

func resolveGitLabOrg(ev gitlabWebhookEvent) string {
	full := strings.Trim(strings.TrimSpace(ev.Project.PathWithNamespace), "/")
	topNS := ""
	if full != "" {
		topNS, _, _ = strings.Cut(full, "/")
	}
	ns := strings.TrimSpace(ev.Project.Namespace)
	for _, cand := range []string{full, topNS, ns} {
		if cand == "" {
			continue
		}
		if org, ok := OrgForExternalID("gitlab", cand); ok {
			return org
		}
		if org, ok := OrgForExternalID("gitlab", strings.ToLower(cand)); ok {
			return org
		}
	}
	if ev.Project.ID > 0 {
		if org, ok := OrgForExternalID("gitlab", strconv.FormatInt(ev.Project.ID, 10)); ok {
			return org
		}
	}
	for _, cand := range []string{topNS, ns} {
		if cand == "" {
			continue
		}
		if org, err := forge.AccountOrg(cand); err == nil {
			return org
		}
	}
	return ""
}

func verifyGitLabToken(s *cloud.Service[state], org, token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	if org != "" && s != nil && s.State.kms != nil {
		if sec, err := kmsGet(s, kmsPath(org, "gitlab"), gitlabWebhookSecret); err == nil {
			secStr := strings.TrimSpace(string(sec))
			if secStr != "" && subtle.ConstantTimeCompare([]byte(token), []byte(secStr)) == 1 {
				return true
			}
		}
	}
	if envSec := strings.TrimSpace(env.Or(gitlabWebhookSecretEnv, "")); envSec != "" {
		return subtle.ConstantTimeCompare([]byte(token), []byte(envSec)) == 1
	}
	return false
}

func gitlabNoteableKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "mergerequest", "merge_request":
		return "merge_request"
	case "issue":
		return "issue"
	case "commit":
		return "commit"
	case "snippet":
		return "snippet"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// gitlabWebhook verifies and processes an inbound GitLab webhook delivery.
// It fails closed (401) unless X-Gitlab-Token matches the org's KMS webhook
// secret (or GITLAB_WEBHOOK_SECRET), and answers a benign 200 for unknown
// organizations or unsupported event kinds so GitLab does not retry-storm.
func gitlabWebhook(s *cloud.Service[state], c *zip.Ctx) error {
	body := c.Body()
	if len(body) > gitlabMaxWebhookBody {
		return zip.Errorf(http.StatusRequestEntityTooLarge, "payload too large")
	}
	var ev gitlabWebhookEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid payload")
	}
	org := resolveGitLabOrg(ev)
	if !verifyGitLabToken(s, org, c.Header("X-Gitlab-Token")) {
		return zip.Errorf(http.StatusUnauthorized, "invalid token")
	}
	if org == "" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "unknown organization"})
	}

	headerEvent := strings.TrimSpace(c.Header("X-Gitlab-Event"))
	kind := strings.ToLower(strings.TrimSpace(ev.ObjectKind))
	repo := strings.TrimSpace(ev.Project.Name)
	fullName := strings.Trim(strings.TrimSpace(ev.Project.PathWithNamespace), "/")
	if repo == "" && fullName != "" {
		if idx := strings.LastIndex(fullName, "/"); idx >= 0 {
			repo = fullName[idx+1:]
		} else {
			repo = fullName
		}
	}
	actor := ev.actor()
	dedupeHdr := firstNonEmpty(c.Header("X-Gitlab-Event-UUID"), c.Header("X-Gitlab-Webhook-UUID"))

	var (
		name    string
		dedupe  string
		payload map[string]any
	)
	switch {
	case headerEvent == "Merge Request Hook" || kind == "merge_request":
		name = triggerName("merge_request", ev.ObjectAttributes.Action)
		dedupe = firstNonEmpty(dedupeHdr, fmt.Sprintf("mr:%s!%d:%s", fullName, ev.ObjectAttributes.IID, ev.ObjectAttributes.Action))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "action": ev.ObjectAttributes.Action,
			"number": ev.ObjectAttributes.IID, "title": ev.ObjectAttributes.Title,
			"state": ev.ObjectAttributes.State, "html_url": ev.ObjectAttributes.URL,
			"head": ev.ObjectAttributes.SourceBranch, "base": ev.ObjectAttributes.TargetBranch,
			"sender": actor,
		}
	case headerEvent == "Issue Hook" || kind == "issue":
		name = triggerName("issue", ev.ObjectAttributes.Action)
		dedupe = firstNonEmpty(dedupeHdr, fmt.Sprintf("issue:%s#%d:%s", fullName, ev.ObjectAttributes.IID, ev.ObjectAttributes.Action))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "action": ev.ObjectAttributes.Action,
			"number": ev.ObjectAttributes.IID, "title": ev.ObjectAttributes.Title,
			"state": ev.ObjectAttributes.State, "html_url": ev.ObjectAttributes.URL,
			"sender": actor,
		}
	case headerEvent == "Note Hook" || kind == "note":
		nKind := gitlabNoteableKind(ev.ObjectAttributes.NoteableType)
		name = triggerName("note", nKind)
		var num int64
		if ev.MergeRequest != nil && ev.MergeRequest.IID > 0 {
			num = ev.MergeRequest.IID
		} else if ev.Issue != nil && ev.Issue.IID > 0 {
			num = ev.Issue.IID
		}
		dedupe = firstNonEmpty(dedupeHdr, fmt.Sprintf("note:%s#%d:%d", fullName, num, ev.ObjectAttributes.ID))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "noteable_type": nKind,
			"is_pull": nKind == "merge_request", "number": num,
			"comment_id": ev.ObjectAttributes.ID, "comment_body": ev.ObjectAttributes.Note,
			"html_url": ev.ObjectAttributes.URL, "sender": actor,
		}
	case headerEvent == "Push Hook" || kind == "push":
		name = "push"
		dedupe = firstNonEmpty(dedupeHdr, ev.After, fmt.Sprintf("push:%s:%s", fullName, ev.Ref))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "ref": ev.Ref, "branch": refShort(ev.Ref),
			"before": ev.Before, "after": ev.After, "pusher": actor,
		}
	default:
		return c.JSON(http.StatusOK, map[string]any{"ignored": "event"})
	}

	triggered := false
	if !isGitLabBotActor(actor) {
		fireTrigger(c.Context(), org, "gitlab", name, dedupe, 0, payload)
		triggered = true
	}
	return c.JSON(http.StatusOK, map[string]any{"triggered": triggered, "event": name, "org": org})
}
