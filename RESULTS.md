# Results

Machine: Apple M5 Pro, 15 cores, 24 GB, macOS (Darwin 27.2), Go 1.26.2,
ClickHouse 26.12.2.9 in Docker (colima, arm64), Redis local. Date: 2026-12-21.
All data is synthetic (see caveats). Simulation numbers are medians of 3 seeds
(42, 1042, 2042) unless stated; the committed `results/` files are seed 42.

## 1. A/A simulation: false-positive rates

Command (seed 42 is what `make simulate` runs; the other seeds add `-seed 1042` / `-seed 2042`):

```
./bin/expctl simulate -n 5000 -users 4000 -peek 200 -effect 0.3 -tau 0.3 -seed 42 -out results
```

Setup: **n = 5,000 simulated A/A experiments per seed** (15,000 over 3 seeds),
4,000 users each, assigned through `assign.Config.Evaluate` with a fresh salt per
experiment (50/50 control/treatment), metric `post = 10 + U + e` with
`U ~ N(0, 2.3)` per user and `e ~ N(0, 1.9)` (total sd 2.98), pre-period
covariate `pre = 10 + U + e'`; alpha = 0.05; a peek every 200 users = 20 peeks.
Runtime ~3.5 s per 5,000 experiments.

| Decision rule (A/A, 4,000 users, 20 peeks)                 | seed 42 | 1042  | 2042  | **median** | 95% CI (seed 42) |
|-------------------------------------------------------------|---------|-------|-------|------------|------------------|
| Fixed-horizon Welch t-test, read once at the end            | 5.18%   | 5.06% | 5.32% | **5.2%**   | [4.6%, 5.8%]     |
| Fixed-horizon t-test read at every peek, stop at first p<α  | 24.7%   | 24.4% | 25.4% | **24.7%**  | [23.5%, 25.9%]   |
| mSPRT always-valid p-value, read at every peek              | 1.28%   | 1.16% | 1.40% | **1.3%**   | [1.0%, 1.6%]     |
| CUPED-adjusted fixed-horizon, read once                     | 5.18%   | 4.82% | 5.32% | **5.2%**   | [4.6%, 5.8%]     |
| CUPED-adjusted mSPRT, every peek                            | 1.48%   | 1.50% | 1.64% | **1.5%**   | [1.2%, 1.9%]     |

- Peeking at a fixed-horizon test inflates the false-positive rate ~5x (24.7%).
- mSPRT read at the same 20 peeks stays at 1.3%, well under 5%: the Ville bound is
  over an infinite horizon, so at a finite one the realised error is below alpha.
- With 8,000 users and 40 peeks (`results/horizon8000/`, seed 42): fixed-once
  5.0%, fixed-peeking **30.5%**, mSPRT **1.7%**, CUPED mSPRT 1.9%.
- SRM alarms (chi-square p < 0.001) on these healthy splits: 7, 5, 5 of 5,000 =
  **0.10%**, matching the threshold. An injected 10% exposure loss in one arm is
  flagged (`TestAnalyzeSRMWarning`, 20k units, p < 0.001).

Figures: `results/fpr_bars.png`, `results/fpr_by_peek.png` (cumulative false
positives vs. peeks: red climbs, blue flattens), `results/pvalue_paths_aa.png`
(12 A/A experiments: fixed p bounces across alpha, always-valid p is monotone).

## 2. Power on a true effect and early stopping

Same command; second scenario adds `effect = 0.3` to treatment (≈ 0.10 sd, the
kind of lift a well-powered product test is sized for).

| Decision rule (effect 0.3)                  | 4,000 users, 20 peeks (median of 3 seeds) | 8,000 users, 40 peeks (seed 42) |
|---------------------------------------------|-------------------------------------------|---------------------------------|
| Fixed-horizon, read once                    | **89.4%**                                 | 99.6%                           |
| Fixed-horizon, peeking (invalid, for scale) | 94.3%                                     | 99.8%                           |
| mSPRT, every peek                           | **64.4%**                                 | **94.5%**                       |
| CUPED fixed-horizon, read once              | 97.8%                                     | 100.0%                          |
| CUPED mSPRT, every peek                     | **86.7%**                                 | 99.5%                           |
| mSPRT mean stopping point when it rejected  | 59% of horizon                            | 43% of horizon                  |

mSPRT buys the right to stop early by paying power at a fixed sample size; with
~2x the horizon it reaches the fixed-horizon power and still stops, on average,
before half the users are seen. CUPED recovers most of the gap at the shorter
horizon (64% -> 87%).

## 3. CUPED variance reduction

From the same runs (pooled theta, pre-period covariate = same metric before
exposure): **variance reduction 35.3%** (= corr^2 with observed pre/post
correlation 0.594), identical across seeds and horizons as the data model
fixes it. Welch standard error of the difference **0.0943 -> 0.0759** (19.5%
smaller), equivalent to needing ~35% fewer users for the same precision.
On the ClickHouse demo (section 5, 19,110 units): 34.0%.

## 4. Assignment micro-benchmark

```
go test -run xxx -bench Evaluate -benchmem -count=3 ./internal/assign/
BenchmarkEvaluate-15   7437361   154.6 ns/op   103 B/op   1 allocs/op
BenchmarkEvaluate-15   7471420   159.4 ns/op   103 B/op   1 allocs/op
BenchmarkEvaluate-15   7089879   165.2 ns/op   103 B/op   1 allocs/op
```

Config: 2 layers, 4 experiments (3 running), 10% holdout; median **159 ns per
unit** (holdout hash + one hash per layer + one per matched experiment), the one
allocation is the returned assignment slice. ~6 M evaluations/s on one core.

Bucket uniformity: 200k units over 100 bins, chi-square 99 df below the 0.1%
critical value (`TestBucketDeterministicAndUniform`). Layer exclusivity,
orthogonality (joint share of two 50% experiments in different layers = 25%
+/- 1%), holdout share (10% +/- 0.5%), 2:1:1 variant weights and ramp
stability are each asserted on 50k-100k units.

## 5. ClickHouse path

```
docker run -d --name spo26-n13-clickhouse -e CLICKHOUSE_PASSWORD=spo26 -p 18123:8123 -p 19000:9000 clickhouse/clickhouse-server:latest
CLICKHOUSE_PASSWORD=spo26 ./bin/expctl demo -clickhouse 127.0.0.1:19000 -users 40000 -out results/clickhouse_demo.json
```

40,000 units evaluated against the built-in config (5% holdout, experiment owns
50% of its layer) -> **19,110 exposed**; 19,110 exposures + 57,330 metric rows
(pre-period lesson count, post-period lesson count, latency guardrail) written
through the batched async logger in **311 ms** (0 dropped, 0 flush errors);
readout (`argMin` first exposure, pre/post `sumIf` split, LEFT JOIN on metrics)
in **82 ms**. Readout (`results/clickhouse_demo.json`): SRM chi2 1.18, p 0.28, no
alarm; Welch diff +0.155 (true 0.15), p 3.6e-4; CUPED theta 0.585, reduction
34.0%, diff +0.163, p 3.8e-6; mSPRT always-valid p 0.011 (reject), confidence
sequence [0.021, 0.289]; guardrail latency_ms +4.4 ms vs. a 10 ms
non-inferiority margin, upper bound 5.4 ms -> pass.

`TestClickHouseMatchesMemory` (run with `CLICKHOUSE_ADDR=127.0.0.1:19000`) writes
3,000 units to both stores and checks the ClickHouse queries return exactly the
in-memory reference rows and counts. `TestRedis` round-trips a message through
the Redis adapter (local redis-server, skipped when absent). Full run:

```
CLICKHOUSE_ADDR=127.0.0.1:19000 CLICKHOUSE_PASSWORD=spo26 go test -count=1 ./...   # all ok
go test -count=1 -race ./internal/assign/ ./internal/pubsub/ ./internal/exposure/ ./internal/api/   # ok
```

The container was stopped at the end (`docker stop spo26-n13-clickhouse`); it is
left created so `make demo` reproduces.

## 6. Caveats (honest differences from the bullet)

- **Synthetic data.** Users, metrics and effects are normal draws; real metrics
  are skewed, zero-inflated and have outliers. SRM and bucketing results do not
  depend on this; the Welch/mSPRT/CUPED numbers do (they are what the normal
  model gives). No SpeakX data or code was used.
- **mSPRT uses sample variances**, so its validity is asymptotic (as in
  Optimizely's implementation); with 4,000 users the realised A/A error (1.3%) is
  comfortably below alpha. `tau` was set equal to the effect of interest (0.3);
  it affects power, not validity.
- **Realised mSPRT error is well below 5%**, not at it: this is the known
  conservativeness of a finite horizon under an infinite-horizon bound, and the
  reason its power at a fixed N is lower than the t-test's.
- **"Config pushed via pub/sub"** is measured only as "the SDK sees the new
  version within the test's 1 s bound with polling disabled" (`TestClientPushRefresh`,
  `TestAssignAndConfigPush`), not as a latency distribution. The Redis adapter
  is exercised by `TestRedis` against the local Redis.
- **ClickHouse is a single Docker node**, no replication, no real traffic; the
  timings above are a 76k-row batch, not a throughput benchmark.
- The current `clickhouse/clickhouse-server:latest` image refuses non-localhost
  connections without a password, so `CLICKHOUSE_PASSWORD=spo26` was added to
  the brief's `docker run` line (the client reads `$CLICKHOUSE_PASSWORD`).
- No multi-instance deployment was run; one process hosted both the publisher
  and the SDK client in the tests.
