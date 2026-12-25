package admin

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
)

func baseConfig() *assign.Config {
	return &assign.Config{
		Version: 1,
		Holdout: assign.Holdout{Salt: "uc", Bps: 500},
		Layers:  []assign.Layer{{Name: "onboarding", Salt: "ob"}},
	}
}

func spec(key string) *assign.Experiment {
	return &assign.Experiment{Key: key, Layer: "onboarding", Arms: 4,
		Serve: map[string]string{"control": "old", "A": "new", "B": "old", "C": "old"}}
}

func newService(bus pubsub.Bus) (*Service, *assign.MemoryStore) {
	st := assign.NewMemoryStore(baseConfig())
	return &Service{Store: st, Publisher: assign.NewPublisher(nil, bus)}, st
}

func do(t *testing.T, s *Service, cmd Command) *Outcome {
	t.Helper()
	if cmd.Reason == "" {
		cmd.Reason = "test"
	}
	if cmd.Actor == "" {
		cmd.Actor = "admin-app"
	}
	out, err := s.Do(context.Background(), cmd)
	if err != nil {
		t.Fatalf("%s %s: %v", cmd.Action, cmd.Experiment, err)
	}
	return out
}

func TestRegisterStartAndHistory(t *testing.T) {
	bus := pubsub.NewMemory()
	msgs, cancel, _ := bus.Subscribe(context.Background(), assign.Topic)
	defer cancel()
	s, st := newService(bus)
	out := do(t, s, Command{Action: assign.ActRegister, Input: assign.Input{Spec: spec("home")}})
	if out.ConfigVersion != 2 || out.Experiment.Status != assign.StatusReady || out.Change.Before != nil {
		t.Fatalf("%+v", out)
	}
	if got := string(<-msgs); got != "2" {
		t.Fatalf("announced %q, want the version only", got)
	}
	out = do(t, s, Command{Experiment: "home", Action: assign.ActStart, Revision: 1, Reason: "launch"})
	if out.Experiment.Status != assign.StatusRunning || out.Experiment.Revision != 2 || out.ConfigVersion != 3 {
		t.Fatalf("%+v", out)
	}
	h, _ := s.History(context.Background(), "home")
	if len(h) != 2 || h[1].Action != assign.ActStart || h[1].Reason != "launch" || h[1].Actor != "admin-app" ||
		h[1].Before.Status != assign.StatusReady || h[1].After.Status != assign.StatusRunning || h[1].Version != 3 {
		t.Fatalf("history %+v", h)
	}
	cfg, _ := st.Fetch(context.Background())
	if cfg.Version != 3 || cfg.Experiments[0].Status != assign.StatusRunning {
		t.Fatalf("stored %+v", cfg)
	}
}

func TestRefusals(t *testing.T) {
	s, _ := newService(nil)
	ctx := context.Background()
	do(t, s, Command{Action: assign.ActRegister, Input: assign.Input{Spec: spec("home")}})
	if _, err := s.Do(ctx, Command{Action: assign.ActRegister, Reason: "x", Input: assign.Input{Spec: spec("home")}}); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate register: %v", err)
	}
	if _, err := s.Do(ctx, Command{Experiment: "home", Action: assign.ActStart, Revision: 1}); !errors.Is(err, ErrReasonRequired) {
		t.Fatalf("no reason: %v", err)
	}
	if _, err := s.Do(ctx, Command{Experiment: "nope", Action: assign.ActStart, Revision: 1, Reason: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	var re *RevisionError
	if _, err := s.Do(ctx, Command{Experiment: "home", Action: assign.ActStart, Revision: 7, Reason: "x"}); !errors.As(err, &re) || re.Have != 1 {
		t.Fatalf("stale revision: %v", err)
	}
	var te *assign.TransitionError
	if _, err := s.Do(ctx, Command{Experiment: "home", Action: assign.ActKill, Revision: 1, Reason: "x"}); !errors.As(err, &te) {
		t.Fatalf("kill a ready experiment: %v", err)
	}
	bad := spec("other")
	bad.Layer = "missing"
	if _, err := s.Do(ctx, Command{Action: assign.ActRegister, Reason: "x", Input: assign.Input{Spec: bad}}); !errors.Is(err, assign.ErrInvalid) {
		t.Fatalf("unknown layer: %v", err)
	}
}

// A double click sends the same request twice with one idempotency key: the
// change is applied once and the second call gets the first result back.
func TestIdempotentReplay(t *testing.T) {
	s, st := newService(nil)
	do(t, s, Command{Action: assign.ActRegister, Input: assign.Input{Spec: spec("home")}})
	cmd := Command{Experiment: "home", Action: assign.ActStart, Revision: 1, IdempotencyKey: "click-1"}
	first := do(t, s, cmd)
	second := do(t, s, cmd) // revision 1 is stale now, but the key wins
	if first.Replayed || !second.Replayed || second.ConfigVersion != first.ConfigVersion {
		t.Fatalf("first %+v second %+v", first, second)
	}
	cfg, _ := st.Fetch(context.Background())
	if cfg.Version != 3 {
		t.Fatalf("applied twice: version %d", cfg.Version)
	}
	if _, err := s.Do(context.Background(), Command{Experiment: "home", Action: assign.ActPause, Revision: 2, Reason: "x", IdempotencyKey: "click-1"}); !errors.Is(err, ErrKeyReused) {
		t.Fatalf("key reused for another action: %v", err)
	}
}

// Changes to different experiments at the same moment both land: the loser
// of the version race reads again and re-applies on top. Changes to the same
// experiment cannot both land: the second fails the revision check.
func TestConcurrentChanges(t *testing.T) {
	s, st := newService(nil)
	const n = 6
	for i := 0; i < n; i++ {
		do(t, s, Command{Action: assign.ActRegister, Input: assign.Input{Spec: spec(fmt.Sprintf("e%d", i))}})
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.Do(context.Background(), Command{Experiment: fmt.Sprintf("e%d", i), Action: assign.ActStart, Revision: 1, Reason: "go"})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("e%d: %v", i, err)
		}
	}
	cfg, _ := st.Fetch(context.Background())
	for _, e := range cfg.Experiments {
		if e.Status != assign.StatusRunning {
			t.Fatalf("%s lost its start: %+v", e.Key, e)
		}
	}
	if cfg.Version != 1+2*n {
		t.Fatalf("version %d", cfg.Version)
	}

	ok := 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.Do(context.Background(), Command{Experiment: "e0", Action: assign.ActPause, Revision: 2, Reason: "race"})
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		var re *RevisionError
		var te *assign.TransitionError
		switch {
		case err == nil:
			ok++
		case errors.As(err, &re), errors.As(err, &te):
		default:
			t.Fatalf("unexpected: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d concurrent pauses of one experiment succeeded, want 1", ok)
	}
}

type downBus struct{}

func (downBus) Publish(context.Context, string, []byte) error { return errors.New("redis down") }
func (downBus) Subscribe(context.Context, string) (<-chan []byte, func(), error) {
	return nil, func() {}, errors.New("redis down")
}

func TestSavedEvenIfAnnounceFails(t *testing.T) {
	s, st := newService(downBus{})
	out := do(t, s, Command{Action: assign.ActRegister, Input: assign.Input{Spec: spec("home")}})
	if out.Announced || len(out.Warnings) == 0 {
		t.Fatalf("%+v", out)
	}
	if cfg, _ := st.Fetch(context.Background()); cfg.Find("home") < 0 {
		t.Fatal("not saved")
	}
}

func TestReshuffleWarns(t *testing.T) {
	s, _ := newService(nil)
	do(t, s, Command{Action: assign.ActRegister, Input: assign.Input{Spec: spec("home")}})
	do(t, s, Command{Experiment: "home", Action: assign.ActStart, Revision: 1})
	out := do(t, s, Command{Experiment: "home", Action: assign.ActReshuffle, Revision: 2})
	if len(out.Warnings) == 0 || out.Experiment.Salt == "home-r1" {
		t.Fatalf("%+v", out)
	}
}
