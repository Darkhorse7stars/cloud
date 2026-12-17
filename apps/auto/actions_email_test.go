package auto

import (
	"context"
	"errors"
	"strings"
	"testing"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/client"
)

func TestEmailConnectorSend(t *testing.T) {
	orig := emailSend
	t.Cleanup(func() { emailSend = orig })

	var gotLetter *client.EmailLetter
	emailSend = func(_ context.Context, in *client.EmailLetter) (*client.EmailPosted, error) {
		gotLetter = in
		if in.To == "suppressed@example.com" {
			return &client.EmailPosted{Refused: "unsubscribed"}, nil
		}
		if in.To == "boom@example.com" {
			return nil, errors.New("ses throttled")
		}
		return &client.EmailPosted{Message: "ses:msg-123"}, nil
	}

	// Happy path: org comes strictly from rc.Org, idempotency key and list forwarded.
	out, err := runEmailSend(context.Background(), provider.RunContext{
		Org: "hanzo",
		Input: map[string]any{
			"to":             "Founder@Example.com",
			"subject":        "Welcome to Hanzo AI",
			"html":           "<p>Hello</p>",
			"from":           "team@hanzo.ai",
			"name":           "Hanzo AI",
			"list":           "founders",
			"provider":       "SES",
			"idempotencyKey": "founder-2026-1",
		},
	})
	if err != nil {
		t.Fatalf("runEmailSend: %v", err)
	}
	m := out.(map[string]any)
	if m["sent"] != true || m["message"] != "ses:msg-123" || gotLetter.Org != "hanzo" || gotLetter.To != "founder@example.com" || gotLetter.Key != "founder-2026-1" || gotLetter.Provider != "ses" {
		t.Fatalf("unexpected out=%+v letter=%+v", m, gotLetter)
	}

	// Suppressed recipient returns sent=false with refusal reason.
	out, err = runEmailSend(context.Background(), provider.RunContext{
		Org: "hanzo",
		Input: map[string]any{
			"to":      "suppressed@example.com",
			"subject": "Digest",
			"text":    "Hi",
		},
	})
	if err != nil {
		t.Fatalf("suppressed runEmailSend err: %v", err)
	}
	m = out.(map[string]any)
	if m["sent"] != false || m["refused"] != "unsubscribed" {
		t.Fatalf("suppressed out = %+v", m)
	}

	// Missing required fields fail closed.
	for _, tc := range []map[string]any{
		{"subject": "S", "text": "T"},
		{"to": "a@b.co", "text": "T"},
		{"to": "a@b.co", "subject": "S"},
	} {
		if _, err := runEmailSend(context.Background(), provider.RunContext{Org: "hanzo", Input: tc}); err == nil {
			t.Errorf("input %+v succeeded, want validation error", tc)
		}
	}

	// Upstream error propagates cleanly.
	if _, err := runEmailSend(context.Background(), provider.RunContext{
		Org:   "hanzo",
		Input: map[string]any{"to": "boom@example.com", "subject": "S", "text": "T"},
	}); err == nil || !strings.Contains(err.Error(), "ses throttled") {
		t.Fatalf("upstream error = %v", err)
	}
}
