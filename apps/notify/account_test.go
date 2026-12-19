package notify

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	ntypes "github.com/hanzoai/notify/pkg/types"
	"github.com/kevinburke/rest/resterror"
)

// relayChannel is served by relay alone, so these tests see no shipped provider.
const relayChannel = ntypes.Channel("relay")

// relay delivers unless its token says otherwise, and records the tokens it was sent
// with. "bad" is a provider's refusal of the request (a 401): nothing was sent. "late"
// is a message that was delivered and whose answer never arrived (a timeout).
type relay struct{ token string }

var relayed []string

func (r relay) Send(context.Context, string, string) error {
	relayed = append(relayed, r.token)
	switch r.token {
	case "bad":
		return &resterror.Error{Title: "refused for +15550001111", Status: http.StatusUnauthorized}
	case "late":
		return errors.New("read tcp: i/o timeout")
	}
	return nil
}

func init() {
	register(&provider{
		ID: "relay", Channels: []ntypes.Channel{relayChannel}, Rank: 9,
		Keys: []string{"token"}, Needs: []string{"token"},
		Open: func(c map[string]string, _ []string) (notifier, error) { return relay{c["token"]}, nil },
	})
}

func relays(tokens map[string]string) *service {
	m := map[string]string{}
	for addr, tok := range tokens {
		m["orgs/acme/notify/"+addr+"/token"] = tok
	}
	relayed = nil
	return &service{kms: fakeKMS{m: m}}
}

func sendRelay(t *testing.T, s *service, provider string, to ...string) (string, error) {
	t.Helper()
	used, _, err := s.sendReal(t.Context(), "acme", string(relayChannel), provider, to, "", "hi", "", nil)
	return used, err
}

func TestARefusedSendGoesToTheNextAccount(t *testing.T) {
	s := relays(map[string]string{"relay": "bad", "relay-3": "good"})
	used, err := sendRelay(t, s, "", "+15550001111")
	if err != nil || used != "relay-3" {
		t.Fatalf("delivered through %q, %v, want relay-3", used, err)
	}
	if !slices.Equal(relayed, []string{"bad", "good"}) {
		t.Fatalf("tried %v, want the first account and then the next", relayed)
	}
}

func TestADeliveredMessageIsSentOnce(t *testing.T) {
	s := relays(map[string]string{"relay": "good", "relay-2": "spare"})
	if used, err := sendRelay(t, s, "", "+15550001111"); err != nil || used != "relay" {
		t.Fatalf("delivered through %q, %v, want relay", used, err)
	}
	if len(relayed) != 1 {
		t.Fatalf("sent %d times, want 1", len(relayed))
	}
}

func TestEveryRefusalIsAnsweredWhenNoAccountDelivers(t *testing.T) {
	s := relays(map[string]string{"relay": "bad", "relay-2": "bad"})
	_, err := sendRelay(t, s, "", "+15550001111")
	if err == nil || !strings.Contains(err.Error(), "relay: ") || !strings.Contains(err.Error(), "relay-2: ") {
		t.Fatalf("err = %v, want both accounts named", err)
	}
}

func TestAPinnedOrSharedSendUsesOneAccount(t *testing.T) {
	for name, tc := range map[string]struct {
		pin string
		to  []string
	}{
		"pinned":             {"relay", []string{"+15550001111"}},
		"several recipients": {"", []string{"+15550001111", "+15550002222"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := relays(map[string]string{"relay": "bad", "relay-2": "good"})
			if _, err := sendRelay(t, s, tc.pin, tc.to...); err == nil || len(relayed) != 1 {
				t.Fatalf("err = %v after %d sends, want one refused send", err, len(relayed))
			}
		})
	}
}

func TestAnotherProviderComesBeforeASecondAccount(t *testing.T) {
	got := accounts(ntypes.ChannelSMS)
	if p, two := slices.Index(got, "plivo"), slices.Index(got, "twilio-2"); got[0] != "twilio" || p < 0 || two < p {
		t.Fatalf("order = %v, want twilio, plivo, then twilio-2", got)
	}
}

func TestAnAddressNamesAnAccountWithinTheBound(t *testing.T) {
	for _, addr := range []string{"twilio", "twilio-2", "twilio-3"} {
		if p := providerOf(addr); p == nil || p.ID != "twilio" {
			t.Fatalf("providerOf(%q) = %v, want twilio", addr, p)
		}
	}
	for _, addr := range []string{"", "twilio-1", "twilio-4", "twilio-02", "twilio-2-2", "nobody-2"} {
		if p := providerOf(addr); p != nil {
			t.Fatalf("providerOf(%q) = %s, want none", addr, p.ID)
		}
	}
}

func TestAnAdminSetsASecondAccountBesideTheFirst(t *testing.T) {
	kms := fakeKMS{m: map[string]string{"orgs/acme/notify/twilio/auth-token": "first"}}
	code, body := credential(t, credApp(t, kms), http.MethodPut, "/v1/notify/credentials/twilio-2/auth-token", orgAdmin, map[string]string{"value": "second"})
	if code != http.StatusOK {
		t.Fatalf("set: %d %s", code, body)
	}
	if kms.m["orgs/acme/notify/twilio/auth-token"] != "first" || kms.m["orgs/acme/notify/twilio-2/auth-token"] != "second" {
		t.Fatalf("sealed %v, want each account its own", kms.m)
	}
}
