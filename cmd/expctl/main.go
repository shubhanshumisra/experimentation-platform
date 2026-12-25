// expctl is the CLI: run the HTTP service, run the A/A simulation, analyse an
// experiment, or load a demo dataset into ClickHouse and analyse it there.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/analysis"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/api"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/configstore"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/exposure"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/plot"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/sim"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "simulate":
		err = simulate(os.Args[2:])
	case "demo":
		err = demo(os.Args[2:])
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
  serve     run the HTTP API (assign, exposure, metric, config, results)
  simulate  run n A/A + A/B simulations, write results/*.json and PNGs
  demo      load a synthetic experiment into ClickHouse and analyse it there
  assign    evaluate a unit against a config file`)
	os.Exit(2)
}

// defaultConfig is the config `serve` starts with: two layers, a 5% holdout.
func defaultConfig() *assign.Config {
	return &assign.Config{
		Version: 1,
		Holdout: assign.Holdout{Salt: "uc-2026", Bps: 500},
		Layers:  []assign.Layer{{Name: "onboarding", Salt: "ob-l1"}, {Name: "pricing", Salt: "pr-l1"}},
		Experiments: []assign.Experiment{
			{Key: "ob_character_intro", Layer: "onboarding", Status: assign.StatusRunning, Salt: "s1",
				Ranges:   []assign.Range{{Lo: 0, Hi: 5000}},
				Variants: []assign.Variant{{Name: "control", Weight: 1}, {Name: "A", Weight: 1}}},
			{Key: "ob_profession_q", Layer: "onboarding", Status: assign.StatusRunning, Salt: "s2",
				Ranges:   []assign.Range{{Lo: 5000, Hi: 10000}},
				Variants: []assign.Variant{{Name: "control", Weight: 1}, {Name: "A", Weight: 1}, {Name: "B", Weight: 1}}},
			{Key: "monthly_price", Layer: "pricing", Status: assign.StatusRunning, Salt: "s3",
				Ranges:   []assign.Range{{Lo: 0, Hi: 10000}},
				Variants: []assign.Variant{{Name: "control", Weight: 2}, {Name: "p399", Weight: 1}, {Name: "p499", Weight: 1}}},
		},
	}
}

func openSink(ctx context.Context, ch string) (exposure.Sink, exposure.Store, func(), error) {
	if ch == "" {
		m := exposure.NewMemory()
		return m, m, func() {}, nil
	}
	c, err := exposure.OpenClickHouse(ctx, ch, "spo26_n13")
	if err != nil {
		return nil, nil, nil, err
	}
	return c, c, func() { _ = c.Close() }, nil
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
	ch := fs.String("clickhouse", "", "ClickHouse native addr (e.g. 127.0.0.1:19000); empty = in-memory")
	rd := fs.String("redis", "", "Redis addr for config pub/sub; empty = in-process bus")
	mg := fs.String("mongo", "", "MongoDB URI for the shared config store (or $MONGO_URI); empty = in-memory, single instance only")
	mgDB := fs.String("mongo-db", "spo26_n13", "MongoDB database for the config store")
	poll := fs.Duration("poll", 3*time.Second, "config poll interval: the worst-case delay for a change when pub/sub fails")
	jitter := fs.Duration("jitter", time.Second, "max random delay before a pub/sub-triggered config read (spreads the load on the store)")
	cfgPath := fs.String("config", "", "initial config JSON (default: built-in demo config); with -mongo it only seeds an empty store")
	_ = fs.Parse(args)
	// Cloud Run (and similar platforms) set PORT; it wins unless -addr was given.
	if p := os.Getenv("PORT"); p != "" && !flagSet(fs, "addr") {
		*addr = ":" + p
	}
	if *mg == "" {
		*mg = os.Getenv("MONGO_URI") // keeps credentials out of the command line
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
	sink, rstore, closeSink, err := openSink(ctx, *ch)
	if err != nil {
		return err
	}
	defer closeSink()
	logger := exposure.NewLogger(sink, exposure.LoggerOptions{})
	defer logger.Close()

	srv := &api.Server{Client: client, Publisher: assign.NewPublisher(store, bus), Logger: logger, Store: rstore}
	hs := &http.Server{Addr: *addr, Handler: srv.Handler()}
	go func() {
		<-ctx.Done()
		// Give in-flight requests (and open SSE streams, which end on shutdown) up to 10 s.
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	slog.Info("listening", "addr", *addr, "clickhouse", *ch != "", "redis", *rd != "",
		"configStore", srcName, "configVersion", client.Config().Version, "poll", *poll, "jitter", *jitter)
	if err := hs.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// openConfigStore returns the config Source and Store. With a Mongo URI every
// instance shares one store, seeded with cfg by whichever instance finds it
// empty first; otherwise the store lives in this process only.
func openConfigStore(ctx context.Context, uri, db string, cfg *assign.Config) (assign.Source, assign.Store, string, func(), error) {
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

func simulate(args []string) error {
	fs := flag.NewFlagSet("simulate", flag.ExitOnError)
	d := sim.Defaults()
	n := fs.Int("n", d.Experiments, "number of simulated experiments per scenario")
	users := fs.Int("users", d.Users, "users per experiment (both arms)")
	peek := fs.Int("peek", d.PeekEvery, "peek every k users")
	effect := fs.Float64("effect", 0.3, "true lift for the power scenario")
	tau := fs.Float64("tau", d.Tau, "mSPRT mixing scale")
	seed := fs.Uint64("seed", d.Seed, "rng seed")
	out := fs.String("out", "results", "output directory")
	_ = fs.Parse(args)
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	p := d
	p.Experiments, p.Users, p.PeekEvery, p.Tau, p.Seed = *n, *users, *peek, *tau, *seed

	t0 := time.Now()
	p.Effect = 0
	aa := sim.Run(p)
	tAA := time.Since(t0)
	p.Effect = *effect
	p.Seed = *seed + 1
	ab := sim.Run(p)
	tAB := time.Since(t0) - tAA

	fmt.Printf("A/A  n=%d users=%d peeks=%d  (%.1fs)\n", aa.Params.Experiments, aa.Params.Users, len(aa.PeekN), tAA.Seconds())
	printRates(aa)
	fmt.Printf("  SRM alarms (p<%.3f): %d / %d\n", 0.001, aa.SRMAlarms, aa.Params.Experiments)
	fmt.Printf("  CUPED variance reduction: %.1f%% (pre/post corr %.3f); SE %.4f -> %.4f\n",
		100*aa.CUPEDVarianceReduction, aa.PrePostCorrelation, aa.MeanSE, aa.MeanSECUPED)
	fmt.Printf("A/B  effect=%.2f  (%.1fs)\n", ab.Params.Effect, tAB.Seconds())
	printRates(ab)
	fmt.Printf("  mSPRT mean stop at %.0f%% of horizon when it rejected\n", 100*ab.MSPRTMeanStopFrac)

	aaTraj := aa.Trajectories
	aa.Trajectories = nil
	ab.Trajectories = nil
	if err := writeJSON(filepath.Join(*out, "simulation.json"), map[string]any{
		"generatedAt": time.Now().Format(time.RFC3339),
		"aa":          aa, "ab": ab,
		"durations": map[string]string{"aa": tAA.String(), "ab": tAB.String()},
	}); err != nil {
		return err
	}
	aa.Trajectories = aaTraj
	files, err := plot.All(*out, aa, ab)
	if err != nil {
		return err
	}
	fmt.Println("wrote", filepath.Join(*out, "simulation.json"), "and", strings.Join(files, ", "))
	return nil
}

func printRates(r sim.Report) {
	row := func(name string, x sim.Rate) {
		fmt.Printf("  %-22s %6.3f  [%.3f, %.3f]  (%d/%d)\n", name, x.Rate, x.CILow, x.CIHigh, x.Rejections, x.Trials)
	}
	row("fixed, no peeking", r.FixedFinal)
	row("fixed, peeking", r.FixedPeeking)
	row("mSPRT, peeking", r.MSPRT)
	row("CUPED fixed", r.CUPEDFixed)
	row("CUPED mSPRT", r.CUPEDMSPRT)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// demo writes a synthetic experiment (exposures + a pre/post metric + a
// guardrail metric) through the batched logger into ClickHouse, then runs
// the analysis against ClickHouse and prints the readout.
func demo(args []string) error {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	ch := fs.String("clickhouse", "127.0.0.1:19000", "ClickHouse native addr")
	users := fs.Int("users", 20000, "units to expose")
	effect := fs.Float64("effect", 0.15, "true lift on the metric for arm A")
	out := fs.String("out", "results/clickhouse_demo.json", "where to write the readout")
	_ = fs.Parse(args)
	ctx := context.Background()
	c, err := exposure.OpenClickHouse(ctx, *ch, "spo26_n13")
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.Truncate(ctx); err != nil {
		return err
	}
	cfg := defaultConfig()
	logger := exposure.NewLogger(c, exposure.LoggerOptions{BatchSize: 5000})
	t0 := time.Now()
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := sim.Defaults()
	rng := sim.NewRNG(7)
	exposed := 0
	for i := 0; i < *users; i++ {
		unit := fmt.Sprintf("user-%06d", i)
		a, ok := cfg.Assign("ob_character_intro", unit)
		if !ok {
			continue // holdout or other half of the layer
		}
		exposed++
		trait := rng.NormFloat64() * p.SigmaUser
		pre := p.Mu + trait + rng.NormFloat64()*p.SigmaNoise
		post := p.Mu + trait + rng.NormFloat64()*p.SigmaNoise
		lat := 300 + rng.NormFloat64()*40
		if a.Variant == "A" {
			post += *effect
			lat += 5
		}
		expTS := base.Add(time.Duration(i) * time.Second)
		logger.LogMetric(exposure.Metric{Unit: unit, Metric: "lessons", Value: pre, TS: expTS.Add(-24 * time.Hour)})
		logger.LogExposure(exposure.Exposure{Unit: unit, Exp: a.Experiment, Variant: a.Variant, Layer: a.Layer, TS: expTS})
		logger.LogMetric(exposure.Metric{Unit: unit, Metric: "lessons", Value: post, TS: expTS.Add(time.Hour)})
		logger.LogMetric(exposure.Metric{Unit: unit, Metric: "latency_ms", Value: lat, TS: expTS.Add(time.Minute)})
	}
	logger.Close()
	tWrite := time.Since(t0)
	fmt.Printf("wrote %d exposures + %d metric rows to ClickHouse in %s (dropped %d, flush errors %d)\n",
		exposed, 3*exposed, tWrite.Round(time.Millisecond), logger.Dropped.Load(), logger.FlushErrs.Load())

	t1 := time.Now()
	res, err := analysis.Analyze(ctx, c, cfg, analysis.Request{
		Experiment: "ob_character_intro", Metric: "lessons", Tau: 0.2,
		Guardrails: []analysis.GuardrailSpec{{Metric: "latency_ms", Margin: 10, HigherIsBetter: false}},
	})
	if err != nil {
		return err
	}
	tRead := time.Since(t1)
	fmt.Printf("analysis over ClickHouse took %s\n", tRead.Round(time.Millisecond))
	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
	return writeJSON(*out, map[string]any{
		"units": exposed, "writeDuration": tWrite.String(), "analysisDuration": tRead.String(), "result": res,
	})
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
