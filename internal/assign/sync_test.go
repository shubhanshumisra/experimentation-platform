package assign

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
)

// countingSource wraps a MemoryStore and counts full reads and version reads.
type countingSource struct {
	*MemoryStore
	fetches  atomic.Int64
	versions atomic.Int64
}

func (c *countingSource) Fetch(ctx context.Context) (*Config, error) {
	c.fetches.Add(1)
	return c.MemoryStore.Fetch(ctx)
}

func (c *countingSource) LatestVersion(ctx context.Context) (int64, error) {
	c.versions.Add(1)
	return c.MemoryStore.LatestVersion(ctx)
}

// fetchOnlySource hides LatestVersion (a named field, not an embedded one,
// so the method is not promoted) and the client must Fetch every time.
type fetchOnlySource struct{ inner *countingSource }

func (f fetchOnlySource) Fetch(ctx context.Context) (*Config, error) {
	return f.inner.Fetch(ctx)
}

func eventually(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", d, what)
}

// Many announcements for one change while a jittered refresh is pending must
// cost a single read of the store.
func TestClientJitterCoalescesAnnouncements(t *testing.T) {
	ctx := context.Background()
	bus := pubsub.NewMemory()
	src := &countingSource{MemoryStore: NewMemoryStore(cfg2layers())}
	c, err := New(ctx, Options{Source: src, Bus: bus, PollInterval: time.Hour, Jitter: 40 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	base := src.fetches.Load()

	next := cfg2layers()
	next.Version = 2
	src.Put(next)
	for i := 0; i < 5; i++ {
		_ = bus.Publish(ctx, Topic, []byte("2"))
	}
	waitVersion(t, c, 2, time.Second)
	time.Sleep(60 * time.Millisecond) // past any second jitter window
	if got := src.fetches.Load() - base; got != 1 {
		t.Fatalf("full reads after 5 announcements = %d, want 1", got)
	}
	if got := c.PushRefreshes.Load(); got != 1 {
		t.Fatalf("push refreshes = %d, want 1", got)
	}
}

// The jitter must actually delay the read (it spreads a fleet's reads out).
func TestClientJitterDelaysRead(t *testing.T) {
	ctx := context.Background()
	bus := pubsub.NewMemory()
	src := &countingSource{MemoryStore: NewMemoryStore(cfg2layers())}
	// Every random delay in [0, 1h) is far beyond the test's window except
	// with negligible probability, so the read must not happen yet.
	c, err := New(ctx, Options{Source: src, Bus: bus, PollInterval: time.Hour, Jitter: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	next := cfg2layers()
	next.Version = 2
	src.Put(next)
	_ = bus.Publish(ctx, Topic, []byte("2"))
	time.Sleep(30 * time.Millisecond)
	if c.Config().Version != 1 {
		t.Fatal("config refreshed before the jitter elapsed")
	}
}

// An announcement for a version the client already holds must not touch the
// store at all.
func TestClientIgnoresKnownAnnouncement(t *testing.T) {
	ctx := context.Background()
	bus := pubsub.NewMemory()
	src := &countingSource{MemoryStore: NewMemoryStore(cfg2layers())}
	c, err := New(ctx, Options{Source: src, Bus: bus, PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	f0, v0 := src.fetches.Load(), src.versions.Load()
	_ = bus.Publish(ctx, Topic, []byte("1"))
	eventually(t, time.Second, "announcement received", func() bool { return c.Announcements.Load() == 1 })
	time.Sleep(10 * time.Millisecond)
	if src.fetches.Load() != f0 || src.versions.Load() != v0 {
		t.Fatal("known version caused a store read")
	}
}

// With a VersionSource, an idle poll reads only the version, never the config.
func TestClientPollChecksVersionFirst(t *testing.T) {
	ctx := context.Background()
	src := &countingSource{MemoryStore: NewMemoryStore(cfg2layers())}
	c, err := New(ctx, Options{Source: src, PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	f0 := src.fetches.Load()
	eventually(t, time.Second, "several polls", func() bool { return src.versions.Load() >= 5 })
	if src.fetches.Load() != f0 {
		t.Fatalf("idle polls did %d full reads, want 0", src.fetches.Load()-f0)
	}
	next := cfg2layers()
	next.Version = 2
	src.Put(next)
	waitVersion(t, c, 2, time.Second)
	if got := c.PollRefreshes.Load(); got != 1 {
		t.Fatalf("poll refreshes = %d, want 1", got)
	}
}

// Without a VersionSource every poll falls back to a full read (and still
// only swaps when the version is newer).
func TestClientPollWithoutVersionSource(t *testing.T) {
	ctx := context.Background()
	inner := &countingSource{MemoryStore: NewMemoryStore(cfg2layers())}
	c, err := New(ctx, Options{Source: fetchOnlySource{inner}, PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	eventually(t, time.Second, "several full-read polls", func() bool { return inner.fetches.Load() >= 4 })
	if c.Refreshes.Load() != 1 {
		t.Fatalf("refreshes = %d, want 1 (the initial load)", c.Refreshes.Load())
	}
}

// A change written to the store but never announced is found by polling and
// counted as a missed push: pub/sub is broken for this instance.
func TestClientDetectsMissedPush(t *testing.T) {
	ctx := context.Background()
	bus := pubsub.NewMemory()
	src := NewMemoryStore(cfg2layers())
	c, err := New(ctx, Options{Source: src, Bus: bus, PollInterval: 5 * time.Millisecond, MissedPushGrace: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	next := cfg2layers()
	next.Version = 2
	src.Put(next) // stored, never announced
	waitVersion(t, c, 2, time.Second)
	eventually(t, time.Second, "missed push counted", func() bool { return c.MissedPushes.Load() == 1 })
	st := c.Stats()
	if !st.PubSubSuspect || st.LastMissed != 2 || st.LastChangeVia != "poll" {
		t.Fatalf("stats = %+v, want pubsubSuspect for version 2 via poll", st)
	}
}

// When the announcement arrives after polling already found the version (a
// race, not a failure), nothing is counted.
func TestClientLateAnnouncementIsNotMissed(t *testing.T) {
	ctx := context.Background()
	bus := pubsub.NewMemory()
	src := NewMemoryStore(cfg2layers())
	c, err := New(ctx, Options{Source: src, Bus: bus, PollInterval: 5 * time.Millisecond, MissedPushGrace: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	next := cfg2layers()
	next.Version = 2
	src.Put(next)
	waitVersion(t, c, 2, time.Second) // found by polling
	_ = bus.Publish(ctx, Topic, []byte("2"))
	time.Sleep(250 * time.Millisecond)
	if got := c.MissedPushes.Load(); got != 0 {
		t.Fatalf("missed pushes = %d, want 0", got)
	}
	if c.Stats().PubSubSuspect {
		t.Fatal("pub/sub flagged after a late but delivered announcement")
	}
}

// Two instances that share one store converge on the same version, whichever
// of them the change was published through.
func TestInstancesShareStoreConverge(t *testing.T) {
	ctx := context.Background()
	bus := pubsub.NewMemory()
	shared := NewMemoryStore(cfg2layers())
	a, err := New(ctx, Options{Source: shared, Bus: bus, PollInterval: time.Hour, Jitter: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := New(ctx, Options{Source: shared, Bus: bus, PollInterval: time.Hour, Jitter: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	next := cfg2layers()
	next.Version = 0
	next.Experiments[0].Serve["A"] = "other_intro"
	if _, err := NewPublisher(shared, bus).Publish(ctx, next); err != nil {
		t.Fatal(err)
	}
	waitVersion(t, a, 2, time.Second)
	waitVersion(t, b, 2, time.Second)
	for _, u := range units(500) {
		ra, rb := a.Evaluate(u), b.Evaluate(u)
		if len(ra.Assignments) != len(rb.Assignments) || ra.InHoldout != rb.InHoldout {
			t.Fatalf("instances disagree for %s: %+v vs %+v", u, ra, rb)
		}
		for i := range ra.Assignments {
			if ra.Assignments[i] != rb.Assignments[i] {
				t.Fatalf("instances disagree for %s: %+v vs %+v", u, ra, rb)
			}
		}
	}
}

func TestMemoryStoreSaveVersions(t *testing.T) {
	ctx := context.Background()
	m := NewMemoryStore(cfg2layers()) // version 1
	next := cfg2layers()
	next.Version = 0
	got, err := m.Save(ctx, next)
	if err != nil || got.Version != 2 {
		t.Fatalf("auto version: %v %v", got, err)
	}
	old := cfg2layers()
	old.Version = 2
	if _, err := m.Save(ctx, old); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("explicit old version: err = %v, want ErrVersionConflict", err)
	}
	jump := cfg2layers()
	jump.Version = 10
	if got, err := m.Save(ctx, jump); err != nil || got.Version != 10 {
		t.Fatalf("explicit newer version: %v %v", got, err)
	}
}

// failingBus stores nothing and fails every publish.
type failingBus struct{}

func (failingBus) Publish(context.Context, string, []byte) error { return errors.New("bus down") }
func (failingBus) Subscribe(context.Context, string) (<-chan []byte, func(), error) {
	return make(chan []byte), func() {}, nil
}

// A failed announcement still stores the config and returns it with the error.
func TestPublishStoresEvenIfAnnounceFails(t *testing.T) {
	ctx := context.Background()
	m := NewMemoryStore(cfg2layers())
	next := cfg2layers()
	next.Version = 0
	stored, err := NewPublisher(m, failingBus{}).Publish(ctx, next)
	if err == nil || stored == nil || stored.Version != 2 {
		t.Fatalf("stored=%v err=%v, want version 2 and an error", stored, err)
	}
	if v, _ := m.LatestVersion(ctx); v != 2 {
		t.Fatalf("store version %d, want 2", v)
	}
}
