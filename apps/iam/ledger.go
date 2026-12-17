// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"errors"
	"fmt"
	"time"

	"hanzo.ai/cloud/client"
	commercepeer "hanzo.ai/cloud/client/commerce"
	"hanzo.ai/cloud/sdk"
	iamserver "hanzo.ai/iam/server"
)

// The books IAM cannot read.
//
// IAM founds an org for a stranded sign-up when its person signs in (Settle), which moves
// the account out of the org its wallet is filed under and into one that spends its own
// pool. Money left in the old wallet is then unspendable, so IAM asks whether the wallet
// holds anything and waits for finance.Transfer to carry it. It links no ledger (cloud
// imports IAM), so this host binds the answer, as it binds the beta gate and the delivery
// transport.
//
// The ask is the one every reader of a balance makes: the commerce peer over the plane, for
// the account's own org, so a caller cannot read another tenant's books. Any failure, and a
// deployment with no commerce peer, is a hold: nothing known to be empty is moved.

// ledgerWait bounds the read on the sign-in path: a ledger that stalls must not stall a
// login, and silence is a hold rather than a release.
const ledgerWait = 3 * time.Second

// bindLedger is called at Mount, beside bindBetaGate, before IAM serves.
func bindLedger() { iamserver.BindLedger(books{}) }

// books is a value with no fields: the peer is resolved by name on every call.
type books struct{}

// Holds reports whether the wallet of owner/name in owner's books holds anything, or
// cannot be read.
func (books) Holds(ctx context.Context, owner, name string) (bool, error) {
	if owner == "" || name == "" {
		return true, errors.New("ledger: no account to read")
	}
	call, cancel := context.WithTimeout(cloud.For(ctx, owner), ledgerWait)
	defer cancel()
	bal, err := commercepeer.FinanceBalance(call, &client.BalanceIn{Subject: owner + "/" + name, Currency: "usd"})
	if err != nil {
		return true, fmt.Errorf("ledger: read %s/%s: %w", owner, name, err)
	}
	return holdsMoney(bal)
}

// holdsMoney reads a balance: cash, credit and what is owed. Anything that does not read,
// or an answer with nothing in it, is held with the reason.
func holdsMoney(bal *client.Balance) (bool, error) {
	if bal == nil {
		return true, errors.New("ledger: the books answered nothing")
	}
	held := false
	for _, m := range []client.Money{bal.Amount, bal.Cash, bal.Credit, bal.Owed} {
		a, err := m.Parse()
		if err != nil {
			return true, err
		}
		if a.Sign() != 0 {
			held = true
		}
	}
	return held, nil
}
