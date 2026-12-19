package notify

// A caller that loses the answer to "send this" (a timeout, a 502, a dropped
// connection) must be able to retry without the person getting the message twice.
// These hold what lets it, through the routes notify serves: the same
// Idempotency-Key sends once, even when the two sends arrive together; the same key
// with another message is 409; a key under which nothing went out sends again, and
// one under which a provider did not answer stays claimed; and a key is one org's. The
// rule itself is sdk/once's, and its own tests hold it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinburke/rest/resterror"
	"hanzo.ai/cloud/sdk"
	_ "hanzo.ai/cloud/sdk/kit/master"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/once"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// testMaster is the data-plane master a test deployment is given (cloud.Deps.MasterKey).
var testMaster = bytes.Repeat([]byte{0x5a}, 32)

// keyedApp mounts notify the way the host does — behind cloud.Bridge, with a data
// directory and a master — for two orgs whose only email provider is postbox, which
// records every message it is handed. The claims are a SQLite file here; the same
// claim code runs on both engines in apps/tel's suite (sdk/once).
func keyedApp(t *testing.T) *zip.App {
	t.Helper()
	t.Setenv(locus.Env, "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	kms := fakeKMS{m: map[string]string{
		"orgs/acme/notify/postbox/token":   "tok",
		"orgs/globex/notify/postbox/token": "tok",
	}}
	if err := Use(app, cloud.Deps{KMS: kms, MasterKey: testMaster}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })
	return app
}

// sendKeyed serves the routes over a claims store of their own, with send standing
// in for every provider, so a test decides when and how a send comes back. Each org
// holds a postbox account, which is the one a keyed send names.
func sendKeyed(t *testing.T, send func(ctx context.Context, org, channel, provider string, to []string, subject, body string) (string, error)) *zip.App {
	t.Helper()
	t.Setenv(locus.Env, "")
	st, err := openStore(t.TempDir(), testMaster, nil)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	kms := fakeKMS{m: map[string]string{
		"orgs/acme/notify/postbox/token":   "tok",
		"orgs/globex/notify/postbox/token": "tok",
	}}
	routes(app, &service{log: luxlog.New("test"), kms: kms, send: send, keys: st.keys})
	return app
}

func receipt(text string) map[string]any {
	return map[string]any{"to": []string{"ana@acme.test"}, "channel": "email", "subject": "Receipt", "body": text}
}

func messageID(t *testing.T, raw []byte) string {
	t.Helper()
	var out notifyOutcome
	if err := json.Unmarshal(raw, &out); err != nil || out.MessageID == "" {
		t.Fatalf("not an outcome: %s (%v)", raw, err)
	}
	return out.MessageID
}

func TestASendUnderOneKeyGoesOutOnce(t *testing.T) {
	app := keyedApp(t)
	before := len(posted)
	c1, b1 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-1", receipt("paid"))
	c2, b2 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-1", receipt("paid"))
	if c1 != http.StatusOK || c2 != http.StatusOK {
		t.Fatalf("first %d %s, repeat %d %s, want 200 both", c1, b1, c2, b2)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("the repeat answered another send: %s then %s", b1, b2)
	}
	if n := len(posted) - before; n != 1 {
		t.Fatalf("the provider was handed %d messages, want 1", n)
	}
}

func TestAKeyUsedForAnotherSendIsRefused(t *testing.T) {
	app := keyedApp(t)
	before := len(posted)
	if c, b := postKeyed(t, app, "/v1/notify/send/email?sync=true", "acme", "u_acme", "k-2", receipt("paid")); c != http.StatusOK {
		t.Fatalf("first: %d %s", c, b)
	}
	if c, b := postKeyed(t, app, "/v1/notify/send/email?sync=true", "acme", "u_acme", "k-2", receipt("refunded")); c != http.StatusConflict {
		t.Fatalf("another message under the same key: %d %s, want 409", c, b)
	}
	if n := len(posted) - before; n != 1 {
		t.Fatalf("the provider was handed %d messages, want 1", n)
	}
}

func TestAnotherOrgsKeyIsItsOwn(t *testing.T) {
	app := keyedApp(t)
	before := len(posted)
	c1, b1 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-3", receipt("paid"))
	c2, b2 := postKeyed(t, app, "/v1/notify/send?sync=true", "globex", "u_globex", "k-3", receipt("paid"))
	if c1 != http.StatusOK || c2 != http.StatusOK {
		t.Fatalf("acme %d %s, globex %d %s, want 200 both", c1, b1, c2, b2)
	}
	if messageID(t, b1) == messageID(t, b2) {
		t.Fatalf("globex was answered acme's send: %s", b2)
	}
	if n := len(posted) - before; n != 2 {
		t.Fatalf("the provider was handed %d messages, want 2: one per org", n)
	}
}

// Every recipient failed, so nothing went out: the claim is given back and the same
// key sends again. The send that went out is then the one a repeat answers.
func TestAKeyUnderWhichNothingWentOutSendsAgain(t *testing.T) {
	var calls atomic.Int32
	var down atomic.Bool
	down.Store(true)
	app := sendKeyed(t, func(context.Context, string, string, string, []string, string, string) (string, error) {
		calls.Add(1)
		if down.Load() {
			return "postbox", &resterror.Error{Title: "provider down", Status: http.StatusBadRequest}
		}
		return "postbox", nil
	})
	c1, b1 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-4", receipt("paid"))
	if c1 != http.StatusOK || !strings.Contains(string(b1), `"status":"failed"`) {
		t.Fatalf("first: %d %s, want 200 failed", c1, b1)
	}
	down.Store(false)
	c2, b2 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-4", receipt("paid"))
	if c2 != http.StatusOK || !strings.Contains(string(b2), `"status":"sent"`) {
		t.Fatalf("retry after nothing went out: %d %s, want 200 sent", c2, b2)
	}
	c3, b3 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-4", receipt("paid"))
	if c3 != http.StatusOK || !bytes.Equal(b2, b3) {
		t.Fatalf("repeat of the send that went out: %d %s, want %s", c3, b3, b2)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("the provider was asked %d times, want 2: the failure and the retry", n)
	}
}

// Two sends under one key at once: the second meets the first's claim while the
// first is still with the provider, and is 409. The provider is asked once, and a
// repeat after the first finishes answers what it answered.
func TestTwoSendsUnderOneKeyAtOnceGoOutOnce(t *testing.T) {
	var calls atomic.Int32
	inside := make(chan struct{}, 1)
	release := make(chan struct{})
	app := sendKeyed(t, func(context.Context, string, string, string, []string, string, string) (string, error) {
		calls.Add(1)
		inside <- struct{}{}
		<-release
		return "postbox", nil
	})
	type answer struct {
		code int
		body []byte
		err  error
	}
	first := make(chan answer, 1)
	go func() {
		c, b, err := request(app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-5", receipt("paid"))
		first <- answer{c, b, err}
	}()
	select {
	case <-inside:
	case a := <-first:
		t.Fatalf("the first send answered before it reached the provider: %d %s %v", a.code, a.body, a.err)
	case <-time.After(10 * time.Second):
		t.Fatal("the first send never reached the provider")
	}
	c2, b2 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-5", receipt("paid"))
	close(release)
	if c2 != http.StatusConflict {
		t.Fatalf("a send under a key another send holds: %d %s, want 409", c2, b2)
	}
	a := <-first
	if a.err != nil || a.code != http.StatusOK {
		t.Fatalf("first: %d %s %v, want 200", a.code, a.body, a.err)
	}
	c3, b3 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-5", receipt("paid"))
	if c3 != http.StatusOK || !bytes.Equal(a.body, b3) {
		t.Fatalf("repeat after the first finished: %d %s, want %s", c3, b3, a.body)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("the provider was asked %d times, want 1", n)
	}
}

// A provider that did not answer may have delivered, so the key stays claimed and every
// repeat is told so. A key under which a recipient was sent is kept whole, whatever
// became of the others: the repeat answers the first send and asks no provider again.
func TestAProviderThatDidNotAnswerKeepsTheKey(t *testing.T) {
	var calls atomic.Int32
	app := sendKeyed(t, func(_ context.Context, _, _, _ string, to []string, _, _ string) (string, error) {
		calls.Add(1)
		if to[0] == "b@acme.test" {
			return "postbox", errors.New("read tcp: i/o timeout")
		}
		return "postbox", nil
	})
	post := func(key string, to ...string) (int, []byte) {
		return postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", key, map[string]any{
			"to": to, "channel": "email", "subject": "Receipt", "body": "paid"})
	}
	for range 3 {
		if c, b := post("k-6", "b@acme.test"); c != http.StatusConflict || !strings.Contains(string(b), once.Stuck) {
			t.Fatalf("a timeout under a key: %d %s, want 409 %s", c, b, once.Stuck)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("the provider was asked %d times, want 1", n)
	}

	calls.Store(0)
	c1, b1 := post("k-7", "a@acme.test", "b@acme.test")
	c2, b2 := post("k-7", "a@acme.test", "b@acme.test")
	if c1 != http.StatusOK || c2 != http.StatusOK || !bytes.Equal(b1, b2) || !strings.Contains(string(b1), `"status":"sent"`) {
		t.Fatalf("a batch with one sent: %d %s, repeat %d %s, want the same 200 twice", c1, b1, c2, b2)
	}
	if !strings.Contains(string(b1), `"status":"unknown"`) || strings.Contains(string(b1), `"status":"failed"`) {
		t.Fatalf("the recipient that timed out: %s, want it unknown and not failed", b1)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("the provider was asked %d times, want 2: one per recipient, once", n)
	}

	// With no key a timeout is a 200, never a conflict, and as unknown as it is under one.
	if c, b := post("", "b@acme.test"); c != http.StatusOK || !strings.Contains(string(b), `"status":"unknown"`) {
		t.Fatalf("a timeout without a key: %d %s, want 200 unknown", c, b)
	}
}

// What a hung-up client leaves behind is a record, not a stuck key; and a record made
// before the account was kept with it is still read.
func TestARecordOutlivesItsRequest(t *testing.T) {
	t.Setenv(locus.Env, "")
	st, err := openStore(t.TempDir(), testMaster, nil)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &service{log: luxlog.New("test"), keys: st.keys}
	never := func() (attempt, error) { t.Fatal("sent again"); return attempt{}, nil }

	ctx, hangUp := context.WithCancel(context.Background())
	facts := once.Facts("hung")
	if _, err := s.keyed(ctx, "acme", "k-hung", facts, func() (attempt, error) {
		hangUp()
		return attempt{out: &notifyDelivery{Items: []notifyOutcome{{MessageID: "m-1", Status: "sent"}}}, account: "postbox"}, nil
	}); err != nil {
		t.Fatalf("first: %v", err)
	}
	if got, err := s.keyed(context.Background(), "acme", "k-hung", facts, never); err != nil || got.Items[0].MessageID != "m-1" {
		t.Fatalf("repeat: %v %v, want the first send's answer", got, err)
	}

	facts = once.Facts("old")
	if _, err := once.Do(context.Background(), st.keys, sending, "acme", "k-old", facts,
		func(string) (*int, error) { return nil, nil },
		func() (*int, string, error) { return nil, `[{"message_id":"m-old","status":"sent"}]`, nil }); err != nil {
		t.Fatalf("old record: %v", err)
	}
	if got, err := s.keyed(context.Background(), "acme", "k-old", facts, never); err != nil || got.Items[0].MessageID != "m-old" {
		t.Fatalf("old record repeat: %v %v, want m-old", got, err)
	}
}

// Shutdown closes the claims store opened lazily on first keyed send.
func TestShutdownClosesTheClaims(t *testing.T) {
	app := keyedApp(t)
	if opened != nil {
		t.Fatal("Use eagerly opened claims store at boot; expected lazy open on first keyed send")
	}
	code, body := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-shutdown", receipt("paid"))
	if code != http.StatusOK {
		t.Fatalf("keyed send: %d %s", code, body)
	}
	openedMu.Lock()
	st := opened
	openedMu.Unlock()
	if st == nil {
		t.Fatal("keyed send opened no claims store")
	}
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := st.db.Ping(); err == nil {
		t.Fatal("the claims store is still open after Shutdown")
	}
}
