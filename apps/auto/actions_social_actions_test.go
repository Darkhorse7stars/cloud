package auto

import (
	"context"
	"strings"
	"testing"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/client"
)

func TestSocialConnectorCreatePost(t *testing.T) {
	orig := socialPostCreate
	t.Cleanup(func() { socialPostCreate = orig })

	var gotIn *client.PlanePostCreateIn
	socialPostCreate = func(_ context.Context, in *client.PlanePostCreateIn) (*client.PlanePostCreateOut, error) {
		gotIn = in
		return &client.PlanePostCreateOut{
			PlanePost: client.PlanePost{
				ID:      "post_1",
				Channel: in.Channel,
				Status:  in.Status,
			},
		}, nil
	}

	// Default status is draft (never auto-publishes unless explicitly specified).
	out, err := runSocialCreatePost(context.Background(), provider.RunContext{
		Org: "hanzo",
		Input: map[string]any{
			"content":        "Shipping Hanzo Flow 4x/day multi-channel drafts.",
			"channels":       []any{"x", "linkedin", "threads", "bluesky"},
			"idempotencyKey": "slot-2026-12-16-0900",
		},
	})
	if err != nil {
		t.Fatalf("runSocialCreatePost: %v", err)
	}
	m := out.(map[string]any)
	if m["id"] != "post_1" || m["status"] != "draft" || gotIn.Status != "draft" || gotIn.IdempotencyKey != "slot-2026-12-16-0900" {
		t.Fatalf("unexpected out=%+v in=%+v", m, gotIn)
	}

	// Unsupported channel fails closed.
	if _, err := runSocialCreatePost(context.Background(), provider.RunContext{
		Org:   "hanzo",
		Input: map[string]any{"content": "Hi", "channel": "myspace"},
	}); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unknown channel err = %v", err)
	}

	// Invalid status fails closed.
	if _, err := runSocialCreatePost(context.Background(), provider.RunContext{
		Org:   "hanzo",
		Input: map[string]any{"content": "Hi", "channel": "x", "status": "yolo"},
	}); err == nil {
		t.Fatal("invalid status succeeded")
	}
}
