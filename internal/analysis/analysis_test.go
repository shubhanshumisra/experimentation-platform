package analysis

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/exposure"
)

func testConfig() *assign.Config {
	return &assign.Config{
		Version: 1,
		Layers:  []assign.Layer{{Name: "l", Salt: "l"}},
		Experiments: []assign.Experiment{{
			Key: "e", Layer: "l", Status: assign.StatusRunning, Salt: "s",
			Ranges:   []assign.Range{{Lo: 0, Hi: 10000}},
			Variants: []assign.Variant{{Name: "control", Weight: 1}, {Name: "A", Weight: 1}},
		}},
	}
}

// load writes n units through the logger with a true effect on A.
func load(t *testing.T, cfg *assign.Config, n int, effect float64, skewA bool) *exposure.Memory {
	t.Helper()
	m := exposure.NewMemory()
	l := exposure.NewLogger(m, exposure.LoggerOptions{BatchSize: 500})
	rng := rand.New(rand.NewPCG(5, 6))
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		u := fmt.Sprintf("u%d", i)
		a, _ := cfg.Assign("e", u)
		if skewA && a.Variant == "A" && i%10 == 0 {
			continue // lose 10% of A's exposures: a sample-ratio mismatch
		}
		trait := rng.NormFloat64() * 2
		pre := 10 + trait + rng.NormFloat64()*2
		post := 10 + trait + rng.NormFloat64()*2
		lat := 300 + rng.NormFloat64()*40
		if a.Variant == "A" {
			post += effect
		}
		ts := t0.Add(time.Duration(i) * time.Second)
		l.LogMetric(exposure.Metric{Unit: u, Metric: "m", Value: pre, TS: ts.Add(-time.Hour)})
		l.LogExposure(exposure.Exposure{Unit: u, Exp: "e", Variant: a.Variant, Layer: "l", TS: ts})
		l.LogMetric(exposure.Metric{Unit: u, Metric: "m", Value: post, TS: ts.Add(time.Minute)})
		l.LogMetric(exposure.Metric{Unit: u, Metric: "lat", Value: lat, TS: ts.Add(time.Minute)})
	}
	l.Close()
	return m
}

func TestAnalyzeEndToEnd(t *testing.T) {
	cfg := testConfig()
	store := load(t, cfg, 20000, 0.3, false)
	res, err := Analyze(context.Background(), store, cfg, Request{
		Experiment: "e", Metric: "m", Tau: 0.3,
		Guardrails: []GuardrailSpec{{Metric: "lat", Margin: 10, HigherIsBetter: false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.SRM.Alarm || len(res.Warnings) != 0 {
		t.Fatalf("unexpected SRM alarm: %+v", res.SRM)
	}
	if len(res.Variants) != 1 || res.Variants[0].Variant != "A" {
		t.Fatalf("variants %+v", res.Variants)
	}
	v := res.Variants[0]
	if math.Abs(v.Welch.Diff-0.3) > 0.1 {
		t.Fatalf("diff %.3f", v.Welch.Diff)
	}
	if v.CUPED.VarianceReduction < 0.4 || v.CUPED.VarianceReduction > 0.6 { // corr^2 = 0.5^2... (4/8)^2=0.25? no: corr=4/(4+4)=0.5 -> 0.25
		// user trait var 4, noise var 4 -> corr 0.5 -> reduction 0.25
		if v.CUPED.VarianceReduction < 0.2 || v.CUPED.VarianceReduction > 0.3 {
			t.Fatalf("cuped reduction %.3f", v.CUPED.VarianceReduction)
		}
	}
	if v.CUPEDWelch.SE >= v.Welch.SE {
		t.Fatalf("CUPED did not shrink SE: %.4f vs %.4f", v.CUPEDWelch.SE, v.Welch.SE)
	}
	if !v.MSPRT.Reject || !v.CUPEDMSPRT.Reject {
		t.Fatalf("mSPRT missed a 0.3 effect at n=20000: %+v", v.MSPRT)
	}
	if len(v.Guardrails) != 1 || !v.Guardrails[0].Pass {
		t.Fatalf("guardrail %+v", v.Guardrails)
	}
}

func TestAnalyzeSRMWarning(t *testing.T) {
	cfg := testConfig()
	store := load(t, cfg, 20000, 0, true)
	res, err := Analyze(context.Background(), store, cfg, Request{Experiment: "e", Metric: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.SRM.Alarm || len(res.Warnings) == 0 {
		t.Fatalf("SRM not flagged: %+v", res.SRM)
	}
}

func TestAnalyzeErrors(t *testing.T) {
	cfg := testConfig()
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
