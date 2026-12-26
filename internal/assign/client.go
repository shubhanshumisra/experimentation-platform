package assign

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
)

// Topic is the pub/sub channel on which config version bumps are announced.
const Topic = "exp.config"

// Source is where a client fetches the latest config from (a DB, an HTTP
// endpoint, a file). The pub/sub message only says "there is a new version";
// the payload itself is fetched here so that late joiners and the polling
// fallback go through the same path.
type Source interface {
	Fetch(ctx context.Context) (*Config, error)
}

// VersionSource is an optional Source extension: a cheap "what is the latest
// version?" query. When the Source implements it, every refresh asks for the
// version first and fetches the full config only when it is newer, so a
// short poll interval costs one tiny read per tick, not a full document.
type VersionSource interface {
	LatestVersion(ctx context.Context) (int64, error)
}

// Store is the control-plane side of a config source: Save stores cfg as a
// new version and returns it with the version assigned. Version 0 means
// "current + 1"; an explicit version must be newer than the current one, or
// Save returns ErrVersionConflict.
type Store interface {
	Save(ctx context.Context, cfg *Config) (*Config, error)
}

// ErrVersionConflict is returned by Store.Save when the requested version is
// not newer than the stored one (another publisher got there first).
var ErrVersionConflict = errors.New("assign: config version is not newer than the stored version")

// Client is the SDK side: it holds the current config in an atomic pointer,
// so Evaluate is lock-free on the hot path, and keeps it fresh in two ways:
//   - push: a pub/sub announcement triggers a refresh after a random jitter,
//     so a fleet of servers does not hit the Source at the same instant;
//   - pull: a ticker refreshes every PollInterval in case a message was lost.
//
// When polling finds a version that no announcement delivered, the client
// counts a missed push: the pub/sub path is not working for this instance.
type Client struct {
	src     Source
	srcName string
	bus     pubsub.Bus
	poll    time.Duration
	jitter  time.Duration
	grace   time.Duration
	cfg     atomic.Pointer[Config]
	log     *slog.Logger
	stopCh  chan struct{}
	wg      sync.WaitGroup

	// Refreshes counts successful config swaps (tests and metrics).
	Refreshes atomic.Int64
	// PushRefreshes and PollRefreshes split Refreshes by what triggered them.
	PushRefreshes atomic.Int64
	PollRefreshes atomic.Int64
	// Announcements counts pub/sub messages received.
	Announcements atomic.Int64
	// MissedPushes counts versions found by polling that no announcement
	// delivered within the grace period.
	MissedPushes atomic.Int64

	lastAnnounced atomic.Int64 // highest version announced on pub/sub
	lastMissed    atomic.Int64 // last version that pub/sub failed to deliver
	lastRefresh   atomic.Int64 // unix nanos of the last config swap
	lastVia       atomic.Value // "initial", "push" or "poll"

	// changed is closed and replaced at every config swap, so any number of
	// waiters (open /config/stream connections) wake up at once.
	changedMu sync.Mutex
	changed   chan struct{}
}

// Options for New.
type Options struct {
	Source Source
	// SourceName labels the source in Stats ("memory", "mongo").
	SourceName string
	Bus        pubsub.Bus // may be nil: polling only
	// PollInterval is the worst-case delay for a change when pub/sub fails.
	PollInterval time.Duration
	// Jitter is the maximum random delay before a push-triggered refresh.
	// Announcements that arrive while one is pending are coalesced. 0 = none.
	Jitter time.Duration
	// MissedPushGrace is how long an announcement may lag behind a version
	// that polling already found before it counts as missed. Default: the
	// poll interval plus the jitter.
	MissedPushGrace time.Duration
	Logger          *slog.Logger
}

// New builds a client and performs the initial fetch synchronously so that
// the first Evaluate already sees a config.
func New(ctx context.Context, o Options) (*Client, error) {
	if o.Source == nil {
		return nil, errors.New("assign: Source is required")
	}
	if o.PollInterval <= 0 {
		o.PollInterval = 30 * time.Second
	}
	if o.Jitter < 0 {
		o.Jitter = 0
	}
	if o.MissedPushGrace <= 0 {
		o.MissedPushGrace = o.PollInterval + o.Jitter
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	c := &Client{
		src: o.Source, srcName: o.SourceName, bus: o.Bus,
		poll: o.PollInterval, jitter: o.Jitter, grace: o.MissedPushGrace,
		log: o.Logger, stopCh: make(chan struct{}), changed: make(chan struct{}),
	}
	// Subscribe before the initial fetch so that a version published between
	// the fetch and the loop starting is announced, not lost.
	var msgs <-chan []byte
	cancel := func() {}
	if c.bus != nil {
		ch, cf, err := c.bus.Subscribe(ctx, Topic)
		if err != nil {
			c.log.Warn("assign: subscribe failed, polling only", "err", err)
		} else {
			msgs, cancel = ch, cf
		}
	}
	if _, err := c.refresh(ctx, "initial"); err != nil {
		cancel()
		return nil, err
	}
	c.wg.Add(1)
	go c.loop(ctx, msgs, cancel)
	return c, nil
}

// Config returns the current snapshot. Never nil after New succeeded.
func (c *Client) Config() *Config { return c.cfg.Load() }

// Evaluate is the hot path: one atomic load, then pure hashing. It never
// touches the Source: every server answers from its in-memory snapshot, and
// servers holding the same version give the same answer for the same unit.
func (c *Client) Evaluate(unit string) Result { return c.cfg.Load().Evaluate(unit) }

// Changed returns a channel that is closed at the next config swap. To wait
// for a version newer than the one in hand without missing a swap, take the
// channel first, then read Config, then wait on the channel.
func (c *Client) Changed() <-chan struct{} {
	c.changedMu.Lock()
	defer c.changedMu.Unlock()
	return c.changed
}

// Close stops the refresh loop.
func (c *Client) Close() { close(c.stopCh); c.wg.Wait() }

// refresh loads the latest config if it is newer than the current one and
// swaps it in. It reports whether the config changed.
func (c *Client) refresh(ctx context.Context, via string) (bool, error) {
	cur := c.cfg.Load()
	if vs, ok := c.src.(VersionSource); ok && cur != nil {
		v, err := vs.LatestVersion(ctx)
		if err != nil {
			return false, err
		}
		if v <= cur.Version {
			return false, nil // nothing new: skip the full read
		}
	}
	cfg, err := c.src.Fetch(ctx)
	if err != nil {
		return false, err
	}
	if err := cfg.Validate(); err != nil {
		return false, err
	}
	cur = c.cfg.Load()
	if cur != nil && cfg.Version <= cur.Version {
		return false, nil // stale or duplicate announcement
	}
	c.cfg.Store(cfg)
	c.changedMu.Lock()
	close(c.changed)
	c.changed = make(chan struct{})
	c.changedMu.Unlock()
	c.Refreshes.Add(1)
	switch via {
	case "push":
		c.PushRefreshes.Add(1)
	case "poll":
		c.PollRefreshes.Add(1)
	}
	c.lastRefresh.Store(time.Now().UnixNano())
	c.lastVia.Store(via)
	c.log.Debug("assign: config refreshed", "version", cfg.Version, "via", via)
	return true, nil
}

func (c *Client) loop(ctx context.Context, msgs <-chan []byte, cancel func()) {
	defer c.wg.Done()
	defer cancel()
	t := time.NewTicker(c.poll)
	defer t.Stop()

	var jitterC <-chan time.Time // pending push-triggered refresh
	var graceC <-chan time.Time  // pending missed-push check
	var awaiting int64           // version found by polling, not yet announced

	for {
		select {
		case <-c.stopCh:
			return
		case <-ctx.Done():
			return
		case b, ok := <-msgs:
			if !ok {
				msgs = nil
				continue
			}
			c.Announcements.Add(1)
			v, perr := strconv.ParseInt(string(b), 10, 64)
			if perr == nil {
				if v > c.lastAnnounced.Load() {
					c.lastAnnounced.Store(v)
				}
				if awaiting != 0 && v >= awaiting {
					awaiting, graceC = 0, nil // the push did arrive, just later
				}
				if v <= c.cfg.Load().Version {
					continue // already have it (polling got there first)
				}
			}
			if jitterC != nil {
				continue // a refresh is already scheduled; coalesce
			}
			if c.jitter > 0 {
				jitterC = time.After(rand.N(c.jitter))
				continue
			}
			if _, err := c.refresh(ctx, "push"); err != nil {
				c.log.Warn("assign: push refresh failed", "err", err)
			}
		case <-jitterC:
			jitterC = nil
			if _, err := c.refresh(ctx, "push"); err != nil {
				c.log.Warn("assign: push refresh failed", "err", err)
			}
		case <-t.C:
			changed, err := c.refresh(ctx, "poll")
			if err != nil {
				c.log.Warn("assign: poll refresh failed", "err", err)
				continue
			}
			if changed && c.bus != nil {
				v := c.cfg.Load().Version
				if c.lastAnnounced.Load() < v {
					// Polling found it first. The announcement may still be
					// in flight, so wait a grace period before calling it lost.
					awaiting = v
					graceC = time.After(c.grace)
				}
			}
		case <-graceC:
			graceC = nil
			if awaiting != 0 && c.lastAnnounced.Load() < awaiting {
				c.MissedPushes.Add(1)
				c.lastMissed.Store(awaiting)
				c.log.Warn("assign: config version found by polling was never announced on pub/sub; the subscription may be broken",
					"version", awaiting, "lastAnnounced", c.lastAnnounced.Load())
			}
			awaiting = 0
		}
	}
}

// Stats is a snapshot of how this instance keeps its config in sync.
type Stats struct {
	ConfigVersion   int64     `json:"configVersion"`
	Source          string    `json:"source"`
	PubSub          bool      `json:"pubsub"`
	PollInterval    string    `json:"pollInterval"`
	Jitter          string    `json:"jitter"`
	Refreshes       int64     `json:"refreshes"`
	PushRefreshes   int64     `json:"pushRefreshes"`
	PollRefreshes   int64     `json:"pollRefreshes"`
	Announcements   int64     `json:"announcements"`
	LastAnnounced   int64     `json:"lastAnnounced"`
	MissedPushes    int64     `json:"missedPushes"`
	LastMissed      int64     `json:"lastMissedVersion,omitempty"`
	LastChangeVia   string    `json:"lastChangeVia"`
	LastRefreshedAt time.Time `json:"lastRefreshedAt"`
	// PubSubSuspect is true when the latest config change reached this
	// instance only through polling: pub/sub is probably not working here.
	PubSubSuspect bool `json:"pubsubSuspect"`
}

// Stats reports the sync state; safe to call concurrently.
func (c *Client) Stats() Stats {
	via, _ := c.lastVia.Load().(string)
	cur := c.cfg.Load().Version
	missed := c.lastMissed.Load()
	return Stats{
		ConfigVersion: cur, Source: c.srcName, PubSub: c.bus != nil,
		PollInterval: c.poll.String(), Jitter: c.jitter.String(),
		Refreshes: c.Refreshes.Load(), PushRefreshes: c.PushRefreshes.Load(), PollRefreshes: c.PollRefreshes.Load(),
		Announcements: c.Announcements.Load(), LastAnnounced: c.lastAnnounced.Load(),
		MissedPushes: c.MissedPushes.Load(), LastMissed: missed,
		LastChangeVia: via, LastRefreshedAt: time.Unix(0, c.lastRefresh.Load()).UTC(),
		PubSubSuspect: missed != 0 && missed == cur,
	}
}

// Publisher is the control-plane side: it stores a new config and announces
// the version on the bus.
type Publisher struct {
	store Store
	bus   pubsub.Bus
}

func NewPublisher(store Store, bus pubsub.Bus) *Publisher {
	return &Publisher{store: store, bus: bus}
}

// Publish validates, stores (the Store assigns the version) and announces.
// The announcement carries only the version number; every client reads the
// config itself from the shared Source.
func (p *Publisher) Publish(ctx context.Context, cfg *Config) (*Config, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	stored, err := p.store.Save(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := p.Announce(ctx, stored.Version); err != nil {
		// Stored but not announced: clients still pick it up by polling.
		return stored, err
	}
	return stored, nil
}

// Announce tells every client that version v exists. The message is only the
// version number: a lost or late message cannot leave a client with wrong
// settings, because each client reads the config itself from the store.
func (p *Publisher) Announce(ctx context.Context, v int64) error {
	if p.bus == nil {
		return nil
	}
	return p.bus.Publish(ctx, Topic, []byte(strconv.FormatInt(v, 10)))
}

// MemoryStore is an in-process config store that doubles as a Source. It is
// per process: with several server instances, use a shared store (Mongo).
// It also implements ChangeStore.
type MemoryStore struct {
	mu      sync.RWMutex
	cfg     *Config
	changes []Change
}

// SaveChange implements ChangeStore.
func (m *MemoryStore) SaveChange(_ context.Context, cfg *Config, ch Change) (*Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cur int64
	if m.cfg != nil {
		cur = m.cfg.Version
	}
	if cfg.Version <= cur {
		return nil, ErrVersionConflict
	}
	if ch.IdempotencyKey != "" {
		for _, c := range m.changes {
			if c.IdempotencyKey == ch.IdempotencyKey {
				return nil, ErrVersionConflict
			}
		}
	}
	cp := cfg.Clone()
	ch.Version = cp.Version
	m.cfg = cp
	m.changes = append(m.changes, ch)
	return cp.Clone(), nil
}

// History implements ChangeStore.
func (m *MemoryStore) History(_ context.Context, experiment string) ([]Change, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Change
	for _, c := range m.changes {
		if c.Experiment == experiment {
			out = append(out, c)
		}
	}
	return out, nil
}

// FindChange implements ChangeStore.
func (m *MemoryStore) FindChange(_ context.Context, key string) (*Change, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for i := range m.changes {
		if m.changes[i].IdempotencyKey == key {
			c := m.changes[i]
			return &c, nil
		}
	}
	return nil, nil
}

func NewMemoryStore(initial *Config) *MemoryStore { return &MemoryStore{cfg: initial} }

func (m *MemoryStore) Fetch(context.Context) (*Config, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cfg == nil {
		return nil, errors.New("assign: no config stored")
	}
	cp := *m.cfg
	return &cp, nil
}

// LatestVersion implements VersionSource.
func (m *MemoryStore) LatestVersion(context.Context) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cfg == nil {
		return 0, nil
	}
	return m.cfg.Version, nil
}

// Save implements Store: version 0 becomes current+1; an explicit version
// must be newer than the current one.
func (m *MemoryStore) Save(_ context.Context, cfg *Config) (*Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cur int64
	if m.cfg != nil {
		cur = m.cfg.Version
	}
	cp := *cfg
	switch {
	case cp.Version == 0:
		cp.Version = cur + 1
	case cp.Version <= cur:
		return nil, ErrVersionConflict
	}
	m.cfg = &cp
	return &cp, nil
}

// Put stores cfg unconditionally (tests use it to simulate out-of-band
// writes); a zero Version is replaced by current+1.
func (m *MemoryStore) Put(cfg *Config) *Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *cfg
	if cp.Version == 0 {
		if m.cfg != nil {
			cp.Version = m.cfg.Version + 1
		} else {
			cp.Version = 1
		}
	}
	m.cfg = &cp
	return &cp
}
