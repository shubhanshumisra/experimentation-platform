package stats

import "math"

// CUPED (Controlled-experiment Using Pre-Experiment Data, Deng et al. 2013)
// removes the part of the outcome Y that a pre-period covariate X already
// explains:  Y' = Y - theta (X - mean X),  theta = cov(X,Y) / var(X).
// theta is estimated on the pooled sample (both arms), which keeps the
// adjustment independent of assignment and the estimator unbiased.
type CUPED struct {
	Theta float64 `json:"theta"`
	// VarianceReduction is 1 - var(Y')/var(Y) on the pooled sample; equals
	// corr(X,Y)^2 in the limit.
	VarianceReduction float64 `json:"varianceReduction"`
	MeanX             float64 `json:"meanX"`
}

// Covariance accumulates sums for theta in O(1) per observation.
type Covariance struct {
	N    int
	SumX float64
	SumY float64
	SXX  float64
	SXY  float64
	SYY  float64
}

func (c *Covariance) Add(x, y float64) {
	c.N++
	c.SumX += x
	c.SumY += y
	c.SXX += x * x
	c.SXY += x * y
	c.SYY += y * y
}

// Fit computes theta and the variance reduction from the accumulated sums.
func (c Covariance) Fit() CUPED {
	if c.N < 3 {
		return CUPED{}
	}
	n := float64(c.N)
	mx, my := c.SumX/n, c.SumY/n
	varX := c.SXX/n - mx*mx
	varY := c.SYY/n - my*my
	cov := c.SXY/n - mx*my
	if varX <= 0 || varY <= 0 {
		return CUPED{MeanX: mx}
	}
	theta := cov / varX
	rho2 := cov * cov / (varX * varY)
	return CUPED{Theta: theta, VarianceReduction: math.Max(0, rho2), MeanX: mx}
}

// Adjust returns the CUPED-adjusted outcome for one unit.
func (c CUPED) Adjust(x, y float64) float64 { return y - c.Theta*(x-c.MeanX) }

// FitCUPED fits on slices (pooled) and returns adjusted outcomes.
func FitCUPED(pre, post []float64) (CUPED, []float64) {
	var cov Covariance
	for i := range pre {
		cov.Add(pre[i], post[i])
	}
	c := cov.Fit()
	adj := make([]float64, len(post))
	for i := range post {
		adj[i] = c.Adjust(pre[i], post[i])
	}
	return c, adj
}
