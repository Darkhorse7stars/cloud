package auto

import (
	"context"
	"strings"
	"testing"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/internal/sqltest"
)

func TestInboxActions(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		_ = newApp(t)

		// All four marketing/growth/credit decision scopes queue cleanly into
		// automations_inbox_cards + automations_approvals + automations_task_continuations.
		for _, scope := range []string{ScopeSocialPost, ScopeCampaignSend, ScopeOutreachSend, ScopeCreditGrant} {
			out, err := runInboxRequestApproval(context.Background(), provider.RunContext{
				Org: "hanzo",
				Input: map[string]any{
					"title":             "Approve " + scope,
					"scope":             scope,
					"summary":           "Draft ready for Antje review.",
					"why":               "Human approval required before outbound execution.",
					"recommendedAction": "Approve or edit in Inbox",
					"agent":             "hanzo-mkt",
					"metadata":          map[string]any{"workflow": "hanzo-mkt-test", "channel": "x"},
				},
			})
			if err != nil {
				t.Fatalf("scope %q request_approval failed: %v", scope, err)
			}
			m, ok := out.(map[string]any)
			if !ok {
				t.Fatalf("scope %q output type = %T, want map", scope, out)
			}
			cardID, _ := m["cardId"].(string)
			apprID, _ := m["approvalId"].(string)
			taskID, _ := m["taskId"].(string)
			digest, _ := m["paramsDigest"].(string)
			if cardID == "" || apprID == "" || taskID == "" || len(digest) != 64 {
				t.Fatalf("scope %q unexpected output: %+v", scope, m)
			}
			// Verify persisted in the org's store and isolated from other orgs.
			card, err := mounted.State.store.GetInboxCard(context.Background(), "hanzo", cardID)
			if err != nil {
				t.Fatalf("GetInboxCard(%q): %v", cardID, err)
			}
			if card.Scope != scope || card.ApprovalID != apprID || card.Status != CardStatusNeedsYou {
				t.Fatalf("persisted card = %+v", card)
			}
			if _, err := mounted.State.store.GetInboxCard(context.Background(), "other-org", cardID); err == nil {
				t.Fatalf("cross-org GetInboxCard succeeded for %q", cardID)
			}
		}

		// Forbidden, wildcard, and unknown scopes fail closed.
		for _, badScope := range []string{"", "*", "prod.deploy", "social.*", "unknown.action"} {
			if _, err := runInboxRequestApproval(context.Background(), provider.RunContext{
				Org:   "hanzo",
				Input: map[string]any{"title": "Bad", "scope": badScope},
			}); err == nil {
				t.Errorf("badScope %q was admitted, want error", badScope)
			}
		}

		// inbox.notify posts read and todo cards and refuses decision cards.
		for _, kind := range []string{"", "read", "todo"} {
			out, err := runInboxNotify(context.Background(), provider.RunContext{
				Org: "hanzo",
				Input: map[string]any{
					"title":   "Credit grant receipt",
					"type":    kind,
					"summary": "$30 starter credit granted",
				},
			})
			if err != nil {
				t.Fatalf("inbox.notify(%q): %v", kind, err)
			}
			m := out.(map[string]any)
			if m["cardId"] == "" || m["org"] != "hanzo" {
				t.Fatalf("inbox.notify(%q) = %+v", kind, m)
			}
		}
		if _, err := runInboxNotify(context.Background(), provider.RunContext{
			Org:   "hanzo",
			Input: map[string]any{"title": "Sneaky", "type": "decision"},
		}); err == nil || !strings.Contains(err.Error(), "request_approval") {
			t.Fatalf("inbox.notify(decision) = %v, want refusal", err)
		}
	})
}
