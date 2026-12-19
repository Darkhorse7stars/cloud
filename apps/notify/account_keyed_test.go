package notify

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	_ "hanzo.ai/cloud/sdk/kit/master"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/once"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// accountApp serves the send routes for org acme, whose relay accounts hold tokens, with
// the real delivery behind them: a refused send is the relay's, not a stand-in's.
func accountApp(t *testing.T, tokens map[string]string) *zip.App {
	t.Helper()
	m := map[string]string{}
	for addr, tok := range tokens {
		m["orgs/acme/notify/"+addr+"/token"] = tok
	}
	return accountAppOn(t, fakeKMS{m: m})
}

// accountAppOn is accountApp over a store the test supplies.
func accountAppOn(t *testing.T, kms secret.Store) *zip.App {
	t.Helper()
	t.Setenv(locus.Env, "")
	st, err := openStore(t.TempDir(), testMaster, nil)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &service{log: luxlog.New("test"), kms: kms, keys: st.keys}
	s.send = func(ctx context.Context, org, channel, provider string, to []string, subject, body string) (string, error) {
		svc, _, err := s.sendReal(ctx, org, channel, provider, to, subject, body, "", nil)
		return svc, err
	}
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	routes(app, s)
	return app
}

// flaky is a store that cannot be reached for the refs down names: a transport error,
// as a KMS that is restarting answers, and not the store's "not found".
type flaky struct {
	fakeKMS
	down func(ref string) bool
}

func (f flaky) GetSecret(ctx context.Context, ref string) ([]byte, error) {
	if f.down(ref) {
		return nil, errors.New("kms: connection reset by peer")
	}
	return f.fakeKMS.GetSecret(ctx, ref)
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

const stuckCode = `"` + once.Stuck + `"`

// A provider that times out may have delivered. The key stays claimed, and the retry is
// told so, whatever else the org holds: the send is not made again, on this account or
// on the next.
func TestATimeoutAfterDeliveryIsNeverSentTwice(t *testing.T) {
	app := accountApp(t, map[string]string{"relay": "late", "relay-2": "good"})
	relayed = nil
	for i, want := range []string{"first", "retry", "another retry"} {
		code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-late", relaySend("+15550001111"))
		if code != http.StatusConflict || !strings.Contains(string(body), stuckCode) {
			t.Fatalf("%s (%d): %d %s, want 409 %s", want, i, code, body, once.Stuck)
		}
	}
	if !slices.Equal(relayed, []string{"late"}) {
		t.Fatalf("the relays were handed %v, want the one send alone", relayed)
	}
}

// The peer plane names no account either. A provider that times out may have delivered,
// and the retry is told so; one that refuses the request took nothing, and the key is
// free to send again.
func TestAPeerSendKeepsTheKeyOnlyWhenTheMessageMayHaveGone(t *testing.T) {
	t.Setenv(locus.Env, "")
	st, err := openStore(t.TempDir(), testMaster, nil)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	token := map[string]string{"orgs/acme/notify/courier/token": "late"}
	s := &service{log: luxlog.New("test"), keys: st.keys, kms: fakeKMS{m: token}}
	req := &client.Send{Org: "acme", Channel: "sms", To: "+15550001111", Body: "hi", IdempotencyKey: "k-peer"}
	var he *zip.HTTPError

	couriered = nil
	if _, err := send(context.Background(), s, req); err == nil {
		t.Fatal("a timeout was answered as a delivery")
	}
	for range 2 {
		if _, err := send(context.Background(), s, req); !errors.As(err, &he) || he.Code != once.Stuck || he.Status != http.StatusConflict {
			t.Fatalf("retry after a timeout = %v, want 409 %s", err, once.Stuck)
		}
	}
	if !slices.Equal(couriered, []string{"late"}) {
		t.Fatalf("the provider was handed %v, want the one send alone", couriered)
	}

	couriered = nil
	token["orgs/acme/notify/courier/token"] = "refuse"
	req.IdempotencyKey = "k-peer-2"
	if _, err := send(context.Background(), s, req); err == nil {
		t.Fatal("a refusal was answered as a delivery")
	}
	token["orgs/acme/notify/courier/token"] = "good"
	if out, err := send(context.Background(), s, req); err != nil || out.Provider != "courier" {
		t.Fatalf("retry after a refusal = %+v, %v, want it sent", out, err)
	}
	if !slices.Equal(couriered, []string{"refuse", "good"}) {
		t.Fatalf("the provider was handed %v, want the refusal and then the send", couriered)
	}
}

// A refusal the provider made of the request sent nothing: the key is given back and the
// retry goes out. The same key and a different account is never tried between the two.
func TestARefusalFreesTheKey(t *testing.T) {
	m := map[string]string{"orgs/acme/notify/relay/token": "bad", "orgs/acme/notify/relay-2/token": "spare"}
	app := accountAppOn(t, fakeKMS{m: m})
	relayed = nil
	for range 2 {
		code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-bad", relaySend("+15550001111"))
		if code != http.StatusOK || !strings.Contains(string(body), `"status":"failed"`) {
			t.Fatalf("%d %s, want 200 failed", code, body)
		}
	}
	m["orgs/acme/notify/relay/token"] = "good"
	code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-bad", relaySend("+15550001111"))
	if code != http.StatusOK || !strings.Contains(string(body), `"status":"sent"`) {
		t.Fatalf("%d %s, want 200 sent", code, body)
	}
	if !slices.Equal(relayed, []string{"bad", "bad", "good"}) {
		t.Fatalf("the relays were handed %v, want the refusals and then the first account alone", relayed)
	}
}

// A store that cannot be read is not a store that holds nothing. The first account's
// credentials are out of reach for a moment: the keyed retry is refused (503), it does
// not pass over that account to the second, and it goes out through the first once it
// can be read.
func TestAKmsFaultOnRetryDoesNotSwitchAccounts(t *testing.T) {
	m := map[string]string{"orgs/acme/notify/relay/token": "bad", "orgs/acme/notify/relay-2/token": "spare"}
	var down atomic.Bool
	app := accountAppOn(t, flaky{fakeKMS{m: m}, func(ref string) bool {
		return down.Load() && ref == "orgs/acme/notify/relay/token"
	}})
	relayed = nil
	if code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-kms", relaySend("+15550001111")); code != http.StatusOK {
		t.Fatalf("first: %d %s", code, body)
	}
	down.Store(true)
	if code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-kms", relaySend("+15550001111")); code != http.StatusServiceUnavailable {
		t.Fatalf("retry while the store is down: %d %s, want 503", code, body)
	}
	down.Store(false)
	m["orgs/acme/notify/relay/token"] = "good"
	if code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-kms", relaySend("+15550001111")); code != http.StatusOK || !strings.Contains(string(body), `"status":"sent"`) {
		t.Fatalf("retry after it came back: %d %s, want 200 sent", code, body)
	}
	if !slices.Equal(relayed, []string{"bad", "good"}) {
		t.Fatalf("the relays were handed %v, want the first account twice and never the second", relayed)
	}
}

// pick and the failover read the same way: an account that cannot be read stops the
// choice, it is not passed over.
func TestAnAccountThatCannotBeReadIsNotPassedOver(t *testing.T) {
	m := map[string]string{"orgs/acme/notify/relay/token": "good", "orgs/acme/notify/relay-2/token": "spare"}
	s := &service{kms: flaky{fakeKMS{m: m}, func(ref string) bool { return ref == "orgs/acme/notify/relay/token" }}}
	relayed = nil
	if got, err := s.pick(t.Context(), "acme", string(relayChannel)); err == nil {
		t.Fatalf("pick = %q, want the first account's read fault", got)
	}
	if _, err := sendRelay(t, s, "", "+15550001111"); err == nil || len(relayed) != 0 {
		t.Fatalf("unkeyed send: %v after %d sends, want a fault and none sent", err, len(relayed))
	}
}

// A keyed send that cannot name its account sends nothing, and does not hand the send to
// the failover, which reads the store again and could find an account the pick did not.
func TestAKeyedSendThatCannotPickDoesNotFailOver(t *testing.T) {
	m := map[string]string{"orgs/acme/notify/relay/token": "bad", "orgs/acme/notify/relay-2/token": "spare"}
	var reads atomic.Int32
	app := accountAppOn(t, flaky{fakeKMS{m: m}, func(string) bool { return reads.Add(1) <= 3 }})
	relayed = nil
	code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-pick", relaySend("+15550001111"))
	if code != http.StatusServiceUnavailable || len(relayed) != 0 {
		t.Fatalf("%d %s after %d sends (%v), want 503 and none sent", code, body, len(relayed), relayed)
	}
}
