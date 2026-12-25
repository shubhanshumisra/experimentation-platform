package analysis

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/exposure"
)

func testConfig(arms int) *assign.Config {
	serve := map[string]string{"control": "old", "A": "new"}
	if arms == 4 {
		serve["B"], serve["C"] = "new", "old"
	}
	return &assign.Config{
		Version: 1,
		Holdout: assign.Holdout{Salt: "uc", Bps: 500},
		Layers:  []assign.Layer{{Name: "l", Salt: "l"}},
		Experiments: []assign.Experiment{{
			Key: "e", Layer: "l", Status: assign.StatusRunning, Salt: "s", Arms: arms,
			Serve: serve, Baseline: "old", Revision: 1,
		}},
	}
}

// load writes n units through the logger, as an application would: an
// exposure only for tracked assignments, with a true effect on every unit
// whose arm serves "new".
func load(t *testing.T, cfg *assign.Config, n int, effect float64) *exposure.Memory {
	t.Helper()
	m := exposure.NewMemory()
	l := exposure.NewLogger(m, exposure.LoggerOptions{BatchSize: 500})
	rng := rand.New(rand.NewPCG(5, 6))
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		u := fmt.Sprintf("u%d", i)
		a, ok := cfg.Assign("e", u)
		if !ok || !a.Tracked {
			continue
		}
		trait := rng.NormFloat64() * 2
		pre := 10 + trait + rng.NormFloat64()*2
		post := 10 + trait + rng.NormFloat64()*2
		lat := 300 + rng.NormFloat64()*40
		if a.Behaviour == "new" {
			post += effect
		}
		ts := t0.Add(time.Duration(i) * time.Second)
		l.LogMetric(exposure.Metric{Unit: u, Metric: "m", Value: pre, TS: ts.Add(-time.Hour)})
		l.LogExposure(exposure.Exposure{Unit: u, Exp: "e", Variant: a.Arm, Layer: "l", TS: ts})
		l.LogMetric(exposure.Metric{Unit: u, Metric: "m", Value: post, TS: ts.Add(time.Minute)})
		l.LogMetric(exposure.Metric{Unit: u, Metric: "lat", Value: lat, TS: ts.Add(time.Minute)})
	}
	l.Close()
	return m
}

func TestAnalyzeEndToEnd(t *testing.T) {
	cfg := testConfig(2)
	store := load(t, cfg, 20000, 0.3)
	res, err := Analyze(context.Background(), store, cfg, Request{
		Experiment: "e", Metric: "m", PlannedN: 9000,
		Guardrails: []GuardrailSpec{{Metric: "lat", Margin: 10, HigherIsBetter: false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Final || len(res.Warnings) != 0 {
		t.Fatalf("final %v warnings %v", res.Final, res.Warnings)
	}
	if len(res.Arms) != 1 || res.Arms[0].Arm != "A" || res.Arms[0].Behaviour != "new" {
		t.Fatalf("arms %+v", res.Arms)
	}
	if res.Exposures["control"]+res.Exposures["A"] != res.ControlN+res.Arms[0].N {
		t.Fatalf("exposure counts %v", res.Exposures)
	}
	v := res.Arms[0]
	if math.Abs(v.Welch.Diff-0.3) > 0.1 {
		t.Fatalf("diff %.3f", v.Welch.Diff)
	}
	// user trait var 4, noise var 4 -> pre/post corr 0.5 -> reduction ~0.25
	if v.CUPED.VarianceReduction < 0.2 || v.CUPED.VarianceReduction > 0.3 {
		t.Fatalf("cuped reduction %.3f", v.CUPED.VarianceReduction)
	}
	if v.CUPEDWelch.SE >= v.Welch.SE {
		t.Fatalf("CUPED did not shrink SE: %.4f vs %.4f", v.CUPEDWelch.SE, v.Welch.SE)
	}
	if v.CUPEDWelch.CILow <= 0 || v.CUPEDWelch.CILow > 0.3 || v.CUPEDWelch.CIHigh < 0.3 {
		t.Fatalf("95%% CI [%.3f, %.3f] should exclude 0 and contain 0.3", v.CUPEDWelch.CILow, v.CUPEDWelch.CIHigh)
	}
	if math.Abs(v.Lift-0.03) > 0.012 {
		t.Fatalf("lift %.4f, want ~0.03 (0.3 on a mean of 10)", v.Lift)
	}
	if len(v.Guardrails) != 1 || !v.Guardrails[0].Pass {
		t.Fatalf("guardrail %+v", v.Guardrails)
	}
}

func TestAnalyzeFourArms(t *testing.T) {
	cfg := testConfig(4)
	res, err := Analyze(context.Background(), load(t, cfg, 20000, 0.3), cfg, Request{Experiment: "e", Metric: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Arms) != 3 {
		t.Fatalf("arms %+v", res.Arms)
	}
	for _, a := range res.Arms {
		effectExpected := a.Behaviour == "new"
		if significant := a.CUPEDWelch.CILow > 0; significant != effectExpected && a.Arm != "C" {
			t.Errorf("arm %s (%s): CI [%.3f, %.3f]", a.Arm, a.Behaviour, a.CUPEDWelch.CILow, a.CUPEDWelch.CIHigh)
		}
	}
}

func TestReadoutIsNotFinalBeforePlannedSample(t *testing.T) {
	cfg := testConfig(2)
	store := load(t, cfg, 2000, 0.3)
	res, _ := Analyze(context.Background(), store, cfg, Request{Experiment: "e", Metric: "m", PlannedN: 5000})
	if res.Final || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "not final") {
		t.Fatalf("final %v warnings %v", res.Final, res.Warnings)
	}
	res, _ = Analyze(context.Background(), store, cfg, Request{Experiment: "e", Metric: "m"})
	if res.Final || !strings.Contains(res.Warnings[0], "provisional") {
		t.Fatalf("no plannedN: %v", res.Warnings)
	}
	cfg.Experiments[0].Status = assign.StatusPaused
	res, _ = Analyze(context.Background(), store, cfg, Request{Experiment: "e", Metric: "m", PlannedN: 100})
	if !res.Final || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "paused") {
		t.Fatalf("paused: final %v warnings %v", res.Final, res.Warnings)
	}
}

func TestAnalyzeErrors(t *testing.T) {
	cfg := testConfig(2)
	if _, err := Analyze(context.Background(), exposure.NewMemory(), cfg, Request{Experiment: "nope", Metric: "m"}); err == nil {
		t.Fatal("unknown experiment accepted")
	}
	if _, err := Analyze(context.Background(), exposure.NewMemory(), cfg, Request{Experiment: "e", Metric: "m"}); err == nil {
		t.Fatal("empty store accepted")
	}
	if _, err := ParseGuardrail("lat:10:sideways"); err == nil {
		t.Fatal("bad direction accepted")
	}
	g, err := ParseGuardrail("lat:10:lower")
	if err != nil || g.Metric != "lat" || g.Margin != 10 || g.HigherIsBetter {
		t.Fatalf("%+v %v", g, err)
	}
}
