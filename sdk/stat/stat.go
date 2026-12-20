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
