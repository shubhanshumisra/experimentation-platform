# API gateway: the experimentation API on Apigee X

The experimentation service (`expctl serve`) runs as a **private Cloud Run
service**. Clients never call it directly: every request goes through an
**Apigee X** proxy that authenticates the caller, applies per-tier rate limits,
caches readouts and turns gateway failures into the same JSON error shape the
backend uses.

> Status: proxies, spec and scripts are written and linted. Deployment
> results (smoke test and load test numbers) go in `results/gateway/` once
> the scripts have run against a live evaluation org.

```
client ──HTTPS──> Apigee X  (env group host, basePath /v1/exp)
                   │  VerifyAPIKey -> SpikeArrest -> Quota      (every call except /healthz)
                   │  OAuthV2 VerifyAccessToken, one scope per admin route (/admin/experiments/...)
                   │  ResponseCache 5 s                          (GET /results/{exp})
                   │  EventFlow, separate "sse" target           (GET /config/stream)
                   └──HTTPS + Google ID token (proxy service account)──> Cloud Run (private, run.invoker)
client ──POST /v1/oauth/token (client_credentials)──> experimentation-oauth proxy (no target)
```

## Layout

```
openapi/experimentation-api.yaml          OpenAPI 3.0 contract of the public API (Redocly-linted)
apigee/proxies/experimentation-v1/        main proxy: ProxyEndpoint, 2 TargetEndpoints, policies, JS
apigee/proxies/experimentation-oauth/     token endpoint: OAuthV2 GenerateAccessToken, client credentials
scripts/common.ps1                        settings (project, region, org, env) and API helpers
scripts/1-deploy-backend.ps1              Cloud Run deploy from source, private, + proxy service account
scripts/2-deploy-proxies.ps1              bundle, import revisions, deploy with the service account
scripts/3-setup-products.ps1              API products (2 tiers + 3 admin roles), developer, five apps, keys
scripts/4-smoke-test.ps1                  end-to-end checks (keys, admin roles and scopes, revisions, idempotency, cache, SSE config stream, 404, private backend)
scripts/5-load-test.ps1                   offers more load than each tier allows (uses cmd/gwload)
```

## Policies and why each is there

| Policy | Where | What it does |
|---|---|---|
| `VA-VerifyKey` (VerifyAPIKey) | PreFlow, all but `/healthz` | Key from `x-api-key`; identifies the developer app and its API product |
| `SA-PerApp` (SpikeArrest) | PreFlow | Per-app burst limit; rate read from the product attribute `spike_rate` (5ps free, 50ps pro) |
| `Q-ProductQuota` (Quota) | PreFlow | Per-app requests per minute from the product (60 free, 600 pro); distributed and synchronous |
| `AM-StripCredentials` | PreFlow | Removes the key and any client-sent `X-Scopes` before the backend; adds `X-Client-App` and `X-Api-Product` instead |
| `OA-VerifyRead`, `-Write`, `-Start`, `-Arms`, `-Scale`, `-Kill` (OAuthV2) | admin flows | Bearer token must carry the one scope that route needs (`experiments.read` ... `experiments.kill`) |
| `AM-ForwardScopes` | admin flows | After a verified token: `X-Scopes` = the token's scopes, so the backend checks the same scope again and records the app in the change history |
| `AM-StripAuthorization` | admin flows | Client token stops at the gateway; Apigee sends its own Google ID token to Cloud Run |
| `RC-Results` (ResponseCache) | `getResults` flow | 5 s cache keyed by path and query string; `Cache-Control: no-cache` skips it; errors not cached |
| `AM-CacheHitHeader` | PostFlow | `X-Cache-Hit: true/false` so a cache hit is visible to the client |
| `RF-NotFound` (RaiseFault) | catch-all flow | Unknown path or verb -> 404 JSON, without calling the backend |
| `AM-Error*`, `JS-QuotaRetryAfter` | FaultRules | 401 / 403 / 429 with `{"error": ...}`; 429s carry `Retry-After` |
| `OA-GenerateToken` (OAuthV2) | oauth proxy | Client-credentials grant; scopes limited to what the app's product allows |

The target endpoints authenticate with `<GoogleIDToken>`: the proxy is deployed
with the service account `apigee-proxy@PROJECT.iam.gserviceaccount.com`, which
is the only principal with `roles/run.invoker` on the service. A direct call
to the Cloud Run URL gets 403 (the smoke test checks this).

## Design notes

**Keys for identity, OAuth for privilege.** Read and ingest calls only need to
know *which app* is calling (for limits and analytics), so an API key is enough.
Admin actions change what users see, so they also need a short-lived (30 min)
token carrying the scope of that action. Roles are API products:
`exp-admin-viewer` (read), `exp-admin-editor` (+ write: register, edit, cancel)
and `exp-admin-lifecycle` (+ start, arms, scale, kill). An app can only mint the
scopes its product grants, so an editor cannot start an experiment even with a
valid token (403).

**Checked twice.** The backend trusts `X-Scopes` only because Cloud Run is
private and only the proxy can call it, and the proxy strips any `X-Scopes` a
client sends. The backend still checks the scope itself, so a misconfigured
flow fails closed, and it records `X-Client-App` as the actor in the change
history. Roles are not stored in the backend at all.

**Spike arrest and quota do different jobs.** Spike arrest smooths bursts
(requests per second) and protects the backend right now; quota is the
commercial or fair-use allowance per minute per app, and comes from the API
product, so a tier change needs no proxy redeploy. Spike arrest runs first so a
burst is rejected before it consumes quota.

**Why the stream has its own target.** Apigee streams `text/event-stream`
responses event by event through an `EventFlow`, and its docs recommend a
separate TargetEndpoint for SSE so buffered and streamed responses do not share
one definition. The stream (`GET /config/stream`) pushes each new config
version to clients and is never cached. Every event's `id:` is the config
version, so a reconnecting EventSource resumes with `Last-Event-ID`; the
backend sends a randomized `retry:` hint and a heartbeat comment every 25 s so
idle streams are not cut, and validates `since` before it sends headers, so a
bad request still gets a normal 400 JSON error. The target's 5-minute I/O
timeout only bounds a silent stream; clients reconnect and resume.

**Caching readouts is safe for 5 seconds.** A readout scans every exposure of
an experiment; dashboards poll it. Results change slowly relative to 5 s, and
the cache key includes the whole query string, so different metrics or
guardrails never collide.

**One Cloud Run instance.** The demo backend (`-auth gateway`) keeps exposures and config in
memory, so `--max-instances 1` keeps every request on the same data. With the
ClickHouse and Redis adapters (already in the code) the service is stateless and
can scale out.

## Run it

Prerequisites: a Google Cloud project with billing enabled (free-trial credit),
an Apigee X evaluation organization provisioned in it, `gcloud` signed in, Go
1.26+, PowerShell.

```powershell
$env:EXP_PROJECT = 'apigee-gateway-demo'   # optional overrides: EXP_REGION, EXP_ENV, EXP_HOST
.\gateway\scripts\1-deploy-backend.ps1
.\gateway\scripts\2-deploy-proxies.ps1
.\gateway\scripts\3-setup-products.ps1
.\gateway\scripts\4-smoke-test.ps1
.\gateway\scripts\5-load-test.ps1
```

Lint locally (Node.js):

```powershell
npx apigeelint --profile apigeex -s gateway/apigee/proxies/experimentation-v1/apiproxy -f table.js
npx @redocly/cli lint gateway/openapi/experimentation-api.yaml
```

The one remaining apigeelint warning (TD002, "use a TargetServer") is deliberate:
Cloud Run checks that the ID token's audience equals the service URL, which the
target URL provides directly.
