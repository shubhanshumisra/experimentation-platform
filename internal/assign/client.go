package assign

import (
	"context"
	"errors"
	"log/slog"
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

// Client is the SDK side: it holds the current config in an atomic pointer,
// so Evaluate is lock-free on the hot path, and keeps it fresh in two ways:
//   - push: a pub/sub subscription triggers an immediate Fetch;
//   - pull: a ticker Fetches every PollInterval in case a message was lost.
type Client struct {
	src    Source
	bus    pubsub.Bus
	poll   time.Duration
	cfg    atomic.Pointer[Config]
	log    *slog.Logger
	stopCh chan struct{}
	wg     sync.WaitGroup
	// Refreshes counts successful config swaps (tests and metrics).
	Refreshes atomic.Int64
}

// Options for New.
type Options struct {
	Source       Source
	Bus          pubsub.Bus // may be nil: polling only
	PollInterval time.Duration
	Logger       *slog.Logger
}

// New builds a client and performs the initial fetch synchronously so that
// the first Evaluate already sees a config.
func New(ctx context.Context, o Options) (*Client, error) {
	if o.Source == nil {
		return nil, errors.New("assign: Source is required")
	}
	if o.PollInterval == 0 {
		o.PollInterval = 30 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	c := &Client{src: o.Source, bus: o.Bus, poll: o.PollInterval, log: o.Logger, stopCh: make(chan struct{})}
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
	if err := c.refresh(ctx); err != nil {
		cancel()
		return nil, err
	}
	c.wg.Add(1)
	go c.loop(ctx, msgs, cancel)
	return c, nil
}

// Config returns the current snapshot. Never nil after New succeeded.
func (c *Client) Config() *Config { return c.cfg.Load() }

// Evaluate is the hot path: one atomic load, then pure hashing.
func (c *Client) Evaluate(unit string) Result { return c.cfg.Load().Evaluate(unit) }

// Close stops the refresh loop.
func (c *Client) Close() { close(c.stopCh); c.wg.Wait() }

func (c *Client) refresh(ctx context.Context) error {
	cfg, err := c.src.Fetch(ctx)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	cur := c.cfg.Load()
	if cur != nil && cfg.Version <= cur.Version {
		return nil // stale or duplicate announcement
	}
	c.cfg.Store(cfg)
	c.Refreshes.Add(1)
	c.log.Debug("assign: config refreshed", "version", cfg.Version)
	return nil
}

func (c *Client) loop(ctx context.Context, msgs <-chan []byte, cancel func()) {
	defer c.wg.Done()
	defer cancel()
	t := time.NewTicker(c.poll)
	defer t.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ctx.Done():
			return
		case _, ok := <-msgs:
			if !ok {
				msgs = nil
				continue
			}
			if err := c.refresh(ctx); err != nil {
				c.log.Warn("assign: push refresh failed", "err", err)
			}
		case <-t.C:
			if err := c.refresh(ctx); err != nil {
				c.log.Warn("assign: poll refresh failed", "err", err)
			}
		}
	}
}

// Publisher is the control-plane side: it stores a new config and announces
// the version on the bus.
type Publisher struct {
	store *MemoryStore
	bus   pubsub.Bus
}

func NewPublisher(store *MemoryStore, bus pubsub.Bus) *Publisher {
	return &Publisher{store: store, bus: bus}
}

// Publish validates, bumps the version if the caller left it at zero, stores
// and announces.
func (p *Publisher) Publish(ctx context.Context, cfg *Config) (*Config, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	stored := p.store.Put(cfg)
	if p.bus != nil {
		if err := p.bus.Publish(ctx, Topic, []byte(itoa(stored.Version))); err != nil {
			return stored, err
		}
	}
	return stored, nil
}

// MemoryStore is an in-process config store that doubles as a Source.
type MemoryStore struct {
	mu  sync.RWMutex
	cfg *Config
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

// Put stores cfg; a zero Version is replaced by current+1.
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

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}
