package auto

import (
	"context"
	"fmt"
	"strings"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/client"
	emailpeer "hanzo.ai/cloud/client/email"
	"hanzo.ai/cloud/sdk"
)

// actions_email.go registers the native "email" connector so durable flows and
// MCP agents can send transactional or commercial email through the org's own
// KMS-configured AWS SES or SendGrid provider (apps/email/send_rpc.go) with
// automatic suppression checking, RFC 8058 unsubscribe headers, and idempotency.
//
// Org tenancy comes strictly from rc.Org (validated principal) — never from
// step input. Package var emailSend is overridden only in unit tests.
var emailSend = emailpeer.EmailSend

func init() {
	provider.RegisterActions("email", "Hanzo Email", map[string]*provider.Action{
		"send": {
			Name:        "send",
			DisplayName: "Send Email",
			Description: "Send an email through the org's KMS-configured AWS SES or SendGrid provider with suppression check and idempotency.",
			Props: []provider.PropSpec{
				{Name: "to", Type: "string", Required: true, Description: "Recipient email address."},
				{Name: "subject", Type: "string", Required: true, Description: "Email subject line."},
				{Name: "text", Type: "string", Description: "Plain text body."},
				{Name: "html", Type: "string", Description: "HTML body."},
				{Name: "from", Type: "string", Description: "Optional sender email address (defaults to org provider default)."},
				{Name: "name", Type: "string", Description: "Optional sender display name."},
				{Name: "replyTo", Type: "string", Description: "Optional Reply-To address."},
				{Name: "list", Type: "string", Description: "Optional marketing list slug for RFC 8058 one-click unsubscribe."},
				{Name: "provider", Type: "string", Description: "Optional provider override: ses or sendgrid."},
				{Name: "idempotencyKey", Type: "string", Description: "Idempotency key to prevent duplicate sends on retry."},
			},
			Run: runEmailSend,
		},
	}, nil)
}

func runEmailSend(ctx context.Context, rc provider.RunContext) (any, error) {
	org := strings.TrimSpace(rc.Org)
	if org == "" {
		return nil, fmt.Errorf("email send: org is required")
	}
	to := strings.ToLower(strInput(rc.Input, "to"))
	subject := strInput(rc.Input, "subject")
	textBody := strInput(rc.Input, "text")
	htmlBody := strInput(rc.Input, "html")
	if to == "" || subject == "" {
		return nil, fmt.Errorf("email send: to and subject are required")
	}
	if textBody == "" && htmlBody == "" {
		return nil, fmt.Errorf("email send: text or html body is required")
	}
	letter := &client.EmailLetter{
		Org:      org,
		To:       to,
		From:     strInput(rc.Input, "from"),
		Name:     strInput(rc.Input, "name"),
		ReplyTo:  strInput(rc.Input, "replyTo"),
		Subject:  subject,
		Text:     textBody,
		HTML:     htmlBody,
		Provider: strings.ToLower(strInput(rc.Input, "provider")),
		List:     strInput(rc.Input, "list"),
		Key:      strInput(rc.Input, "idempotencyKey"),
	}
	posted, err := emailSend(cloud.For(ctx, org), letter)
	if err != nil {
		return nil, fmt.Errorf("email send: %w", err)
	}
	if posted == nil {
		return nil, fmt.Errorf("email send: empty response from email service")
	}
	out := map[string]any{
		"org": org,
		"to":  to,
	}
	if posted.Refused != "" {
		out["sent"] = false
		out["refused"] = posted.Refused
		return out, nil
	}
	out["sent"] = true
	out["message"] = posted.Message
	return out, nil
}
