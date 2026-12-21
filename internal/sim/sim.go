// Package sim runs many simulated A/A (and A/B) experiments through the real
// assignment library and the real test statistics to measure, empirically,
// the false-positive rate of three decision rules:
//
//   - fixed-horizon Welch t-test read once at the end (the textbook rule),
//   - the same t-test read at every peek, stopping at the first p < alpha
//     (what people actually do with a dashboard; inflates the error),
//   - mSPRT always-valid p-value read at every peek (must stay <= alpha).
//
// It also measures power on a true effect and the variance CUPED removes.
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
	Tau         float64 `json:"tau"`
	Effect      float64 `json:"effect"` // true lift added to treatment (0 = A/A)
	Seed        uint64  `json:"seed"`
	// Metric model: Y_pre = Mu + U + e1, Y_post = Mu + U + e2 (+ Effect),
	// U ~ N(0, SigmaUser) is the per-user trait that makes pre and post
	// correlated (CUPED's lever), e ~ N(0, SigmaNoise).
	Mu         float64 `json:"mu"`
	SigmaUser  float64 `json:"sigmaUser"`
	SigmaNoise float64 `json:"sigmaNoise"`
	// Trajectories is how many per-experiment p-value paths to keep for plots.
	Trajectories int `json:"trajectories"`
}

// Defaults returns the parameters used for the reported numbers.
func Defaults() Params {
	return Params{
		Experiments: 1000, Users: 4000, PeekEvery: 200, Alpha: 0.05, Tau: 0.3,
		Effect: 0, Seed: 42, Mu: 10, SigmaUser: 2.3, SigmaNoise: 1.9, Trajectories: 12,
	}
}

// Trajectory is one experiment's p-values at each peek, for plotting.
type Trajectory struct {
	N     []int     `json:"n"`
	Fixed []float64 `json:"fixed"`
	MSPRT []float64 `json:"msprt"`
}

// Rates holds rejection rates with a 95% Wilson interval.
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
	MSPRT        Rate `json:"msprt"`
	CUPEDFixed   Rate `json:"cupedFixedFinal"`
	CUPEDMSPRT   Rate `json:"cupedMsprt"`
	// SRM alarms across all experiments (expected ~0.1% of healthy splits).
	SRMAlarms int `json:"srmAlarms"`
	// Mean CUPED variance reduction (fraction) across experiments.
	CUPEDVarianceReduction float64 `json:"cupedVarianceReduction"`
	// Mean observed pre/post correlation.
	PrePostCorrelation float64 `json:"prePostCorrelation"`
	// Cumulative rejection rate after each peek (index = peek number).
	PeekN           []int     `json:"peekN"`
	FixedCumulative []float64 `json:"fixedCumulative"`
	MSPRTCumulative []float64 `json:"msprtCumulative"`
	// Mean fraction of the horizon used when mSPRT stopped (effect runs).
	MSPRTMeanStopFrac float64 `json:"msprtMeanStopFrac"`
	// Mean Welch SE at the end, raw vs CUPED.
	MeanSE       float64      `json:"meanSE"`
	MeanSECUPED  float64      `json:"meanSECUPED"`
	Trajectories []Trajectory `json:"trajectories,omitempty"`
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
	msprtCum := make([]int, peeks)
	var fixedFinal, fixedPeek, msprtRej, cupedFixed, cupedMsprt int
	var varRedSum, corrSum, seSum, seCupedSum, stopFracSum float64
	stopCount := 0

	for e := 0; e < p.Experiments; e++ {
		cfg := &assign.Config{
			Version: 1,
			Layers:  []assign.Layer{{Name: "sim", Salt: fmt.Sprintf("sim-layer-%d", e)}},
			Experiments: []assign.Experiment{{
				Key: "aa", Layer: "sim", Status: assign.StatusRunning,
				Salt:     fmt.Sprintf("salt-%d-%d", p.Seed, e),
				Ranges:   []assign.Range{{Lo: 0, Hi: assign.Buckets}},
				Variants: []assign.Variant{{Name: "control", Weight: 1}, {Name: "treatment", Weight: 1}},
			}},
		}
		var ctl, trt stats.Covariance
		ms := stats.NewMSPRT(p.Tau, p.Alpha)
		msC := stats.NewMSPRT(p.Tau, p.Alpha)
		fixedEver, msprtEver := false, false
		stoppedAt := -1
		var traj *Trajectory
		if e < p.Trajectories {
			traj = &Trajectory{}
		}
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
			if a.Variant == "treatment" {
				post += p.Effect
				trt.Add(pre, post)
			} else {
				ctl.Add(pre, post)
			}
			if u%p.PeekEvery != 0 {
				continue
			}
			w := stats.WelchTest(ctl.Raw(), trt.Raw(), p.Alpha)
			st := ms.Update(ctl.Raw(), trt.Raw())
			fit := ctl.Merge(trt).Fit()
			msC.Update(stats.AdjustedRunning(ctl, fit), stats.AdjustedRunning(trt, fit))
			if w.P < p.Alpha {
				fixedEver = true
			}
			if st.Reject && !msprtEver {
				msprtEver = true
				stoppedAt = u
			}
			if fixedEver {
				fixedCum[peek]++
			}
			if msprtEver {
				msprtCum[peek]++
			}
			if traj != nil {
				traj.N = append(traj.N, u)
				traj.Fixed = append(traj.Fixed, w.P)
				traj.MSPRT = append(traj.MSPRT, st.P)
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
		if msprtEver {
			msprtRej++
			stopFracSum += float64(stoppedAt) / float64(p.Users)
			stopCount++
		}
		fit := ctl.Merge(trt).Fit()
		cw := stats.WelchTest(stats.AdjustedRunning(ctl, fit), stats.AdjustedRunning(trt, fit), p.Alpha)
		if cw.P < p.Alpha {
			cupedFixed++
		}
		if msC.P() <= p.Alpha {
			cupedMsprt++
		}
		varRedSum += fit.VarianceReduction
		corrSum += math.Sqrt(fit.VarianceReduction)
		seSum += w.SE
		seCupedSum += cw.SE
		counts := map[string]int{"control": ctl.N, "treatment": trt.N}
		if stats.SRMTest(counts, map[string]int{"control": 1, "treatment": 1}).Alarm {
			rep.SRMAlarms++
		}
		if traj != nil {
			rep.Trajectories = append(rep.Trajectories, *traj)
		}
	}
	n := p.Experiments
	rep.FixedFinal = newRate(fixedFinal, n)
	rep.FixedPeeking = newRate(fixedPeek, n)
	rep.MSPRT = newRate(msprtRej, n)
	rep.CUPEDFixed = newRate(cupedFixed, n)
	rep.CUPEDMSPRT = newRate(cupedMsprt, n)
	rep.CUPEDVarianceReduction = varRedSum / float64(n)
	rep.PrePostCorrelation = corrSum / float64(n)
	rep.MeanSE = seSum / float64(n)
	rep.MeanSECUPED = seCupedSum / float64(n)
	if stopCount > 0 {
		rep.MSPRTMeanStopFrac = stopFracSum / float64(stopCount)
	}
	rep.FixedCumulative = make([]float64, peeks)
	rep.MSPRTCumulative = make([]float64, peeks)
	for i := 0; i < peeks; i++ {
		rep.FixedCumulative[i] = float64(fixedCum[i]) / float64(n)
		rep.MSPRTCumulative[i] = float64(msprtCum[i]) / float64(n)
	}
	return rep
}

// NewRNG exposes the simulator's generator for the demo loader.
func NewRNG(seed uint64) *rand.Rand { return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) }
