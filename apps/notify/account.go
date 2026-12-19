package notify

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	ntypes "github.com/hanzoai/notify/pkg/types"
)

// account.go lets an org hold several accounts with one provider and delivers
// through the next account when one refuses.
//
// An account is addressed by its provider's id, and every one after the first adds
// its number: twilio, twilio-2, twilio-3. The address is what a caller pins, the
// segment its credentials are sealed under, and the name a send answers with. The
// first account's address is the provider's id, so credentials already sealed are
// its own.

// maxAccounts bounds the accounts one org holds with one provider. The bound is what
// lets a send find them by reading, since the store it reads has no listing.
const maxAccounts = 3

// account is the address of the nth account, counting from 1, with the provider id.
func account(id string, n int) string {
	if n == 1 {
		return id
	}
	return id + "-" + strconv.Itoa(n)
}

// providerOf is the provider an account address names, or nil when it names none.
func providerOf(addr string) *provider {
	if p, ok := providers[addr]; ok {
		return p
	}
	for n := 2; n <= maxAccounts; n++ {
		if id, ok := strings.CutSuffix(addr, "-"+strconv.Itoa(n)); ok {
			return providers[id]
		}
	}
	return nil
}

// accounts is every account address that can deliver on channel, in the order a send
// tries them: each provider's first account by Rank, then each one's second. Another
// provider comes before another account with the same one, because whatever stops one
// account can stop its siblings too.
func accounts(channel ntypes.Channel) []string {
	ps := forChannel(channel)
	out := make([]string, 0, len(ps)*maxAccounts)
	for n := 1; n <= maxAccounts; n++ {
		for _, p := range ps {
			out = append(out, account(p.ID, n))
		}
	}
	return out
}

// single is the one account a keyed send uses. A provider that fails without answering
// may still have delivered, and a key's single claim cannot tell, so a send under an
// Idempotency-Key must never reach a second account. With no key, or a provider already
// named, it is the provider as given. With a key and none named, it is the first account
// the org has configured, which is where sendNext would have begun.
//
// It answers pick's refusal when there is none, or errCredentials when an account's
// credentials could not be read: never an empty account, which would hand the send to
// sendNext and its failover.
func (s *service) single(ctx context.Context, org, channel, provider, key string) (string, error) {
	if key == "" || provider != "" {
		return provider, nil
	}
	return s.pick(ctx, org, channel)
}

// sendNext delivers one message to one recipient through the first of the org's
// accounts that takes it. Accounts missing a required credential are passed over, and
// one is read only once every account before it has refused.
//
// An account that fails without answering may still have delivered, so the recipient
// can get the message twice. A caller that must not repeat one sends under an
// Idempotency-Key, which uses a single account.
//
// It answers the last account tried, and every refusal when none took the message.
func (s *service) sendNext(ctx context.Context, org, channel, to, subject, body, text string, headers map[string]string) (svc, id string, err error) {
	var refused []error
	for _, addr := range accounts(ntypes.Channel(channel)) {
		creds, err := s.creds(ctx, org, addr)
		if err != nil {
			// An account that could not be read is not one that is missing: the send
			// stops here and does not carry on to the next.
			if len(refused) == 0 {
				return "", "", unsent{err}
			}
			return svc, "", errors.Join(append(refused, err)...)
		}
		if !hasKeys(creds, providerOf(addr).Needs...) {
			continue
		}
		svc = addr
		n, err := open(addr, creds, []string{to})
		if err == nil {
			if id, err = deliverWith(ctx, n, channel, subject, body, text, headers); err == nil {
				return addr, id, nil
			}
		}
		refused = append(refused, fmt.Errorf("%s: %w", addr, err))
		if s.log != nil {
			// A provider's error can quote the recipient; the log does not.
			s.log.Warn("notify: account did not take the message", "org", org, "channel", channel,
				"account", addr, "err", strings.ReplaceAll(err.Error(), to, "…"))
		}
		if ctx.Err() != nil {
			break
		}
	}
	if len(refused) == 0 {
		// Nothing is configured, and pick words that refusal.
		_, err := s.pick(ctx, org, channel)
		return "", "", err
	}
	return svc, "", errors.Join(refused...)
}
