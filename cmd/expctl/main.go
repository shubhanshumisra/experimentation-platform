// expctl is the CLI: run the HTTP service, or evaluate a unit against a config.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/admin"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/api"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/auth"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/configstore"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "assign":
		err = assignCmd(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: expctl <command> [flags]
  serve     run the HTTP API (assign, config, config stream, admin)
  assign    evaluate a unit against a config file`)
	os.Exit(2)
}

// defaultConfig is the config `serve` starts with: two layers, a 5% universal
// control, and three running experiments. ob_profession_q shows a ramp in
// progress: of its four arms only A gets the new question so far.
func defaultConfig() *assign.Config {
	exp := func(key, layer, salt string, serve ...string) assign.Experiment {
		e := assign.Experiment{Key: key, Layer: layer, Status: assign.StatusRunning, Salt: salt,
			Arms: len(serve), Serve: map[string]string{}, Baseline: serve[0], Revision: 2}
		for i, b := range serve {
			e.Serve[assign.ArmNames(len(serve))[i]] = b
		}
		return e
	}
	return &assign.Config{
		Version: 1,
		Holdout: assign.Holdout{Salt: "uc-2026", Bps: 500},
		Layers:  []assign.Layer{{Name: "onboarding", Salt: "ob-l1"}, {Name: "pricing", Salt: "pr-l1"}},
		Experiments: []assign.Experiment{
			exp("ob_character_intro", "onboarding", "s1", "no_intro", "character_intro"),
			exp("ob_profession_q", "onboarding", "s2", "no_question", "profession_question", "no_question", "no_question"),
			exp("monthly_price", "pricing", "s3", "p299", "p399", "p499", "p299"),
		},
	}
}

func openBus(redisAddr string) pubsub.Bus {
	if redisAddr == "" {
		return pubsub.NewMemory()
	}
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		slog.Warn("redis unreachable, using in-process bus", "addr", redisAddr, "err", err)
		return pubsub.NewMemory()
	}
	slog.Info("config pub/sub on redis", "addr", redisAddr)
	return pubsub.NewRedis(rdb)
}

// flagSet reports whether the named flag was given on the command line.
func flagSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8089", "listen address")
	rd := fs.String("redis", "", "Redis addr for config pub/sub; empty = in-process bus")
	mg := fs.String("mongo", "", "MongoDB URI for the shared config store (or $MONGO_URI); empty = in-memory, single instance only")
	mgDB := fs.String("mongo-db", "spo26_n13", "MongoDB database for the config store")
	poll := fs.Duration("poll", 3*time.Second, "config poll interval: the worst-case delay for a change when pub/sub fails")
	jitter := fs.Duration("jitter", time.Second, "max random delay before a pub/sub-triggered config read (spreads the load on the store)")
	cfgPath := fs.String("config", "", "initial config JSON (default: built-in demo config); with -mongo it only seeds an empty store")
	adminOn := fs.Bool("admin", true, "serve the admin API (/admin/...); run serving-only instances with -admin=false")
	tokensPath := fs.String("auth-tokens", "", "JSON file of bearer token -> {client, role} for the admin API (or $AUTH_TOKENS_FILE; see examples/dev-tokens.json)")
	_ = fs.Parse(args)
	// Cloud Run (and similar platforms) set PORT; it wins unless -addr was given.
	if p := os.Getenv("PORT"); p != "" && !flagSet(fs, "addr") {
		*addr = ":" + p
	}
	if *mg == "" {
		*mg = os.Getenv("MONGO_URI") // keeps credentials out of the command line
	}
	if *tokensPath == "" {
		*tokensPath = os.Getenv("AUTH_TOKENS_FILE") // e.g. a mounted secret
	}
	// Cloud Run sends SIGTERM before stopping an instance.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := defaultConfig()
	if *cfgPath != "" {
		b, err := os.ReadFile(*cfgPath)
		if err != nil {
			return err
		}
		if cfg, err = assign.Unmarshal(b); err != nil {
			return err
		}
	}
	bus := openBus(*rd)
	src, store, srcName, closeStore, err := openConfigStore(ctx, *mg, *mgDB, cfg)
	if err != nil {
		return err
	}
	defer closeStore()
	client, err := assign.New(ctx, assign.Options{
		Source: src, SourceName: srcName, Bus: bus, PollInterval: *poll, Jitter: *jitter,
	})
	if err != nil {
		return err
	}
	defer client.Close()
	srv := &api.Server{Client: client}
	if *adminOn {
		if srv.Auth, err = openAuth(*tokensPath); err != nil {
			return err
		}
		srv.Admin = &admin.Service{Store: store, Publisher: assign.NewPublisher(nil, bus)}
	}
	// Requests inherit ctx, so open /config/stream connections end at shutdown
	// (their clients reconnect to another instance) instead of holding it up.
	hs := &http.Server{Addr: *addr, Handler: srv.Handler(),
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		<-ctx.Done()
		// Give in-flight requests up to 10 s.
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	slog.Info("listening", "addr", *addr, "redis", *rd != "",
		"configStore", srcName, "configVersion", client.Config().Version, "poll", *poll, "jitter", *jitter)
	if err := hs.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// openAuth loads the bearer tokens of the admin API. Each token maps to a
// client and one role; the role's scopes decide which admin actions it may
// take (see internal/auth).
func openAuth(tokensPath string) (auth.Authenticator, error) {
	if tokensPath == "" {
		return nil, errors.New("the admin API needs -auth-tokens FILE (or $AUTH_TOKENS_FILE), or run with -admin=false")
	}
	t, err := auth.LoadTokens(tokensPath)
	if err != nil {
		return nil, err
	}
	slog.Info("admin API bearer tokens loaded", "file", tokensPath, "tokens", len(t))
	return t, nil
}

// openConfigStore returns the config Source and the store the admin API
// writes to. With a Mongo URI every instance shares one store, seeded with
// cfg by whichever instance finds it empty first; otherwise the store lives in
// this process only.
func openConfigStore(ctx context.Context, uri, db string, cfg *assign.Config) (assign.Source, assign.ChangeStore, string, func(), error) {
	if uri == "" {
		m := assign.NewMemoryStore(cfg)
		return m, m, "memory", func() {}, nil
	}
	m, err := configstore.OpenMongo(ctx, uri, db)
	if err != nil {
		return nil, nil, "", nil, err
	}
	seeded, err := m.Seed(ctx, cfg)
	if err != nil {
		_ = m.Close(context.Background())
		return nil, nil, "", nil, err
	}
	slog.Info("config store: mongo", "db", db, "seeded", seeded)
	closeFn := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.Close(cctx)
	}
	return m, m, "mongo", closeFn, nil
}

func assignCmd(args []string) error {
	fs := flag.NewFlagSet("assign", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config JSON (default: built-in demo config)")
	unit := fs.String("unit", "", "unit id")
	_ = fs.Parse(args)
	cfg := defaultConfig()
	if *cfgPath != "" {
		b, err := os.ReadFile(*cfgPath)
		if err != nil {
			return err
		}
		if cfg, err = assign.Unmarshal(b); err != nil {
			return err
		}
	}
	b, _ := json.MarshalIndent(cfg.Evaluate(*unit), "", "  ")
	fmt.Println(string(b))
	return nil
}
