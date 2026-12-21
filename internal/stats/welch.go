package stats

import (
	"math"

	"gonum.org/v1/gonum/stat/distuv"
)

// Welch is the result of Welch's unequal-variance t-test, treatment - control.
type Welch struct {
	Diff   float64 `json:"diff"`
	SE     float64 `json:"se"`
	T      float64 `json:"t"`
	DF     float64 `json:"df"`
	P      float64 `json:"p"` // two-sided
	CILow  float64 `json:"ciLow"`
	CIHigh float64 `json:"ciHigh"`
}

// WelchTest compares two Running summaries.
func WelchTest(control, treatment Running, alpha float64) Welch {
	if control.N < 2 || treatment.N < 2 {
		return Welch{P: 1, Diff: math.NaN()}
	}
	vc, vt := control.Var(), treatment.Var()
	nc, nt := float64(control.N), float64(treatment.N)
	se2 := vc/nc + vt/nt
	w := Welch{Diff: treatment.Mean() - control.Mean(), SE: math.Sqrt(se2)}
	if se2 == 0 {
		w.P = 1
		if w.Diff != 0 {
			w.P = 0
		}
		return w
	}
	// Welch–Satterthwaite degrees of freedom.
	w.DF = se2 * se2 / ((vc*vc)/(nc*nc*(nc-1)) + (vt*vt)/(nt*nt*(nt-1)))
	w.T = w.Diff / w.SE
	dist := distuv.StudentsT{Mu: 0, Sigma: 1, Nu: w.DF}
	w.P = 2 * dist.Survival(math.Abs(w.T))
	q := dist.Quantile(1 - alpha/2)
	w.CILow, w.CIHigh = w.Diff-q*w.SE, w.Diff+q*w.SE
	return w
}
