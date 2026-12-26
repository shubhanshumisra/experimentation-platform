# Experimentation platform: assignment, experiment lifecycle, readouts

A small but complete A/B experimentation stack in Go 1.26, with MongoDB as the
config store, Redis pub/sub for change signals, ClickHouse for exposures, and
an Apigee X gateway in front:

- **Assignment library** (`internal/assign`): every experiment deals units into
  **2 or 4 equal arms** (control, A, B, C) with an xxhash of
  `layerSalt/experimentSalt:unit`, so experiments are independent of each
  other. A **universal control** (global holdout) is decided first and never
  enters an experiment until it graduates. Experiments are grouped in
  **layers**, each with its own salt. The hot path is one atomic pointer load
  plus hashing.
- **Experiment lifecycle** (`internal/assign/lifecycle.go`):
  `ready -> running <-> paused -> scaled -> graduated`, `kill` from running,
  paused or scaled, `cancel` from ready. What each arm receives is a setting
  (`serve`: arm -> behaviour), so ramping, pausing, scaling and killing change
  what people see **without moving anyone between arms and without a deploy**.
- **Admin API** (`internal/admin`, `internal/api/admin.go`): one endpoint per
  action. Every change needs a written reason and the experiment's revision
  (a stale screen gets 409, not a silent overwrite), an optional
  Idempotency-Key makes a double click apply once, and every change is stored
  with who, when, why and the experiment before and after: the
  **change history** is part of the config store.
- **RBAC through OAuth scopes** (`internal/auth`, `gateway/`): roles `viewer`,
  `editor` and `lifecycle_admin` map to scopes `experiments.read|write|start|arms|scale|kill`.
  Apigee checks the scope on each admin route, and the backend checks it again.
- **Shared config, push + poll** (`internal/configstore`, `internal/pubsub`):
  every change is a new versioned document in MongoDB; Redis only announces
  the version. Instances refresh after a random jitter, and poll the latest
  version so a lost message is caught (and counted) within one poll interval.
- **Config changes pushed to clients** (`GET /config/stream`): server-sent
  events carry each new config version, whole, to the apps, browsers and
  services holding a stream to an instance, so they evaluate locally without
  polling. Reconnects resume from `Last-Event-ID`, with a randomized `retry:`
  so clients of a stopped instance do not all reconnect at once.
- **Exposure logger** (`internal/exposure`): non-blocking, batched async writes
  of exposures and metric events to ClickHouse (or memory for tests).
- **Readouts** (`internal/stats`, `internal/analysis`): per arm, the
  **CUPED-adjusted difference with a Welch 95% CI** and the lift, plus
  guardrail non-inferiority checks. A readout is marked **final only when
  every arm reaches the planned sample size** (`plannedN`); before that it
  carries a "not final" warning, since reading a fixed-horizon test early
  inflates false positives (measured below). Exposed as
  `GET /results/{exp}`.
- **Simulation** (`internal/sim`): thousands of A/A and A/B experiments through
  the real assigner and statistics, measuring false-positive rate, the cost of
  peeking, power and CUPED's variance reduction. Output lands in `results/`.
- **API gateway** (`gateway/`): Apigee X in front of a private Cloud Run
  service: OpenAPI 3 spec, API keys and products (free / pro tiers, plus one
  product per admin role), OAuth 2.0 client credentials with per-route scope
  checks, spike arrest and quota, a response cache on readouts, uniform JSON
  errors and SSE pass-through for the config stream. See [gateway/README.md](gateway/README.md).

## How a change reaches users

```
admin panel ──HTTPS──> Apigee (API key + token scope) ──> admin API
                                                           │ 1. read latest config from MongoDB
                                                           │ 2. check revision, apply the action
                                                           │ 3. save as version N+1 with the change record
                                                           │ 4. publish "version N+1" on Redis
every instance <── Redis ──┘ waits 0-jitter, reads MongoDB, swaps its in-memory config
               <── poll ───  every -poll interval: is there a version newer than mine?
                                   │
clients (apps, browsers, services) <── SSE /config/stream ── each instance pushes the new config, whole
                                   <── GET /config ──────── now and then, in case a stream stalls
```

Instances answer `/assign` from memory, so MongoDB is not on the request
path. If saving succeeds but the Redis publish fails, the change still counts
(the response says `announced: false`); instances pick it up at their next
poll.

The two push hops do different jobs. Redis fans a change out **between
instances**: a client connected to instance B still hears about a change made
through instance A. SSE is the **last hop**, from an instance to the clients
connected to it, over plain HTTP that apps and browsers can hold open (they
cannot subscribe to Redis). MongoDB stays the source of truth for both: it
holds every config version and the change history, and it is what instances
read at start-up, after an announcement, and when polling.

## Serving rule

| Status    | Units in an arm get     | Universal control gets | Exposure logged |
|-----------|-------------------------|------------------------|-----------------|
| ready     | no answer (app fallback) | no answer             | no              |
| running   | their arm's behaviour   | baseline               | yes (arms only) |
| paused    | baseline                | baseline               | no              |
| scaled    | winner                  | baseline               | no              |
| graduated | winner                  | winner                 | no              |
| killed    | baseline                | baseline               | no              |
| cancelled | no answer               | no answer              | no              |

The **baseline** is control's behaviour when the experiment was registered,
and control can never be changed, so a kill is always a true rollback, even
after scaling. Scaling needs a winner that some arm receives right now.

**Ramping with arms.** To start small, register 4 arms and give only arm A the
new behaviour (25% of non-holdout traffic), then set B and C to it as
confidence grows. Units never change arm; only what their arm receives does.
A **reshuffle** (new salt) re-deals everyone and is the only action that moves
units; the response warns that results before and after cannot be combined.

## Roles

| Scope               | Actions                                  | viewer | editor | lifecycle_admin |
|---------------------|------------------------------------------|:------:|:------:|:---------------:|
| `experiments.read`  | list, get, history                       | yes    | yes    | yes             |
| `experiments.write` | register, edit (while ready), cancel     |        | yes    | yes             |
| `experiments.start` | start                                    |        |        | yes             |
| `experiments.arms`  | set an arm's behaviour, pause, resume, reshuffle |  |        | yes             |
| `experiments.scale` | scale, graduate                          |        |        | yes             |
| `experiments.kill`  | kill                                     |        |        | yes             |

Where roles live: in **Apigee**, as API products (`exp-admin-viewer`,
`exp-admin-editor`, `exp-admin-lifecycle`); each admin-panel client is an app
subscribed to one of them. Apigee verifies the bearer token's scope on each
route and forwards `X-Client-App` and `X-Scopes`; the backend checks the scope
again (`-auth gateway`) and records the client in the change history. Locally,
`-auth tokens` reads a JSON file of bearer tokens and roles
(`examples/dev-tokens.json`). MongoDB stores experiments and their history,
never roles.

## Build, run, test

```sh
make build            # bin/expctl
make test             # go test ./...  (in-memory paths; no Docker needed)
make simulate         # reproduces results/simulation.json and the plots
make demo             # starts ClickHouse in Docker, loads 40k units, analyses there
make test-integration # same tests with the ClickHouse + Redis adapters exercised
MONGO_URI=mongodb://localhost:27017 go test ./internal/configstore/   # config store tests
```

Several instances that share config: give each one the same `-mongo` (or
`$MONGO_URI`) and `-redis`; run serving-only instances with `-admin=false`.

Serve the API with `make serve` (or `./bin/expctl serve -auth-tokens examples/dev-tokens.json`), then:

```sh
curl 'localhost:8089/assign?unit=user-42'
curl -X POST localhost:8089/exposure -d '{"unit":"user-42","exp":"monthly_price","variant":"A"}'
curl -X POST localhost:8089/metric   -d '{"unit":"user-42","metric":"lessons","value":3}'
curl 'localhost:8089/results/monthly_price?metric=lessons&plannedN=4000&guardrail=latency_ms:10:lower'
curl -N 'localhost:8089/config/stream'      # current config at once, then every change (try an admin action below)

E='Authorization: Bearer dev-editor-token'; A='Authorization: Bearer dev-admin-token'
curl -X POST localhost:8089/admin/experiments -H "$E" -d '{"key":"home_screen","layer":"onboarding","arms":4,
     "serve":{"control":"old_home","A":"new_home","B":"old_home","C":"old_home"},"reason":"new home screen, 25% first"}'
curl -X POST localhost:8089/admin/experiments/home_screen/start -H "$E" -d '{"revision":1,"reason":"go"}'   # 403: editors cannot start
curl -X POST localhost:8089/admin/experiments/home_screen/start -H "$A" -d '{"revision":1,"reason":"go"}'
curl -X POST localhost:8089/admin/experiments/home_screen/arms  -H "$A" -H 'Idempotency-Key: ramp-b' \
     -d '{"revision":2,"reason":"ramp to 50%","arm":"B","behaviour":"new_home"}'
curl -X POST localhost:8089/admin/experiments/home_screen/kill  -H "$A" -d '{"revision":3,"reason":"crash rate up"}'
curl localhost:8089/admin/experiments/home_screen/history -H "$E"
curl localhost:8089/internal/sync      # this instance: config version, push/poll counts, missed pushes
```

## Design notes

**Arms instead of bucket ranges.** An earlier version gave each experiment a
range of a layer's 10,000 buckets plus weighted variants. Changing a range or
a weight silently moved people between groups, which corrupts the exposure
history. With a fixed number of equal arms the grouping is decided once by the
salt; all later changes edit what an arm receives. Two or four arms keeps the
split equal, which keeps each comparison against control simple.

**Experiments are independent.** Each experiment hashes with its own salt
under its layer's salt, so a unit's arm in one experiment says nothing about
its arm in another (`TestExperimentsAreIndependent`). Layers group experiments
by product area and give the hash a namespace.

**Universal control.** A holdout salt picks `bps/10000` of units before any
experiment is consulted. They keep the baseline of every experiment until it
graduates, which makes them the clean baseline for the cumulative effect of
everything shipped. They are never logged as exposures.

**Optimistic changes, not locks.** Every admin action reads the latest config,
applies the change to a copy, and saves it as exactly `current + 1`. MongoDB's
unique `_id` makes the second of two racing saves fail; the service then
re-reads and, if the change was to a different experiment, re-applies it on
top (up to 8 times). Two people changing the same experiment are separated by
the revision check instead: the slower one gets 409 with the current revision.
A unique index on the idempotency key makes a retried request return the
first result.

**Exposure, not assignment, is logged.** Assignment is pure; what goes to
ClickHouse is the moment an arm actually affected the unit, and only while the
experiment is running (`tracked`). The readout takes the first exposure per
unit so a double-logged unit counts once.

**Fixed horizon with a planned sample.** The readout is a fixed-horizon Welch
test on CUPED-adjusted outcomes. The simulation shows why the planned sample
matters: reading the same test at every one of 20 peeks and stopping at the
first p < 0.05 gives about a 25% false-positive rate instead of 5%, so
readouts before `plannedN` carry a "not final" warning.

**CUPED on running sums.** `theta = cov(pre, post)/var(pre)` is estimated on the
pooled sample so it cannot depend on the arm; the adjusted outcome's sums are
derived from the raw per-arm sums (`stats.AdjustedRunning`), so the simulation
runs CUPED at every peek in O(1).

## Layout

```
cmd/expctl              CLI: serve, simulate, demo, assign
cmd/gwload              open-loop load generator for the gateway
internal/assign         hash, config + validation, serving rule, lifecycle, SDK client (push+poll)
internal/admin          admin service: revision checks, idempotency, retries, change history
internal/auth           scopes, roles, gateway-header and bearer-token authenticators
internal/api            HTTP API: assign, config (+SSE stream), exposure, metric, results, admin routes
internal/pubsub         Bus interface, in-process bus, Redis adapter
internal/configstore    versioned config + change history in MongoDB
internal/exposure       Exposure/Metric types, batched async Logger, Memory and ClickHouse stores
internal/stats          running sums, Welch, CUPED, guardrail
internal/analysis       experiment readout over a Store
internal/sim            A/A and A/B simulation with peeking
internal/plot           PNG figures (gonum/plot)
examples/               local dev bearer tokens
results/                simulation.json, clickhouse_demo.json, *.png
gateway/                Apigee X proxies, OpenAPI spec, deploy / smoke / load-test scripts
```

## License

MIT, Shubhanshu Mishra.
