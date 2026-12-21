package stats

import "math"

// MSPRT is the mixture sequential probability ratio test of Johari, Pekelis
// and Walsh (2017, "Peeking at A/B tests"; also Johari, Koomen, Pekelis,
// Walsh 2022). It tests H0: delta = 0 for the difference of two means.
//
// With a N(0, tau^2) mixing prior over the alternative, the likelihood
// ratio of the running estimate d_n (variance V_n = s_c^2/n_c + s_t^2/n_t) is
//
//	Lambda_n = sqrt(V_n / (V_n + tau^2)) * exp( tau^2 d_n^2 / (2 V_n (V_n + tau^2)) )
//
// Under H0 Lambda_n is a non-negative martingale with mean 1, so by Ville's
// inequality P(sup_n Lambda_n >= 1/alpha) <= alpha. The always-valid p-value
// p_n = min(1, min_{k<=n} 1/Lambda_k) therefore controls type-I error at every
// stopping rule, which is what lets an experimenter peek and stop early.
// The matching (1-alpha) confidence sequence is
//
//	d_n +/- sqrt( (V_n + tau^2)/tau^2 * V_n * log( (V_n + tau^2) / (alpha^2 V_n) ) )
//
// (For equal n and known sigma this reduces to the paper's closed form.)
// Caveat: V_n uses sample variances, so validity is asymptotic, as in the
// production implementations (Optimizely Stats Engine) that use this test.
type MSPRT struct {
	Tau   float64 // mixing scale; affects power, not validity
	Alpha float64
	// state
	pMin float64
}

// NewMSPRT starts a test. tau should be on the order of the effect size one
// hopes to detect: too small wastes power on big effects, too large on
// small ones (Johari et al. recommend tuning it to the expected effect).
func NewMSPRT(tau, alpha float64) *MSPRT {
	return &MSPRT{Tau: tau, Alpha: alpha, pMin: 1}
}

// Step is the result of one update.
type Step struct {
	Diff   float64 `json:"diff"`
	Lambda float64 `json:"lambda"`
	// P is the always-valid p-value (monotone non-increasing in n).
	P float64 `json:"p"`
	// CILow/CIHigh is the confidence sequence at this n.
	CILow  float64 `json:"ciLow"`
	CIHigh float64 `json:"ciHigh"`
	Reject bool    `json:"reject"`
}

// Update recomputes the statistic for the current summaries. It may be called
// after every unit or every k units; validity does not depend on when.
func (m *MSPRT) Update(control, treatment Running) Step {
	if control.N < 2 || treatment.N < 2 {
		return Step{P: 1, Lambda: 1, CILow: math.Inf(-1), CIHigh: math.Inf(1)}
	}
	d := treatment.Mean() - control.Mean()
	v := control.Var()/float64(control.N) + treatment.Var()/float64(treatment.N)
	if v <= 0 {
		return Step{Diff: d, P: m.pMin, Lambda: 1}
	}
	t2 := m.Tau * m.Tau
	logLambda := 0.5*math.Log(v/(v+t2)) + t2*d*d/(2*v*(v+t2))
	lambda := math.Exp(logLambda)
	p := math.Min(1, math.Exp(-logLambda))
	if p < m.pMin {
		m.pMin = p
	}
	half := math.Sqrt((v + t2) / t2 * v * math.Log((v+t2)/(m.Alpha*m.Alpha*v)))
	return Step{
		Diff: d, Lambda: lambda, P: m.pMin,
		CILow: d - half, CIHigh: d + half,
		Reject: m.pMin <= m.Alpha,
	}
}

// P returns the running always-valid p-value.
func (m *MSPRT) P() float64 { return m.pMin }
