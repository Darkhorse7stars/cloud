// Package stat is the two tests a benchmark score is read through: the Wilson
// interval around one accuracy and the exact McNemar test between two arms that
// answered the same items. One implementation, so the benchmark board, the eval
// service and the research ledger can never disagree about an interval.
package stat

import "math"

// z95 is the two-sided 95% normal quantile.
const z95 = 1.959963985

// Wilson is the 95% Wilson score interval for k successes in n trials, as
// fractions of one. Wilson rather than the normal approximation because the
// normal one leaves [0,1] exactly where benchmark scores live. No trials is no
// interval: (0, 0), never a wide one.
func Wilson(k, n int) (lo, hi float64) {
	if n <= 0 {
		return 0, 0
	}
	p := float64(k) / float64(n)
	fn := float64(n)
	den := 1 + z95*z95/fn
	centre := (p + z95*z95/(2*fn)) / den
	half := z95 * math.Sqrt(p*(1-p)/fn+z95*z95/(4*fn*fn)) / den
	return math.Max(0, centre-half), math.Min(1, centre+half)
}

// McNemarExact is the two-sided exact binomial p-value on the discordant pairs
// of two arms over one item set: b items only the first arm got right, c items
// only the second did. Under the null each discordant pair is a fair coin, so
// p = 2 * P(X <= min(b,c)) for X ~ Binomial(b+c, 1/2), capped at 1. With no
// discordant pair the arms are not distinguished and p is 1.
//
// It is summed in log space, so a few thousand discordant pairs neither
// overflow nor lose the tail.
func McNemarExact(b, c int) float64 {
	n := b + c
	if n <= 0 {
		return 1
	}
	lo := min(b, c)
	logHalfN := -float64(n) * math.Ln2
	var tail float64
	for k := 0; k <= lo; k++ {
		tail += math.Exp(logChoose(n, k) + logHalfN)
	}
	return math.Min(1, 2*tail)
}

// logChoose is ln C(n, k).
func logChoose(n, k int) float64 {
	a, _ := math.Lgamma(float64(n) + 1)
	b, _ := math.Lgamma(float64(k) + 1)
	c, _ := math.Lgamma(float64(n-k) + 1)
	return a - b - c
}

// PairedDiff is the difference between two arms' accuracies over one item set, arm
// one minus arm two, with its 95% interval, as fractions of one. only1 is the items
// only arm one got right, only2 the items only arm two did, both and neither the
// rest. The interval is Newcombe's score interval for matched pairs (method 10),
// which takes the correlation of the arms into account. Arms that agreed on every
// item would make that interval a point, which no sample can claim, so then it is
// the interval for one disagreement split evenly. No trials is (0, 0, 0).
func PairedDiff(only1, only2, both, neither int) (diff, lo, hi float64) {
	n := only1 + only2 + both + neither
	if n <= 0 {
		return 0, 0, 0
	}
	b, c := float64(only1), float64(only2)
	if only1+only2 == 0 {
		b, c = 0.5, 0.5
	}
	d, l, h := newcombe(b, c, float64(both), float64(neither))
	diff = float64(only1-only2) / float64(n)
	return diff, math.Max(-1, diff-(d-l)), math.Min(1, diff+(h-d))
}

// newcombe is method 10 over a table of counts, which need not be whole.
func newcombe(only1, only2, both, neither float64) (diff, lo, hi float64) {
	n := only1 + only2 + both + neither
	p1, p2 := (both+only1)/n, (both+only2)/n
	l1, u1 := wilsonOf(p1, n)
	l2, u2 := wilsonOf(p2, n)
	var phi float64
	if den := math.Sqrt((both + only1) * (only2 + neither) * (both + only2) * (only1 + neither)); den > 0 {
		phi = (both*neither - only1*only2) / den
	}
	diff = p1 - p2
	lo = diff - math.Sqrt(math.Max(0, (p1-l1)*(p1-l1)-2*phi*(p1-l1)*(u2-p2)+(u2-p2)*(u2-p2)))
	hi = diff + math.Sqrt(math.Max(0, (u1-p1)*(u1-p1)-2*phi*(u1-p1)*(p2-l2)+(p2-l2)*(p2-l2)))
	return diff, lo, hi
}

// wilsonOf is the Wilson interval for a proportion p over n trials.
func wilsonOf(p, n float64) (lo, hi float64) {
	den := 1 + z95*z95/n
	centre := (p + z95*z95/(2*n)) / den
	half := z95 * math.Sqrt(p*(1-p)/n+z95*z95/(4*n*n)) / den
	return math.Max(0, centre-half), math.Min(1, centre+half)
}
