package auto

import (
	"context"
	"fmt"
	"strings"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/client"
	socialpeer "hanzo.ai/cloud/client/social"
	"hanzo.ai/cloud/sdk"
)

// actions_social.go registers the native "social" connector so durable flows
// and MCP agents can create drafts, schedule posts, or publish across any
// channel connected in apps/social (X, LinkedIn, Instagram, Threads, Bluesky,
// YouTube, TikTok, Facebook, Mastodon, Reddit, etc.) with idempotency.
//
// Safe default: status defaults to "draft" so flows never auto-publish unless
// explicitly transitioned or invoked after human Inbox approval.
var socialPostCreate = socialpeer.SocialPostCreate

func init() {
	provider.RegisterActions("social", "Hanzo Social", map[string]*provider.Action{
		"create_post": {
			Name:        "create_post",
			DisplayName: "Create Social Post",
			Description: "Create a draft, scheduled, or published social post across one or more connected org channels with idempotency.",
			Props: []provider.PropSpec{
				{Name: "content", Type: "string", Required: true, Description: "Post text / caption."},
				{Name: "channel", Type: "string", Description: "Single target channel (e.g. x, linkedin, instagram, threads, bluesky, youtube, tiktok)."},
				{Name: "channels", Type: "array", Description: "Multiple target channels for fan-out."},
				{Name: "status", Type: "string", Description: "draft (default), scheduled, or published."},
				{Name: "scheduleAt", Type: "number", Description: "Optional Unix timestamp (ms) when status is scheduled."},
				{Name: "media", Type: "array", Description: "Optional list of public photo/video URLs."},
				{Name: "group", Type: "string", Description: "Optional brand or employee channel group."},
				{Name: "idempotencyKey", Type: "string", Description: "Idempotency key to prevent duplicate posts on retry."},
			},
			Run: runSocialCreatePost,
		},
	}, nil)
}

func runSocialCreatePost(ctx context.Context, rc provider.RunContext) (any, error) {
	org := strings.TrimSpace(rc.Org)
	if org == "" {
		return nil, fmt.Errorf("social create_post: org is required")
	}
	content := strInput(rc.Input, "content")
	if content == "" {
		return nil, fmt.Errorf("social create_post: content is required")
	}
	channel := strings.ToLower(strInput(rc.Input, "channel"))
	channels := strsInput(rc.Input, "channels")
	for i := range channels {
		channels[i] = strings.ToLower(strings.TrimSpace(channels[i]))
	}
	if channel == "" && len(channels) == 0 {
		return nil, fmt.Errorf("social create_post: channel or channels is required")
	}
	// Validate target channel names against the known social targets map.
	toCheck := channels
	if channel != "" {
		toCheck = append([]string{channel}, toCheck...)
	}
	if _, err := postTargets(toCheck); err != nil {
		return nil, fmt.Errorf("social create_post: %w", err)
	}
	status := strings.ToLower(strInput(rc.Input, "status"))
	if status == "" {
		status = "draft"
	}
	switch status {
	case "draft", "scheduled", "published":
	default:
		return nil, fmt.Errorf("social create_post: status must be draft, scheduled, or published")
	}
	in := &client.PlanePostCreateIn{
		Content:        content,
		Channel:        channel,
		Channels:       channels,
		Group:          strInput(rc.Input, "group"),
		Status:         status,
		ScheduleAt:     int64(numInput(rc.Input, "scheduleAt")),
		Media:          strsInput(rc.Input, "media"),
		IdempotencyKey: strInput(rc.Input, "idempotencyKey"),
	}
	out, err := socialPostCreate(cloud.For(ctx, org), in)
	if err != nil {
		return nil, fmt.Errorf("social create_post: %w", err)
	}
	if out == nil {
		return nil, fmt.Errorf("social create_post: empty response from social service")
	}
	return map[string]any{
		"org":      org,
		"id":       out.ID,
		"status":   out.Status,
		"channel":  out.Channel,
		"posts":    out.Posts,
		"existing": out.Existing,
	}, nil
}
