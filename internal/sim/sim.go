// Package sim runs many simulated A/A (and A/B) experiments through the real
// assignment library and the real test statistics to measure, empirically:
//
//   - the false-positive rate of the fixed-horizon Welch t-test read once at
//     the planned sample size (must stay near alpha),
//   - the same test read at every peek, stopping at the first p < alpha (what
//     people do with a live dashboard; it inflates the error, which is why a
//     readout reports whether the planned sample was reached),
//   - power on a true effect, and the variance CUPED removes.
package sim

import (
	"fmt"
	"math"
	"math/rand/v2"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/stats"
)

// Params controls one simulation batch.
type Params struct {
	Experiments int     `json:"experiments"` // number of simulated experiments
	Users       int     `json:"users"`       // users per experiment (both arms)
	PeekEvery   int     `json:"peekEvery"`   // peek after every k users
	Alpha       float64 `json:"alpha"`
	Effect      float64 `json:"effect"` // true lift added to arm A (0 = A/A)
	Seed        uint64  `json:"seed"`
	// Metric model: Y_pre = Mu + U + e1, Y_post = Mu + U + e2 (+ Effect),
	// U ~ N(0, SigmaUser) is the per-user trait that makes pre and post
	// correlated (CUPED's lever), e ~ N(0, SigmaNoise).
	Mu         float64 `json:"mu"`
	SigmaUser  float64 `json:"sigmaUser"`
	SigmaNoise float64 `json:"sigmaNoise"`
}

// Defaults returns the parameters used for the reported numbers.
func Defaults() Params {
	return Params{
		Experiments: 1000, Users: 4000, PeekEvery: 200, Alpha: 0.05,
		Effect: 0, Seed: 42, Mu: 10, SigmaUser: 2.3, SigmaNoise: 1.9,
	}
}

// Rate holds a rejection rate with a 95% Wilson interval.
type Rate struct {
	Rejections int     `json:"rejections"`
	Trials     int     `json:"trials"`
	Rate       float64 `json:"rate"`
	CILow      float64 `json:"ciLow"`
	CIHigh     float64 `json:"ciHigh"`
}

func newRate(k, n int) Rate {
	r := Rate{Rejections: k, Trials: n}
	if n == 0 {
		return r
	}
	p := float64(k) / float64(n)
	z := 1.959964
	nn := float64(n)
	den := 1 + z*z/nn
	centre := (p + z*z/(2*nn)) / den
	half := z * math.Sqrt(p*(1-p)/nn+z*z/(4*nn*nn)) / den
	r.Rate, r.CILow, r.CIHigh = p, math.Max(0, centre-half), math.Min(1, centre+half)
	return r
}

// Report is the output of Run.
type Report struct {
	Params Params `json:"params"`
	// Rejection rates: under Effect == 0 these are false-positive rates,
	// otherwise power.
	FixedFinal   Rate `json:"fixedFinal"`
	FixedPeeking Rate `json:"fixedPeeking"`
	CUPEDFixed   Rate `json:"cupedFixedFinal"`
	// Mean CUPED variance reduction (fraction) across experiments.
	CUPEDVarianceReduction float64 `json:"cupedVarianceReduction"`
	// Mean observed pre/post correlation.
	PrePostCorrelation float64 `json:"prePostCorrelation"`
	// Cumulative rejection rate of the peeking rule after each peek.
	PeekN           []int     `json:"peekN"`
	FixedCumulative []float64 `json:"fixedCumulative"`
	// Mean Welch SE at the end, raw vs CUPED.
	MeanSE      float64 `json:"meanSE"`
	MeanSECUPED float64 `json:"meanSECUPED"`
}

// Run executes the batch. Assignment goes through assign.Config.Evaluate with
// a fresh salt per experiment, so the arm sizes are whatever the hash gives,
// exactly as in production.
func Run(p Params) Report {
	rng := rand.New(rand.NewPCG(p.Seed, p.Seed^0x9e3779b97f4a7c15))
	peeks := p.Users / p.PeekEvery
	rep := Report{Params: p, PeekN: make([]int, peeks)}
	for i := range rep.PeekN {
		rep.PeekN[i] = (i + 1) * p.PeekEvery
	}
	fixedCum := make([]int, peeks)
	var fixedFinal, fixedPeek, cupedFixed int
	var varRedSum, corrSum, seSum, seCupedSum float64

	for e := 0; e < p.Experiments; e++ {
		cfg := &assign.Config{
			Version: 1,
			Layers:  []assign.Layer{{Name: "sim", Salt: fmt.Sprintf("sim-layer-%d", e)}},
			Experiments: []assign.Experiment{{
				Key: "aa", Layer: "sim", Status: assign.StatusRunning,
				Salt: fmt.Sprintf("salt-%d-%d", p.Seed, e), Arms: 2,
				Serve: map[string]string{assign.ArmControl: "old", "A": "new"}, Baseline: "old",
			}},
		}
		var ctl, trt stats.Covariance
		fixedEver := false
		peek := 0
		for u := 1; u <= p.Users; u++ {
			unit := fmt.Sprintf("u-%d-%d", e, u)
			a, ok := cfg.Assign("aa", unit)
			if !ok {
				panic("unit not assigned")
			}
			trait := rng.NormFloat64() * p.SigmaUser
			pre := p.Mu + trait + rng.NormFloat64()*p.SigmaNoise
			post := p.Mu + trait + rng.NormFloat64()*p.SigmaNoise
			if a.Arm == "A" {
				post += p.Effect
				trt.Add(pre, post)
			} else {
				ctl.Add(pre, post)
			}
			if u%p.PeekEvery != 0 {
				continue
			}
			if stats.WelchTest(ctl.Raw(), trt.Raw(), p.Alpha).P < p.Alpha {
				fixedEver = true
			}
			if fixedEver {
				fixedCum[peek]++
			}
			peek++
		}
		// Final readouts.
		w := stats.WelchTest(ctl.Raw(), trt.Raw(), p.Alpha)
		if w.P < p.Alpha {
			fixedFinal++
		}
		if fixedEver {
			fixedPeek++
		}
		fit := ctl.Merge(trt).Fit()
		cw := stats.WelchTest(stats.AdjustedRunning(ctl, fit), stats.AdjustedRunning(trt, fit), p.Alpha)
		if cw.P < p.Alpha {
			cupedFixed++
		}
		varRedSum += fit.VarianceReduction
		corrSum += math.Sqrt(fit.VarianceReduction)
		seSum += w.SE
		seCupedSum += cw.SE
	}
	n := p.Experiments
	rep.FixedFinal = newRate(fixedFinal, n)
	rep.FixedPeeking = newRate(fixedPeek, n)
	rep.CUPEDFixed = newRate(cupedFixed, n)
	rep.CUPEDVarianceReduction = varRedSum / float64(n)
	rep.PrePostCorrelation = corrSum / float64(n)
	rep.MeanSE = seSum / float64(n)
	rep.MeanSECUPED = seCupedSum / float64(n)
	rep.FixedCumulative = make([]float64, peeks)
	for i := 0; i < peeks; i++ {
		rep.FixedCumulative[i] = float64(fixedCum[i]) / float64(n)
	}
	return rep
}

// NewRNG exposes the simulator's generator for the demo loader.
func NewRNG(seed uint64) *rand.Rand { return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) }
