package cloud

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/account"
	"zap-proto.io/zip"
)

func TestPaidStanding(t *testing.T) {
	ctx := context.Background()
	orgPayer := account.PayerOf("", "acme")
	signupPayer := account.Person(account.SignupOrg, "alice")

	resetPeers := func(t *testing.T, p Peers) {
		t.Helper()
		prev := peersOf()
		SetPeers(p)
		InvalidateTier("")
		t.Cleanup(func() {
			SetPeers(prev)
			InvalidateTier("")
		})
	}

	t.Run("unattributable payer fails closed", func(t *testing.T) {
		resetPeers(t, Peers{TierOf: func(context.Context, string) (string, error) { return "pro", nil }})
		paid, err := PaidStanding(ctx, nil, account.Account{}, "git_private")
		if err != nil || paid {
			t.Fatalf("got paid=%v err=%v, want false, nil", paid, err)
		}
	})

	t.Run("superadmin always admitted", func(t *testing.T) {
		resetPeers(t, Peers{TierOf: func(context.Context, string) (string, error) { return "free", nil }})
		sctx := zip.WithCaller(ctx, zip.Caller{Org: "acme", User: "u1", Admin: true})
		paid, err := PaidStanding(sctx, nil, orgPayer, "git_private")
		if err != nil || !paid {
			t.Fatalf("got paid=%v err=%v, want true, nil", paid, err)
		}
	})

	t.Run("paid tier admitted", func(t *testing.T) {
		resetPeers(t, Peers{TierOf: func(context.Context, string) (string, error) { return "pro", nil }})
		paid, err := PaidStanding(ctx, nil, orgPayer, "git_private")
		if err != nil || !paid {
			t.Fatalf("got paid=%v err=%v, want true, nil", paid, err)
		}
	})

	t.Run("free tier with no funded wallet denied", func(t *testing.T) {
		resetPeers(t, Peers{TierOf: func(context.Context, string) (string, error) { return "free", nil }})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"available":0,"balance":0,"currency":"usd"}`))
		}))
		defer srv.Close()
		bill := NewMeter(Deps{Metering: mustClient(t, srv.URL)}, "git")
		paid, err := PaidStanding(ctx, bill, orgPayer, "git_private")
		if err != nil || paid {
			t.Fatalf("got paid=%v err=%v, want false, nil", paid, err)
		}
	})

	t.Run("free tier with funded prepaid wallet admitted", func(t *testing.T) {
		resetPeers(t, Peers{TierOf: func(context.Context, string) (string, error) { return "free", nil }})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"available":500,"balance":500,"currency":"usd"}`))
		}))
		defer srv.Close()
		bill := NewMeter(Deps{Metering: mustClient(t, srv.URL)}, "git")
		paid, err := PaidStanding(ctx, bill, orgPayer, "git_private")
		if err != nil || !paid {
			t.Fatalf("got paid=%v err=%v, want true, nil", paid, err)
		}
	})

	t.Run("commerce outage fails closed", func(t *testing.T) {
		resetPeers(t, Peers{TierOf: func(context.Context, string) (string, error) {
			return "", errors.New("commerce unreachable")
		}})
		paid, err := PaidStanding(ctx, nil, orgPayer, "git_private")
		if err == nil || paid {
			t.Fatalf("got paid=%v err=%v, want false, non-nil error", paid, err)
		}
	})

	t.Run("signup org checks personal subject not org pool", func(t *testing.T) {
		var gotSubject string
		resetPeers(t, Peers{TierOf: func(_ context.Context, subject string) (string, error) {
			gotSubject = subject
			return "free", nil
		}})
		paid, err := PaidStanding(ctx, nil, signupPayer, "git_private")
		if err != nil || paid {
			t.Fatalf("got paid=%v err=%v, want false, nil", paid, err)
		}
		if gotSubject != signupPayer.Subject() {
			t.Fatalf("subject = %q, want %q", gotSubject, signupPayer.Subject())
		}
	})

	t.Run("isolated unit test harness without billing stays open", func(t *testing.T) {
		resetPeers(t, Peers{})
		paid, err := PaidStanding(ctx, nil, orgPayer, "git_private")
		if err != nil || !paid {
			t.Fatalf("got paid=%v err=%v, want true, nil", paid, err)
		}
	})
}
