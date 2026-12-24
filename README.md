# api-gateway

A distributed API gateway in Go with per-plan quotas and usage metering. Several
gateways share each customer's quota through Redis, and usage is recorded in Postgres
for billing.

The point is not another reverse proxy. It is to measure how accurate quotas and
billing stay when gateways and Redis crash.

> **Status:** the gateway works: load balancing, API keys, an admin API, monthly quotas
> and per-minute limits shared by three gateways, usage recorded in Postgres, and
> Prometheus metrics. Quota is checked either with one Redis script per request or from
> batches held in memory. Crash tests measure how far quotas and billing are off when
> things fail, and benchmarks compare the two quota modes.

## Requirements

- Go 1.26 or newer
- Docker with Compose 2.24.4 or newer
- GNU Make and a POSIX shell (Git Bash works on Windows)
- A C compiler for the race detector (`go test -race` needs cgo; on Windows use
  64-bit MinGW-w64)

## Quick start

```sh
make up     # create .env if missing, then start Redis, Postgres, 3 backends, 3 gateways
make test   # all tests, with the race detector
make lint   # go vet and golangci-lint (installed into ./bin on first use)
make chaos RUNS=1 OUT=   # a short crash test; see below
make bench  # the full benchmark, a little over an hour; see below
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
curl -H "Authorization: Bearer $TOKEN" \
  http://127.0.0.1:9091/admin/customers/<customer id>/usage   # -> {"used":1,"limit":100000,...}
```

## How a request flows

```mermaid
flowchart LR
    client[Client] --> id[Request ID] --> log[Access log] --> key[API key] --> limit[Body limit] --> quota[Quota] --> pick[Pick backend] --> fwd[Forward]
    fwd --> b1[backend1]
    fwd --> b2[backend2]
    fwd --> b3[backend3]
    hc[Health checks every 2 s] -.-> pick
    pg[(Postgres)] -.->|cached 5 s| key
    quota <-->|one script per request or batch| redis[(Redis)]
    quota -.->|usage totals every 1 s| pg
```

1. **Request ID.** A client's `X-Request-ID` is kept if it is 1 to 128 characters of
   `A-Z a-z 0-9 . _ -`; otherwise the gateway makes a random 128-bit one. It is sent
   to the backend, returned to the client, logged, and included in error bodies.
2. **API key.** `X-API-Key` is hashed and looked up (see below). A missing, malformed,
   unknown or revoked key gets `401`. The header is removed before the request goes
   further, so backends and logs never see the key.
3. **Body limit.** A declared `Content-Length` over 10 MiB gets `413` before anything
   is forwarded. A body without a length is cut off when it passes the limit.
4. **Quota.** The request is taken from the customer's minute and month, or
   refused with `429` (see below).
5. **Pick a backend.** The healthy backend with the fewest requests in flight, with
   ties broken by rotation. Choosing and counting happen under one lock, so two
   requests arriving together cannot both take the same idle backend.
6. **Forward** with `httputil.ReverseProxy`.

### Errors

| Situation | Status |
| --- | --- |
| Missing, malformed, unknown or revoked API key | `401` |
| Key not cached and Postgres unreachable | `503` |
| Per-minute limit reached | `429`, `Retry-After` until the next request fits |
| Monthly quota used up | `429`, `Retry-After` until the month ends |
| Quota cannot be checked | `503`, or allowed with `QUOTA_ON_REDIS_DOWN=open` |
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
  The cost is one TCP connection per request, and a DNS lookup if the backend is given by
  name. It is the largest cost found in the [benchmarks](#benchmarks).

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

A plan change applies at once; usage so far in the month is kept. A month is a UTC
calendar month.

### Quotas: simple mode

`QUOTA_MODE=simple`, the default. Every request runs one Lua script in Redis that checks both limits and takes from both,
or from neither. Redis runs scripts one at a time, so two gateways can never both take a
customer's last request. `TestLastRequestsAreSharedExactly` sends 1,000 requests at once
through three gateways for a customer with 100 left, starting with an empty Redis. It
checks that exactly 100 are served, that the backends received those 100 once each, and
that the usage record ends exactly at the limit.

Responses carry `X-Quota-Limit` and `X-Quota-Remaining` for the month.

- **The month comes from Redis's clock,** not the gateways'. A gateway passes the month
  it believes in, and the script refuses and corrects it if that is wrong.
- **The per-minute limit is a token bucket** that holds one minute of requests.
- **Scripts are never sent twice.** The Redis client's own retries are off, because a
  script whose reply was lost may have run.

### Quotas: batch mode

`QUOTA_MODE=batch`. A gateway borrows a **lease** of up to 50 requests (`BATCH_SIZE`) and
serves them from memory. Redis keeps two counts per customer and month: `used`, which
gateways have reported, and `leased`, which they hold and have not reported.

1. **Acquire.** When a lease is spent, one script checks that `used + leased` is below the
   limit and grants `max(1, min(50, a quarter of what is left))`. Batches shrink near the
   limit, so one gateway does not hold all of the rest.
2. **Report.** Every second a gateway sends each lease's total so far, which moves that
   part from `leased` to `used` and renews the lease for 10 s (`LEASE_TIME`). Totals are
   cumulative, so a repeated or late report changes nothing.
3. **Release.** A lease that is spent, unused for 5 s (`IDLE_RELEASE`) or from a past month
   is given back, as is everything on a clean stop. This waits for requests that hold part
   of the lease but have not been sent yet.
4. **Reclaim.** If a gateway crashes, its leases expire. The next acquire for that customer
   gives back what was not reported and deletes the lease in the same script, so that
   happens once.

**A slow gateway is not a dead one.** A paused gateway could wake up and spend a lease that
Redis has already given to someone else. So it stops using a lease 8 s after it *sent* the
last successful report, 2 s before Redis can expire it (`LEASE_SAFETY_MARGIN`), and checks
this on every request. `TestPausedGatewayDoesNotUseItsOldLease` covers it.

**Lost reports.** Requests that were sent but never reported are still in Postgres. After a
rejected report or a reclaim, the gateway raises `used` until `used + leased` is at least
the recorded total. Requests inside a live lease are already part of `leased`, so none is
counted twice. Unused quota in a live lease can hide missing requests, so the gateway
compares again every 10 s until the customer has no leases left.

**The per-minute limit** is applied by each gateway alone, as its share of the plan's limit:
`ceil(limit / live gateways)`. Gateways count each other through a heartbeat in Redis.

`X-Quota-Remaining` is approximate in this mode. If the quota is used up but part of it is
still leased, `Retry-After` is the lease time, because some of it may come back.

### What counts as used

A request counts if a backend may have received it, whatever the response. It is counted
when the connection to the backend is open, just before it is sent. If no connection was
ever opened (no healthy backend, connection refused, client already gone), its quota is
given back. `TestWhatCounts` covers each case.

### Usage record

Postgres is the billing record; Redis only enforces limits. Each gateway keeps a total
per customer and month, and writes changed totals every second. They are **cumulative
totals, not increments**, stored under an ID that is new at every start, and the database
keeps the larger value. A write that is repeated or arrives late therefore changes
nothing. A customer's usage is the sum over all gateways. If Postgres is down, totals
wait in memory.

### When Redis fails

Redis has no persistence, so after a restart it is empty. The first request of each
customer then rebuilds the quota from the usage record. Totals not yet written by other
gateways are missing from it, so a customer can go over the limit by at most what those
gateways served since their last write.

While Redis is unreachable, `QUOTA_ON_REDIS_DOWN` decides. In batch mode that starts once a
customer's lease is spent or past its deadline.

- `closed` (default): `503`. Never gives quota away.
- `open`: requests are allowed and still counted for billing. The monthly limit is not
  enforced, and each gateway applies the per-minute limit on its own. Once Redis is back,
  the gateways add this usage to it, also when Redis had kept its old data.

### Metrics

`GET /metrics` on the admin port, in Prometheus format and without a token: requests by
status, latency, Redis calls by script, quota decisions, leases granted, reclaimed and
rejected, live gateways, backend health, usage writes, and
`gateway_usage_unwritten_requests`, the number of requests a crash would lose right now.
Customers are never a label.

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
Requests still running after that are cut off and logged. Then the last usage totals are
written, with retries for up to 10 s, so a clean stop loses no usage. In batch mode the
leases are then given back. Compose gives
gateways 50 s to stop, because Docker's default of 10 s would kill them before that.

## Local stack

| Service | Host address | Notes |
| --- | --- | --- |
| gateway1..3 | `127.0.0.1:8090`..`8092` | Client traffic |
| gateway1..3 admin | `127.0.0.1:9091`..`9093` | Admin API, `/metrics`, `/healthz`, `/readyz` |
| backend1..3 | `127.0.0.1:8081`..`8083` | Demo servers that record every request ID they receive |
| Redis 7 | `127.0.0.1:6379` | No persistence: after a restart it starts empty |
| Postgres 16 | `127.0.0.1:5433` | Port 5433 avoids clashing with a local Postgres |
| migrate | | Applies the database migrations once, then exits; gateways start after it |

`make up` creates `.env` from `.env.example` on first run, with a random
`ADMIN_TOKEN`. Host ports can be changed there.

Migrations are SQL files run by goose under a Postgres advisory lock, in a one-shot
`migrate` container, so the gateways never need permission to change the schema.

`make test` runs the Postgres and Redis tests against the Compose servers, so run
`make up` first. Each test has its own Postgres schema and its own customer in Redis. Set
`TEST_DATABASE_URL` and `TEST_REDIS_URL` to use other servers. Without them those tests
are skipped, except in CI, where they fail instead.

### Demo backend

| Endpoint | What it does |
| --- | --- |
| `GET /healthz` | `200` while running |
| `GET /received` | JSON count of each `X-Request-ID` received; a count above 1 means a duplicate delivery |
| `DELETE /received` | Clears the record |
| anything else | Records the request ID and returns the backend's name; `?sleep=2s` waits first |

## Crash tests

`make chaos RUNS=20` starts stacks of its own, sends traffic through three gateways, and
breaks things: it kills gateways and Redis, and pauses gateways, Redis and Postgres. Then it
compares what the backends received with what was billed, and writes
[docs/RESULTS.md](docs/RESULTS.md). It fails if anything is further off than the design
explains. The stack that `make up` started is not touched.

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNS` | `20` | Crash runs per quota mode. Clean runs, which only stop gateways properly, are a quarter of that |
| `SEED` | `1` | First seed. A seed fixes the faults, their times and the traffic |
| `STACKS` | `2` | Stacks that run side by side. Use 1 on a small or busy machine |
| `OUT` | `docs/RESULTS.md` | Results file. Empty only prints |

Results of `make chaos RUNS=20 SEED=1`, on one laptop, from [docs/RESULTS.md](docs/RESULTS.md):

| Mode, runs | Served | Billing error | Most over a limit, one customer |
| --- | ---: | ---: | ---: |
| Simple, 20 with crashes | 114,127 | 1,775 (1.555%) | 39 requests |
| Batch, 20 with crashes | 121,639 | 1,928 (1.585%) | 58 requests |
| Simple, 5 with clean stops only | 15,310 | 0 | 0 |
| Batch, 5 with clean stops only | 15,842 | 0 | 37 requests |

- Every error was within the bound for its run, and all three broken gateways were noticed.
- The percentages are high because each of these runs kills a gateway three times in about
  40 s. What matters is the loss per crash: the last second or so of one gateway's traffic, and
  more if Postgres is away at that moment.
- Batch mode goes further over the limit than simple mode, as designed: a crashed gateway's
  unused quota is given back, and Redis cannot know how much of it was used.
- The 37 requests came without a gateway crash: Redis is killed in the clean runs too. It then
  forgets the quota that gateways had borrowed, and what they had used of it in the last moments
  is not in Postgres yet. The bill was still exact.
- The bounds for batch mode are wide. They assume that all quota lent to a crashed gateway
  was used, and the real excess was well below that.
- These runs do not compare speed.

To repeat one kind of run: `go run ./cmd/chaos -runs 1 -seed 7 -only "batch crash" -out ""`.

How it knows:

- **Billing.** Each backend keeps the ID of every request it received. That is compared with
  the usage record for each gateway process and customer, so errors cannot cancel out. After a
  kill, only requests since the last possible write may be missing. After a clean stop, none.
- **Quota.** Redis's `MONITOR` shows every write, also those inside Lua scripts. The runner
  replays them, so it can check each lease from outside the gateway.
- **The checks themselves.** The runner also builds three gateways with a mistake in them, and
  fails if the checks do not notice.
- **Runs that break off.** If Docker stalls and the runner cannot finish a run, it does that
  run once more and says so in the results. A failed check is never repeated.

## Benchmarks

`make bench` compares the quota modes and batch settings on a stack of its own, and writes
[docs/RESULTS.md](docs/RESULTS.md). It takes a little over an hour. Stop the stack from
`make up` first, and leave the machine alone: anything else that runs changes the numbers.

| Variable | Default | What it does |
| --- | --- | --- |
| `REPEATS` | `5` | Measurements of each setup |
| `RATE` | `1300` | Requests/s for the loads at a fixed rate |
| `WARM_UP` | `3s` | Load before each measurement |
| `MEASURE` | `10s` | Length of each measurement |
| `CRASH_RUNS` | `10` | Crash runs with each batch setting. 0 leaves them out |
| `OUT` | `docs/RESULTS.md` | Results file. Empty only prints |

Results of `make bench REPEATS=5 RATE=1300 WARM_UP=3s MEASURE=10s CRASH_RUNS=10`, on one laptop,
from [docs/RESULTS.md](docs/RESULTS.md). Each number is a median of 5; the ranges are there.

| | Simple | Batch |
| --- | ---: | ---: |
| Most requests/s | 3,313 | 3,739 |
| p50 / p99 at 1,300 requests/s | 2.86 / 9.57 ms | 2.32 / 7.72 ms |
| Most requests/s, Redis 2 ms further away | 2,837 | 3,728 |
| p50 / p99, Redis 2 ms further away | 6.02 / 14.37 ms | 2.39 / 12.74 ms |
| Redis calls per request, 30 customers | 1.000 | 0.111 |
| Redis calls per request, 1,000 customers | 1.000 | 2.218 |
| Redis CPU time per request, busy | 96.1 µs | 14.5 µs |

- **Batch mode helps most when Redis is further away.** With Redis on the same machine the gain
  is small. The added 2 ms is simulated, by a proxy that holds back Redis's replies.
- **Batch mode is worse for many quiet customers.** Every gateway reports every lease each
  second, so 1,000 customers who share the same traffic cause more than twice the Redis calls
  of simple mode, and p99 was higher too (23.74 against 15.45 ms).
- **Batch mode is not clearly better at p99** with 30 customers: the ranges of the two modes
  overlap, with and without the added delay.
- **Larger batches and rarer reports save Redis calls, but hardly any latency** while Redis is
  close. Batches of 200 needed 0.082 calls per request, and batches of 10 needed 0.265.
- **Batch settings did not visibly change the billing error after crashes.** It was 1.372% to
  1.820% with no order to it. That error comes from the time between writes to Postgres. In
  total customers got more over their limits in batch mode: 29 to 57 requests per run (medians),
  against 16 in simple mode. Ten runs each are too few to rank the batch settings.
- **New connections to backends cost more than quota checks.** In simple mode, keep-alives would
  raise the most requests/s from 3,313 to 5,826, but Go could then send a request twice. Giving
  backends by IP address, which saves the DNS lookup, lowered p50 from 2.86 to 2.01 ms.

How it is kept fair:

- The setups take turns, each time with new gateways and an empty Redis. Each gateway may run Go
  code on one CPU at a time.
- The load generator is a container beside the gateways. At a fixed rate, latency counts from
  when a request was due, so waiting behind a stall is not hidden.
- Every measurement also checks that all requests got `200`, reached a backend exactly once and
  were billed exactly. Otherwise the benchmark fails.

## Configuration

The gateway reads environment variables and checks all of them at startup. It
reports every bad value at once and exits. Error messages never include secrets.
`.env.example` lists each setting with its default.

## Known limits so far

- If a gateway crashes, the usage it counted since its last write to Postgres is lost.
- In simple mode, a request reserved in Redis but not sent when its gateway crashes stays
  counted in Redis until the month ends or Redis restarts. Billing is not affected.
- In batch mode, when a gateway crashes, the customer can go over the limit by what it had
  used from its leases but not reported to Redis. Afterwards Redis learns of the part that
  had reached Postgres.
- Those errors add up: after a gateway crash loses usage, a Redis crash makes the customer's
  quota forget it too, so it can be used again.
- If a gateway freezes between connecting to a backend and sending, the backend may give up on
  the connection. The client gets `502`, but the request is billed, as it may have arrived.
- In batch mode one gateway can refuse a customer while another still holds unused quota,
  until that gateway has used it or gone 5 s without a request for them.
- In batch mode the per-minute limit is approximate. Rounding up allows a Free customer 12
  a minute on three gateways instead of 10, and a customer whose traffic mostly reaches
  one gateway is limited too early.
- In batch mode a request can be sent after its lease has expired, if the gateway pauses
  between the check and sending, or if connecting to a backend is slow while the lease
  could not be renewed. It is still billed.
- In batch mode, requests that Redis missed can stay hidden behind the unused part of live
  leases until those shrink or end. Billing is not affected.
- Batch mode relies on Redis's clock not running ahead by more than the 2 s margin within
  one lease time. If it did, Redis could give a lease away while it is still in use.
- The token bucket can allow up to twice the per-minute limit in the first 60 s after a
  pause: a full bucket plus its refill.
- With `open` and Redis down, three gateways may together allow three times the
  per-minute limit.
- When Redis does not answer at all, each request waits up to 500 ms (`REDIS_TIMEOUT`)
  before it is refused or allowed.
- One Redis and one Postgres, with no failover.
- One connection per backend request, because keep-alives are off (see above). If backends are
  given by name, each request also needs a DNS lookup.
- In batch mode the number of Redis calls grows with the number of active customers, so with
  many quiet customers it is higher than in simple mode.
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
cmd/bench              runs the benchmarks
cmd/chaos              runs the crash tests
internal/gateway       wires the parts together; client and admin servers, shutdown
internal/auth          API key check and its cache
internal/admin         admin API
internal/apikey        key generation and hashing
internal/quota         limits: Redis scripts, leases, rebuilding, behaviour when Redis is down
internal/usage         cumulative usage totals, written to Postgres
internal/metrics       Prometheus metrics
internal/store         Postgres queries and SQL migrations
internal/proxy         reverse proxy, error mapping, retry, request IDs, access log, body limit
internal/balancer      least-connections backend pool
internal/health        backend health checks
internal/clock         clock interface with real and fake versions, so tests never sleep
internal/config        settings from environment variables
internal/probe         self health check for distroless containers
internal/demobackend   demo backend
internal/bench         benchmarks: what is compared, checks, tables
internal/chaos         crash tests: faults, load, checks, results
internal/stack         throwaway Compose stacks for tests, and gateways built with changed source
```
