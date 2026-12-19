package notify

import (
	"context"
	"net/http"
	"slices"
	"testing"

	luxlog "lux.network/log"
	"hanzo.ai/cloud/sdk"
	_ "hanzo.ai/cloud/sdk/kit/master"
	"hanzo.ai/cloud/sdk/locus"
	"zap-proto.io/zip"
)

// accountApp serves the send routes for org acme, whose relay accounts hold tokens, with
// the real delivery behind them: a refused send is the relay's, not a stand-in's.
func accountApp(t *testing.T, tokens map[string]string) *zip.App {
	t.Helper()
	t.Setenv(locus.Env, "")
	st, err := openStore(t.TempDir(), testMaster, nil)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := map[string]string{}
	for addr, tok := range tokens {
		m["orgs/acme/notify/"+addr+"/token"] = tok
	}
	s := &service{log: luxlog.New("test"), kms: fakeKMS{m: m}, keys: st.keys}
	s.send = func(ctx context.Context, org, channel, provider string, to []string, subject, body string) (string, error) {
		svc, _, err := s.sendReal(ctx, org, channel, provider, to, subject, body, "", nil)
		return svc, err
	}
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	routes(app, s)
	return app
}

func relaySend(to ...string) map[string]any {
	return map[string]any{"to": to, "channel": string(relayChannel), "body": "hi"}
}

// An account that refuses may still have delivered, and a key's one claim cannot tell.
// So a send under an Idempotency-Key keeps to the first account, for every recipient,
// and the same send without a key goes on to the next account.
func TestAKeyedSendNeverFailsOverToAnotherAccount(t *testing.T) {
	app := accountApp(t, map[string]string{"relay": "bad", "relay-2": "good"})

	relayed = nil
	if code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "", relaySend("+15550001111")); code != http.StatusOK {
		t.Fatalf("unkeyed: %d %s", code, body)
	}
	if !slices.Equal(relayed, []string{"bad", "good"}) {
		t.Fatalf("unkeyed tried %v, want the first account and then the next", relayed)
	}

	relayed = nil
	if code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-one", relaySend("+15550001111")); code != http.StatusOK {
		t.Fatalf("keyed: %d %s", code, body)
	}
	if !slices.Equal(relayed, []string{"bad"}) {
		t.Fatalf("keyed tried %v, want the first account alone", relayed)
	}

	relayed = nil
	if code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-two", relaySend("+15550001111", "+15550002222")); code != http.StatusOK {
		t.Fatalf("keyed to two: %d %s", code, body)
	}
	if !slices.Equal(relayed, []string{"bad", "bad"}) {
		t.Fatalf("keyed to two tried %v, want each recipient on the first account", relayed)
	}
}

// With nothing configured the keyed send is refused as it always was: a failed outcome
// in a 200, and no account tried.
func TestAKeyedSendWithNoAccountIsRefusedAsBefore(t *testing.T) {
	app := accountApp(t, nil)
	relayed = nil
	code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-none", relaySend("+15550001111"))
	if code != http.StatusOK || len(relayed) != 0 {
		t.Fatalf("%d %s after %d sends, want a 200 outcome and none sent", code, body, len(relayed))
	}
}
