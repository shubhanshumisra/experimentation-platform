// Package analysis turns raw exposure/metric rows into an experiment readout:
// per arm, the mean, the difference from control with a Welch 95% confidence
// interval, the same with CUPED variance reduction, and guardrails.
//
// The test is fixed-horizon: it is valid when read once, at a sample size
// planned before the start. Reading it repeatedly and stopping at the first
// significant result inflates false positives (results/simulation.json
// measures by how much), so the readout says whether the planned sample has
// been reached.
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

// Request describes one readout. Every treatment arm is compared with the
// control arm.
type Request struct {
	Experiment string  `json:"experiment"`
	Metric     string  `json:"metric"`
	Alpha      float64 `json:"alpha"` // defaults to 0.05
	// PlannedN is the sample size per arm fixed before the start. The readout
	// is final only once every arm has reached it.
	PlannedN   int             `json:"plannedN"`
	Guardrails []GuardrailSpec `json:"guardrails"`
}

// ArmResult is the readout for one treatment arm against control.
type ArmResult struct {
	Arm       string  `json:"arm"`
	Behaviour string  `json:"behaviour"`
	N         int     `json:"n"`
	Mean      float64 `json:"mean"`
	// Welch is the raw difference from control; CUPEDWelch the same after
	// CUPED adjustment, with a narrower interval when the pre-period metric
	// predicts the outcome. The decision uses CUPEDWelch.
	Welch      stats.Welch       `json:"welch"`
	CUPED      stats.CUPED       `json:"cuped"`
	CUPEDWelch stats.Welch       `json:"cupedWelch"`
	Lift       float64           `json:"lift"` // CUPED difference / control mean
	Guardrails []stats.Guardrail `json:"guardrails,omitempty"`
}

// Result is the full readout.
type Result struct {
	Experiment    string         `json:"experiment"`
	Status        assign.Status  `json:"status"`
	Metric        string         `json:"metric"`
	ControlN      int            `json:"controlN"`
	ControlMean   float64        `json:"controlMean"`
	Exposures     map[string]int `json:"exposures"`
	PlannedN      int            `json:"plannedN"`
	Final         bool           `json:"final"`
	Arms          []ArmResult    `json:"arms"`
	Warnings      []string       `json:"warnings,omitempty"`
	ConfigVersion int64          `json:"configVersion"`
}

// Analyze runs the readout for req over store. cfg supplies the experiment's
// arms and behaviours.
func Analyze(ctx context.Context, store exposure.Store, cfg *assign.Config, req Request) (*Result, error) {
	if req.Alpha == 0 {
		req.Alpha = 0.05
	}
	i := cfg.Find(req.Experiment)
	if i < 0 {
		return nil, fmt.Errorf("unknown experiment %q", req.Experiment)
	}
	exp := cfg.Experiments[i]
	res := &Result{Experiment: req.Experiment, Status: exp.Status, Metric: req.Metric,
		PlannedN: req.PlannedN, ConfigVersion: cfg.Version}

	counts, err := store.VariantCounts(ctx, req.Experiment)
	if err != nil {
		return nil, err
	}
	res.Exposures = counts

	rows, err := store.UnitRows(ctx, req.Experiment, req.Metric)
	if err != nil {
		return nil, err
	}
	byArm := map[string]*stats.Covariance{}
	for _, r := range rows {
		c := byArm[r.Variant]
		if c == nil {
			c = &stats.Covariance{}
			byArm[r.Variant] = c
		}
		c.Add(r.Pre, r.Post)
	}
	ctl := byArm[assign.ArmControl]
	if ctl == nil {
		return nil, fmt.Errorf("no exposures for the control arm of %q", req.Experiment)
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

	names := make([]string, 0, len(byArm))
	for a := range byArm {
		if a != assign.ArmControl {
			names = append(names, a)
		}
	}
	sort.Strings(names)
	minN := ctl.N
	for _, name := range names {
		trt := byArm[name]
		minN = min(minN, trt.N)
		ar := ArmResult{Arm: name, Behaviour: exp.Serve[name], N: trt.N, Mean: trt.Raw().Mean()}
		ar.Welch = stats.WelchTest(ctl.Raw(), trt.Raw(), req.Alpha)
		fit := ctl.Merge(*trt).Fit()
		ar.CUPED = fit
		ar.CUPEDWelch = stats.WelchTest(stats.AdjustedRunning(*ctl, fit), stats.AdjustedRunning(*trt, fit), req.Alpha)
		if res.ControlMean != 0 && !math.IsNaN(res.ControlMean) {
			ar.Lift = ar.CUPEDWelch.Diff / res.ControlMean
		}
		for _, g := range req.Guardrails {
			m := guardRows[g.Metric]
			var c, t stats.Running
			if m[assign.ArmControl] != nil {
				c = *m[assign.ArmControl]
			}
			if m[name] != nil {
				t = *m[name]
			}
			ar.Guardrails = append(ar.Guardrails, stats.GuardrailTest(g.Metric, c, t, g.Margin, g.HigherIsBetter, req.Alpha))
		}
		res.Arms = append(res.Arms, ar)
	}

	switch {
	case req.PlannedN == 0:
		res.Warnings = append(res.Warnings, "no planned sample size (plannedN): treat this readout as provisional")
	case minN < req.PlannedN:
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"not final: the smallest arm has %d of the planned %d units; stopping at the first significant readout inflates false positives", minN, req.PlannedN))
	default:
		res.Final = true
	}
	if exp.Status != assign.StatusRunning {
		res.Warnings = append(res.Warnings, fmt.Sprintf("experiment is %s: only exposures logged while it ran are counted", exp.Status))
	}
	return res, nil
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
