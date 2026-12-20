package stat

import (
	"math"
	"testing"
)

func TestWilsonKnownValues(t *testing.T) {
	// 194/198 is the top of a GPQA-diamond board: the interval stays inside [0,1].
	lo, hi := Wilson(194, 198)
	if lo < 0.94 || lo > 0.96 || hi > 1 || hi < 0.99 {
		t.Fatalf("194/198 = [%.4f, %.4f]", lo, hi)
	}
	if lo, hi := Wilson(0, 10); lo != 0 || hi < 0.25 || hi > 0.32 {
		t.Fatalf("0/10 = [%.4f, %.4f]", lo, hi)
	}
	if lo, hi := Wilson(10, 10); hi != 1 || lo < 0.68 || lo > 0.73 {
		t.Fatalf("10/10 = [%.4f, %.4f]", lo, hi)
	}
	if lo, hi := Wilson(0, 0); lo != 0 || hi != 0 {
		t.Fatalf("no trials must be no interval, got [%v, %v]", lo, hi)
	}
}

func TestMcNemarExact(t *testing.T) {
	if p := McNemarExact(0, 0); p != 1 {
		t.Fatalf("no discordant pairs: p = %v, want 1", p)
	}
	// 10 vs 0: p = 2 * (1/2)^10.
	if p := McNemarExact(10, 0); math.Abs(p-2.0/1024) > 1e-12 {
		t.Fatalf("10,0: p = %v, want %v", p, 2.0/1024)
	}
	// Symmetric in its arguments.
	if McNemarExact(3, 9) != McNemarExact(9, 3) {
		t.Fatal("McNemar must not depend on which arm is first")
	}
	// An even split is not evidence of anything.
	if p := McNemarExact(7, 7); p != 1 {
		t.Fatalf("7,7: p = %v, want 1", p)
	}
	// 5 vs 1: 2 * (1+6)/64.
	if p := McNemarExact(5, 1); math.Abs(p-14.0/64) > 1e-12 {
		t.Fatalf("5,1: p = %v, want %v", p, 14.0/64)
	}
	// Large counts do not overflow.
	if p := McNemarExact(5000, 5000); p != 1 {
		t.Fatalf("5000,5000: p = %v", p)
	}
	if p := McNemarExact(6000, 4000); p <= 0 || p >= 1e-6 {
		t.Fatalf("6000,4000: p = %v, want tiny and positive", p)
	}
}

func TestPairedDiffHoldsTheDifferenceAndSwapsSign(t *testing.T) {
	for _, c := range [][4]int{{20, 5, 60, 15}, {0, 0, 50, 50}, {0, 0, 100, 0}, {7, 0, 0, 93}, {1, 1, 1, 1}, {30, 10, 0, 0}} {
		d, lo, hi := PairedDiff(c[0], c[1], c[2], c[3])
		n := float64(c[0] + c[1] + c[2] + c[3])
		if want := float64(c[0]-c[1]) / n; math.Abs(d-want) > 1e-12 {
			t.Errorf("%v: diff %v, want %v", c, d, want)
		}
		if !(lo < hi) || d < lo || d > hi || lo < -1 || hi > 1 {
			t.Errorf("%v: interval [%v, %v] does not hold %v inside [-1, 1] with width", c, lo, hi, d)
		}
		d2, lo2, hi2 := PairedDiff(c[1], c[0], c[2], c[3])
		if math.Abs(d2+d) > 1e-12 || math.Abs(lo2+hi) > 1e-12 || math.Abs(hi2+lo) > 1e-12 {
			t.Errorf("%v: swapping the arms is not a sign flip: [%v %v %v] vs [%v %v %v]", c, lo, d, hi, lo2, d2, hi2)
		}
	}
	if d, lo, hi := PairedDiff(0, 0, 0, 0); d != 0 || lo != 0 || hi != 0 {
		t.Errorf("no trials: %v %v %v", d, lo, hi)
	}
}

func TestPairedDiffIsTighterThanTheUnmatchedIntervalWhenArmsAgree(t *testing.T) {
	// 100 items, the arms agree on 90 and split the other 10 in favour of arm one: with the
	// arms' correlation counted the interval is narrower than the one that ignores it.
	d, lo, hi := PairedDiff(8, 2, 60, 30)
	p1, p2 := 0.68, 0.62
	l1, u1 := Wilson(68, 100)
	l2, u2 := Wilson(62, 100)
	lo0 := d - math.Sqrt((p1-l1)*(p1-l1)+(u2-p2)*(u2-p2))
	hi0 := d + math.Sqrt((u1-p1)*(u1-p1)+(p2-l2)*(p2-l2))
	if hi-lo >= hi0-lo0 {
		t.Errorf("matched width %v is not below the unmatched %v", hi-lo, hi0-lo0)
	}
}
