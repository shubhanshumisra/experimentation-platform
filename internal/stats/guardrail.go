package stats

import (
	"gonum.org/v1/gonum/stat/distuv"
)

// Guardrail is a non-inferiority check on a metric that must not get worse
// (latency, crash rate, unsubscribe rate...). With HigherIsBetter the
// hypothesis is H0: mu_t - mu_c <= -margin (treatment is worse by at least
// the margin); the guardrail passes when a one-sided (1-alpha) lower
// confidence bound of the difference is above -margin. For lower-is-better
// metrics the signs flip. Unlike a plain "not significantly worse" check,
// this cannot pass just because the sample is too small.
type Guardrail struct {
	Metric         string  `json:"metric"`
	HigherIsBetter bool    `json:"higherIsBetter"`
	Margin         float64 `json:"margin"`
	Diff           float64 `json:"diff"`
	Bound          float64 `json:"bound"` // the relevant one-sided bound
	P              float64 `json:"p"`     // one-sided p for H0: inferior
	Pass           bool    `json:"pass"`
	// Inconclusive is true when the bound did not clear the margin but the
	// point estimate is not itself beyond it: more data may settle it.
	Inconclusive bool `json:"inconclusive"`
}

func GuardrailTest(metric string, control, treatment Running, margin float64, higherIsBetter bool, alpha float64) Guardrail {
	g := Guardrail{Metric: metric, HigherIsBetter: higherIsBetter, Margin: margin}
	if control.N < 2 || treatment.N < 2 {
		g.P, g.Inconclusive = 1, true
		return g
	}
	w := WelchTest(control, treatment, alpha)
	g.Diff = w.Diff
	if w.SE == 0 {
		g.Pass = (higherIsBetter && w.Diff > -margin) || (!higherIsBetter && w.Diff < margin)
		return g
	}
	dist := distuv.StudentsT{Mu: 0, Sigma: 1, Nu: w.DF}
	q := dist.Quantile(1 - alpha)
	if higherIsBetter {
		g.Bound = w.Diff - q*w.SE
		g.P = dist.Survival((w.Diff + margin) / w.SE)
		g.Pass = g.Bound > -margin
		g.Inconclusive = !g.Pass && w.Diff > -margin
	} else {
		g.Bound = w.Diff + q*w.SE
		g.P = dist.Survival((margin - w.Diff) / w.SE)
		g.Pass = g.Bound < margin
		g.Inconclusive = !g.Pass && w.Diff < margin
	}
	return g
}
