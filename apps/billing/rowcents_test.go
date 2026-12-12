package billing

import (
	"testing"

	"hanzo.ai/cloud/finance"
	"hanzo.ai/cloud/money"
)

// A sub-cent charge is never shown as zero, and the page can only understate the
// balance, never overstate it.
func TestRowCentsRoundsAgainstTheCustomerNever(t *testing.T) {
	for _, tc := range []struct {
		usd  string
		kind finance.Kind
		want int64
	}{
		{"0.0004", finance.KindUsage, 1}, // a 0.04-cent call is not a 0-cent row
		{"0.0051", finance.KindUsage, 1},
		{"0.0100", finance.KindUsage, 1},
		{"0.0149", finance.KindUsage, 2},
		{"5.00999", finance.KindDeposit, 500}, // money in is never overstated
	} {
		a, err := money.ParseUSD(tc.usd)
		if err != nil {
			t.Fatal(err)
		}
		if got := rowCents(tc.kind, a); got != tc.want {
			t.Errorf("%s %s = %d cents, want %d", tc.kind, tc.usd, got, tc.want)
		}
	}
}
