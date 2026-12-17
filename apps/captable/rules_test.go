package captable

// rules_test.go states the cap table's arithmetic as worked examples. Every number
// below was computed by hand, and the working is in the comment beside it.

import (
	"math"
	"slices"
	"testing"
	"time"
)

func day(s string) time.Time {
	d, ok := parseDate(s)
	if !ok {
		panic("bad test date " + s)
	}
	return d
}

// TestWholeSharesRoundDown: shares are whole, and money is divided as it was written.
func TestWholeSharesRoundDown(t *testing.T) {
	for _, c := range []struct {
		amount, price float64
		want          int64
	}{
		{10000, 2, 5000}, // 10,000 / 2.00
		{1000, 3, 333},   // 333.33 down
		{2.99, 3, 0},     // not one whole share
		{8000000, 4, 2000000},
		{0.30, 0.10, 3},  // 0.3 / 0.1 is 2.9999999999999996 in binary floats: three shares, not two
		{1.15, 0.05, 23}, // and 1.15 / 0.05 is 22.999999999999996
		{0, 5, 0},
	} {
		got, ok := wholeShares(c.amount, c.price)
		if !ok || got != c.want {
			t.Errorf("%v at %v: got %d (%v), want %d", c.amount, c.price, got, ok, c.want)
		}
	}
	if _, ok := wholeShares(1e30, 0.01); ok {
		t.Error("a share count beyond int64 must be refused, not wrapped")
	}
}

// TestPointsAddToAHundred: percentages in hundredths, shared out by largest remainder.
func TestPointsAddToAHundred(t *testing.T) {
	for _, c := range []struct {
		name  string
		parts []int64
		want  []int64
	}{
		// 1/3 each is 3333.33: three floors give 9999, the odd point goes to the first.
		{"thirds", []int64{1, 1, 1}, []int64{3334, 3333, 3333}},
		// 700/1200 = 5833.33, 400/1200 = 3333.33, 100/1200 = 833.33: all tie, the first wins.
		{"a three-way tie", []int64{700, 400, 100}, []int64{5834, 3333, 833}},
		// 1/3 = 3333.33 (rem .33), 2/3 = 6666.67 (rem .67): the larger remainder gets the point.
		{"the larger remainder", []int64{1, 2}, []int64{3333, 6667}},
		{"exact", []int64{5, 3, 2}, []int64{5000, 3000, 2000}},
		// 10000 / 7 = 1428 rem 4: the four left over go to the first four.
		{"sevenths", []int64{1, 1, 1, 1, 1, 1, 1}, []int64{1429, 1429, 1429, 1429, 1428, 1428, 1428}},
		{"nothing issued", []int64{0, 0}, []int64{0, 0}},
		{"one holder", []int64{0, 9}, []int64{0, 10000}},
	} {
		got := points(c.parts)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v -> %v, want %v", c.name, c.parts, got, c.want)
		}
	}
	if percent(5834) != 58.34 {
		t.Errorf("percent(5834) = %v", percent(5834))
	}
}

// TestVesting: monthly, with a cliff, rounded down, whole at the end of the term.
func TestVesting(t *testing.T) {
	const cliff, term = 12, 48
	start := day("2026-01-15")
	for _, c := range []struct {
		total int64
		on    string
		cliff int64
		want  int64
		why   string
	}{
		{4800, "2025-12-01", cliff, 0, "before the start"},
		{4800, "2026-12-14", cliff, 0, "10 months"},
		{4800, "2027-01-14", cliff, 0, "11 months: the 12th completes on the 15th"},
		{4800, "2027-01-15", cliff, 1200, "the cliff: 12 of 48 months, all at once"},
		{4800, "2027-02-14", cliff, 1200, "12 months, the 13th is a day off"},
		{4800, "2027-02-15", cliff, 1300, "13 of 48"},
		{4800, "2030-01-14", cliff, 4700, "47 of 48"},
		{4800, "2030-01-15", cliff, 4800, "the term is over"},
		{4800, "2035-01-01", cliff, 4800, "long after"},
		{4800, "2026-02-14", 0, 0, "no cliff: nothing in the first month"},
		{4800, "2026-02-15", 0, 100, "no cliff: 1 of 48"},
		// 1,000 / 48 = 20.83 a month: each month's total is rounded down, and the last month is whole.
		{1000, "2027-01-15", cliff, 250, "12 of 48 = 250"},
		{1000, "2027-02-15", cliff, 270, "13 of 48 = 270.83, down"},
		{1000, "2030-01-14", cliff, 979, "47 of 48 = 979.17, down"},
		{1000, "2030-01-15", cliff, 1000, "48 of 48: the rounding is made up"},
	} {
		if got := vested(c.total, start, day(c.on), c.cliff, term); got != c.want {
			t.Errorf("%d on %s (%s): vested %d, want %d", c.total, c.on, c.why, got, c.want)
		}
	}

	// A month ends on the same day of the month, or the last day of a short one.
	jan31 := day("2026-01-31")
	for _, c := range []struct {
		start time.Time
		on    string
		want  int64
	}{
		{jan31, "2026-02-27", 0},
		{jan31, "2026-02-28", 1}, // February 2026 has 28 days
		{jan31, "2026-03-30", 1}, // March has a 31st; the second month is not done until then
		{jan31, "2026-03-31", 2},
		{day("2028-01-31"), "2028-02-28", 0}, // 2028 is a leap year: the month ends on the 29th
		{day("2028-01-31"), "2028-02-29", 1},
	} {
		if got := monthsBetween(c.start, day(c.on)); got != c.want {
			t.Errorf("months from %s to %s: %d, want %d", c.start.Format("2006-01-02"), c.on, got, c.want)
		}
	}
	if got := vested(1200, jan31, day("2026-03-31"), 0, 12); got != 200 {
		t.Errorf("1,200 over 12 months, 2 done: %d, want 200", got)
	}

	// No term is fully vested on issue, whatever the date.
	if got := vested(700, start, day("2020-01-01"), 0, 0); got != 700 {
		t.Errorf("no vesting term: %d, want 700", got)
	}
}

// TestVestedToday: a missing term is vested, a missing start is not.
func TestVestedToday(t *testing.T) {
	for _, c := range []struct {
		start        string
		cliff, years int64
		want         int64
	}{
		{"2000-01-01", 1, 4, 1000}, // long over
		{"2999-01-01", 1, 4, 0},    // not started
		{"", 1, 4, 0},              // a term with no readable start has vested nothing
		{"not a date", 0, 4, 0},
		{"", 0, 0, 1000},                     // no term: vested whatever the start
		{"2000-01-01T00:00:00Z", 1, 4, 1000}, // the date part of a timestamp is read
	} {
		if got := vestedToday(1000, c.start, c.cliff, c.years); got != c.want {
			t.Errorf("start %q cliff %d term %d: %d, want %d", c.start, c.cliff, c.years, got, c.want)
		}
	}
}

// TestNoteInterestIsSimple: actual days over 365, not compounded, to the cent.
func TestNoteInterestIsSimple(t *testing.T) {
	for _, c := range []struct {
		principal, rate float64
		from, to        string
		want            float64
	}{
		// 100,000 x 8% x 181/365: 8,000 x 181 = 1,448,000; / 365 = 3,967.1233
		{100000, 8, "2026-01-01", "2026-07-01", 3967.12},
		// A year of 365 days is exactly the rate.
		{100000, 5, "2026-01-01", "2027-01-01", 5000},
		// Two years, not compounded: 2 x 5,000, where compounding would give 10,250.
		{100000, 5, "2026-01-01", "2028-01-01", 10000},
		// 50,000 x 6% x 90/365 = 3,000 x 90 / 365 = 739.726
		{50000, 6, "2026-01-01", "2026-04-01", 739.73},
		{100000, 0, "2026-01-01", "2027-01-01", 0},
		{100000, 8, "2026-07-01", "2026-01-01", 0}, // never negative
	} {
		if got := interest(c.principal, c.rate, day(c.from), day(c.to)); got != c.want {
			t.Errorf("%v at %v%% %s to %s: %v, want %v", c.principal, c.rate, c.from, c.to, got, c.want)
		}
	}
}

// TestConversion: post-money SAFE conversion as the post-money SAFE defines it. base is
// 8,000,000 shares before the round (issued, options and pool) and the round is $2.00.
func TestConversion(t *testing.T) {
	const base, round = 8000000, 2.0
	type tc struct {
		name  string
		round float64 // the round's price; 2.00 unless set
		ts    []terms
		want  []int64
		wantK float64
	}
	for _, c := range []tc{
		{
			// f = 1,000,000 / 10,000,000 = 0.1. K = 8,000,000 / 0.9 = 8,888,888.89 and the SAFE
			// owns 0.1 of it: 888,888.89 shares, a price of 10M / K = $1.125, where the round
			// price would give only 500,000.
			name: "post-money cap", want: []int64{888888}, wantK: 8888888.888888889,
			ts: []terms{{capital: 1e6, cap: 1e7, post: true}},
		},
		{
			// Two SAFEs, 0.1 each: K = 8,000,000 / 0.8 = 10,000,000, so a million shares each,
			// at $1.00 and at $0.50.
			name: "two post-money caps share one capitalization", want: []int64{1000000, 1000000}, wantK: 1e7,
			ts: []terms{{capital: 1e6, cap: 1e7, post: true}, {capital: 5e5, cap: 5e6, post: true}},
		},
		{
			// Price 2.00 x 80% = 1.60: 200,000 / 1.6 = 125,000.
			name: "discount only", want: []int64{125000}, wantK: 8125000,
			ts: []terms{{capital: 2e5, discount: 20}},
		},
		{
			// Cap: f = 0.02, K = 8,000,000 / 0.98 = 8,163,265.31, cap shares 163,265.31.
			// Discount: 100,000 / 1.60 = 62,500. Round: 50,000. The cap gives most.
			name: "cap beats discount", want: []int64{163265}, wantK: 8163265.306122449,
			ts: []terms{{capital: 1e5, cap: 5e6, discount: 20, post: true}},
		},
		{
			// A cheap round, 0.50: discount price 0.40 gives 250,000, more than the cap's
			// 163,265, so the discount governs and K is just 8,000,000 + 250,000.
			name: "discount beats cap", round: 0.5, want: []int64{250000}, wantK: 8250000,
			ts: []terms{{capital: 1e5, cap: 5e6, discount: 20, post: true}},
		},
		{
			// f = 0.002 gives only 16,032 shares; the round price gives 100,000 / 2.00 = 50,000.
			name: "a cap above the round gives way to the round price", want: []int64{50000}, wantK: 8050000,
			ts: []terms{{capital: 1e5, cap: 5e7, post: true}},
		},
		{
			// A pre-money cap is measured on the 8,000,000 before any conversion:
			// price 8,000,000 / 8,000,000 = $1.00, so 100,000 shares.
			name: "pre-money cap", want: []int64{100000}, wantK: 8100000,
			ts: []terms{{capital: 1e5, cap: 8e6}},
		},
		{
			// A note with its interest, 100,000 + 3,967.12 = 103,967.12, on a $10M cap:
			// 10,000,000 / 8,000,000 = $1.25, so 83,173.696 shares; its discount price,
			// $1.60, gives fewer.
			name: "note on a cap", want: []int64{83173}, wantK: 8083173.696,
			ts: []terms{{capital: 103967.12, cap: 1e7, discount: 20}},
		},
		{
			// With no cap, 25% off 2.00 is $1.50: 103,967.12 / 1.5 = 69,311.41.
			name: "note on a discount", want: []int64{69311}, wantK: 8069311.413333333,
			ts: []terms{{capital: 103967.12, discount: 25}},
		},
		{
			// An MFN SAFE with nothing later to take converts at the round price.
			name: "MFN with nothing later", want: []int64{50000}, wantK: 8050000,
			ts: []terms{{capital: 1e5, mfn: true, issued: day("2026-01-01")}},
		},
		{
			// X is MFN, $100,000, issued first; Y, $200,000 on a $10M post-money cap, later.
			// Alone X would get 50,000 and Y 164,285.7 at K = 8,050,000 / 0.98 = 8,214,285.7.
			// At that K the cap would give X 0.01 x K = 82,142.9, more than 50,000, so X takes
			// Y's terms whole. Then f = 0.01 and 0.02, K = 8,000,000 / 0.97 = 8,247,422.68:
			// X 82,474.23, Y 164,948.45.
			name: "MFN takes the later cap", want: []int64{82474, 164948}, wantK: 8247422.680412371,
			ts: []terms{
				{capital: 1e5, mfn: true, issued: day("2026-01-01")},
				{capital: 2e5, cap: 1e7, post: true, issued: day("2026-02-01")},
			},
		},
		{
			// The same two, but Y came first: an earlier security is not one X may take.
			name: "MFN does not take an earlier cap", want: []int64{50000, 164285}, wantK: 8214285.714285715,
			ts: []terms{
				{capital: 1e5, mfn: true, issued: day("2026-02-01")},
				{capital: 2e5, cap: 1e7, post: true, issued: day("2026-01-01")},
			},
		},
	} {
		price := round
		if c.round != 0 {
			price = c.round
		}
		got, k, ok := convert(price, base, c.ts)
		if !ok || !slices.Equal(got, c.want) || math.Abs(k-c.wantK) > 0.001 {
			t.Errorf("%s: shares %v K %v ok %v, want %v K %v", c.name, got, k, ok, c.want, c.wantK)
		}
	}

	// Post-money caps that add up to the whole company cannot all be met.
	if got, _, ok := convert(round, base, []terms{{capital: 1e7, cap: 1e7, post: true}}); ok || got[0] != 0 {
		t.Errorf("a cap that gives the SAFE the whole company: %v %v", got, ok)
	}
	// And nothing converting is nothing.
	if got, _, ok := convert(round, base, nil); !ok || len(got) != 0 {
		t.Errorf("no securities: %v %v", got, ok)
	}
}
