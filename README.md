# api-gateway

A distributed API gateway in Go with per-plan quotas and usage metering. Several
gateways share each customer's quota through Redis, and usage is recorded in Postgres
for billing.

The point is not another reverse proxy. It is to measure how accurate quotas and
billing stay when gateways and Redis crash.

> **Status:** the proxy layer and API keys work: least-connections load balancing,
> health checks, clear errors, request IDs, JSON logs, clean shutdown, customers on
> plans, hashed API keys and an admin API, with three gateways in the local stack.
> Quotas, usage metering and the crash tests are not built yet.

## Requirements

- Go 1.26 or newer
- Docker with Compose v2
- GNU Make and a POSIX shell (Git Bash works on Windows)
- A C compiler for the race detector (`go test -race` needs cgo; on Windows use
  64-bit MinGW-w64)

## Quick start

```sh
make up     # create .env if missing, then start Redis, Postgres, 3 backends, 3 gateways
make test   # all tests, with the race detector
make lint   # go vet and golangci-lint (installed into ./bin on first use)
make down   # stop everything; Postgres data is kept in a volume
```

Every client request needs an API key. Create a customer and a key through the admin
API on any gateway's admin port, using `ADMIN_TOKEN` from `.env`:

```sh
TOKEN=$(grep '^ADMIN_TOKEN=' .env | cut -d= -f2-)
curl -H "Authorization: Bearer $TOKEN" -d '{"name":"Acme","plan":"pro"}' \
  http://127.0.0.1:9091/admin/customers               # -> {"id":"<customer id>",...}
curl -X POST -H "Authorization: Bearer $TOKEN" \
  http://127.0.0.1:9091/admin/customers/<customer id>/keys   # -> {"key":"gwk_...",...}
```

Then send a request through a gateway:

```sh
curl -i -H 'X-API-Key: gwk_...' -H 'X-Request-ID: hello' http://127.0.0.1:8090/
                                     # -> backendN, X-Request-ID: hello
curl -i http://127.0.0.1:8090/       # -> 401 without a key
curl http://127.0.0.1:9091/readyz    # -> {"ready":true,"healthy_backends":3,...}
```

## How a request flows

```mermaid
flowchart LR
    client[Client] --> id[Request ID] --> log[Access log] --> key[API key] --> limit[Body limit] --> pick[Pick backend] --> fwd[Forward]
    fwd --> b1[backend1]
    fwd --> b2[backend2]
    fwd --> b3[backend3]
    hc[Health checks every 2 s] -.-> pick
    pg[(Postgres)] -.->|cached 5 s| key
```

1. **Request ID.** A client's `X-Request-ID` is kept if it is 1 to 128 characters of
   `A-Z a-z 0-9 . _ -`; otherwise the gateway makes a random 128-bit one. It is sent
   to the backend, returned to the client, logged, and included in error bodies.
2. **API key.** `X-API-Key` is hashed and looked up (see below). A missing, malformed,
   unknown or revoked key gets `401`. The header is removed before the request goes
   further, so backends and logs never see the key.
3. **Body limit.** A declared `Content-Length` over 10 MiB gets `413` before anything
   is forwarded. A body without a length is cut off when it passes the limit.
4. **Pick a backend.** The healthy backend with the fewest requests in flight, with
   ties broken by rotation. Choosing and counting happen under one lock, so two
   requests arriving together cannot both take the same idle backend.
5. **Forward** with `httputil.ReverseProxy`.

### Errors

| Situation | Status |
| --- | --- |
| Missing, malformed, unknown or revoked API key | `401` |
| Key not cached and Postgres unreachable | `503` |
| No healthy backend | `503` |
| Connection to the backend could not be opened | tried once on another backend, then `502` |
| No response headers within 30 s | `504` |
| Connection broke after the request was sent | `502`, never retried |
| Body too large | `413` |
| Client went away | logged as `499` |

Error bodies are JSON: `{"error": "...", "request_id": "..."}`.

### Never sending a request twice

A request that may have reached a backend is never sent again, because a `POST`
could then run twice. Two details make that hold:

- **One retry, only when nothing was sent.** If the connection to a backend cannot be
  opened, the request never left the gateway, so it goes to one other healthy
  backend. Any later failure is returned as it is.
- **Keep-alives to backends are off.** Go's `http.Transport` re-sends idempotent
  requests (`GET`, `HEAD`, ...) by itself when a *reused* connection fails after the
  request was written. A backend may already have run it. With a new connection per
  request, nothing is ever reused, so that retry cannot happen. The test
  `TestDefaultTransportWouldRetry` shows a default transport delivering one `GET`
  twice; `TestBrokenConnectionIs502AndNotRetried` shows this gateway delivering it once.
  The cost is one TCP connection per request; the benchmark will measure it.

### API keys

A key is `gwk_` followed by 32 random bytes in base64url, 256 bits in all. Only its
SHA-256 hash is stored; the key is shown once, when it is created. A plain hash is
enough because the key is random: unlike a password there is nothing to guess, and a
slow hash would only add latency to every request.

Each gateway caches lookups for 5 s (`AUTH_CACHE_TTL`), including keys that were not
found, so repeated bad keys do not reach Postgres every time. Concurrent requests for
the same key share one query. A revoked key or a plan change therefore reaches every
gateway within 5 s. Malformed keys are refused without a lookup.

The cache holds at most 100,000 keys (`AUTH_CACHE_SIZE`). When it is full a random
entry is dropped, and entries unused for a minute are swept.

**When Postgres is down,** a key the gateway has already seen keeps working on its last
result, and the gateway retries the lookup once per 5 s per key rather than on every
request. A key it has never seen gets `503`, not `401`, because the gateway cannot
tell whether it is valid.

### Admin API

On each gateway's admin port. Every `/admin/` route needs
`Authorization: Bearer <ADMIN_TOKEN>`; the token is compared in constant time.
`/healthz` and `/readyz` need no token.

| Route | Body | Result |
| --- | --- | --- |
| `POST /admin/customers` | `{"name": "Acme", "plan": "pro"}` | `201` with the customer |
| `POST /admin/customers/{id}/keys` | | `201` with `{"id", "customer_id", "key"}`; the only time the key is shown |
| `POST /admin/keys/{id}/revoke` | | `204`; revoking twice is fine |
| `PUT /admin/customers/{id}/plan` | `{"plan": "enterprise"}` | `200` with the customer |
| `GET /admin/customers/{id}/usage?period=2027-01` | | `200` with `used` and `limit`; the period defaults to the current UTC month |

Errors: `400` for a bad body or period, `401` without the token, `404` for an unknown
customer or key, `422` for an unknown plan, `503` when Postgres is unreachable.

### Plans

| Plan | Per minute | Per month |
| --- | ---: | ---: |
| `free` | 10 | 1,000 |
| `pro` | 100 | 100,000 |
| `enterprise` | 1,000 | 5,000,000 |

A plan change applies at once; usage so far in the month is kept. The limits are
stored now, and enforcing them is the next step.

### Health checks

Each gateway checks every backend's `/healthz` every 2 s with a 1 s timeout. Three
failures in a row remove a backend; two successes bring it back. At startup every
backend is unhealthy and checked at once, and a single success is enough, so a
gateway is ready in milliseconds rather than after two intervals.

`TestBackendFailureUnderLoad` kills one of three backends while 8 clients send
requests nonstop. After the health checks remove it, every request succeeds on the
other two, and none is even tried on the dead one. Health-check time runs on a fake
clock, so the test does not sleep.

### Shutdown

On `SIGTERM` a gateway turns `/readyz` to `503` (`"draining": true`), stops accepting
connections, and gives active requests up to 30 s (`SHUTDOWN_TIMEOUT`) to finish.
Requests still running after that are cut off and logged.

## Local stack

| Service | Host address | Notes |
| --- | --- | --- |
| gateway1..3 | `127.0.0.1:8090`..`8092` | Client traffic |
| gateway1..3 admin | `127.0.0.1:9091`..`9093` | `/healthz`, `/readyz` |
| backend1..3 | `127.0.0.1:8081`..`8083` | Demo servers that record every request ID they receive |
| Redis 7 | `127.0.0.1:6379` | No persistence: after a restart it starts empty |
| Postgres 16 | `127.0.0.1:5433` | Port 5433 avoids clashing with a local Postgres |
| migrate | | Applies the database migrations once, then exits; gateways start after it |

`make up` creates `.env` from `.env.example` on first run, with a random
`ADMIN_TOKEN`. Host ports can be changed there.

Migrations are SQL files run by goose under a Postgres advisory lock, in a one-shot
`migrate` container, so the gateways never need permission to change the schema.

`make test` runs the Postgres tests against the Compose database, each in its own
schema, so run `make up` first. Set `TEST_DATABASE_URL` to use another database.
Without it the Postgres tests are skipped, except in CI, where they fail instead.

### Demo backend

| Endpoint | What it does |
| --- | --- |
| `GET /healthz` | `200` while running |
| `GET /received` | JSON count of each `X-Request-ID` received; a count above 1 means a duplicate delivery |
| `DELETE /received` | Clears the record |
| anything else | Records the request ID and returns the backend's name; `?sleep=2s` waits first |

## Configuration

The gateway reads environment variables and checks all of them at startup. It
reports every bad value at once and exits. Error messages never include secrets.
`.env.example` lists each setting with its default.

## Known limits so far

- One connection per backend request, because keep-alives are off (see above).
- A request on a connection the backend had already accepted when it died gets `502`:
  it may have arrived, so it is not retried.
- Each gateway balances on its own view of in-flight requests; gateways do not share it.
- A revoked key or a plan change can take up to 5 s (`AUTH_CACHE_TTL`) to reach every
  gateway.
- A flood of distinct, well-formed random keys still reaches Postgres once per key.
  The cache bounds memory, not database load.
- If one gateway loses Postgres while the others keep it, that gateway keeps accepting
  a key revoked in the meantime until it reconnects.

## Layout

```
cmd/gateway            gateway entry point
cmd/backend            demo backend entry point
cmd/migrate            applies database migrations, then exits
internal/gateway       wires the parts together; client and admin servers, shutdown
internal/auth          API key check and its cache
internal/admin         admin API
internal/apikey        key generation and hashing
internal/store         Postgres queries and SQL migrations
internal/proxy         reverse proxy, error mapping, retry, request IDs, access log, body limit
internal/balancer      least-connections backend pool
internal/health        backend health checks
internal/clock         clock interface with real and fake versions, so tests never sleep
internal/config        settings from environment variables
internal/probe         self health check for distroless containers
internal/demobackend   demo backend
```
