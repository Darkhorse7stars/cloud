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
