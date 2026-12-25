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

func testExp(key, layer, salt string, status Status, serve ...string) Experiment {
	e := Experiment{Key: key, Layer: layer, Status: status, Salt: salt, Arms: len(serve),
		Serve: map[string]string{}, Baseline: serve[0], Revision: 1}
	for i, b := range serve {
		e.Serve[ArmNames(len(serve))[i]] = b
	}
	return e
}

// cfg2layers: a 10% universal control, two four-arm experiments in one layer,
// a two-arm one in another, and one that is still ready.
func cfg2layers() *Config {
	return &Config{
		Version: 1,
		Holdout: Holdout{Salt: "uc", Bps: 1000},
		Layers:  []Layer{{Name: "L1", Salt: "l1"}, {Name: "L2", Salt: "l2"}},
		Experiments: []Experiment{
			testExp("x", "L1", "sx", StatusRunning, "old", "new", "old", "old"),
			testExp("y", "L1", "sy", StatusRunning, "old", "new", "new", "old"),
			testExp("z", "L2", "sz", StatusRunning, "old", "new"),
			testExp("off", "L2", "so", StatusReady, "old", "new"),
		},
	}
}

func TestArmsSplitEquallyOutsideHoldout(t *testing.T) {
	c := cfg2layers()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	const n = 100_000
	holdout := 0
	arms := map[string]map[string]int{"x": {}, "z": {}}
	for _, u := range units(n) {
		r := c.Evaluate(u)
		if r.InHoldout {
			holdout++
		}
		if len(r.Assignments) != 3 {
			t.Fatalf("%s: want 3 live experiments, got %d (ready ones must not answer)", u, len(r.Assignments))
		}
		for _, a := range r.Assignments {
			if r.InHoldout != (a.Arm == ArmHoldout) {
				t.Fatalf("%s: holdout %v but arm %q", u, r.InHoldout, a.Arm)
			}
			if a.Tracked == r.InHoldout {
				t.Fatalf("%s: tracked must be exactly the non-holdout units of a running experiment", u)
			}
			if m := arms[a.Experiment]; m != nil {
				m[a.Arm]++
			}
		}
	}
	near := func(name string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 0.01 {
			t.Errorf("%s: %.4f, want %.4f", name, got, want)
		}
	}
	near("holdout share", float64(holdout)/n, 0.10)
	inArms := float64(n - holdout)
	for _, a := range ArmNames(4) {
		near("x arm "+a, float64(arms["x"][a])/inArms, 0.25)
	}
	for _, a := range ArmNames(2) {
		near("z arm "+a, float64(arms["z"][a])/inArms, 0.50)
	}
}

// Experiments in the same layer use their own salts, so their arms are
// independent: x's arm A holds the same share of y's arm A as everyone does.
func TestExperimentsAreIndependent(t *testing.T) {
	c := cfg2layers()
	var inXA, inBoth, tested int
	for _, u := range units(100_000) {
		x, _ := c.Assign("x", u)
		y, _ := c.Assign("y", u)
		if x.Arm == ArmHoldout {
			continue
		}
		tested++
		if x.Arm == "A" {
			inXA++
			if y.Arm == "A" {
				inBoth++
			}
		}
	}
	if share := float64(inBoth) / float64(inXA); math.Abs(share-0.25) > 0.015 {
		t.Fatalf("share of x/A also in y/A = %.3f, want ~0.25 (independent)", share)
	}
}

func TestServingRuleByStatus(t *testing.T) {
	type want struct{ arm, holdout string }
	cases := map[Status]want{
		StatusRunning:   {"<arm>", "old"},
		StatusPaused:    {"old", "old"},
		StatusScaled:    {"new", "old"},
		StatusGraduated: {"new", "new"},
		StatusKilled:    {"old", "old"},
	}
	for st, w := range cases {
		c := cfg2layers()
		c.Experiments[0].Status, c.Experiments[0].Winner = st, "new"
		for _, u := range units(2000) {
			a, ok := c.Assign("x", u)
			if !ok {
				t.Fatalf("%s: no answer", st)
			}
			got := a.Behaviour
			switch {
			case a.Arm == ArmHoldout && got != w.holdout:
				t.Fatalf("%s: holdout gets %q, want %q", st, got, w.holdout)
			case a.Arm != ArmHoldout && w.arm == "<arm>" && got != c.Experiments[0].Serve[a.Arm]:
				t.Fatalf("%s: arm %s gets %q", st, a.Arm, got)
			case a.Arm != ArmHoldout && w.arm != "<arm>" && got != w.arm:
				t.Fatalf("%s: arm %s gets %q, want %q", st, a.Arm, got, w.arm)
			}
			if a.Tracked != (st == StatusRunning && a.Arm != ArmHoldout) {
				t.Fatalf("%s: tracked=%v for arm %s", st, a.Tracked, a.Arm)
			}
		}
	}
	c := cfg2layers()
	c.Experiments[0].Status = StatusCancelled
	if _, ok := c.Assign("x", "u1"); ok {
		t.Fatal("cancelled experiment must not answer")
	}
}

func TestValidate(t *testing.T) {
	bad := map[string]func(c *Config){
		"unknown layer":     func(c *Config) { c.Experiments[0].Layer = "nope" },
		"three arms":        func(c *Config) { c.Experiments[0].Arms = 3 },
		"missing arm":       func(c *Config) { delete(c.Experiments[0].Serve, "C") },
		"empty behaviour":   func(c *Config) { c.Experiments[0].Serve["A"] = "" },
		"scaled, no winner": func(c *Config) { c.Experiments[0].Status = StatusScaled },
		"bad key":           func(c *Config) { c.Experiments[0].Key = "Has Space" },
		"duplicate key":     func(c *Config) { c.Experiments[1].Key = "x" },
		"unknown status":    func(c *Config) { c.Experiments[0].Status = "stopped" },
	}
	for name, mutate := range bad {
		c := cfg2layers()
		mutate(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: not caught", name)
		}
	}
	c := cfg2layers()
	b, _ := c.Marshal()
	if _, err := Unmarshal(b); err != nil {
		t.Fatal(err)
	}
}

func TestCloneIsDeep(t *testing.T) {
	c := cfg2layers()
	d := c.Clone()
	d.Experiments[0].Serve["A"] = "changed"
	d.Layers[0].Salt = "changed"
	if c.Experiments[0].Serve["A"] != "new" || c.Layers[0].Salt != "l1" {
		t.Fatal("clone shares state with the original")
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

// The allocation-free arm hash must hash exactly the bytes the joined salt
// did, or every running experiment would re-deal its units on upgrade.
func TestArmBucketMatchesJoinedSalt(t *testing.T) {
	for _, u := range units(2000) {
		if armBucket("l1", "sx", u) != Bucket("l1/sx", u) {
			t.Fatalf("unit %s: armBucket differs from Bucket of the joined salt", u)
		}
	}
}
