# api-gateway

A distributed API gateway in Go with per-plan quotas and usage metering. Several
gateways share each customer's quota through Redis, and usage is recorded in Postgres
for billing.

The point is not another reverse proxy. It is to measure how accurate quotas and
billing stay when gateways and Redis crash.

> **Status:** the proxy layer works: least-connections load balancing, health checks,
> clear errors, request IDs, JSON logs and clean shutdown, with three gateways in the
> local stack. API keys, quotas, usage metering and the crash tests are not built yet.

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

Send a request through a gateway:

```sh
curl -i -H 'X-Request-ID: hello' http://127.0.0.1:8090/   # -> backendN, X-Request-ID: hello
curl http://127.0.0.1:9091/readyz                          # -> {"ready":true,"healthy_backends":3,...}
```

## How a request flows

```mermaid
flowchart LR
    client[Client] --> id[Request ID] --> log[Access log] --> limit[Body limit] --> pick[Pick backend] --> fwd[Forward]
    fwd --> b1[backend1]
    fwd --> b2[backend2]
    fwd --> b3[backend3]
    hc[Health checks every 2 s] -.-> pick
```

1. **Request ID.** A client's `X-Request-ID` is kept if it is 1 to 128 characters of
   `A-Z a-z 0-9 . _ -`; otherwise the gateway makes a random 128-bit one. It is sent
   to the backend, returned to the client, logged, and included in error bodies.
2. **Body limit.** A declared `Content-Length` over 10 MiB gets `413` before anything
   is forwarded. A body without a length is cut off when it passes the limit.
3. **Pick a backend.** The healthy backend with the fewest requests in flight, with
   ties broken by rotation. Choosing and counting happen under one lock, so two
   requests arriving together cannot both take the same idle backend.
4. **Forward** with `httputil.ReverseProxy`.

### Errors

| Situation | Status |
| --- | --- |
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

`make up` creates `.env` from `.env.example` on first run, with a random
`ADMIN_TOKEN`. Host ports can be changed there.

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

## Layout

```
cmd/gateway            gateway entry point
cmd/backend            demo backend entry point
internal/gateway       wires the parts together; client and admin servers, shutdown
internal/proxy         reverse proxy, error mapping, retry, request IDs, access log, body limit
internal/balancer      least-connections backend pool
internal/health        backend health checks
internal/clock         clock interface with real and fake versions, so tests never sleep
internal/config        settings from environment variables
internal/probe         self health check for distroless containers
internal/demobackend   demo backend
```
