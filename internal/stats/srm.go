package stats

import (
	"gonum.org/v1/gonum/stat/distuv"
)

// SRM is a sample-ratio-mismatch check: a chi-square goodness-of-fit of the
// observed per-variant unit counts against the configured weights. A tiny
// p-value means the split is not what the config says: a bug in bucketing,
// exposure logging, redirects, bots, crashes in one arm... Any metric result
// on top of a mismatched sample is untrustworthy, so SRM is checked first and
// the threshold is deliberately strict (p < 0.001 by convention, Fabijan et
// al. 2019) to avoid crying wolf on healthy experiments.
type SRM struct {
	Observed map[string]int     `json:"observed"`
	Expected map[string]float64 `json:"expected"`
	ChiSq    float64            `json:"chiSq"`
	DF       int                `json:"df"`
	P        float64            `json:"p"`
	Alarm    bool               `json:"alarm"`
}

// SRMThreshold is the alarm threshold on the p-value.
const SRMThreshold = 0.001

// SRMTest compares observed counts to weights (not necessarily normalised).
func SRMTest(observed map[string]int, weights map[string]int) SRM {
	total := 0
	wsum := 0
	for v, w := range weights {
		wsum += w
		total += observed[v]
	}
	res := SRM{Observed: observed, Expected: map[string]float64{}, DF: len(weights) - 1, P: 1}
	if total == 0 || wsum == 0 || res.DF < 1 {
		return res
	}
	for v, w := range weights {
		exp := float64(total) * float64(w) / float64(wsum)
		res.Expected[v] = exp
		o := float64(observed[v])
		res.ChiSq += (o - exp) * (o - exp) / exp
	}
	res.P = distuv.ChiSquared{K: float64(res.DF)}.Survival(res.ChiSq)
	res.Alarm = res.P < SRMThreshold
	return res
}
