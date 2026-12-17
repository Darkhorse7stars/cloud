package captable

// rules.go is the cap table's arithmetic, stated once and kept free of storage so
// each rule can be read, and checked by hand, on its own. rules_test.go holds the
// worked examples.
//
// Rounding. Shares are whole numbers and every rule that turns money or time into
// shares rounds DOWN: a share is never issued, vested or converted before it is
// whole. Money is rounded to cents only where it is a result a person reads
// (accrued interest). Percentages are in hundredths of a percent and are shared out
// so they add to exactly 100.00.
//
// Prices and amounts are taken as the decimal text they were written in (0.3 is
// 3/10), so a quotient is exact: 0.30 at 0.10 buys 3 shares, not 2.

import (
	"math"
	"math/big"
	"math/bits"
	"strconv"
	"time"
)

// decimal is the exact base-10 value a float64 was written as.
func decimal(f float64) *big.Rat {
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(f, 'f', -1, 64))
	if !ok {
		return new(big.Rat)
	}
	return r
}

// floor is the whole part of a non-negative rational, and whether it fits an int64.
func floor(r *big.Rat) (int64, bool) {
	if r.Sign() <= 0 {
		return 0, true
	}
	n := new(big.Int).Quo(r.Num(), r.Denom())
	if !n.IsInt64() {
		return 0, false
	}
	return n.Int64(), true
}

// wholeShares is how many whole shares an amount buys at a price: the quotient
// rounded down. It is false when the answer does not fit a share count.
func wholeShares(amount, price float64) (int64, bool) {
	if price <= 0 || amount <= 0 {
		return 0, true
	}
	return floor(new(big.Rat).Quo(decimal(amount), decimal(price)))
}

// points shares 100% across parts in hundredths of a percent, by the largest
// remainder: each part gets floor(part × 10000 ÷ total), and the points left over go
// one each to the parts with the largest remainders, earlier parts first on a tie.
// The result adds to exactly 10000 whenever the parts add to anything, so the
// percentages a caller shows add to 100.00. A part that is 0 gets 0.
func points(parts []int64) []int64 {
	out := make([]int64, len(parts))
	var total int64
	for _, p := range parts {
		total += p
	}
	if total <= 0 {
		return out
	}
	rem := make([]uint64, len(parts))
	var given int64
	for i, p := range parts {
		if p <= 0 {
			continue
		}
		hi, lo := bits.Mul64(uint64(p), 10000)
		q, r := bits.Div64(hi, lo, uint64(total))
		out[i], rem[i] = int64(q), r
		given += int64(q)
	}
	for left := 10000 - given; left > 0; left-- {
		best := -1
		for i := range parts {
			if parts[i] > 0 && (best < 0 || rem[i] > rem[best]) {
				best = i
			}
		}
		out[best]++
		rem[best] = 0
	}
	return out
}

// percent is hundredths of a percent as a percentage.
func percent(points int64) float64 { return float64(points) / 100 }

// parseDate reads the YYYY-MM-DD date at the start of a stored date text.
func parseDate(s string) (time.Time, bool) {
	if len(s) < 10 {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", s[:10])
	return t, err == nil
}

// monthsBetween is the whole months from start to on. A month is complete on the
// day of the month the vesting started on, or on the last day of a month that is
// too short to have that day: from 31 January, one month is complete on 28 February
// (29 in a leap year).
func monthsBetween(start, on time.Time) int64 {
	k := (on.Year()-start.Year())*12 + int(on.Month()-start.Month())
	for ; k > 0; k-- {
		first := time.Date(start.Year(), start.Month()+time.Month(k), 1, 0, 0, 0, 0, time.UTC)
		day := min(start.Day(), first.AddDate(0, 1, -1).Day())
		if !on.Before(first.AddDate(0, 0, day-1)) {
			break
		}
	}
	return int64(max(k, 0))
}

// vested is how much of total has vested on a date. Vesting is monthly: after the
// cliff, a month's worth (total ÷ term, rounded down) is earned at the end of each
// complete month from start; before the cliff nothing is, and at the cliff
// everything earned so far is, in one step. The whole of total has vested once the
// term is over, so rounding down never leaves a share unvested for good. A term of
// 0 months is fully vested on issue.
func vested(total int64, start, on time.Time, cliffMonths, termMonths int64) int64 {
	if termMonths <= 0 {
		return total
	}
	k := monthsBetween(start, on)
	switch {
	case k < cliffMonths:
		return 0
	case k >= termMonths:
		return total
	}
	hi, lo := bits.Mul64(uint64(total), uint64(k))
	q, _ := bits.Div64(hi, lo, uint64(termMonths))
	return int64(q)
}

// interest is simple interest on principal at an annual percentage rate from one
// date to another, actual days over 365, rounded to cents. A note's rate is a plain
// annual rate: the interest does not compound.
func interest(principal, ratePct float64, from, to time.Time) float64 {
	days := int64(to.Sub(from).Hours() / 24)
	if days <= 0 || principal <= 0 || ratePct <= 0 {
		return 0
	}
	r := new(big.Rat).Mul(decimal(principal), decimal(ratePct))
	r.Mul(r, big.NewRat(days, 36500))
	f, _ := r.Float64()
	return math.Round(f*100) / 100
}

// terms are what one convertible security says about the price it converts at.
type terms struct {
	// capital is the money it converts: a SAFE's purchase amount, or a note's
	// principal plus its accrued interest.
	capital float64
	// cap is the valuation cap, 0 for none.
	cap float64
	// discount is the percentage off the round's price, 0 for none.
	discount float64
	// post says the cap is a post-money cap, measured against a capitalization that
	// includes every security converting in the round, itself too. A pre-money SAFE
	// and a note measure it against the capitalization before any of them.
	post bool
	// mfn says the security takes the best terms of any convertible issued after it.
	mfn bool
	// issued is when it was issued, to tell which are "after".
	issued time.Time
}

// convert says how many whole shares each security converts into at a priced round,
// and the capitalization its price was measured on. round is the price per share of
// the round's Standard Preferred Stock; base is the shares in the company before the
// round, not counting anything converting: issued shares, granted options and the
// unissued pool.
//
// Each security converts at the price that gives the investor the MOST shares of
// these, as the post-money SAFE defines its conversion:
//
//   - the round price, capital ÷ round;
//   - the discount price, capital ÷ (round × (100 − discount) ÷ 100), if it has a
//     discount;
//   - the cap price, if it has a cap: a pre-money cap or a note's cap is cap ÷ base,
//     and a post-money cap is cap ÷ K, where K is the capitalization that counts
//     every converting security's shares, this one's included. That makes the shares
//     of every post-money-cap security depend on K and K on them, so K is solved
//     exactly: with S the securities the cap governs and f = capital ÷ cap for each,
//     K = (base + the others' shares) ÷ (1 − Σ f), and a security whose cap shares
//     f × K fall short of its other price leaves S, until none does.
//
// An MFN security first converts on the terms it has, and then takes, whole, the
// terms of the later-issued security that would have given it the most shares at
// that K, if they are better than its own, and converts again.
//
// ok is false when the caps cannot all be honoured (the post-money caps say the
// securities own all of the company or more); shares are then zero.
func convert(round, base float64, ts []terms) (shares []int64, k float64, ok bool) {
	shares = make([]int64, len(ts))
	if round <= 0 || base < 0 {
		return shares, 0, false
	}
	exact, kr, ok := solve(round, base, ts)
	if !ok {
		return shares, 0, false
	}
	adopted := false
	resolved := append([]terms(nil), ts...)
	for i, t := range ts {
		if !t.mfn {
			continue
		}
		best, bestShares := t, exactShares(round, kr, base, t, t.capital)
		for j, o := range ts {
			if j == i || !o.issued.After(t.issued) {
				continue
			}
			cand := terms{capital: t.capital, cap: o.cap, discount: o.discount, post: o.post}
			if s := exactShares(round, kr, base, cand, t.capital); s.Cmp(bestShares) > 0 {
				best, bestShares = terms{capital: t.capital, cap: o.cap, discount: o.discount, post: o.post, mfn: true, issued: t.issued}, s
				adopted = true
			}
		}
		resolved[i] = best
	}
	if adopted {
		if exact, kr, ok = solve(round, base, resolved); !ok {
			return shares, 0, false
		}
	}
	for i, r := range exact {
		shares[i], _ = floor(r)
	}
	k, _ = kr.Float64()
	return shares, k, true
}

// exactShares is the shares one security's own terms give, at a given K.
func exactShares(round float64, k *big.Rat, base float64, t terms, capital float64) *big.Rat {
	c := decimal(capital)
	best := new(big.Rat).Quo(c, decimal(round))
	if t.discount > 0 {
		price := new(big.Rat).Mul(decimal(round), new(big.Rat).Quo(new(big.Rat).Sub(big.NewRat(100, 1), decimal(t.discount)), big.NewRat(100, 1)))
		if price.Sign() > 0 {
			if s := new(big.Rat).Quo(c, price); s.Cmp(best) > 0 {
				best = s
			}
		}
	}
	if t.cap > 0 {
		var s *big.Rat
		if t.post {
			s = new(big.Rat).Mul(new(big.Rat).Quo(c, decimal(t.cap)), k)
		} else {
			s = new(big.Rat).Quo(new(big.Rat).Mul(c, decimal(base)), decimal(t.cap))
		}
		if s.Cmp(best) > 0 {
			best = s
		}
	}
	return best
}

// solve finds the exact shares of every security, and the capitalization K, on the
// terms as given (MFN not yet resolved).
func solve(round, base float64, ts []terms) ([]*big.Rat, *big.Rat, bool) {
	out := make([]*big.Rat, len(ts))
	// What each security gets without a post-money cap, which does not depend on K.
	fixed := make([]*big.Rat, len(ts))
	capped := make([]bool, len(ts)) // in S: governed by a post-money cap
	f := make([]*big.Rat, len(ts))
	for i, t := range ts {
		u := t
		if t.post {
			u.cap = 0 // a post-money cap gets its own, K-dependent, shares below
		}
		fixed[i] = exactShares(round, nil, base, u, t.capital)
		if t.post && t.cap > 0 {
			capped[i] = true
			f[i] = new(big.Rat).Quo(decimal(t.capital), decimal(t.cap))
		}
	}
	for {
		sum, others := new(big.Rat), decimal(base)
		for i := range ts {
			if capped[i] {
				sum.Add(sum, f[i])
			} else {
				others.Add(others, fixed[i])
			}
		}
		room := new(big.Rat).Sub(big.NewRat(1, 1), sum)
		if room.Sign() <= 0 {
			return nil, nil, false
		}
		k := new(big.Rat).Quo(others, room)
		moved := false
		for i := range ts {
			if capped[i] && new(big.Rat).Mul(f[i], k).Cmp(fixed[i]) < 0 {
				capped[i], moved = false, true
			}
		}
		if moved {
			continue
		}
		for i := range ts {
			if capped[i] {
				out[i] = new(big.Rat).Mul(f[i], k)
			} else {
				out[i] = fixed[i]
			}
		}
		return out, k, true
	}
}
