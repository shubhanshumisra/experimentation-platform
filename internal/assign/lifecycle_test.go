package assign

import (
	"errors"
	"testing"
)

func registered(t *testing.T) Experiment {
	t.Helper()
	e, err := Apply(Experiment{}, ActRegister, Input{Spec: &Experiment{
		Key: "home", Layer: "L1", Arms: 4,
		Serve: map[string]string{"control": "old", "A": "new", "B": "old", "C": "old"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func must(t *testing.T, e Experiment, act Action, in Input) Experiment {
	t.Helper()
	next, err := Apply(e, act, in)
	if err != nil {
		t.Fatalf("%s from %s: %v", act, e.Status, err)
	}
	if next.Revision != e.Revision+1 {
		t.Fatalf("%s: revision %d -> %d", act, e.Revision, next.Revision)
	}
	return next
}

func TestRegister(t *testing.T) {
	e := registered(t)
	if e.Status != StatusReady || e.Baseline != "old" || e.Revision != 1 || e.Salt != "home-r1" {
		t.Fatalf("%+v", e)
	}
	for name, spec := range map[string]*Experiment{
		"three arms":   {Key: "k", Layer: "L1", Arms: 3, Serve: map[string]string{"control": "a", "A": "b", "B": "c"}},
		"missing arm":  {Key: "k", Layer: "L1", Arms: 2, Serve: map[string]string{"control": "a"}},
		"no spec":      nil,
		"bad key":      {Key: "Bad-Key", Layer: "L1", Arms: 2, Serve: map[string]string{"control": "a", "A": "b"}},
		"no behaviour": {Key: "k", Layer: "L1", Arms: 2, Serve: map[string]string{"control": "a", "A": ""}},
	} {
		if _, err := Apply(Experiment{}, ActRegister, Input{Spec: spec}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v", name, err)
		}
	}
}

// Every action from every status: allowed ones succeed, the rest return a
// TransitionError and change nothing.
func TestTransitionTable(t *testing.T) {
	inputs := map[Action]Input{
		ActEdit:   {Spec: &Experiment{Key: "home", Layer: "L1", Arms: 2, Serve: map[string]string{"control": "old", "A": "new"}}},
		ActSetArm: {Arm: "B", Behaviour: "new"},
		ActScale:  {Winner: "new"}, ActGraduate: {Winner: "new"},
	}
	allowed := map[Status][]Action{
		StatusReady:     {ActEdit, ActCancel, ActStart},
		StatusRunning:   {ActSetArm, ActPause, ActReshuffle, ActScale, ActGraduate, ActKill},
		StatusPaused:    {ActResume, ActReshuffle, ActKill},
		StatusScaled:    {ActGraduate, ActKill},
		StatusGraduated: {},
		StatusKilled:    {},
		StatusCancelled: {},
	}
	for st, ok := range allowed {
		e := registered(t)
		e.Status = st
		if st == StatusScaled || st == StatusGraduated {
			e.Winner = "new"
		}
		isOK := map[Action]bool{}
		for _, a := range ok {
			isOK[a] = true
		}
		for _, act := range Actions {
			if act == ActRegister {
				continue
			}
			_, err := Apply(e, act, inputs[act])
			var te *TransitionError
			if isOK[act] && err != nil {
				t.Errorf("%s from %s: %v", act, st, err)
			}
			if !isOK[act] && !errors.As(err, &te) {
				t.Errorf("%s from %s: want a transition error, got %v", act, st, err)
			}
		}
	}
}

// The full story of the reference page: start, ramp, pause, resume, scale,
// graduate. No action moves a unit to another arm.
func TestLifecycleKeepsArms(t *testing.T) {
	cfg := cfg2layers()
	e := registered(t)
	cfg.Experiments = append(cfg.Experiments, e)
	idx := len(cfg.Experiments) - 1
	armsBefore := map[string]string{}
	e = must(t, e, ActStart, Input{})
	cfg.Experiments[idx] = e
	for _, u := range units(3000) {
		a, _ := cfg.Assign("home", u)
		armsBefore[u] = a.Arm
	}
	steps := []struct {
		act Action
		in  Input
	}{
		{ActSetArm, Input{Arm: "B", Behaviour: "new"}}, // ramp to 50% of tested units
		{ActPause, Input{}},
		{ActResume, Input{}},
		{ActScale, Input{Winner: "new"}},
		{ActGraduate, Input{}},
	}
	for _, s := range steps {
		e = must(t, e, s.act, s.in)
		cfg.Experiments[idx] = e
		for u, arm := range armsBefore {
			if a, _ := cfg.Assign("home", u); a.Arm != arm {
				t.Fatalf("after %s, %s moved from arm %s to %s", s.act, u, arm, a.Arm)
			}
		}
	}
	if e.Status != StatusGraduated || e.Winner != "new" {
		t.Fatalf("%+v", e)
	}
}

func TestSetArmRules(t *testing.T) {
	e := must(t, registered(t), ActStart, Input{})
	if _, err := Apply(e, ActSetArm, Input{Arm: ArmControl, Behaviour: "new"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("changing control must be refused: %v", err)
	}
	if _, err := Apply(e, ActSetArm, Input{Arm: "D", Behaviour: "new"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown arm: %v", err)
	}
	if _, err := Apply(e, ActSetArm, Input{Arm: "A"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty behaviour: %v", err)
	}
	next := must(t, e, ActSetArm, Input{Arm: "C", Behaviour: "newer"})
	if next.Serve["C"] != "newer" || e.Serve["C"] != "old" {
		t.Fatal("set-arm must change the copy only")
	}
}

func TestScaleNeedsLiveWinner(t *testing.T) {
	e := must(t, registered(t), ActStart, Input{})
	if _, err := Apply(e, ActScale, Input{Winner: "untested"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("untested winner: %v", err)
	}
	if _, err := Apply(e, ActScale, Input{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing winner: %v", err)
	}
	s := must(t, e, ActScale, Input{Winner: "new"})
	if _, err := Apply(s, ActGraduate, Input{Winner: "old"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("graduate must keep the scaled winner: %v", err)
	}
	g := must(t, e, ActGraduate, Input{Winner: "new"}) // scale + graduate at once
	if g.Status != StatusGraduated || g.Winner != "new" {
		t.Fatalf("%+v", g)
	}
}

// Killing a scaled experiment is a true rollback: everyone, universal control
// included, goes back to the original baseline.
func TestKillAfterScaleRollsBack(t *testing.T) {
	cfg := cfg2layers()
	e := must(t, registered(t), ActStart, Input{})
	e = must(t, e, ActScale, Input{Winner: "new"})
	e = must(t, e, ActKill, Input{})
	cfg.Experiments = append(cfg.Experiments, e)
	for _, u := range units(2000) {
		if a, _ := cfg.Assign("home", u); a.Behaviour != "old" {
			t.Fatalf("%s (arm %s) gets %q after kill", u, a.Arm, a.Behaviour)
		}
	}
}

func TestReshuffleDealsAgain(t *testing.T) {
	cfg := cfg2layers()
	e := must(t, registered(t), ActStart, Input{})
	cfg.Experiments = append(cfg.Experiments, e)
	idx := len(cfg.Experiments) - 1
	before := map[string]string{}
	for _, u := range units(4000) {
		a, _ := cfg.Assign("home", u)
		before[u] = a.Arm
	}
	e = must(t, e, ActReshuffle, Input{})
	if e.Salt == "home-r1" {
		t.Fatal("salt unchanged")
	}
	cfg.Experiments[idx] = e
	moved, tested := 0, 0
	for u, arm := range before {
		if arm == ArmHoldout {
			continue
		}
		tested++
		if a, _ := cfg.Assign("home", u); a.Arm != arm {
			moved++
		}
	}
	// With 4 arms, about 3 in 4 units land in a different arm.
	if f := float64(moved) / float64(tested); f < 0.70 || f > 0.80 {
		t.Fatalf("reshuffle moved %.2f of units", f)
	}
}
