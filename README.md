# Experimentation platform: bucketing, exposure logs, sequential testing

A small but complete A/B experimentation stack in Go 1.26 with ClickHouse as the
analytics store:

- **Assignment library** (`internal/assign`): deterministic xxhash bucketing of
  `salt:unit` into 10,000 buckets; experiments live in **layers** (mutually
  exclusive by non-overlapping bucket ranges, validated), layers are orthogonal
  to each other (per-layer salt); a **universal-control holdout** (global slice
  of units that no experiment ever touches); versioned config kept in a **shared MongoDB store**, **announced over
  pub/sub** (in-process bus or Redis) with **jittered reads** and a **polling
  fallback** that also detects a broken subscription. The hot path is
  one atomic pointer load plus hashing: ~160 ns, 1 allocation.
- **Exposure logger** (`internal/exposure`): non-blocking, batched, async writes
  of exposures and metric events to ClickHouse MergeTree tables (or memory for
  tests). Exposure time splits each unit's metric stream into a pre-period
  covariate (for CUPED) and the outcome.
- **Analysis** (`internal/stats`, `internal/analysis`): sample-ratio-mismatch
  chi-square alarm first, then per-variant means, Welch t-test, **CUPED**
  variance reduction, the **mSPRT** always-valid p-value and confidence
  sequence (Johari, Pekelis, Walsh 2017), and **guardrail** non-inferiority
  tests. Exposed as `GET /results/{exp}` and used by the simulation.
- **Simulation** (`internal/sim`): thousands of A/A and A/B experiments run
  through the real assigner and the real statistics with peeking every k users,
  to measure false-positive rates, power, CUPED's variance reduction and SRM
  behaviour empirically. Plots and a metrics JSON land in `results/`.
- **HTTP API + CLI** (`internal/api`, `cmd/expctl`): `/assign`, `/exposure`,
  `/metric`, `/config` (PUT publishes a new version), `/results/{exp}`;
  `expctl serve | simulate | demo | assign`.
- **API gateway** (`gateway/`): the API published through **Apigee X** in front
  of a private Cloud Run service: OpenAPI 3 spec, API keys and API products
  (free / pro tiers), OAuth 2.0 client credentials for config publishing, spike
  arrest and per-product quota, a response cache on readouts, uniform JSON
  errors, and a server-sent-events stream of live readouts
  (`GET /results/{exp}/stream`). See [gateway/README.md](gateway/README.md).

## Resume bullets (measured, see RESULTS.md)

- Hash-based bucketing, layered mutually-exclusive experiments, universal-control
  holdout; config pushed via pub/sub (Redis adapter + in-process bus, polling
  fallback); assignment ~160 ns/unit.
- Exposures -> ClickHouse (76k rows batched in 0.3 s, readout query 82 ms on 19k
  units); CUPED variance reduction (**35.3%** with pre/post correlation 0.59;
  standard error 19.5% smaller, i.e. the same precision from ~35% fewer users);
  always-valid sequential tests (mSPRT) for safe early stopping.
- **5,000 simulated A/A tests** (x3 seeds) verify the false-positive rate <= 5%:
  fixed-horizon read once **5.2%**, mSPRT read at every one of 20 peeks
  **1.3%**, while the naive fixed-horizon test read at the same 20 peeks reaches
  **24.7%**. Sample-ratio-mismatch alarms fire on 0.10% of healthy splits (as
  designed for p < 0.001) and on every injected 10% exposure loss; guardrail
  metrics use non-inferiority bounds.
- Grounded in running server-driven A/B experiments in production at SpeakX
  (no code from there; the layer/holdout/bucket design mirrors that setup).

## Build, run, test (5 commands)

```sh
make build            # bin/expctl
make test             # go test ./...  (in-memory paths; no Docker needed)
make simulate         # reproduces results/ (5000 A/A + 5000 A/B, two horizons, ~20 s)
make demo             # starts ClickHouse in Docker, loads 40k units, analyses there
make test-integration # same tests with the ClickHouse + Redis adapters exercised
MONGO_URI=mongodb://localhost:27017 go test ./internal/configstore/   # shared config store tests
```

Several instances that share config: give each one the same `-mongo` (or
`$MONGO_URI`) and `-redis`, e.g. `./bin/expctl serve -addr :8089 -mongo mongodb://localhost:27017 -redis 127.0.0.1:6379`
(`-poll 3s` and `-jitter 1s` are the defaults). Without `-mongo` the config lives
in one process only.

Serve the API: `make serve` (or `./bin/expctl serve` for all in-memory), then

```sh
curl 'localhost:8089/assign?unit=user-42'
curl -X POST localhost:8089/exposure -d '{"unit":"user-42","exp":"monthly_price","variant":"p399"}'
curl -X POST localhost:8089/metric   -d '{"unit":"user-42","metric":"lessons","value":3}'
curl 'localhost:8089/results/monthly_price?metric=lessons&guardrail=latency_ms:10:lower'
curl -X PUT localhost:8089/config -d @config.json   # version 0 = auto-bump; every SDK refreshes
curl -N 'localhost:8089/results/monthly_price/stream?metric=lessons&interval=1s&max=5'   # SSE readouts
curl localhost:8089/internal/sync                    # this instance: config version, push/poll counts, missed pushes
```

## Design notes

**Why layers instead of one global bucket space.** With one space, every
experiment competes for the same buckets, and a 50% test blocks half the
population for everyone else. Layers give each product area its own 10,000
buckets: experiments inside a layer are mutually exclusive (config validation
rejects overlapping ranges), and because each layer hashes with its own salt a
unit's bucket in `onboarding` is independent of its bucket in `pricing`, so
experiments in different layers can run at full traffic without interacting
(`TestLayersHoldoutAndOrthogonality` measures the joint share at 25% for two 50%
experiments).

**Variant hash separate from the layer hash.** The arm is chosen with
`hash(expKey/salt, unit)`, not from the position inside the bucket range.
Ramping an experiment from 10% to 50% then keeps every already-assigned unit in
the same arm (`TestVariantWeightsAndRampStability`); otherwise ramp-ups would
silently re-randomise people and break the exposure history.

**Universal control.** A holdout salt picks `bps/10000` of units before any
layer is consulted; they get an empty assignment list and are never exposed.
They are the only clean baseline for the cumulative effect of everything that
shipped, which is why the holdout is global and not per layer.

**Shared store, push + poll.** Every published config is a new document in
MongoDB (`internal/configstore`) whose `_id` is its version, so two
publishers cannot both take version 8 (the loser gets a duplicate-key error
and retries as 9) and the history doubles as an audit log. Redis carries only
the version number. Each instance keeps the config in memory and answers
`/assign` from there without touching Mongo, so all instances on the same
version give the same answer for a unit. On an announcement newer than what
it holds, an instance waits a random jitter (default up to 1 s, coalescing
repeats) and then reads Mongo, so a fleet does not hit it at once. Every
poll interval (default 3 s) it reads only the latest `_id` from the index and
fetches the document only when it is newer: that bounds the delay when
pub/sub fails. If polling finds a version that no announcement delivered
within a grace period, the instance counts a missed push and flags pub/sub as
suspect (`GET /internal/sync`). A single global version counter is used
instead of a sum of per-experiment versions, which can stay unchanged across
two edits. The subscription is opened before the initial fetch so a publish
in between is not missed (that race showed up as a flaky test and was fixed by
reordering).

**Exposure, not assignment, is logged.** Assignment is pure and stateless;
what goes to ClickHouse is the moment a variant actually affected the unit. A
unit assigned to B that never reached the changed screen would otherwise
dilute B's effect. The ClickHouse readout takes `argMin(variant, ts)` per unit so
a double-logged unit counts once, with its first arm.

**SRM before anything else.** A sample ratio that disagrees with the
configured weights means the exposed population is not a random split (lost
logs in one arm, crashes, bots, redirects); the readout prints a warning on
top and the threshold is strict (p < 0.001) so it fires on real bugs rather than
noise. On healthy splits it fires 0.10% of the time, as the threshold implies.

**CUPED on running sums.** `theta = cov(pre, post)/var(pre)` is estimated on the
pooled sample so it cannot depend on the arm; the adjusted outcome's sums are
derived algebraically from the raw per-arm sums (`stats.AdjustedRunning`), which
lets the simulation run CUPED at every peek in O(1) and lets the analysis
service avoid a second pass over the rows.

**mSPRT.** The likelihood ratio with a N(0, tau^2) mixture over the effect is a
non-negative martingale with mean 1 under H0, so Ville's inequality bounds the
probability it ever exceeds 1/alpha by alpha. The always-valid p-value is the
running minimum of 1/Lambda, hence monotone and valid at any stopping time.
`TestMSPRTMatchesClosedForm` checks the general unequal-n form reduces to the
paper's equal-n formula. The price of validity is power at a fixed horizon
(64% vs 89% for the same 4,000 users) and a conservative realised error (1.3%);
with a longer horizon mSPRT catches up (94.5% at 8,000 users) and stops early
on average (at 43-59% of the horizon). `tau` only affects power: set it near
the effect size you care about.

## Layout

```
cmd/expctl              CLI: serve, simulate, demo, assign
cmd/gwload              open-loop load generator for the gateway (status mix, latency percentiles)
internal/assign         hash, config + validation, evaluate, SDK client (push+poll), publisher
internal/pubsub         Bus interface, in-process bus, Redis adapter
internal/configstore    shared, versioned config store in MongoDB (Source, VersionSource, Store)
internal/exposure       Exposure/Metric types, batched async Logger, Memory and ClickHouse sinks/stores
internal/stats          Running sums, Welch, CUPED, mSPRT, SRM, guardrail
internal/analysis       experiment readout over a Store
internal/sim            A/A and A/B simulation with peeking
internal/plot           PNG figures (gonum/plot)
results/                simulation.json, clickhouse_demo.json, *.png, horizon8000/
gateway/                Apigee X proxies, OpenAPI spec, deploy / smoke / load-test scripts
```

## License

MIT, Shubhanshu Mishra.
