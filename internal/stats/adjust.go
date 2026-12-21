package stats

// AdjustedRunning derives the Running summary of the CUPED-adjusted outcome
// Y' = Y - theta (X - meanX) from the raw per-arm sums, without revisiting
// observations:
//
//	sum Y'  = sum Y - theta (sum X - n meanX)
//	sum Y'^2 = sum Y^2 - 2 theta sum Y (X - meanX) + theta^2 sum (X - meanX)^2
//
// This is what lets the simulation run CUPED at every peek in O(1).
func AdjustedRunning(c Covariance, fit CUPED) Running {
	n := float64(c.N)
	th, mx := fit.Theta, fit.MeanX
	sumXc := c.SumX - n*mx                  // sum (X - mx)
	sumXc2 := c.SXX - 2*mx*c.SumX + n*mx*mx // sum (X - mx)^2
	sumYXc := c.SXY - mx*c.SumY             // sum Y (X - mx)
	return Running{
		N:   c.N,
		Sum: c.SumY - th*sumXc,
		SS:  c.SYY - 2*th*sumYXc + th*th*sumXc2,
	}
}

// Raw returns the Running summary of Y alone.
func (c Covariance) Raw() Running { return Running{N: c.N, Sum: c.SumY, SS: c.SYY} }

// Merge returns the sum of two covariance accumulators (pooling arms).
func (c Covariance) Merge(o Covariance) Covariance {
	return Covariance{N: c.N + o.N, SumX: c.SumX + o.SumX, SumY: c.SumY + o.SumY,
		SXX: c.SXX + o.SXX, SXY: c.SXY + o.SXY, SYY: c.SYY + o.SYY}
}
