# Experimentation platform: assignment, experiment lifecycle, config push

A small A/B experimentation config service in Go 1.26. It decides which arm of
each experiment a user is in, and lets a product team start, ramp, pause,
scale or kill an experiment **without a code change or a deploy**: the change
is a new config version, saved in MongoDB, fanned out to every instance through
Redis, and pushed to apps and services over server-sent events.

- **Assignment library** (`internal/assign`): every experiment deals units into
  **2 or 4 equal arms** (control, A, B, C) with an xxhash of
  `layerSalt/experimentSalt:unit`, so experiments are independent of each
  other. A **universal control** (global holdout) is decided first and never
  enters an experiment until it graduates. Experiments are grouped in
  **layers**, each with its own salt. The hot path is one atomic pointer load
  plus hashing, so apps and services can evaluate locally from their copy of
  the config.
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
- **Role-based access over OAuth 2.0** (`internal/auth`): each admin client
  is registered with one of the roles `viewer`, `editor` and
  `lifecycle_admin`, and gets a 15-minute access token from `POST /oauth/token`
  (client-credentials grant). The token carries the role's scopes; each admin
  route checks one (`experiments.read|write|start|arms|scale|kill`).
- **Shared config, push + poll** (`internal/configstore`, `internal/pubsub`):
  every change is a new versioned document in MongoDB; Redis only announces
  the version. Instances refresh after a random jitter, and poll the latest
  version so a lost message is caught (and counted) within one poll interval.
- **Config changes pushed to clients** (`GET /config/stream`): server-sent
  events carry each new config version, whole, to the apps, browsers and
  services holding a stream to an instance, so they evaluate locally without
  polling. Reconnects resume from `Last-Event-ID`, with a randomized `retry:`
  so clients of a stopped instance do not all reconnect at once.
- **API contract** (`openapi/experimentation-api.yaml`): OpenAPI 3, linted in CI.

## How a change reaches users

```
admin panel ──client ID + secret──> POST /oauth/token ──> access token (15 min)
admin panel ──HTTPS + access token──> admin API (any instance)
                                        │ 1. verify the token, check it has the scope
                                        │ 2. read latest config from MongoDB
                                        │ 3. check revision, apply the action
                                        │ 4. save as version N+1 with the change record
                                        │ 5. publish "version N+1" on Redis
every instance <── Redis ──┘ waits 0-jitter, reads MongoDB, swaps its in-memory config
               <── poll ───  every -poll interval: is there a version newer than mine?
                                   │
clients (apps, browsers, services) <── SSE /config/stream ── each instance pushes the new config, whole
                                   <── GET /config ──────── now and then, in case a stream stalls
```

Instances answer `/assign`, `/config` and the stream from memory, so MongoDB
is not on the request path. If saving succeeds but the Redis publish fails, the
change still counts (the response says `announced: false`); instances pick it
up at their next poll.

The two push hops do different jobs. Redis fans a change out **between
instances**: a client connected to instance B still hears about a change made
through instance A. SSE is the **last hop**, from an instance to the clients
connected to it, over plain HTTP that apps and browsers can hold open (they
cannot subscribe to Redis, and must never hold database credentials). MongoDB
stays the source of truth for both: it holds every config version and the
change history, and it is what instances read at start-up, after an
announcement, and when polling.

## Serving rule

| Status    | Units in an arm get      | Universal control gets | `tracked` |
|-----------|--------------------------|------------------------|-----------|
| ready     | no answer (app fallback) | no answer              | no        |
| running   | their arm's behaviour    | baseline               | yes (arms only) |
| paused    | baseline                 | baseline               | no        |
| scaled    | winner                   | baseline               | no        |
| graduated | winner                   | winner                 | no        |
| killed    | baseline                 | baseline               | no        |
| cancelled | no answer                | no answer              | no        |

`tracked` tells the app when the unit is really in the test, so it records
exposures in its own analytics only then.

The **baseline** is control's behaviour when the experiment was registered,
and control can never be changed, so a kill is always a true rollback, even
after scaling. Scaling needs a winner that some arm receives right now.

**Ramping with arms.** To start small, register 4 arms and give only arm A the
new behaviour (25% of non-holdout traffic), then set B and C to it as
confidence grows. Units never change arm; only what their arm receives does.
A **reshuffle** (new salt) re-deals everyone and is the only action that moves
units; the response warns that data from before and after cannot be combined.

## Roles

| Scope               | Actions                                  | viewer | editor | lifecycle_admin |
|---------------------|------------------------------------------|:------:|:------:|:---------------:|
| `experiments.read`  | list, get, history                       | yes    | yes    | yes             |
| `experiments.write` | register, edit (while ready), cancel     |        | yes    | yes             |
| `experiments.start` | start                                    |        | yes    | yes             |
| `experiments.arms`  | set an arm's behaviour, pause, resume, reshuffle |  |        | yes             |
| `experiments.scale` | scale, graduate                          |        |        | yes             |
| `experiments.kill`  | kill                                     |        |        | yes             |

Editors set an experiment up and launch it; changing it once users are in it
(adjust arms, pause, resume, scale, graduate, kill) needs a lifecycle admin.

Roles live in code (`auth.Roles`). Clients live in a file mounted at start-up
(`-oauth-clients` or `$OAUTH_CLIENTS_FILE`; see `examples/dev-oauth-clients.json`)
that holds each client's role and the SHA-256 of its secret, never the secret
itself. `expctl oauth-client panel-backend editor` prints a new secret and its
entry.

### OAuth 2.0 tokens

- **Grant.** Client credentials (RFC 6749 section 4.4): the callers are
  services such as an admin panel's backend, not browsers, so there is no
  user login or redirect. A person's identity, if the panel has one, stays in
  the panel; the API records the client.
- **Token.** A JWT access token (RFC 9068) signed with Ed25519, holding the
  client, its scopes, issuer, audience and a 15-minute expiry. A client may
  ask for fewer scopes than its role allows (`scope=experiments.read`), never
  more (`invalid_scope`).
- **Verification.** Every admin instance verifies the signature locally with
  the shared key (`-oauth-key` or `$OAUTH_SIGNING_KEY_FILE`, made with
  `expctl oauth-keygen`): no database or token-service call per request, so
  any instance accepts a token issued by any other. The verifier accepts only
  its own header (`alg: EdDSA`), which rules out `alg: none` and
  algorithm-swap tokens. Without a key file, a process makes a random key:
  fine for one local instance, wrong for several.
- **Trade-off.** Tokens cannot be revoked before they expire; the short
  lifetime bounds that, and removing a client from the file stops it getting
  new ones. Revocation lists or opaque tokens with introspection would close
  the gap at the cost of a lookup per request.
- **Upgrading to an identity provider.** If the company already runs one
  (Keycloak, Auth0, Okta), it can issue the tokens instead: the API would
  check them against the provider's public keys (JWKS), and the scope checks
  stay as they are.

The token's client is recorded as the actor in the change history. MongoDB
stores experiments and their history, never roles, clients or keys.

## Why there is no API gateway

The admin API is called by a few people on the product team, and clients read
the config once and then hold one stream each, evaluating assignments
locally. There is little traffic to rate-limit and nothing worth caching (the
config is already served from memory and pushed when it changes), so a
gateway's quotas and caches would protect nothing. Access control is the real
need, and the backend does it with OAuth 2.0 scoped tokens. Put the service behind
your existing load balancer or ingress; keep `/internal/sync` off its public
routes.

## Build, run, test

```sh
make build            # bin/expctl
make test             # go test ./...  (in-memory paths; no services needed)
make bench            # assignment benchmark
make test-integration # same tests with the MongoDB store and Redis bus exercised
```

Several instances that share config: give each one the same `-mongo` (or
`$MONGO_URI`) and `-redis`; run serving-only instances with `-admin=false`.

Serve the API with `make serve` (or `./bin/expctl serve -oauth-clients examples/dev-oauth-clients.json`),
then (the dev clients' secrets are `dev-viewer-secret`, `dev-editor-secret` and
`dev-admin-secret`; local use only):

```sh
curl 'localhost:8089/assign?unit=user-42'
curl -N 'localhost:8089/config/stream'      # current config at once, then every change (try an admin action below)

token() { curl -s -u "$1:$2" -d grant_type=client_credentials localhost:8089/oauth/token | jq -r .access_token; }
E="Authorization: Bearer $(token panel-editor dev-editor-secret)"
A="Authorization: Bearer $(token panel-lifecycle-admin dev-admin-secret)"
curl -X POST localhost:8089/admin/experiments -H "$E" -d '{"key":"home_screen","layer":"onboarding","arms":4,
     "serve":{"control":"old_home","A":"new_home","B":"old_home","C":"old_home"},"reason":"new home screen, 25% first"}'
curl -X POST localhost:8089/admin/experiments/home_screen/start -H "$E" -d '{"revision":1,"reason":"go"}'   # editors may start
curl -X POST localhost:8089/admin/experiments/home_screen/pause -H "$E" -d '{"revision":2,"reason":"bug"}'  # 403: live changes need lifecycle_admin
curl -X POST localhost:8089/admin/experiments/home_screen/arms  -H "$A" -H 'Idempotency-Key: ramp-b' \
     -d '{"revision":2,"reason":"ramp to 50%","arm":"B","behaviour":"new_home"}'
curl -X POST localhost:8089/admin/experiments/home_screen/kill  -H "$A" -d '{"revision":3,"reason":"crash rate up"}'
curl localhost:8089/admin/experiments/home_screen/history -H "$E"
curl localhost:8089/internal/sync      # this instance: config version, push/poll counts, missed pushes
```

## Design notes

**Arms instead of bucket ranges.** An earlier version gave each experiment a
range of a layer's 10,000 buckets plus weighted variants. Changing a range or
a weight silently moved people between groups, which corrupts any comparison
made later. With a fixed number of equal arms the grouping is decided once by
the salt; all later changes edit what an arm receives. Two or four arms keeps
the split equal.

**Experiments are independent.** Each experiment hashes with its own salt
under its layer's salt, so a unit's arm in one experiment says nothing about
its arm in another (`TestExperimentsAreIndependent`). Layers group experiments
by product area and give the hash a namespace.

**Universal control.** A holdout salt picks `bps/10000` of units before any
experiment is consulted. They keep the baseline of every experiment until it
graduates, which makes them the clean baseline for the cumulative effect of
everything shipped.

**Optimistic changes, not locks.** Every admin action reads the latest config,
applies the change to a copy, and saves it as exactly `current + 1`. MongoDB's
unique `_id` makes the second of two racing saves fail; the service then
re-reads and, if the change was to a different experiment, re-applies it on
top (up to 8 times). Two people changing the same experiment are separated by
the revision check instead: the slower one gets 409 with the current revision.
A unique index on the idempotency key makes a retried request return the
first result.

**Whole config in every event.** Clients never read MongoDB; a "config
changed" signal would only make every client call `GET /config` at once. The
config is a few KB, so each event carries it whole, with its version as the
event id.

## Layout

```
cmd/expctl              CLI: serve, assign, oauth-keygen, oauth-client
internal/assign         hash, config + validation, serving rule, lifecycle, SDK client (push+poll)
internal/admin          admin service: revision checks, idempotency, retries, change history
internal/auth           scopes, roles, OAuth 2.0 token endpoint and JWT verifier
internal/api            HTTP API: assign, config (+SSE stream), admin routes
internal/pubsub         Bus interface, in-process bus, Redis adapter
internal/configstore    versioned config + change history in MongoDB
openapi/                OpenAPI 3 contract
examples/               local dev OAuth clients
```

## License

MIT, Shubhanshu Mishra.
