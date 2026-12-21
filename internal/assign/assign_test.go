package assign

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
)

func units(n int) []string {
	u := make([]string, n)
	for i := range u {
		u[i] = fmt.Sprintf("user-%d", i)
	}
	return u
}

func TestBucketDeterministicAndUniform(t *testing.T) {
	if Bucket("s", "u1") != Bucket("s", "u1") {
		t.Fatal("not deterministic")
	}
	if Bucket("s1", "u1") == Bucket("s2", "u1") && Bucket("s1", "u2") == Bucket("s2", "u2") {
		t.Fatal("salt has no effect")
	}
	const bins, n = 100, 200_000
	counts := make([]float64, bins)
	for _, u := range units(n) {
		counts[Bucket("uniform", u)/(Buckets/bins)]++
	}
	exp := float64(n) / bins
	chi := 0.0
	for _, c := range counts {
		chi += (c - exp) * (c - exp) / exp
	}
	// chi-square with 99 df: 0.1% critical value is 148.2
	if chi > 148.2 {
		t.Fatalf("buckets not uniform: chi2=%.1f", chi)
	}
}

func cfg2layers() *Config {
	return &Config{
		Version: 1,
		Holdout: Holdout{Salt: "uc", Bps: 1000},
		Layers:  []Layer{{Name: "L1", Salt: "l1"}, {Name: "L2", Salt: "l2"}},
		Experiments: []Experiment{
			{Key: "x", Layer: "L1", Status: StatusRunning, Salt: "sx", Ranges: []Range{{0, 5000}},
				Variants: []Variant{{"control", 1}, {"A", 1}}},
			{Key: "y", Layer: "L1", Status: StatusRunning, Salt: "sy", Ranges: []Range{{5000, 10000}},
				Variants: []Variant{{"control", 1}, {"A", 1}}},
			{Key: "z", Layer: "L2", Status: StatusRunning, Salt: "sz", Ranges: []Range{{0, 5000}},
				Variants: []Variant{{"control", 2}, {"A", 1}, {"B", 1}}},
			{Key: "off", Layer: "L2", Status: StatusDraft, Salt: "so", Ranges: []Range{{0, 10000}},
				Variants: []Variant{{"control", 1}, {"A", 1}}},
		},
	}
}

func TestLayersHoldoutAndOrthogonality(t *testing.T) {
	c := cfg2layers()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	const n = 100_000
	var holdout, inX, inY, inZ, inXZ, offCount int
	for _, u := range units(n) {
		r := c.Evaluate(u)
		if r.InHoldout {
			holdout++
			if len(r.Assignments) != 0 {
				t.Fatal("holdout unit was assigned")
			}
			continue
		}
		x, y, z := false, false, false
		for _, a := range r.Assignments {
			switch a.Experiment {
			case "x":
				x = true
			case "y":
				y = true
			case "z":
				z = true
			case "off":
				offCount++
			}
		}
		if x && y {
			t.Fatal("unit in two experiments of the same layer")
		}
		if x {
			inX++
		}
		if y {
			inY++
		}
		if z {
			inZ++
		}
		if x && z {
			inXZ++
		}
	}
	if offCount != 0 {
		t.Fatal("draft experiment assigned units")
	}
	near := func(name string, got, want float64, tol float64) {
		if math.Abs(got-want) > tol {
			t.Errorf("%s: got %.4f want %.4f", name, got, want)
		}
	}
	near("holdout share", float64(holdout)/n, 0.10, 0.005)
	exposed := float64(n - holdout)
	near("x share", float64(inX)/exposed, 0.5, 0.01)
	near("y share", float64(inY)/exposed, 0.5, 0.01)
	near("z share", float64(inZ)/exposed, 0.5, 0.01)
	// orthogonal layers: P(x and z) = P(x) P(z)
	near("x&z share", float64(inXZ)/exposed, 0.25, 0.01)
}

func TestVariantWeightsAndRampStability(t *testing.T) {
	c := cfg2layers()
	counts := map[string]int{}
	for _, u := range units(100_000) {
		if a, ok := c.Assign("z", u); ok {
			counts[a.Variant]++
		}
	}
	tot := float64(counts["control"] + counts["A"] + counts["B"])
	for v, want := range map[string]float64{"control": 0.5, "A": 0.25, "B": 0.25} {
		if got := float64(counts[v]) / tot; math.Abs(got-want) > 0.01 {
			t.Errorf("variant %s share %.3f want %.2f", v, got, want)
		}
	}
	// Ramp x from 10% to 50% of its layer: everyone assigned before keeps their arm.
	small := cfg2layers()
	small.Experiments[0].Ranges = []Range{{0, 1000}}
	kept, moved := 0, 0
	for _, u := range units(50_000) {
		a1, ok := small.Assign("x", u)
		if !ok {
			continue
		}
		a2, ok := c.Assign("x", u)
		if !ok {
			t.Fatal("ramp-up dropped a unit")
		}
		if a1.Variant == a2.Variant {
			kept++
		} else {
			moved++
		}
	}
	if moved != 0 || kept == 0 {
		t.Fatalf("ramp changed arms: kept=%d moved=%d", kept, moved)
	}
}

func TestValidate(t *testing.T) {
	c := cfg2layers()
	c.Experiments[1].Ranges = []Range{{4000, 10000}} // overlaps x
	if err := c.Validate(); err == nil {
		t.Fatal("overlap not caught")
	}
	c = cfg2layers()
	c.Experiments[0].Layer = "nope"
	if err := c.Validate(); err == nil {
		t.Fatal("unknown layer not caught")
	}
	c = cfg2layers()
	c.Experiments[0].Variants[0].Weight = 0
	if err := c.Validate(); err == nil {
		t.Fatal("zero weight not caught")
	}
	// stopped experiments may overlap running ones (they claim nothing)
	c = cfg2layers()
	c.Experiments[1].Ranges = []Range{{0, 10000}}
	c.Experiments[1].Status = StatusStopped
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := c.Marshal()
	if _, err := Unmarshal(b); err != nil {
		t.Fatal(err)
	}
}

func waitVersion(t *testing.T, c *Client, want int64, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if c.Config().Version == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("config version %d not seen within %s (have %d)", want, d, c.Config().Version)
}

func TestClientPushRefresh(t *testing.T) {
	ctx := context.Background()
	bus := pubsub.NewMemory()
	store := NewMemoryStore(cfg2layers())
	// Poll interval of an hour: only the push can deliver the update.
	c, err := New(ctx, Options{Source: store, Bus: bus, PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.Config().Version != 1 {
		t.Fatalf("initial version %d", c.Config().Version)
	}
	next := cfg2layers()
	next.Version = 0 // auto-bump
	next.Holdout.Bps = 2000
	pub := NewPublisher(store, bus)
	stored, err := pub.Publish(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Version != 2 {
		t.Fatalf("published version %d", stored.Version)
	}
	waitVersion(t, c, 2, time.Second)
	if c.Config().Holdout.Bps != 2000 {
		t.Fatal("new config not applied")
	}
	// Stale announcement: an older version must not replace the current one.
	old := cfg2layers()
	old.Version = 1
	store.Put(old)
	_ = bus.Publish(ctx, Topic, []byte("1"))
	time.Sleep(20 * time.Millisecond)
	if c.Config().Version != 2 {
		t.Fatal("stale config replaced a newer one")
	}
}

func TestClientPollFallback(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore(cfg2layers())
	c, err := New(ctx, Options{Source: store, Bus: nil, PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	next := cfg2layers()
	next.Version = 7
	store.Put(next) // no announcement at all
	waitVersion(t, c, 7, time.Second)
}

func BenchmarkEvaluate(b *testing.B) {
	c := cfg2layers()
	us := units(1024)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = c.Evaluate(us[i&1023])
	}
}
