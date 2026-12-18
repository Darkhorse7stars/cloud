// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

// The relay asks this op from another binary: the owner of a live source is
// answered yes, and another person, another org and a revoked source no.
func TestOwnsAnswersForTheOwnerOnly(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		mounted = r.svc
		t.Cleanup(func() { mounted = nil })
		dev := newDevice(t)
		id := r.link("alice", "acme", dev)
		ask := func(org, user string) *client.SourceOwned {
			t.Helper()
			ctx := zip.WithCaller(context.Background(), zip.Caller{Org: org, User: user})
			out, err := owns(ctx, &client.SourceOwnsIn{ID: id, Subject: user})
			if err != nil {
				t.Fatalf("owns %s/%s: %v", org, user, err)
			}
			return out
		}
		if out := ask("acme", "alice"); !out.Owned || out.PublicKey != dev.pub {
			t.Fatalf("the owner was refused or missing public key: %+v", out)
		}
		if out := ask("acme", "bob"); out.Owned || out.PublicKey != "" {
			t.Fatalf("someone other than the owner was answered yes or leaked key: %+v", out)
		}
		if out := ask("other", "alice"); out.Owned || out.PublicKey != "" {
			t.Fatalf("another org was answered yes or leaked key: %+v", out)
		}
		if code, _ := r.as("DELETE", "/v1/devices/"+id, "alice", "acme", nil); code != 200 {
			t.Fatalf("revoke: %d", code)
		}
		if out := ask("acme", "alice"); out.Owned || out.PublicKey != "" {
			t.Fatalf("a revoked source is still owned: %+v", out)
		}
	})
}

// A caller that records a device on a machine (apps/agents) reads "not owned" as
// a refusal and an error as the registry being unreachable, so the two never
// blur: a person's live device is owned, an application's fleet node is never a
// person's (no error), and a registry that cannot answer is a 503.
func TestOwnsTellsAFaultFromNotOwned(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		mounted = r.svc
		t.Cleanup(func() { mounted = nil })
		mine := r.link("alice", "acme", newDevice(t))
		node := r.linkNode(grid, newDevice(t), "dgx")
		ask := func(user, id string) (*client.SourceOwned, error) {
			ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: user})
			return owns(ctx, &client.SourceOwnsIn{ID: id, Subject: user})
		}
		if out, err := ask("alice", mine); err != nil || !out.Owned {
			t.Fatalf("the owner: %+v %v", out, err)
		}
		if out, err := ask(grid, node); err != nil || out.Owned {
			t.Fatalf("the application's own node: %+v %v", out, err)
		}
		if out, err := ask("alice", node); err != nil || out.Owned {
			t.Fatalf("a person naming the fleet node: %+v %v", out, err)
		}
		mounted = nil
		var he *zip.HTTPError
		if out, err := ask("alice", mine); !errors.As(err, &he) || he.Status != http.StatusServiceUnavailable {
			t.Fatalf("an unreachable registry: want 503, got %+v %v", out, err)
		}
	})
}

func TestDispatchAndReleaseRPC(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		x := newReady(t)
		mounted = x.r.svc
		t.Cleanup(func() { mounted = nil })

		ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "alice"})
		// Explicit provider + instance grant.
		out, err := dispatchRPC(ctx, &client.SourceDispatchIn{
			ID: x.id, Subject: "alice", Provider: "claude", Instance: "claude-1",
		})
		if err != nil {
			t.Fatalf("dispatchRPC: %v", err)
		}
		if out.Zap != "https://mac.example/zap" || out.Provider != "claude" || out.Instance != "claude-1" || !strings.HasPrefix(out.Lease, "lse_") {
			t.Fatalf("unexpected route: %+v", out)
		}

		// Second dispatch while leased is refused 409 busy.
		if _, err := dispatchRPC(ctx, &client.SourceDispatchIn{
			ID: x.id, Subject: "alice", Provider: "claude", Instance: "claude-1",
		}); err == nil {
			t.Fatal("expected busy refusal")
		} else {
			var he *zip.HTTPError
			if !errors.As(err, &he) || he.Status != http.StatusConflict || he.Code != "busy" {
				t.Fatalf("want 409 busy, got %v", err)
			}
		}

		// Another person cannot release or dispatch.
		bobCtx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "bob"})
		if _, err := releaseRPC(bobCtx, &client.SourceLeaseIn{ID: x.id, Subject: "bob", Lease: out.Lease}); err == nil {
			t.Fatal("bob released alice's lease")
		}
		if _, err := dispatchRPC(bobCtx, &client.SourceDispatchIn{ID: x.id, Subject: "bob", Provider: "claude", Instance: "claude-1"}); err == nil {
			t.Fatal("bob dispatched alice's desktop")
		}

		// Owner releases lease; then HIP-1350 instance-only shorthand (provider="claude-1", instance="") works.
		rel, err := releaseRPC(ctx, &client.SourceLeaseIn{ID: x.id, Subject: "alice", Lease: out.Lease})
		if err != nil || !rel.Released || rel.Lease != out.Lease {
			t.Fatalf("releaseRPC: %+v %v", rel, err)
		}
		out2, err := dispatchRPC(ctx, &client.SourceDispatchIn{
			ID: x.id, Subject: "alice", Provider: "claude-1",
		})
		if err != nil {
			t.Fatalf("shorthand dispatchRPC: %v", err)
		}
		if out2.Provider != "claude" || out2.Instance != "claude-1" || !strings.HasPrefix(out2.Lease, "lse_") {
			t.Fatalf("unexpected shorthand route: %+v", out2)
		}

		// Machine token is refused 403.
		appCtx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "app:acme/ci"})
		if _, err := dispatchRPC(appCtx, &client.SourceDispatchIn{ID: x.id, Subject: "app:acme/ci", Provider: "claude", Instance: "claude-1"}); err == nil {
			t.Fatal("machine token allowed to dispatch")
		} else {
			var he *zip.HTTPError
			if !errors.As(err, &he) || he.Status != http.StatusForbidden {
				t.Fatalf("want 403, got %v", err)
			}
		}
	})
}
