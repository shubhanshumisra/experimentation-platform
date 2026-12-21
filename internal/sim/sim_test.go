package sim

import "testing"

func TestRunSmall(t *testing.T) {
	p := Defaults()
	p.Experiments, p.Users, p.Trajectories = 300, 2000, 2
	aa := Run(p)
	if aa.MSPRT.Rate > p.Alpha+0.02 {
		t.Fatalf("mSPRT FPR %.3f above alpha", aa.MSPRT.Rate)
	}
	if aa.FixedPeeking.Rate <= aa.FixedFinal.Rate {
		t.Fatalf("peeking should inflate: %.3f vs %.3f", aa.FixedPeeking.Rate, aa.FixedFinal.Rate)
	}
	if aa.FixedPeeking.Rate < 0.10 {
		t.Fatalf("peeking inflation smaller than expected: %.3f", aa.FixedPeeking.Rate)
	}
	if aa.SRMAlarms > 3 {
		t.Fatalf("too many SRM alarms on healthy hashing: %d", aa.SRMAlarms)
	}
	if aa.CUPEDVarianceReduction < 0.25 || aa.CUPEDVarianceReduction > 0.45 {
		t.Fatalf("CUPED reduction %.3f", aa.CUPEDVarianceReduction)
	}
	if len(aa.PeekN) != 10 || len(aa.Trajectories) != 2 {
		t.Fatalf("peeks %d trajectories %d", len(aa.PeekN), len(aa.Trajectories))
	}
	p.Effect = 0.5
	ab := Run(p)
	if ab.MSPRT.Rate < 0.5 || ab.FixedFinal.Rate < 0.8 {
		t.Fatalf("power too low: msprt %.3f fixed %.3f", ab.MSPRT.Rate, ab.FixedFinal.Rate)
	}
	if ab.MSPRTMeanStopFrac <= 0 || ab.MSPRTMeanStopFrac > 1 {
		t.Fatalf("stop frac %.3f", ab.MSPRTMeanStopFrac)
	}
}
