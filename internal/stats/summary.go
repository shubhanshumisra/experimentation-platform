// Package stats holds the estimators and tests the analysis service runs:
// Welch's t-test, CUPED, the mixture SPRT (always-valid p-values), the
// sample-ratio-mismatch chi-square and non-inferiority guardrails.
//
// Everything is expressed over running sums so the same code serves the
// batch analysis and the per-peek simulation in O(1) per update.
package stats

import "math"

// Running accumulates count, sum and sum of squares (Welford would be more
// numerically careful, but our metrics are O(10) and n is O(1e4); the
// sum-of-squares form keeps the per-peek update trivially cheap).
type Running struct {
	N   int
	Sum float64
	SS  float64
}

func (r *Running) Add(x float64) {
	r.N++
	r.Sum += x
	r.SS += x * x
}

func (r Running) Mean() float64 {
	if r.N == 0 {
		return math.NaN()
	}
	return r.Sum / float64(r.N)
}

// Var is the unbiased sample variance.
func (r Running) Var() float64 {
	if r.N < 2 {
		return math.NaN()
	}
	n := float64(r.N)
	v := (r.SS - r.Sum*r.Sum/n) / (n - 1)
	if v < 0 {
		return 0
	}
	return v
}

// Summarize builds a Running from a slice.
func Summarize(xs []float64) Running {
	var r Running
	for _, x := range xs {
		r.Add(x)
	}
	return r
}
