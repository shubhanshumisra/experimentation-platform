// Package analysis turns raw exposure/metric rows into an experiment readout:
// SRM first, then per-variant means, Welch and CUPED-adjusted Welch against
// control, the always-valid mSPRT p-value, and guardrails.
package analysis

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/exposure"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/stats"
)

// GuardrailSpec names a metric that must not regress.
type GuardrailSpec struct {
	Metric         string  `json:"metric"`
	Margin         float64 `json:"margin"`
	HigherIsBetter bool    `json:"higherIsBetter"`
}

// Request describes one readout.
type Request struct {
	Experiment string          `json:"experiment"`
	Metric     string          `json:"metric"`
	Control    string          `json:"control"` // defaults to the first variant
	Alpha      float64         `json:"alpha"`   // defaults to 0.05
	Tau        float64         `json:"tau"`     // mSPRT mixing scale; 0 = auto
	Guardrails []GuardrailSpec `json:"guardrails"`
}

// VariantResult is the readout for one treatment arm against control.
type VariantResult struct {
	Variant    string            `json:"variant"`
	N          int               `json:"n"`
	Mean       float64           `json:"mean"`
	Welch      stats.Welch       `json:"welch"`
	CUPED      stats.CUPED       `json:"cuped"`
	CUPEDWelch stats.Welch       `json:"cupedWelch"`
	MSPRT      stats.Step        `json:"msprt"`
	CUPEDMSPRT stats.Step        `json:"cupedMsprt"`
	Guardrails []stats.Guardrail `json:"guardrails,omitempty"`
}

// Result is the full readout.
type Result struct {
	Experiment  string          `json:"experiment"`
	Metric      string          `json:"metric"`
	Control     string          `json:"control"`
	ControlN    int             `json:"controlN"`
	ControlMean float64         `json:"controlMean"`
	SRM         stats.SRM       `json:"srm"`
	Variants    []VariantResult `json:"variants"`
	Warnings    []string        `json:"warnings,omitempty"`
}

// Analyze runs the readout for req over store, using cfg for the variant
// weights (SRM) and the variant order (default control).
func Analyze(ctx context.Context, store exposure.Store, cfg *assign.Config, req Request) (*Result, error) {
	if req.Alpha == 0 {
		req.Alpha = 0.05
	}
	var exp *assign.Experiment
	for i := range cfg.Experiments {
		if cfg.Experiments[i].Key == req.Experiment {
			exp = &cfg.Experiments[i]
		}
	}
	if exp == nil {
		return nil, fmt.Errorf("unknown experiment %q", req.Experiment)
	}
	if req.Control == "" {
		req.Control = exp.Variants[0].Name
	}
	res := &Result{Experiment: req.Experiment, Metric: req.Metric, Control: req.Control}

	counts, err := store.VariantCounts(ctx, req.Experiment)
	if err != nil {
		return nil, err
	}
	weights := map[string]int{}
	for _, v := range exp.Variants {
		weights[v.Name] = v.Weight
	}
	res.SRM = stats.SRMTest(counts, weights)
	if res.SRM.Alarm {
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"SAMPLE RATIO MISMATCH: chi2=%.1f p=%.2g; do not trust metric results", res.SRM.ChiSq, res.SRM.P))
	}

	rows, err := store.UnitRows(ctx, req.Experiment, req.Metric)
	if err != nil {
		return nil, err
	}
	byVar := map[string]*stats.Covariance{}
	for _, r := range rows {
		c := byVar[r.Variant]
		if c == nil {
			c = &stats.Covariance{}
			byVar[r.Variant] = c
		}
		c.Add(r.Pre, r.Post)
	}
	ctl := byVar[req.Control]
	if ctl == nil {
		return nil, fmt.Errorf("no exposures for control variant %q", req.Control)
	}
	res.ControlN, res.ControlMean = ctl.N, ctl.Raw().Mean()

	// Guardrail rows, fetched once per guardrail metric.
	guardRows := map[string]map[string]*stats.Running{}
	for _, g := range req.Guardrails {
		grows, err := store.UnitRows(ctx, req.Experiment, g.Metric)
		if err != nil {
			return nil, err
		}
		m := map[string]*stats.Running{}
		for _, r := range grows {
			if m[r.Variant] == nil {
				m[r.Variant] = &stats.Running{}
			}
			m[r.Variant].Add(r.Post)
		}
		guardRows[g.Metric] = m
	}

	names := make([]string, 0, len(byVar))
	for v := range byVar {
		if v != req.Control {
			names = append(names, v)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		trt := byVar[name]
		vr := VariantResult{Variant: name, N: trt.N, Mean: trt.Raw().Mean()}
		vr.Welch = stats.WelchTest(ctl.Raw(), trt.Raw(), req.Alpha)
		fit := ctl.Merge(*trt).Fit()
		vr.CUPED = fit
		ctlAdj, trtAdj := stats.AdjustedRunning(*ctl, fit), stats.AdjustedRunning(*trt, fit)
		vr.CUPEDWelch = stats.WelchTest(ctlAdj, trtAdj, req.Alpha)
		tau := req.Tau
		if tau == 0 {
			tau = autoTau(ctl.Raw(), trt.Raw())
		}
		vr.MSPRT = stats.NewMSPRT(tau, req.Alpha).Update(ctl.Raw(), trt.Raw())
		vr.CUPEDMSPRT = stats.NewMSPRT(tau, req.Alpha).Update(ctlAdj, trtAdj)
		for _, g := range req.Guardrails {
			m := guardRows[g.Metric]
			var c, t stats.Running
			if m[req.Control] != nil {
				c = *m[req.Control]
			}
			if m[name] != nil {
				t = *m[name]
			}
			vr.Guardrails = append(vr.Guardrails, stats.GuardrailTest(g.Metric, c, t, g.Margin, g.HigherIsBetter, req.Alpha))
		}
		res.Variants = append(res.Variants, vr)
	}
	return res, nil
}

// autoTau is a pragmatic default for the mSPRT mixing scale when the caller
// has no prior: a 5% relative lift on the control mean, floored at a tenth
// of the pooled standard deviation. Only power depends on this choice.
func autoTau(c, t stats.Running) float64 {
	sd := math.Sqrt((c.Var() + t.Var()) / 2)
	tau := 0.05 * math.Abs(c.Mean())
	if tau < 0.1*sd {
		tau = 0.1 * sd
	}
	if tau == 0 || math.IsNaN(tau) {
		tau = 1
	}
	return tau
}

// ParseGuardrail parses "metric:margin:higher|lower".
func ParseGuardrail(s string) (GuardrailSpec, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return GuardrailSpec{}, fmt.Errorf("guardrail %q: want metric:margin:higher|lower", s)
	}
	m, err := strconv.ParseFloat(parts[1], 64)
	if err != nil {
		return GuardrailSpec{}, fmt.Errorf("guardrail %q: bad margin: %w", s, err)
	}
	switch parts[2] {
	case "higher", "lower":
	default:
		return GuardrailSpec{}, fmt.Errorf("guardrail %q: direction must be higher or lower", s)
	}
	return GuardrailSpec{Metric: parts[0], Margin: m, HigherIsBetter: parts[2] == "higher"}, nil
}
