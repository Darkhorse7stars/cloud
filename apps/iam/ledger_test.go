// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"testing"

	"hanzo.ai/cloud/client"
)

func usd(d string) client.Money { return client.Money{Decimal: d, Currency: "USD"} }

// A wallet holds money when any of what it can hold is not zero: cash a customer paid,
// credit the platform minted, or a debt. Settle moves an account only when none is.
func TestAWalletHoldsWhatIsNotZero(t *testing.T) {
	zero := usd("0")
	for _, tc := range []struct {
		name string
		bal  client.Balance
		want bool
	}{
		{"empty", client.Balance{Amount: zero, Cash: zero, Credit: zero, Line: zero, Owed: zero, Limit: zero}, false},
		{"credit", client.Balance{Amount: usd("4.89"), Cash: zero, Credit: usd("4.89"), Owed: zero}, true},
		{"cash only", client.Balance{Amount: usd("10"), Cash: usd("10"), Credit: zero, Owed: zero}, true},
		{"sub-cent credit", client.Balance{Amount: usd("0.000000000000000001"), Cash: zero, Credit: usd("0.000000000000000001"), Owed: zero}, true},
		{"a debt", client.Balance{Amount: zero, Cash: zero, Credit: zero, Owed: usd("2")}, true},
	} {
		held, err := holdsMoney(&tc.bal)
		if err != nil || held != tc.want {
			t.Errorf("%s: holds = %v, %v; want %v", tc.name, held, err, tc.want)
		}
	}
	// A figure that does not read is unknown, which is held.
	if held, err := holdsMoney(&client.Balance{Amount: usd("many"), Cash: usd("0"), Credit: usd("0"), Owed: usd("0")}); !held || err == nil {
		t.Errorf("an unreadable balance: holds = %v, %v; want held with the error", held, err)
	}
	if held, err := holdsMoney(nil); !held || err == nil {
		t.Errorf("a void answer: holds = %v, %v; want held with an error", held, err)
	}
}

// With no ledger to ask, or no name to ask about, nothing is known and the account is
// held where it is.
func TestBooksHoldWhenTheyCannotSay(t *testing.T) {
	for _, who := range [][2]string{{"", "alice"}, {"hanzo", ""}, {"hanzo", "alice"}} {
		held, err := books{}.Holds(context.Background(), who[0], who[1])
		if !held {
			t.Errorf("%v: an account the books could not be asked about was released (err %v)", who, err)
		}
	}
}
