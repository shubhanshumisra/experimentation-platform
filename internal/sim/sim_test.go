package sim

import "testing"

func TestRunSmall(t *testing.T) {
	p := Defaults()
	p.Experiments, p.Users = 300, 2000
	aa := Run(p)
	if aa.FixedFinal.Rate > p.Alpha+0.03 {
		t.Fatalf("fixed-horizon FPR %.3f above alpha", aa.FixedFinal.Rate)
	}
	if aa.FixedPeeking.Rate <= aa.FixedFinal.Rate {
		t.Fatalf("peeking should inflate: %.3f vs %.3f", aa.FixedPeeking.Rate, aa.FixedFinal.Rate)
	}
	if aa.FixedPeeking.Rate < 0.10 {
		t.Fatalf("peeking inflation smaller than expected: %.3f", aa.FixedPeeking.Rate)
	}
	if aa.CUPEDVarianceReduction < 0.25 || aa.CUPEDVarianceReduction > 0.45 {
		t.Fatalf("CUPED reduction %.3f", aa.CUPEDVarianceReduction)
	}
	if aa.MeanSECUPED >= aa.MeanSE {
		t.Fatalf("CUPED should shrink the SE: %.4f vs %.4f", aa.MeanSECUPED, aa.MeanSE)
	}
	if len(aa.PeekN) != 10 {
		t.Fatalf("peeks %d", len(aa.PeekN))
	}
	p.Effect = 0.5
	ab := Run(p)
	if ab.FixedFinal.Rate < 0.8 || ab.CUPEDFixed.Rate < ab.FixedFinal.Rate {
		t.Fatalf("power: fixed %.3f, CUPED %.3f", ab.FixedFinal.Rate, ab.CUPEDFixed.Rate)
	}
}
