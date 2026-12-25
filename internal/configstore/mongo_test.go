package configstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
)

// These tests need a MongoDB: MONGO_URI=mongodb://localhost:27017 go test ./internal/configstore/
func openTest(t *testing.T) *Mongo {
	t.Helper()
	uri := os.Getenv("MONGO_URI")
	if uri == "" {
		t.Skip("MONGO_URI not set")
	}
	ctx := context.Background()
	db := fmt.Sprintf("cfgtest_%d", time.Now().UnixNano())
	m, err := OpenMongo(ctx, uri, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.client.Database(db).Drop(context.Background())
		_ = m.Close(context.Background())
	})
	return m
}

func demoConfig() *assign.Config {
	return &assign.Config{
		Holdout: assign.Holdout{Salt: "uc", Bps: 500},
		Layers:  []assign.Layer{{Name: "onboarding", Salt: "ob"}, {Name: "pricing", Salt: "pr"}},
		Experiments: []assign.Experiment{
			{Key: "e1", Layer: "onboarding", Status: assign.StatusRunning, Salt: "s1", Arms: 2,
				Serve: map[string]string{"control": "old", "A": "new"}, Baseline: "old", Revision: 1},
			{Key: "price", Layer: "pricing", Status: assign.StatusRunning, Salt: "s3", Arms: 4,
				Serve: map[string]string{"control": "p299", "A": "p399", "B": "p499", "C": "p299"}, Baseline: "p299", Revision: 1},
		},
	}
}

func TestMongoEmptyStore(t *testing.T) {
	m := openTest(t)
	ctx := context.Background()
	if v, err := m.LatestVersion(ctx); err != nil || v != 0 {
		t.Fatalf("LatestVersion on empty store = %d, %v", v, err)
	}
	if _, err := m.Fetch(ctx); err == nil {
		t.Fatal("Fetch on empty store succeeded")
	}
}

func TestMongoSaveFetchRoundTrip(t *testing.T) {
	m := openTest(t)
	ctx := context.Background()
	in := demoConfig()
	stored, err := m.Save(ctx, in)
	if err != nil || stored.Version != 1 {
		t.Fatalf("first save: %+v, %v", stored, err)
	}
	got, err := m.Fetch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, stored) {
		t.Fatalf("round trip changed the config:\n got  %+v\n want %+v", got, stored)
	}
	// Same answer for every unit as the config that went in.
	in.Version = 1
	for i := 0; i < 1000; i++ {
		u := fmt.Sprintf("u%d", i)
		if !reflect.DeepEqual(got.Evaluate(u), in.Evaluate(u)) {
			t.Fatalf("assignment differs for %s after the round trip", u)
		}
	}
}

func TestMongoVersioning(t *testing.T) {
	m := openTest(t)
	ctx := context.Background()
	for want := int64(1); want <= 3; want++ {
		s, err := m.Save(ctx, demoConfig())
		if err != nil || s.Version != want {
			t.Fatalf("auto save %d: %+v, %v", want, s, err)
		}
	}
	old := demoConfig()
	old.Version = 3
	if _, err := m.Save(ctx, old); !errors.Is(err, assign.ErrVersionConflict) {
		t.Fatalf("saving an existing version: err = %v, want ErrVersionConflict", err)
	}
	jump := demoConfig()
	jump.Version = 10
	if s, err := m.Save(ctx, jump); err != nil || s.Version != 10 {
		t.Fatalf("explicit newer version: %+v, %v", s, err)
	}
	if v, _ := m.LatestVersion(ctx); v != 10 {
		t.Fatalf("latest = %d, want 10", v)
	}
	got, err := m.Fetch(ctx)
	if err != nil || got.Version != 10 {
		t.Fatalf("fetch latest: %+v, %v", got, err)
	}
}

// Publishers racing on auto versions each get a distinct version, no gaps.
func TestMongoConcurrentSaves(t *testing.T) {
	m := openTest(t)
	ctx := context.Background()
	const n = 4 // within saveAttempts: each publisher can lose at most n-1 races
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		versions []int64
		errs     []error
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := m.Save(ctx, demoConfig())
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			versions = append(versions, s.Version)
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("concurrent saves failed: %v", errs)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
	for i, v := range versions {
		if v != int64(i+1) {
			t.Fatalf("versions = %v, want 1..%d", versions, n)
		}
	}
}

func TestMongoSeedOnce(t *testing.T) {
	m := openTest(t)
	ctx := context.Background()
	first, err := m.Seed(ctx, demoConfig())
	if err != nil || !first {
		t.Fatalf("first seed: %v, %v", first, err)
	}
	other := demoConfig()
	other.Holdout.Bps = 9000
	again, err := m.Seed(ctx, other)
	if err != nil || again {
		t.Fatalf("second seed stored again: %v, %v", again, err)
	}
	got, _ := m.Fetch(ctx)
	if got.Version != 1 || got.Holdout.Bps != 500 {
		t.Fatalf("store holds %+v, want the first seed", got)
	}
}

// End to end: two "servers" share the Mongo store. A change published through
// server A reaches server B through pub/sub, and also through polling alone
// when the announcement is lost. Both then answer every unit the same way.
func TestMongoTwoInstancesConverge(t *testing.T) {
	m := openTest(t)
	ctx := context.Background()
	if _, err := m.Seed(ctx, demoConfig()); err != nil {
		t.Fatal(err)
	}
	bus := pubsub.NewMemory()
	a, err := assign.New(ctx, assign.Options{Source: m, Bus: bus, PollInterval: time.Hour, Jitter: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := assign.New(ctx, assign.Options{Source: m, Bus: bus, PollInterval: time.Hour, Jitter: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// Push path: publish through "server A".
	next := demoConfig()
	next.Experiments[0].Status = assign.StatusKilled
	if _, err := assign.NewPublisher(m, bus).Publish(ctx, next); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return a.Config().Version == 2 && b.Config().Version == 2 })
	sameAnswers(t, a, b)

	// Poll path: a third instance with a dead bus still converges.
	c, err := assign.New(ctx, assign.Options{Source: m, Bus: nil, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	third := demoConfig()
	third.Holdout.Bps = 1000
	if _, err := m.Save(ctx, third); err != nil { // stored, never announced
		t.Fatal(err)
	}
	waitFor(t, func() bool { return c.Config().Version == 3 })
	if c.Config().Holdout.Bps != 1000 {
		t.Fatal("polled config not applied")
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached within 5s")
}

func sameAnswers(t *testing.T, a, b *assign.Client) {
	t.Helper()
	for i := 0; i < 1000; i++ {
		u := fmt.Sprintf("user_%d", i)
		if ra, rb := a.Evaluate(u), b.Evaluate(u); !reflect.DeepEqual(ra, rb) {
			t.Fatalf("instances disagree for %s: %+v vs %+v", u, ra, rb)
		}
	}
}

func change(exp string, act assign.Action, key string) assign.Change {
	return assign.Change{Experiment: exp, Action: act, Actor: "panel-admin", Reason: "test",
		IdempotencyKey: key, At: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)}
}

func TestMongoChangesAndHistory(t *testing.T) {
	m := openTest(t)
	ctx := context.Background()
	if _, err := m.Seed(ctx, demoConfig()); err != nil {
		t.Fatal(err)
	}
	cfg, _ := m.Fetch(ctx)
	next := cfg.Clone()
	next.Version = 2
	before := next.Experiments[0].Clone()
	next.Experiments[0].Status, next.Experiments[0].Revision = assign.StatusPaused, 2
	after := next.Experiments[0].Clone()
	ch := change("e1", assign.ActPause, "")
	ch.Before, ch.After = &before, &after
	if _, err := m.SaveChange(ctx, next, ch); err != nil {
		t.Fatal(err)
	}
	// Same version again: conflict.
	if _, err := m.SaveChange(ctx, next, change("e1", assign.ActResume, "")); !errors.Is(err, assign.ErrVersionConflict) {
		t.Fatalf("duplicate version: %v", err)
	}
	got, _ := m.Fetch(ctx)
	if got.Version != 2 || got.Experiments[0].Status != assign.StatusPaused {
		t.Fatalf("fetched %+v", got)
	}
	h, err := m.History(ctx, "e1")
	if err != nil || len(h) != 1 {
		t.Fatalf("history %+v %v", h, err)
	}
	if h[0].Version != 2 || h[0].Action != assign.ActPause || h[0].Actor != "panel-admin" ||
		h[0].Before.Status != assign.StatusRunning || h[0].After.Status != assign.StatusPaused ||
		!h[0].At.Equal(ch.At) || !reflect.DeepEqual(h[0].After.Serve, after.Serve) {
		t.Fatalf("history entry %+v", h[0])
	}
	if h, _ := m.History(ctx, "price"); len(h) != 0 {
		t.Fatalf("price has no changes: %+v", h)
	}
}

// The unique idempotency index stops two concurrent copies of one request
// from both being saved, even under different versions.
func TestMongoIdempotencyKeyIsUnique(t *testing.T) {
	m := openTest(t)
	ctx := context.Background()
	if _, err := m.Seed(ctx, demoConfig()); err != nil {
		t.Fatal(err)
	}
	cfg, _ := m.Fetch(ctx)
	for _, step := range []struct {
		v       int64
		wantErr bool
	}{{2, false}, {3, true}} {
		v, wantErr := step.v, step.wantErr
		next := cfg.Clone()
		next.Version = v
		a := next.Experiments[0]
		ch := change("e1", assign.ActPause, "click-1")
		ch.After = &a
		_, err := m.SaveChange(ctx, next, ch)
		if wantErr != errors.Is(err, assign.ErrVersionConflict) {
			t.Fatalf("version %d with a used key: err %v", v, err)
		}
		if err != nil && !wantErr {
			t.Fatal(err)
		}
	}
	found, err := m.FindChange(ctx, "click-1")
	if err != nil || found == nil || found.Version != 2 {
		t.Fatalf("FindChange %+v %v", found, err)
	}
	if missing, err := m.FindChange(ctx, "nope"); missing != nil || err != nil {
		t.Fatalf("FindChange(nope) = %+v %v", missing, err)
	}
	// Changes without a key are not caught by the unique index.
	for v := int64(3); v <= 4; v++ {
		next := cfg.Clone()
		next.Version = v
		a := next.Experiments[0]
		ch := change("e1", assign.ActPause, "")
		ch.After = &a
		if _, err := m.SaveChange(ctx, next, ch); err != nil {
			t.Fatalf("keyless change v%d: %v", v, err)
		}
	}
}
