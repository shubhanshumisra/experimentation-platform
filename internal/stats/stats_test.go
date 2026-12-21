package stats

import (
	"math"
	"math/rand/v2"
	"testing"
)

func near(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s: got %.6f want %.6f (tol %.2g)", name, got, want, tol)
	}
}

func TestWelchKnownValues(t *testing.T) {
	// Hand-computed: means 3 vs 4.5, variances 2.5 and 3.5.
	c := Summarize([]float64{1, 2, 3, 4, 5})
	tr := Summarize([]float64{2, 3, 4, 5, 6, 7})
	w := WelchTest(c, tr, 0.05)
	near(t, "diff", w.Diff, 1.5, 1e-9)
	near(t, "se", w.SE, math.Sqrt(2.5/5+3.5/6), 1e-9)
	near(t, "df", w.DF, 8.99, 0.02)
	near(t, "p", w.P, 0.1836, 0.002) // scipy.stats.ttest_ind(equal_var=False)
	if w.CILow > 1.5 || w.CIHigh < 1.5 {
		t.Fatal("CI excludes the point estimate")
	}
}

func TestCUPEDMatchesCorrelationAndRunningForm(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	n := 20000
	pre, post := make([]float64, n), make([]float64, n)
	var cov Covariance
	for i := range pre {
		u := rng.NormFloat64() * 2
		pre[i] = 10 + u + rng.NormFloat64()
		post[i] = 10 + u + rng.NormFloat64()
		cov.Add(pre[i], post[i])
	}
	fit, adj := FitCUPED(pre, post)
	// corr = 4/(4+1) = 0.8 -> reduction 0.64
	near(t, "variance reduction", fit.VarianceReduction, 0.64, 0.02)
	near(t, "theta", fit.Theta, 0.8, 0.02)
	raw, ad := Summarize(post), Summarize(adj)
	near(t, "empirical reduction", 1-ad.Var()/raw.Var(), fit.VarianceReduction, 0.005)
	// The running-sums form must equal the explicit adjustment.
	ar := AdjustedRunning(cov, fit)
	near(t, "adjusted mean", ar.Mean(), ad.Mean(), 1e-6)
	near(t, "adjusted var", ar.Var(), ad.Var(), 1e-6)
}

// The general V_n form must reduce to the paper's equal-n closed form.
func TestMSPRTMatchesClosedForm(t *testing.T) {
	sigma2, n, tau, d := 4.0, 500.0, 0.3, 0.25
	mk := func(mean float64) Running {
		// construct sums so that sample variance is exactly sigma2
		return Running{N: int(n), Sum: mean * n, SS: mean*mean*n + sigma2*(n-1)}
	}
	st := NewMSPRT(tau, 0.05).Update(mk(0), mk(d))
	want := math.Sqrt(2*sigma2/(2*sigma2+n*tau*tau)) *
		math.Exp(n*n*tau*tau*d*d/(4*sigma2*(2*sigma2+n*tau*tau)))
	near(t, "lambda", st.Lambda, want, 1e-9*want)
	near(t, "p", st.P, math.Min(1, 1/want), 1e-12)
}

func TestMSPRTAlwaysValidUnderNull(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 7))
	const exps, users, peek = 2000, 2000, 50
	rejects, fixedRejects := 0, 0
	for e := 0; e < exps; e++ {
		var c, tr Running
		m := NewMSPRT(0.3, 0.05)
		last := 1.0
		fixedEver := false
		for u := 1; u <= users; u++ {
			x := 10 + rng.NormFloat64()*3
			if u%2 == 0 {
				c.Add(x)
			} else {
				tr.Add(x)
			}
			if u%peek == 0 {
				st := m.Update(c, tr)
				if st.P > last {
					t.Fatal("always-valid p-value increased")
				}
				last = st.P
				if WelchTest(c, tr, 0.05).P < 0.05 {
					fixedEver = true
				}
			}
		}
		if m.P() <= 0.05 {
			rejects++
		}
		if fixedEver {
			fixedRejects++
		}
	}
	fpr := float64(rejects) / exps
	if fpr > 0.05+0.01 {
		t.Fatalf("mSPRT FPR %.3f exceeds alpha", fpr)
	}
	if float64(fixedRejects)/exps < 0.10 {
		t.Fatalf("expected peeking t-test to inflate, got %.3f", float64(fixedRejects)/exps)
	}
}

func TestMSPRTDetectsEffectAndCIContainsIt(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	var c, tr Running
	m := NewMSPRT(0.5, 0.05)
	var st Step
	for u := 0; u < 20000; u++ {
		c.Add(10 + rng.NormFloat64()*3)
		tr.Add(11 + rng.NormFloat64()*3)
		if u%500 == 0 {
			st = m.Update(c, tr)
		}
	}
	st = m.Update(c, tr)
	if !st.Reject {
		t.Fatalf("effect of 1.0 not detected: %+v", st)
	}
	if st.CILow > 1 || st.CIHigh < 1 {
		t.Fatalf("confidence sequence [%.3f, %.3f] excludes 1.0", st.CILow, st.CIHigh)
	}
}

func TestSRM(t *testing.T) {
	w := map[string]int{"control": 1, "A": 1}
	if s := SRMTest(map[string]int{"control": 5000, "A": 5080}, w); s.Alarm {
		t.Fatalf("healthy split alarmed: %+v", s)
	}
	s := SRMTest(map[string]int{"control": 5000, "A": 5400}, w)
	if !s.Alarm || s.P > 1e-3 {
		t.Fatalf("mismatch not alarmed: %+v", s)
	}
	near(t, "chi2", s.ChiSq, 2*200.0*200.0/5200.0, 1e-9)
	s3 := SRMTest(map[string]int{"control": 10000, "A": 5000, "B": 4500}, map[string]int{"control": 2, "A": 1, "B": 1})
	if s3.DF != 2 || !s3.Alarm {
		t.Fatalf("3-arm: %+v", s3)
	}
}

func TestGuardrail(t *testing.T) {
	rng := rand.New(rand.NewPCG(9, 9))
	gen := func(n int, mean float64) Running {
		var r Running
		for i := 0; i < n; i++ {
			r.Add(mean + rng.NormFloat64()*40)
		}
		return r
	}
	c := gen(20000, 300)
	// latency up 2 ms with a 10 ms margin: passes
	if g := GuardrailTest("latency", c, gen(20000, 302), 10, false, 0.05); !g.Pass {
		t.Fatalf("should pass: %+v", g)
	}
	// up 20 ms: fails, and conclusively so
	if g := GuardrailTest("latency", c, gen(20000, 320), 10, false, 0.05); g.Pass || g.Inconclusive {
		t.Fatalf("should fail conclusively: %+v", g)
	}
	// tiny sample: cannot pass, flagged inconclusive
	if g := GuardrailTest("latency", gen(5, 300), gen(5, 300), 10, false, 0.05); g.Pass || !g.Inconclusive {
		t.Fatalf("should be inconclusive: %+v", g)
	}
	// higher-is-better: conversion down 0.1pp with 1pp margin passes
	c2 := gen(20000, 50)
	if g := GuardrailTest("conv", c2, gen(20000, 49.9), 1, true, 0.05); !g.Pass {
		t.Fatalf("should pass: %+v", g)
	}
}
